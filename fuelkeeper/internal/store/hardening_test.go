package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A request counts against the quotas from the moment BeginRequest admits it,
// before any of its rows exist (rows are claimed after the gate): an admitted,
// still-drafting request is outstanding and its pairs are spent.
func TestQuotas_InFlightRequestsCount(t *testing.T) {
	for _, e := range openAll(t) {
		t.Run(e.name, func(t *testing.T) {
			ctx := context.Background()
			s, now := e.s, e.c.t.Unix()

			q := Quotas{MaxOutstanding: 1, DailyPairs: 100, PairsPerMinute: 100, GlobalDailyPairs: 1000, InFlightTTL: 60}
			v, err := s.BeginRequest(ctx, "o1", "02aa", now, 1, q)
			require.NoError(t, err)
			require.Equal(t, VerdictOK, v)
			v, err = s.BeginRequest(ctx, "o2", "02aa", now, 1, q)
			require.NoError(t, err)
			require.Equal(t, VerdictQuota, v, "an admitted request with no rows yet is outstanding")

			q = Quotas{MaxOutstanding: 100, DailyPairs: 3, PairsPerMinute: 100, GlobalDailyPairs: 1000, InFlightTTL: 60}
			v, _ = s.BeginRequest(ctx, "d1", "02bb", now, 3, q)
			require.Equal(t, VerdictOK, v)
			v, _ = s.BeginRequest(ctx, "d2", "02bb", now, 1, q)
			require.Equal(t, VerdictQuota, v, "an admitted request's pairs count toward the daily cap before they are claimed")

			// Partly claimed: the claimed row and the unclaimed remainder are
			// counted once each, not twice.
			_, err = s.Claim(ctx, cand("dd.0"), "d1", "02bb", "a.0", 0, 60)
			require.NoError(t, err)
			q.DailyPairs = 4
			v, _ = s.BeginRequest(ctx, "d3", "02bb", now, 1, q)
			require.Equal(t, VerdictOK, v, "3 pairs in flight (1 claimed + 2 pending) < 4")

			q = Quotas{MaxOutstanding: 100, DailyPairs: 100, PairsPerMinute: 6, GlobalDailyPairs: 1000, InFlightTTL: 60}
			// In flight now: o1 (1) + d1 (3, one claimed) + d3 (1) = 5.
			v, _ = s.BeginRequest(ctx, "m1", "02cc", now, 1, q)
			require.Equal(t, VerdictOK, v, "5 < 6")
			v, _ = s.BeginRequest(ctx, "m2", "02dd", now, 1, q)
			require.Equal(t, VerdictUnavailable, v, "global cap counts every requester's in-flight pairs")
		})
	}
}

// A request stops counting as in flight when it ends (EndRequest), when its
// draft commits (its reserved rows count instead), or after InFlightTTL.
func TestQuotas_InFlightEnds(t *testing.T) {
	for _, e := range openAll(t) {
		t.Run(e.name, func(t *testing.T) {
			ctx := context.Background()
			s := e.s
			q := Quotas{MaxOutstanding: 1, DailyPairs: 100, PairsPerMinute: 100, GlobalDailyPairs: 1000, InFlightTTL: 60}

			v, _ := s.BeginRequest(ctx, "a1", "02aa", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictOK, v)
			require.NoError(t, s.EndRequest(ctx, "a1"))
			v, _ = s.BeginRequest(ctx, "a2", "02aa", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictOK, v, "an ended request is no longer outstanding")

			// a2 commits: outstanding through its reserved row, not twice.
			_, _ = s.Claim(ctx, cand("a2.0"), "a2", "02aa", "a.0", 0, 60)
			_, err := s.Commit(ctx, "a2", []CommitPair{{Outpoint: "a2.0"}}, 600)
			require.NoError(t, err)
			q.MaxOutstanding = 2
			v, _ = s.BeginRequest(ctx, "a3", "02aa", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictOK, v, "a committed request counts once (reserved rows)")

			// a3 never ends (a crashed draft): it stops counting after InFlightTTL.
			v, _ = s.BeginRequest(ctx, "a4", "02aa", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictQuota, v)
			e.c.t = e.c.t.Add(61e9)
			v, _ = s.BeginRequest(ctx, "a5", "02aa", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictOK, v, "an abandoned request stops counting after InFlightTTL")
		})
	}
}

