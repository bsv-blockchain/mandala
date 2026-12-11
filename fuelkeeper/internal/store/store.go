// Package store is fuelKeeper's reservation database (spec §4.4, §4.5): the
// fuel_reservations compare-and-set state machine, the all-or-nothing
// /consume batch, the per-requester quota gate (§4.3 step 2) and the deny
// list (§4.8).
//
// One query set serves SQLite and Postgres: every statement is written once
// with `?` placeholders and rebound to `$1..$n` by q when the driver is
// Postgres. Time comes only from the clock injected at Open (unix seconds);
// SQL now() is never used, so tests and both engines agree on every
// timestamp.
//
// Every transition is a CAS: the UPDATE carries the expected current status
// (and the owning request or txid) in its WHERE clause, so a lost race
// affects zero rows instead of overwriting another actor's state.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers "pgx"
	_ "github.com/mattn/go-sqlite3"    // registers "sqlite3" (CGO)
)

// Driver names accepted by Open (the FK_DB_DRIVER values).
const (
	DriverSQLite   = "sqlite"
	DriverPostgres = "postgres"
)

// Status is a fuel_reservations.status value (spec §4.5).
type Status string

const (
	StatusReserving     Status = "reserving"
	StatusReserved      Status = "reserved"
	StatusConsumed      Status = "consumed"
	StatusReleased      Status = "released"
	StatusDropped       Status = "dropped"
	StatusSpentExternal Status = "spent_external"
)

var allStatuses = []Status{StatusReserving, StatusReserved, StatusConsumed, StatusReleased, StatusDropped, StatusSpentExternal}

// QuotaVerdict is the outcome of BeginRequest (spec §4.3 step 2).
type QuotaVerdict string

const (
	VerdictOK          QuotaVerdict = "ok"
	VerdictNonceUsed   QuotaVerdict = "nonce_used"
	VerdictQuota       QuotaVerdict = "quota"
	VerdictUnavailable QuotaVerdict = "unavailable"
)

// Consume refusal reasons. Byte-exact: they travel verbatim to the overlay.
const (
	ReasonConsumedByOther = "consumed by another txid"
	ReasonReservedByOther = "reserved by another request"
	ReasonUnknown         = "unknown"
)

// ErrCommitConflict means at least one pair was no longer `reserving` for the
// committing request (the sweeper or another request got there first). The
// whole commit was rolled back.
var ErrCommitConflict = errors.New("store: commit conflict: a pair is no longer reserving for this request")

// Store is the reservation database handle. Safe for concurrent use.
type Store struct {
	db     *sql.DB
	driver string
	now    func() time.Time
}

// Reservation is one fuel_reservations row.
type Reservation struct {
	Outpoint         string
	Satoshis         uint64
	FuelScript       string
	FuelBeef         string
	DerivationPrefix string
	DerivationSuffix string
	RequestID        string
	Requester        string
	AssetID          string
	PairIndex        int
	FeeScript        string
	FeePrefix        string // BRC-207 derivation prefix of the fee output
	FeeSuffix        string // BRC-207 derivation suffix of the fee output
	FeeAmount        string
	Status           Status
	NeedsRecheck     bool
	Txid             string
	ExpiresAt        int64
	SettledAt        *int64
	CreatedAt        int64
	UpdatedAt        int64
	// RecheckAt and RecheckGap (unix seconds, seconds) schedule rule 2's
	// watch of a cleared released row: the next chain re-check is due at
	// RecheckAt; RecheckGap is the gap that produced it. 0 = not watched.
	// Every consume, release and settle zeroes both, so a row that comes
	// back to the watch starts its back-off over.
	RecheckAt  int64
	RecheckGap int64
}

// Quotas are the per-requester and global draft limits (spec §4.3 step 2).
// A limit ≤ 0 refuses every request (fail closed).
//
// InFlightTTL (seconds) is how long an admitted request that has neither
// committed nor ended (EndRequest) keeps counting as in flight: it bounds the
// damage of a draft that died without cleaning up. The drafter passes the
// reserving TTL, which already bounds how long a draft may hold fuel.
type Quotas struct {
	MaxOutstanding   int
	DailyPairs       int
	PairsPerMinute   int
	GlobalDailyPairs int
	InFlightTTL      int64
}

// Candidate is a fuel output that may be claimed for a draft.
type Candidate struct {
	Outpoint         string
	Satoshis         uint64
	FuelScript       string
	FuelBeef         string
	DerivationPrefix string
	DerivationSuffix string
}

// CommitPair carries the per-pair values written at commit (§4.3 step 10).
type CommitPair struct {
	Outpoint  string
	FeeScript string
	FeePrefix string
	FeeSuffix string
	FeeAmount string
}

// ConsumeItem is one outpoint of a /consume batch with the request the
// submitter claims to hold it under.
type ConsumeItem struct {
	Outpoint  string
	RequestID string
}

// ConsumeRefusal names the first refused outpoint (in caller order) and why.
type ConsumeRefusal struct {
	Outpoint string
	Reason   string
}

