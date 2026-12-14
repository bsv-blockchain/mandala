package store

// Spec §4.4 plus the columns this implementation needs: fuel_beef (the
// proven source BEEF captured at claim, which the relink follow-up needs once
// the row has left the toolbox basket), derivation_prefix/suffix (the fuel
// output's own BRC-29 derivation, to sign it), pair_index (the fee output's
// vout inside its draft, needed by /settle), fee_prefix/fee_suffix (the
// BRC-207 remittance strings the fee output's `p color` key derives under;
// they replace the pre-1Color key_id), fuel_requests.pairs (the pair count of
// a request that is still in flight, which the quota gate counts before its
// rows exist), and recheck_at/recheck_gap (sweeper rule 2's schedule for
// re-checking a cleared released row whose signed draft is still spendable).
//
// Columns added after the first release are also listed in addedColumns, so
// migrate adds them to a database created by an older keeper.

// addedColumn is a column CREATE TABLE IF NOT EXISTS cannot add to an
// existing table.
type addedColumn struct{ table, column, ddl string }

var addedColumns = []addedColumn{
	{"fuel_requests", "pairs", "pairs INTEGER NOT NULL DEFAULT 0"},
	{"fuel_reservations", "fee_prefix", "fee_prefix TEXT"},
	{"fuel_reservations", "fee_suffix", "fee_suffix TEXT"},
	{"fuel_reservations", "recheck_at", "recheck_at BIGINT NOT NULL DEFAULT 0"},
	{"fuel_reservations", "recheck_gap", "recheck_gap BIGINT NOT NULL DEFAULT 0"},
}

const schemaSQLite = `
CREATE TABLE IF NOT EXISTS fuel_requests (
  nonce TEXT PRIMARY KEY, requester TEXT NOT NULL, ts INTEGER NOT NULL, created_at INTEGER NOT NULL,
  pairs INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS fuel_requests_requester ON fuel_requests(requester, created_at);
CREATE INDEX IF NOT EXISTS fuel_requests_created ON fuel_requests(created_at);
CREATE TABLE IF NOT EXISTS fuel_denylist (
  requester TEXT PRIMARY KEY, reason TEXT, outpoint TEXT, created_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS fuel_reservations (
  outpoint TEXT PRIMARY KEY, satoshis INTEGER NOT NULL, fuel_script TEXT NOT NULL, fuel_beef TEXT NOT NULL DEFAULT '',
  derivation_prefix TEXT NOT NULL DEFAULT '', derivation_suffix TEXT NOT NULL DEFAULT '',
  request_id TEXT, requester TEXT, asset_id TEXT, pair_index INTEGER NOT NULL DEFAULT 0,
  fee_script TEXT, fee_prefix TEXT, fee_suffix TEXT, fee_amount TEXT,
  status TEXT NOT NULL, needs_recheck INTEGER NOT NULL DEFAULT 0, txid TEXT,
  expires_at INTEGER NOT NULL, settled_at INTEGER,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  recheck_at BIGINT NOT NULL DEFAULT 0, recheck_gap BIGINT NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS fuel_reservations_status ON fuel_reservations(status, expires_at);
CREATE INDEX IF NOT EXISTS fuel_reservations_request ON fuel_reservations(request_id);
CREATE INDEX IF NOT EXISTS fuel_reservations_txid ON fuel_reservations(txid);
CREATE INDEX IF NOT EXISTS fuel_reservations_requester ON fuel_reservations(requester, created_at);
`

// Postgres: identical shape; INTEGER → BIGINT, BOOLEAN kept as INTEGER 0/1 for
// one query set across both engines.
const schemaPostgres = `
CREATE TABLE IF NOT EXISTS fuel_requests (
  nonce TEXT PRIMARY KEY, requester TEXT NOT NULL, ts BIGINT NOT NULL, created_at BIGINT NOT NULL,
  pairs INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS fuel_requests_requester ON fuel_requests(requester, created_at);
CREATE INDEX IF NOT EXISTS fuel_requests_created ON fuel_requests(created_at);
CREATE TABLE IF NOT EXISTS fuel_denylist (
  requester TEXT PRIMARY KEY, reason TEXT, outpoint TEXT, created_at BIGINT NOT NULL);
CREATE TABLE IF NOT EXISTS fuel_reservations (
  outpoint TEXT PRIMARY KEY, satoshis BIGINT NOT NULL, fuel_script TEXT NOT NULL, fuel_beef TEXT NOT NULL DEFAULT '',
  derivation_prefix TEXT NOT NULL DEFAULT '', derivation_suffix TEXT NOT NULL DEFAULT '',
  request_id TEXT, requester TEXT, asset_id TEXT, pair_index INTEGER NOT NULL DEFAULT 0,
  fee_script TEXT, fee_prefix TEXT, fee_suffix TEXT, fee_amount TEXT,
  status TEXT NOT NULL, needs_recheck INTEGER NOT NULL DEFAULT 0, txid TEXT,
  expires_at BIGINT NOT NULL, settled_at BIGINT,
  created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL,
  recheck_at BIGINT NOT NULL DEFAULT 0, recheck_gap BIGINT NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS fuel_reservations_status ON fuel_reservations(status, expires_at);
CREATE INDEX IF NOT EXISTS fuel_reservations_request ON fuel_reservations(request_id);
CREATE INDEX IF NOT EXISTS fuel_reservations_txid ON fuel_reservations(txid);
CREATE INDEX IF NOT EXISTS fuel_reservations_requester ON fuel_reservations(requester, created_at);
`