// The gate holds under a concurrent burst: exactly MaxOutstanding requests of
// one requester, and exactly PairsPerMinute pairs across requesters, pass.
// Run with -race.
func TestQuotas_ConcurrentBurst(t *testing.T) {
	for _, e := range openAll(t) {
		t.Run(e.name, func(t *testing.T) {
			ctx := context.Background()
			burst := func(q Quotas, requester func(i int) string, prefix string) (ok, refused int) {
				var (
					wg sync.WaitGroup
					mu sync.Mutex
				)
				for i := range 24 {
					wg.Go(func() {
						v, err := e.s.BeginRequest(ctx, fmt.Sprintf("%s%d", prefix, i), requester(i), e.c.t.Unix(), 1, q)
						mu.Lock()
						defer mu.Unlock()
						require.NoError(t, err)
						if v == VerdictOK {
							ok++
						} else {
							refused++
						}
					})
				}
				wg.Wait()
				return ok, refused
			}

			ok, refused := burst(Quotas{MaxOutstanding: 2, DailyPairs: 100, PairsPerMinute: 100, GlobalDailyPairs: 1000, InFlightTTL: 60},
				func(int) string { return "02aa" }, "same")
			require.Equal(t, 2, ok, "MaxOutstanding holds under a burst from one requester")
			require.Equal(t, 22, refused)

			ok, _ = burst(Quotas{MaxOutstanding: 100, DailyPairs: 100, PairsPerMinute: 7, GlobalDailyPairs: 1000, InFlightTTL: 60},
				func(i int) string { return fmt.Sprintf("03%02x", i) }, "many")
			require.Equal(t, 5, ok, "PairsPerMinute holds globally: 2 pairs already in flight + 5 = 7")
		})
	}
}

// A database created by an older keeper (fuel_requests without pairs) is
// migrated in place on Open.
func TestOpen_AddsPairsToOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.sqlite")
	db, err := sql.Open("sqlite3", "file:"+path)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE fuel_requests (nonce TEXT PRIMARY KEY, requester TEXT NOT NULL, ts INTEGER NOT NULL, created_at INTEGER NOT NULL);