// Open connects, applies the schema (idempotent) and returns the store.
// driver is "sqlite" (dsn is a file path) or "postgres" (dsn is a pgx URL).
func Open(driver, dsn string, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	var sqlDriver, sqlDSN string
	switch driver {
	case DriverSQLite:
		path := strings.TrimPrefix(dsn, "file:")
		if path == "" || strings.ContainsAny(path, "?#") {
			return nil, fmt.Errorf("store: sqlite dsn must be a plain file path, got %q", dsn)
		}
		sqlDriver = "sqlite3"
		// _txlock=immediate: every BeginTx is BEGIN IMMEDIATE, which takes the
		// write lock up front; this is what serializes BeginRequest and
		// Consume on SQLite (also across processes sharing the file).
		sqlDSN = "file:" + path + "?_txlock=immediate&_busy_timeout=5000&_journal_mode=WAL"
	case DriverPostgres:
		if dsn == "" {
			return nil, errors.New("store: empty postgres dsn")
		}
		sqlDriver, sqlDSN = "pgx", dsn
	default:
		return nil, fmt.Errorf("store: unsupported driver %q (want %q or %q)", driver, DriverSQLite, DriverPostgres)
	}
	db, err := sql.Open(sqlDriver, sqlDSN)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	if driver == DriverSQLite {
		// One connection: SQLite has one writer anyway, and a single
		// connection makes in-process serialization exact.
		db.SetMaxOpenConns(1)
	}
	s := &Store{db: db, driver: driver, now: now}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	schema := schemaSQLite
	if s.driver == DriverPostgres {
		schema = schemaPostgres
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if s.driver == DriverPostgres {
		// Two processes starting at once would race CREATE ... IF NOT EXISTS
		// on the catalog; DDL is transactional in Postgres, so serialize it.
		if _, err := tx.ExecContext(ctx, s.q(`SELECT pg_advisory_xact_lock(hashtext(?))`), "fuelkeeper.store.migrate"); err != nil {
			return fmt.Errorf("store: migrate lock: %w", err)
		}
	}
	// Columns first: an index in the schema may name an added column.
	for _, c := range addedColumns {
		if err := s.addColumn(ctx, tx, c); err != nil {
			return err
		}
	}
	for _, stmt := range strings.Split(schema, ";") {
		if stmt = strings.TrimSpace(stmt); stmt == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
	}
	// A database from before the rule-2 watch holds released rows already
	// cleared (needs_recheck=0) whose draft was signed: the signature stays
	// spendable while the fuel is, so put them back on the watch, due now.
	// Idempotent: today a signed released row is always on the watch until
	// it is found spent (SetRechecked), so only such old rows match.
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE fuel_reservations SET recheck_at=?
  WHERE status='released' AND needs_recheck=0 AND recheck_at=0 AND fee_script IS NOT NULL AND fee_script<>''`), s.unix()); err != nil {
		return fmt.Errorf("store: migrate: watch cleared rows: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: migrate commit: %w", err)
	}
	return nil
}

// addColumn adds c to its table when the table exists without it (a database
// created by an older keeper). A missing table is left to the schema.
func (s *Store) addColumn(ctx context.Context, tx *sql.Tx, c addedColumn) error {
	if s.driver == DriverPostgres {
		// No-op when the table does not exist yet or already has the column.
		if _, err := tx.ExecContext(ctx, `DO $$ BEGIN IF to_regclass('`+c.table+`') IS NOT NULL THEN
  ALTER TABLE `+c.table+` ADD COLUMN IF NOT EXISTS `+c.ddl+`; END IF; END $$`); err != nil {
			return fmt.Errorf("store: migrate add %s.%s: %w", c.table, c.column, err)
		}
		return nil
	}
	var tables, cols int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, c.table).Scan(&tables); err != nil {
		return fmt.Errorf("store: migrate inspect %s: %w", c.table, err)
	}
	if tables == 0 {
		return nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, c.table, c.column).Scan(&cols); err != nil {
		return fmt.Errorf("store: migrate inspect %s.%s: %w", c.table, c.column, err)
	}
	if cols > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE `+c.table+` ADD COLUMN `+c.ddl); err != nil {
		return fmt.Errorf("store: migrate add %s.%s: %w", c.table, c.column, err)
	}
	return nil
}

// q rebinds `?` placeholders to `$1..$n` for Postgres; SQLite takes the query
// unchanged. A `?` inside a single-quoted SQL literal is left alone (an
// escaped quote, written as two quotes, toggles the state twice and stays
// balanced).
func (s *Store) q(query string) string {
	if s.driver != DriverPostgres {
		return query
	}
	return rebindDollar(query)
}