INSERT INTO fuel_requests VALUES ('old', '02aa', 1, 1);`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	s, err := Open("sqlite", path, func() time.Time { return time.Unix(100, 0) })
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	v, err := s.BeginRequest(context.Background(), "new", "02aa", 100, 1, Quotas{MaxOutstanding: 1, DailyPairs: 1, PairsPerMinute: 1, GlobalDailyPairs: 1000, InFlightTTL: 60})
	require.NoError(t, err)
	require.Equal(t, VerdictOK, v)
}

// A cleared row with a watch gap stays in rule 2's queue: due again only at
// recheck_at, and a spent verdict on it is still a CAS hit.
func TestRecheckWatch(t *testing.T) {
	for _, e := range openAll(t) {
		t.Run(e.name, func(t *testing.T) {
			ctx := context.Background()
			s := e.s
			_, _ = s.Claim(ctx, cand("ww.0"), "w1", "02aa", "a.0", 0, 60)
			_, err := s.Commit(ctx, "w1", []CommitPair{{Outpoint: "ww.0", FeeScript: "fee"}}, 600)
			require.NoError(t, err)
			_, err = s.ReleaseRequest(ctx, "w1")
			require.NoError(t, err)

			ok, err := s.SetRechecked(ctx, "ww.0", true, 600)
			require.NoError(t, err)
			require.True(t, ok)
			rows, _ := s.ByRequest(ctx, "w1")
			require.False(t, rows[0].NeedsRecheck)
			require.Equal(t, e.c.t.Unix()+600, rows[0].RecheckAt)
			require.EqualValues(t, 600, rows[0].RecheckGap)
			pend, err := s.RecheckPending(ctx, 10)
			require.NoError(t, err)
			require.Empty(t, pend, "not due yet")

			e.c.t = e.c.t.Add(600e9)
			pend, err = s.RecheckPending(ctx, 10)
			require.NoError(t, err)
			require.Len(t, pend, 1, "due at recheck_at")

			ok, err = s.SetRechecked(ctx, "ww.0", false, 0)
			require.NoError(t, err)
			require.True(t, ok, "a watched row can still be found spent")
			rows, _ = s.ByRequest(ctx, "w1")
			require.Equal(t, StatusSpentExternal, rows[0].Status)
			require.Zero(t, rows[0].RecheckAt)
		})
	}
}

// PruneRequests deletes nonce rows whose ts and admission are both older
// than keep: such a nonce can no longer be replayed (its ts is outside the
// verifier window) and no longer counts for the quotas.
func TestPruneRequests(t *testing.T) {
	for _, e := range openAll(t) {
		t.Run(e.name, func(t *testing.T) {
			ctx := context.Background()
			s := e.s
			q := Quotas{MaxOutstanding: 10, DailyPairs: 10, PairsPerMinute: 10, GlobalDailyPairs: 1000, InFlightTTL: 60}
			t0 := e.c.t
			v, _ := s.BeginRequest(ctx, "old", "02aa", t0.Unix(), 1, q)
			require.Equal(t, VerdictOK, v)
			e.c.t = t0.Add(400e9)
			v, _ = s.BeginRequest(ctx, "new", "02aa", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictOK, v)
			v, _ = s.BeginRequest(ctx, "future", "02aa", e.c.t.Unix()+300, 1, q)
			require.Equal(t, VerdictOK, v)

			n, err := s.PruneRequests(ctx, 300*time.Second)
			require.NoError(t, err)
			require.EqualValues(t, 1, n, "only the nonce older than the window on both clocks")
			v, _ = s.BeginRequest(ctx, "new", "02aa", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictNonceUsed, v, "a nonce inside the window is kept")
			v, _ = s.BeginRequest(ctx, "future", "02aa", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictNonceUsed, v, "a future-dated nonce is kept")
		})
	}
}

// GlobalDailyPairs caps pairs across every requester over 24 h, counting
// in-flight requests like the other quotas: a swarm of fresh keys, each
// under its own DailyPairs, cannot drain more than the cap per day.
func TestQuotas_GlobalDailyCap(t *testing.T) {
	for _, e := range openAll(t) {
		t.Run(e.name, func(t *testing.T) {
			ctx := context.Background()
			s := e.s
			q := Quotas{MaxOutstanding: 9, DailyPairs: 9, PairsPerMinute: 100, GlobalDailyPairs: 3, InFlightTTL: 60}
			_, _ = s.Claim(ctx, cand("g0.0"), "g0", "02a0", "a.0", 0, 60) // one claimed pair
			v, err := s.BeginRequest(ctx, "g1", "02a1", e.c.t.Unix(), 1, q)
			require.NoError(t, err)
			require.Equal(t, VerdictOK, v)
			e.c.t = e.c.t.Add(2 * 3600e9) // per-minute window long gone; in-flight g1 expired
			v, _ = s.BeginRequest(ctx, "g2", "02a2", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictOK, v, "1 claimed pair in the last 24 h < 3")
			v, _ = s.BeginRequest(ctx, "g3", "02a3", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictOK, v, "1 claimed + 1 in flight < 3")
			v, _ = s.BeginRequest(ctx, "g4", "02a4", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictUnavailable, v, "1 claimed + 2 in flight = 3")
		})
	}
}

// A nonce whose fuel_requests row was pruned is still used while any
// reservation row carries it as request_id: request ids must never repeat.
func TestBeginRequest_RefusesANonceStillOnReservations(t *testing.T) {
	for _, e := range openAll(t) {
		t.Run(e.name, func(t *testing.T) {
			ctx := context.Background()
			s := e.s
			q := Quotas{MaxOutstanding: 9, DailyPairs: 9, PairsPerMinute: 9, GlobalDailyPairs: 9, InFlightTTL: 60}
			v, _ := s.BeginRequest(ctx, "r1", "02aa", e.c.t.Unix(), 1, q)
			require.Equal(t, VerdictOK, v)
			_, _ = s.Claim(ctx, cand("r1.0"), "r1", "02aa", "a.0", 0, 60)
			e.c.t = e.c.t.Add(3600e9)
			n, err := s.PruneRequests(ctx, 600*time.Second)
			require.NoError(t, err)
			require.EqualValues(t, 1, n)
			v, err = s.BeginRequest(ctx, "r1", "02aa", e.c.t.Unix(), 1, q)
			require.NoError(t, err)
			require.Equal(t, VerdictNonceUsed, v)
		})
	}
}

// A database from before the rule-2 watch holds released rows already cleared
// (needs_recheck=0) whose draft was signed: Open puts them back on the watch,
// due at once. Released rows that were never signed stay off it.
func TestOpen_WatchesClearedSignedRowsOfOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.sqlite")
	db, err := sql.Open("sqlite3", "file:"+path)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE fuel_reservations (
  outpoint TEXT PRIMARY KEY, satoshis INTEGER NOT NULL, fuel_script TEXT NOT NULL, fuel_beef TEXT NOT NULL DEFAULT '',
  derivation_prefix TEXT NOT NULL DEFAULT '', derivation_suffix TEXT NOT NULL DEFAULT '',
  request_id TEXT, requester TEXT, asset_id TEXT, pair_index INTEGER NOT NULL DEFAULT 0,
  fee_script TEXT, key_id TEXT, fee_amount TEXT,
  status TEXT NOT NULL, needs_recheck INTEGER NOT NULL DEFAULT 0, txid TEXT,
  expires_at INTEGER NOT NULL, settled_at INTEGER,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
INSERT INTO fuel_reservations (outpoint, satoshis, fuel_script, request_id, requester, fee_script, status, expires_at, created_at, updated_at)
  VALUES ('signed.0', 100, 'aa', 'r1', '02aa', 'fee', 'released', 0, 1, 1),
         ('unsigned.0', 100, 'aa', 'r2', '02aa', NULL, 'released', 0, 1, 1),
         ('empty.0', 100, 'aa', 'r3', '02aa', '', 'released', 0, 1, 1),
         ('consumed.0', 100, 'aa', 'r4', '02aa', 'fee', 'consumed', 0, 1, 1);`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	s, err := Open("sqlite", path, func() time.Time { return time.Unix(100, 0) })
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	pend, err := s.RecheckPending(context.Background(), 10)
	require.NoError(t, err)
	require.Len(t, pend, 1)
	require.Equal(t, "signed.0", pend[0].Outpoint)
}