func rebindDollar(query string) string {
	var b strings.Builder
	b.Grow(len(query) + 16)
	n, inQuote := 0, false
	for i := 0; i < len(query); i++ {
		c := query[i]
		switch {
		case c == '\'':
			inQuote = !inQuote
			b.WriteByte(c)
		case c == '?' && !inQuote:
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// forUpdate is the row-lock suffix for reads inside a Postgres write
// transaction. SQLite has no FOR UPDATE; its BEGIN IMMEDIATE already holds
// the database write lock.
func (s *Store) forUpdate() string {
	if s.driver == DriverPostgres {
		return " FOR UPDATE"
	}
	return ""
}

func (s *Store) unix() int64 { return s.now().Unix() }

func satsToDB(v uint64) (int64, error) {
	if v > math.MaxInt64 {
		return 0, fmt.Errorf("store: satoshis %d exceeds int64", v)
	}
	return int64(v), nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

const reservationCols = `outpoint, satoshis, fuel_script, fuel_beef, derivation_prefix, derivation_suffix,
  request_id, requester, asset_id, pair_index, fee_script, fee_prefix, fee_suffix, fee_amount,
  status, needs_recheck, txid, expires_at, settled_at, created_at, updated_at, recheck_at, recheck_gap`

func scanReservations(rows *sql.Rows) ([]Reservation, error) {
	defer rows.Close()
	var out []Reservation
	for rows.Next() {
		var (
			r                          Reservation
			sats                       int64
			reqID, requester, assetID  sql.NullString
			feeScript, feeAmount, txid sql.NullString
			feePrefix, feeSuffix       sql.NullString
			status                     string
			needsRecheck               int64
			settledAt                  sql.NullInt64
		)
		if err := rows.Scan(&r.Outpoint, &sats, &r.FuelScript, &r.FuelBeef, &r.DerivationPrefix, &r.DerivationSuffix,
			&reqID, &requester, &assetID, &r.PairIndex, &feeScript, &feePrefix, &feeSuffix, &feeAmount,
			&status, &needsRecheck, &txid, &r.ExpiresAt, &settledAt, &r.CreatedAt, &r.UpdatedAt, &r.RecheckAt, &r.RecheckGap); err != nil {
			return nil, fmt.Errorf("store: scan reservation: %w", err)
		}
		if sats < 0 {
			return nil, fmt.Errorf("store: negative satoshis on %s", r.Outpoint)
		}
		r.Satoshis = uint64(sats)
		r.RequestID, r.Requester, r.AssetID = reqID.String, requester.String, assetID.String
		r.FeeScript, r.FeeAmount, r.Txid = feeScript.String, feeAmount.String, txid.String
		r.FeePrefix, r.FeeSuffix = feePrefix.String, feeSuffix.String
		r.Status = Status(status)
		r.NeedsRecheck = needsRecheck != 0
		if settledAt.Valid {
			v := settledAt.Int64
			r.SettledAt = &v
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: rows: %w", err)
	}
	return out, nil
}

func (s *Store) selectReservations(ctx context.Context, where string, args ...any) ([]Reservation, error) {
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT `+reservationCols+` FROM fuel_reservations WHERE `+where), args...)
	if err != nil {
		return nil, fmt.Errorf("store: query: %w", err)
	}
	return scanReservations(rows)
}

func (s *Store) exec(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := s.db.ExecContext(ctx, s.q(query), args...)
	if err != nil {
		return 0, fmt.Errorf("store: exec: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: rows affected: %w", err)
	}
	return n, nil
}

// ---------------------------------------------------------------------------
// §4.3 step 2: nonce + quota gate

// beginRequestLock is the Postgres advisory lock key every BeginRequest takes.
const beginRequestLock = "fuelkeeper.store.begin_request"

// BeginRequest records the request nonce and applies the quotas in one
// transaction serialized globally (SQLite: BEGIN IMMEDIATE via the DSN;
// Postgres: one pg_advisory_xact_lock for every requester, since the
// per-minute cap is global). Any verdict other than ok rolls back, so the
// nonce is only kept for requests that proceed.
//
// The request's rows are claimed only after this gate, so counting rows alone
// would let a concurrent burst through before any row exists. The admitted
// request's nonce row therefore carries its pair count, and every quota adds
// the requests still in flight: admitted within InFlightTTL, not yet ended
// (EndRequest) or committed (Commit ends it in the same transaction), each
// counting as outstanding and contributing the pairs it has not claimed yet.
// Each count is one SQL statement, so on Postgres (READ COMMITTED) a claim
// landing mid-check cannot be missed by both halves.
func (s *Store) BeginRequest(ctx context.Context, nonce, requester string, ts int64, pairs int, q Quotas) (QuotaVerdict, error) {
	if nonce == "" || requester == "" {
		return "", errors.New("store: BeginRequest needs nonce and requester")
	}
	if pairs < 0 {
		return "", errors.New("store: BeginRequest needs pairs >= 0")
	}
	now := s.unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("store: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if s.driver == DriverPostgres {
		if _, err := tx.ExecContext(ctx, s.q(`SELECT pg_advisory_xact_lock(hashtext(?))`), beginRequestLock); err != nil {
			return "", fmt.Errorf("store: begin-request lock: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx, s.q(`INSERT INTO fuel_requests(nonce, requester, ts, created_at, pairs) VALUES(?, ?, ?, ?, ?)
  ON CONFLICT(nonce) DO NOTHING`), nonce, requester, ts, now, pairs)
	if err != nil {
		return "", fmt.Errorf("store: insert nonce: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", fmt.Errorf("store: rows affected: %w", err)
	} else if n == 0 {
		return VerdictNonceUsed, nil
	}
	// The nonce is also the request id on every reservation row it claims,
	// which outlive the pruned fuel_requests row: a request id never repeats.
	var reused int
	if err := tx.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM fuel_reservations WHERE request_id=?`), nonce).Scan(&reused); err != nil {
		return "", fmt.Errorf("store: request id lookup: %w", err)
	}
	if reused > 0 {
		return VerdictNonceUsed, nil
	}
	count := func(query string, args ...any) (int, error) {
		var c int
		if err := tx.QueryRowContext(ctx, s.q(query), args...).Scan(&c); err != nil {
			return 0, fmt.Errorf("store: quota count: %w", err)
		}
		return c, nil
	}
	inFlightSince := now - q.InFlightTTL
	outstanding, err := count(`SELECT
  (SELECT COUNT(DISTINCT request_id) FROM fuel_reservations WHERE requester=? AND status='reserved' AND expires_at>?) +
  (SELECT COUNT(*) FROM fuel_requests WHERE requester=? AND pairs>0 AND created_at>? AND nonce<>?)`,
		requester, now, requester, inFlightSince, nonce)
	if err != nil {
		return "", err
	}
	if outstanding >= q.MaxOutstanding {
		return VerdictQuota, nil
	}
	daily, err := count(`SELECT
  (SELECT COUNT(*) FROM fuel_reservations WHERE requester=? AND created_at>?) +`+unclaimedInFlight(`q.requester=? AND `),
		requester, now-86400, requester, inFlightSince, nonce)
	if err != nil {
		return "", err
	}
	if daily >= q.DailyPairs {
		return VerdictQuota, nil
	}
	perMinute, err := count(`SELECT
  (SELECT COUNT(*) FROM fuel_reservations WHERE created_at>?) +`+unclaimedInFlight(``),
		now-60, inFlightSince, nonce)
	if err != nil {
		return "", err
	}
	if perMinute >= q.PairsPerMinute {
		return VerdictUnavailable, nil
	}
	globalDaily, err := count(`SELECT
  (SELECT COUNT(*) FROM fuel_reservations WHERE created_at>?) +`+unclaimedInFlight(``),
		now-86400, inFlightSince, nonce)
	if err != nil {
		return "", err
	}
	if globalDaily >= q.GlobalDailyPairs {
		return VerdictUnavailable, nil
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("store: commit: %w", err)
	}
	return VerdictOK, nil
}

// unclaimedInFlight is the scalar subquery summing, over the in-flight
// requests matching filter (a condition on alias q, ending in AND, or empty),
// the pairs each has not claimed a row for yet. Its placeholders, after
// filter's own: the in-flight cutoff, then the nonce to exclude.
func unclaimedInFlight(filter string) string {
	return `
  (SELECT CAST(COALESCE(SUM(CASE WHEN u.pairs > u.claimed THEN u.pairs - u.claimed ELSE 0 END), 0) AS BIGINT) FROM
    (SELECT q.pairs AS pairs, (SELECT COUNT(*) FROM fuel_reservations f WHERE f.request_id=q.nonce) AS claimed
     FROM fuel_requests q WHERE ` + filter + `q.pairs>0 AND q.created_at>? AND q.nonce<>?) u)`
}

// PruneRequests deletes fuel_requests rows whose request ts and admission
// time are both more than keep ago, and returns how many went. The caller
// picks keep at least the verifier's ts window (an older nonce is refused on
// its ts, so its row no longer guards a replay) and at least the in-flight
// TTL (an older row no longer counts for the quotas). A ts in the future
// keeps its row. A pruned nonce still cannot be reused while a reservation
// row carries it as request_id (BeginRequest checks).
func (s *Store) PruneRequests(ctx context.Context, keep time.Duration) (int64, error) {
	if keep <= 0 {
		return 0, errors.New("store: PruneRequests needs keep > 0")
	}
	cutoff := s.unix() - int64(keep/time.Second)
	return s.exec(ctx, `DELETE FROM fuel_requests WHERE ts<? AND created_at<?`, cutoff, cutoff)
}

// EndRequest takes an admitted request out of flight (BeginRequest): its
// unclaimed pairs stop counting, and it is no longer outstanding unless it
// has reserved rows. The drafter calls it on every path that did not commit.
func (s *Store) EndRequest(ctx context.Context, nonce string) error {
	_, err := s.exec(ctx, `UPDATE fuel_requests SET pairs=0 WHERE nonce=?`, nonce)
	return err
}

// ---------------------------------------------------------------------------
// §4.3 steps 4-10: candidates, claim, drop, release, commit

// ReleasedCandidates lists released rows with needs_recheck=0, oldest first.
// The drafter no longer calls it (spec §13 rev 3: a fuel output that reached
// `reserved` is never issued again, and Claim refuses every known outpoint);
// it is kept for the planned relink task and for inspection.
func (s *Store) ReleasedCandidates(ctx context.Context, limit int) ([]Candidate, error) {
	if limit <= 0 { // Postgres rejects a negative LIMIT; SQLite reads it as "all"
		return nil, nil
	}
	rows, err := s.selectReservations(ctx, `status='released' AND needs_recheck=0 ORDER BY updated_at, outpoint LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	out := make([]Candidate, 0, len(rows))
	for _, r := range rows {
		out = append(out, Candidate{Outpoint: r.Outpoint, Satoshis: r.Satoshis, FuelScript: r.FuelScript,
			FuelBeef: r.FuelBeef, DerivationPrefix: r.DerivationPrefix, DerivationSuffix: r.DerivationSuffix})
	}
	return out, nil
}

// claimSQL inserts a new outpoint as reserving. An outpoint the table already
// holds, in any state, is never taken again (ON CONFLICT DO NOTHING: 0 rows
// affected on both engines): every row was issued to a request once, and a
// row that reached `reserved` left a valid SINGLE|ANYONECANPAY signature with
// its holder, who could break a new holder's transaction by spending the
// same fuel and get the new holder denied (spec §13 rev 3, §4.5: no
// `released → reserving`). A released row stays released; only its last
// holder's late submit may still consume it (Consume).
const claimSQL = `INSERT INTO fuel_reservations
  (outpoint, satoshis, fuel_script, fuel_beef, derivation_prefix, derivation_suffix,
   request_id, requester, asset_id, pair_index, status, needs_recheck, expires_at, created_at, updated_at)
  VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'reserving', 0, ?, ?, ?)
  ON CONFLICT(outpoint) DO NOTHING`

// Claim atomically takes c for requestID (§4.3 step 5): true when this call
// inserted the row as reserving, false when the outpoint is already in the
// table (held by another request, or issued before in any state). Committed
// on its own.
func (s *Store) Claim(ctx context.Context, c Candidate, requestID, requester, assetID string, pairIndex int, reservingTTL int64) (bool, error) {
	if c.Outpoint == "" || requestID == "" || requester == "" {
		return false, errors.New("store: Claim needs outpoint, requestID and requester")
	}
	sats, err := satsToDB(c.Satoshis)
	if err != nil {
		return false, err
	}
	now := s.unix()
	n, err := s.exec(ctx, claimSQL, c.Outpoint, sats, c.FuelScript, c.FuelBeef, c.DerivationPrefix, c.DerivationSuffix,
		requestID, requester, assetID, pairIndex, now+reservingTTL, now, now)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// Drop marks a row this request holds as reserving → dropped (terminal; the
// funder took it between detach and verify). No-op if the CAS misses.
func (s *Store) Drop(ctx context.Context, outpoint, requestID string) error {
	_, err := s.exec(ctx, `UPDATE fuel_reservations SET status='dropped', updated_at=?
  WHERE outpoint=? AND request_id=? AND status='reserving'`, s.unix(), outpoint, requestID)
	return err
}

// ReleaseReserving moves this request's reserving rows → released with the
// given needs_recheck flag.
func (s *Store) ReleaseReserving(ctx context.Context, requestID string, needsRecheck bool) (int64, error) {
	return s.exec(ctx, `UPDATE fuel_reservations SET status='released', needs_recheck=?, updated_at=?
  WHERE request_id=? AND status='reserving'`, b2i(needsRecheck), s.unix(), requestID)
}

// ReleaseReservingOutpoint is sweeper rule 0 for one row: reserving →
// released with the given needs_recheck flag. The CAS carries the holding
// request as well as the status, so a row that moved on after the sweeper
// listed it (its drafter committed or released it) is never touched, and the
// check stays exact even if an outpoint were ever re-claimed (request ids are
// nonces and never repeat). True only when this call made the transition.
func (s *Store) ReleaseReservingOutpoint(ctx context.Context, outpoint, requestID string, needsRecheck bool) (bool, error) {
	if outpoint == "" || requestID == "" {
		return false, errors.New("store: ReleaseReservingOutpoint needs outpoint and requestID")
	}
	n, err := s.exec(ctx, `UPDATE fuel_reservations SET status='released', needs_recheck=?, updated_at=?
  WHERE outpoint=? AND request_id=? AND status='reserving'`, b2i(needsRecheck), s.unix(), outpoint, requestID)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// Commit moves every pair reserving → reserved for requestID in one
// transaction (§4.3 step 10). If any row misses the CAS, nothing changes and
// ErrCommitConflict is returned.
func (s *Store) Commit(ctx context.Context, requestID string, pairs []CommitPair, ttl int64) (int64, error) {
	if requestID == "" {
		return 0, errors.New("store: Commit needs requestID")
	}
	if len(pairs) == 0 {
		return 0, nil
	}
	now := s.unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("store: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Same global lock order as Consume (sorted outpoints): no Postgres deadlock.
	sorted := append([]CommitPair(nil), pairs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Outpoint < sorted[j].Outpoint })
	stmt := s.q(`UPDATE fuel_reservations SET status='reserved', fee_script=?, fee_prefix=?, fee_suffix=?, fee_amount=?, expires_at=?, updated_at=?
  WHERE outpoint=? AND request_id=? AND status='reserving'`)
	for _, p := range sorted {
		res, err := tx.ExecContext(ctx, stmt, p.FeeScript, p.FeePrefix, p.FeeSuffix, p.FeeAmount, now+ttl, now, p.Outpoint, requestID)
		if err != nil {
			return 0, fmt.Errorf("store: commit %s: %w", p.Outpoint, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("store: rows affected: %w", err)
		}
		if n != 1 {
			return 0, ErrCommitConflict
		}
	}
	// The request's reserved rows now carry its quota weight: end it.
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE fuel_requests SET pairs=0 WHERE nonce=?`), requestID); err != nil {
		return 0, fmt.Errorf("store: commit end request: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: commit: %w", err)
	}
	return int64(len(pairs)), nil
}

// ---------------------------------------------------------------------------
// overlay-facing: consume, release

type rowState struct {
	found        bool
	status       Status
	requestID    string
	txid         string
	needsRecheck bool
}

// decideConsume is the §4.5 consume table for one row. It returns write=true
// when the row must move to consumed(txid), or a non-empty refusal reason.
// write=false with no reason is an idempotent ok (already consumed by txid).
func decideConsume(st rowState, txid, requestID string) (write bool, reason string) {
	if !st.found {
		return false, ReasonUnknown
	}
	switch st.status {
	case StatusConsumed:
		if st.txid == txid {
			return false, ""
		}
		return false, ReasonConsumedByOther
	case StatusReserved:
		if st.requestID == requestID {
			return true, ""
		}
		return false, ReasonReservedByOther
	case StatusReleased:
		// Late submit of a released row (never re-drafted, §13 rev 3): only
		// its last holder, and only once the chain recheck cleared it.
		if !st.needsRecheck && st.requestID == requestID {
			return true, ""
		}
		return false, ReasonUnknown
	default: // reserving, dropped, spent_external, anything unexpected
		return false, ReasonUnknown
	}
}

// Consume applies the batch all-or-nothing in one transaction (§4.5
// POST /consume). A nil refusal means every row is now consumed(txid). Any
// refusal rolls the whole batch back and names the first refused outpoint in
// caller order; the error is nil in that case.
//
// Rows are locked in sorted outpoint order before any decision (Postgres
// SELECT ... FOR UPDATE; SQLite already holds the write lock from BEGIN
// IMMEDIATE). Commit and ReleaseEvicted use the same order, so overlapping
// multi-row transactions cannot deadlock each other.
func (s *Store) Consume(ctx context.Context, txid string, items []ConsumeItem) (*ConsumeRefusal, error) {
	if txid == "" {
		return nil, errors.New("store: Consume needs txid")
	}
	if len(items) == 0 {
		return nil, nil
	}
	for i, it := range items {
		if it.Outpoint == "" || it.RequestID == "" {
			return nil, fmt.Errorf("store: Consume item %d needs outpoint and requestID", i)
		}
	}
	now := s.unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	order := make([]string, 0, len(items))
	states := make(map[string]*rowState, len(items))
	for _, it := range items {
		if _, ok := states[it.Outpoint]; !ok {
			states[it.Outpoint] = &rowState{}
			order = append(order, it.Outpoint)
		}
	}
	sort.Strings(order)
	read := s.q(`SELECT status, request_id, txid, needs_recheck FROM fuel_reservations WHERE outpoint=?` + s.forUpdate())
	for _, op := range order {
		var (
			status         string
			reqID, rowTxid sql.NullString
			needsRecheck   int64
		)
		err := tx.QueryRowContext(ctx, read, op).Scan(&status, &reqID, &rowTxid, &needsRecheck)
		if errors.Is(err, sql.ErrNoRows) {
			continue // found=false → unknown
		}
		if err != nil {
			return nil, fmt.Errorf("store: consume read %s: %w", op, err)
		}
		*states[op] = rowState{found: true, status: Status(status), requestID: reqID.String, txid: rowTxid.String, needsRecheck: needsRecheck != 0}
	}

	write := s.q(`UPDATE fuel_reservations SET status='consumed', txid=?, settled_at=NULL, recheck_at=0, recheck_gap=0, updated_at=?
  WHERE outpoint=? AND status=?`)
	for _, it := range items {
		st := states[it.Outpoint]
		doWrite, reason := decideConsume(*st, txid, it.RequestID)
		if reason != "" {
			return &ConsumeRefusal{Outpoint: it.Outpoint, Reason: reason}, nil // deferred rollback
		}
		if !doWrite {
			continue
		}
		res, err := tx.ExecContext(ctx, write, txid, now, it.Outpoint, string(st.status))
		if err != nil {
			return nil, fmt.Errorf("store: consume %s: %w", it.Outpoint, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, fmt.Errorf("store: rows affected: %w", err)
		} else if n != 1 {
			// Unreachable while the row lock holds; refuse to guess.
			return nil, fmt.Errorf("store: consume %s: row changed under lock", it.Outpoint)
		}
		// A repeated outpoint later in the same batch now sees consumed(txid).
		st.status, st.txid, st.needsRecheck = StatusConsumed, txid, false
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit: %w", err)
	}
	return nil, nil
}

// ReleaseRequest is POST /release {requestId}: reserved rows of the request →
// released, needs_recheck=1. Never touches consumed rows.
func (s *Store) ReleaseRequest(ctx context.Context, requestID string) (int64, error) {
	return s.exec(ctx, `UPDATE fuel_reservations SET status='released', needs_recheck=1, recheck_at=0, recheck_gap=0, updated_at=?
  WHERE request_id=? AND status='reserved'`, s.unix(), requestID)
}

// ReleaseEvicted is POST /release {outpoints, txid} (eviction only):
// consumed(txid) → released, needs_recheck=1 for each listed outpoint, in one
// transaction. txid is kept on the row so /settle can still repair it.
func (s *Store) ReleaseEvicted(ctx context.Context, txid string, outpoints []string) (int64, error) {
	if txid == "" {
		return 0, errors.New("store: ReleaseEvicted needs txid")
	}
	if len(outpoints) == 0 {
		return 0, nil
	}
	now := s.unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("store: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	sorted := append([]string(nil), outpoints...)
	sort.Strings(sorted) // same global lock order as Consume
	stmt := s.q(`UPDATE fuel_reservations SET status='released', needs_recheck=1, recheck_at=0, recheck_gap=0, updated_at=?
  WHERE outpoint=? AND txid=? AND status='consumed'`)
	var total int64
	for _, op := range sorted {
		res, err := tx.ExecContext(ctx, stmt, now, op, txid)
		if err != nil {
			return 0, fmt.Errorf("store: release %s: %w", op, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("store: rows affected: %w", err)
		}
		total += n
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: commit: %w", err)
	}
	return total, nil
}

// ReleaseByRule4 is sweeper rule 4 with overlay proof: every unsettled
// consumed(txid) row → released, needs_recheck=1. A settled row is never
// released: its fee is already credited, so the tx it belongs to is real.
func (s *Store) ReleaseByRule4(ctx context.Context, txid string) (int64, error) {
	if txid == "" {
		return 0, errors.New("store: ReleaseByRule4 needs txid")
	}
	return s.exec(ctx, `UPDATE fuel_reservations SET status='released', needs_recheck=1, recheck_at=0, recheck_gap=0, updated_at=?
  WHERE txid=? AND status='consumed' AND settled_at IS NULL`, s.unix(), txid)
}

// ByTxid returns every row whose txid is txid, by pair index.
func (s *Store) ByTxid(ctx context.Context, txid string) ([]Reservation, error) {
	return s.selectReservations(ctx, `txid=? ORDER BY pair_index, outpoint`, txid)
}

// ByRequest returns every row whose request_id is requestID, by pair index.
func (s *Store) ByRequest(ctx context.Context, requestID string) ([]Reservation, error) {
	return s.selectReservations(ctx, `request_id=? ORDER BY pair_index, outpoint`, requestID)
}

// MarkSettled records a successful settle (§4.6): a consumed, released or
// spent_external row carrying this txid → consumed with settled_at. The
// released/spent_external cases repair a wrongful release, which /settle
// reaches only when the overlay admits the txid after the release (rule 4's
// 404 path); a tx the overlay evicted (410) or finally refused never settles.
func (s *Store) MarkSettled(ctx context.Context, outpoint, txid string) (bool, error) {
	if txid == "" {
		return false, errors.New("store: MarkSettled needs txid")
	}
	now := s.unix()
	n, err := s.exec(ctx, `UPDATE fuel_reservations SET status='consumed', needs_recheck=0, settled_at=?, recheck_at=0, recheck_gap=0, updated_at=?
  WHERE outpoint=? AND txid=? AND status IN ('consumed','released','spent_external')`, now, now, outpoint, txid)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// ---------------------------------------------------------------------------
// sweeper (§4.7)

// ExpiredReserving lists reserving rows past expires_at (rule 0).
func (s *Store) ExpiredReserving(ctx context.Context) ([]Reservation, error) {
	return s.selectReservations(ctx, `status='reserving' AND expires_at<? ORDER BY expires_at, outpoint`, s.unix())
}

// ExpireReserved moves reserved rows past expires_at → released,
// needs_recheck=1 (rule 1: the holder may have broadcast the bare draft).
func (s *Store) ExpireReserved(ctx context.Context) (int64, error) {
	now := s.unix()
	return s.exec(ctx, `UPDATE fuel_reservations SET status='released', needs_recheck=1, recheck_at=0, recheck_gap=0, updated_at=?
  WHERE status='reserved' AND expires_at<?`, now, now)
}

// inRecheck is the condition for a released row rule 2 still looks at:
// awaiting its first chain check (needs_recheck=1) or cleared but watched
// (recheck_at > 0).
const inRecheck = `status='released' AND (needs_recheck=1 OR recheck_at>0)`

// RecheckPending lists released rows due for a chain check (rule 2), oldest
// update first: rows awaiting their first check, and watched rows whose
// recheck_at has come.
func (s *Store) RecheckPending(ctx context.Context, limit int) ([]Reservation, error) {
	if limit <= 0 {
		return nil, nil
	}
	return s.selectReservations(ctx, `status='released' AND (needs_recheck=1 OR (recheck_at>0 AND recheck_at<=?))
  ORDER BY updated_at, outpoint LIMIT ?`, s.unix(), limit)
}

// SetRechecked records a rule-2 verdict: unspent → needs_recheck=0 (its last
// holder may submit late), and with watchGap > 0 the row stays watched: the
// next re-check is due watchGap seconds from now (watchGap ≤ 0 ends the
// watch); spent → spent_external (terminal, never watched). CAS on a released
// row rule 2 still looks at. The bool is true only when this call made the
// transition; false means the row moved on meanwhile (e.g. /settle repaired
// it to consumed), so the caller must not deny the requester on a stale
// verdict.
func (s *Store) SetRechecked(ctx context.Context, outpoint string, unspent bool, watchGap int64) (bool, error) {
	now := s.unix()
	query := `UPDATE fuel_reservations SET status='spent_external', needs_recheck=0, recheck_at=0, updated_at=?
  WHERE outpoint=? AND ` + inRecheck
	args := []any{now, outpoint}
	if unspent {
		at := int64(0)
		if watchGap > 0 {
			at = now + watchGap
		} else {
			watchGap = 0
		}
		query = `UPDATE fuel_reservations SET needs_recheck=0, recheck_at=?, recheck_gap=?, updated_at=?
  WHERE outpoint=? AND ` + inRecheck
		args = []any{at, watchGap, now, outpoint}
	}
	n, err := s.exec(ctx, query, args...)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// TouchRecheck moves a row rule 2 still looks at to the back of the
// RecheckPending queue (updated_at = now) without changing anything else, so
// a row whose chain check keeps failing cannot starve the rows behind it.
// CAS on the same condition: a row that moved on is left alone.
func (s *Store) TouchRecheck(ctx context.Context, outpoint string) error {
	if outpoint == "" {
		return errors.New("store: TouchRecheck needs outpoint")
	}
	_, err := s.exec(ctx, `UPDATE fuel_reservations SET updated_at=?
  WHERE outpoint=? AND `+inRecheck, s.unix(), outpoint)
	return err
}

// UnsettledConsumed lists consumed rows without settled_at whose last update
// is older than olderThan (rules 3 and 4), oldest first.
func (s *Store) UnsettledConsumed(ctx context.Context, olderThan time.Duration) ([]Reservation, error) {
	cutoff := s.unix() - int64(olderThan/time.Second)
	return s.selectReservations(ctx, `status='consumed' AND settled_at IS NULL AND updated_at<? ORDER BY updated_at, outpoint`, cutoff)
}

// ---------------------------------------------------------------------------
// deny list + health (§4.8)

// Deny adds requester to the deny list. Idempotent: an existing entry keeps
// its original reason and outpoint.
func (s *Store) Deny(ctx context.Context, requester, reason, outpoint string) error {
	if requester == "" {
		return errors.New("store: Deny needs requester")
	}
	_, err := s.exec(ctx, `INSERT INTO fuel_denylist(requester, reason, outpoint, created_at) VALUES(?, ?, ?, ?)
  ON CONFLICT(requester) DO NOTHING`, requester, reason, outpoint, s.unix())
	return err
}

// IsDenied reports whether requester is on the deny list.
func (s *Store) IsDenied(ctx context.Context, requester string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, s.q(`SELECT 1 FROM fuel_denylist WHERE requester=?`), requester).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: deny lookup: %w", err)
	}
	return true, nil
}

// Undeny removes requester from the deny list; true if an entry was removed.
func (s *Store) Undeny(ctx context.Context, requester string) (bool, error) {
	n, err := s.exec(ctx, `DELETE FROM fuel_denylist WHERE requester=?`, requester)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// Counts returns rows per status (every status present, zero if none), the
// released rows awaiting recheck, the consumed rows not yet settled, and the
// deny-list size.
func (s *Store) Counts(ctx context.Context) (map[Status]int, int, int, int, error) {
	m := make(map[Status]int, len(allStatuses))
	for _, st := range allStatuses {
		m[st] = 0
	}
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT status, COUNT(*) FROM fuel_reservations GROUP BY status`))
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("store: counts: %w", err)
	}
	for rows.Next() {
		var st string
		var c int
		if err := rows.Scan(&st, &c); err != nil {
			_ = rows.Close()
			return nil, 0, 0, 0, fmt.Errorf("store: counts scan: %w", err)
		}
		m[Status(st)] = c
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, 0, 0, 0, fmt.Errorf("store: counts rows: %w", err)
	}
	_ = rows.Close()
	scalar := func(query string) (int, error) {
		var c int
		if err := s.db.QueryRowContext(ctx, s.q(query)).Scan(&c); err != nil {
			return 0, fmt.Errorf("store: counts: %w", err)
		}
		return c, nil
	}
	recheck, err := scalar(`SELECT COUNT(*) FROM fuel_reservations WHERE status='released' AND needs_recheck=1`)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	unsettled, err := scalar(`SELECT COUNT(*) FROM fuel_reservations WHERE status='consumed' AND settled_at IS NULL`)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	denied, err := scalar(`SELECT COUNT(*) FROM fuel_denylist`)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	return m, recheck, unsettled, denied, nil
}

// truncateForTests empties all three tables (Postgres test path).
func (s *Store) truncateForTests(ctx context.Context) error {
	for _, t := range []string{"fuel_reservations", "fuel_requests", "fuel_denylist"} {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM `+t); err != nil {
			return fmt.Errorf("store: truncate %s: %w", t, err)
		}
	}
	return nil
}
