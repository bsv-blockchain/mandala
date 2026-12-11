package sweeper

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sirdeggen/mandala/fuelkeeper/internal/store"
)

// A released draft's SIGHASH_SINGLE|ANYONECANPAY signature stays valid for as
// long as its fuel is unspent, so one "unspent" reading proves nothing about
// later. Rule 2 keeps re-checking a cleared row: a holder who waits until
// after the first check and then spends the fuel outside the overlay is still
// caught and denied.
func TestRule2_DelayedSpendAfterClearIsStillCaught(t *testing.T) {
	e := newEnv(t)
	who := requester(t)
	req, fr := e.released(t, who)
	e.chk.set(fr.Outpoint, true, nil)
	e.tick(t)
	r := e.row(t, req, fr.Outpoint)
	require.Equal(t, store.StatusReleased, r.Status)
	require.False(t, r.NeedsRecheck, "cleared: its last holder may still submit late")

	// The holder spends the expired fuel directly, after the first check.
	e.chk.set(fr.Outpoint, false, nil)
	e.c.add(Rule2WatchMinGap)
	e.tick(t) // first "spent" reading of a watched row
	require.Equal(t, store.StatusReleased, e.row(t, req, fr.Outpoint).Status)
	e.c.add(Rule2ConfirmGap)
	e.tick(t) // confirmed
	r = e.row(t, req, fr.Outpoint)
	require.Equal(t, store.StatusSpentExternal, r.Status)
	require.True(t, e.denied(t, who), "a delayed spend of released fuel is denied like a prompt one")
	require.Contains(t, e.logs.String(), `"alert":"spent_external"`)

	// Terminal: never checked again.
	calls := e.chk.calls[fr.Outpoint]
	e.c.add(Rule2WatchMaxGap * 2)
	e.tick(t)
	require.Equal(t, calls, e.chk.calls[fr.Outpoint])
}

// The watch is bounded: a cleared row is not re-checked before its next due
// time, the gap doubles after every unspent reading up to Rule2WatchMaxGap,
// and a late submit by the last holder ends the watch.
func TestRule2_WatchBacksOffAndEndsOnConsume(t *testing.T) {
	e := newEnv(t)
	req, fr := e.released(t, requester(t))
	op := fr.Outpoint
	e.chk.set(op, true, nil)
	e.tick(t)
	require.Equal(t, 1, e.chk.calls[op])

	e.c.add(Rule2WatchMinGap - time.Second)
	e.tick(t)
	require.Equal(t, 1, e.chk.calls[op], "not due yet")
	e.c.add(time.Second)
	e.tick(t)
	require.Equal(t, 2, e.chk.calls[op], "due after the minimum gap")

	e.c.add(2*Rule2WatchMinGap - time.Second)
	e.tick(t)
	require.Equal(t, 2, e.chk.calls[op], "the gap doubled")
	e.c.add(time.Second)
	e.tick(t)
	require.Equal(t, 3, e.chk.calls[op])

	// Many readings later the gap is capped at the maximum.
	for range 20 {
		e.c.add(Rule2WatchMaxGap)
		e.tick(t)
	}
	r := e.row(t, req, op)
	require.Equal(t, int64(Rule2WatchMaxGap/time.Second), r.RecheckGap)
	before := e.chk.calls[op]
	e.c.add(Rule2WatchMaxGap - time.Second)
	e.tick(t)
	require.Equal(t, before, e.chk.calls[op], "never more than one lookup per row per max gap")

	// The last holder submits late: the row leaves the watch.
	ref, err := e.st.Consume(e.ctx, randTxid(t), []store.ConsumeItem{{Outpoint: op, RequestID: req}})
	require.NoError(t, err)
	require.Nil(t, ref)
	e.c.add(Rule2WatchMaxGap * 2)
	e.tick(t)
	require.Equal(t, before, e.chk.calls[op])
}

// A row released before its draft committed never had a signature handed
// out, so after one clean reading it is not watched.
func TestRule2_UncommittedRowIsNotWatched(t *testing.T) {
	e := newEnv(t)
	fr := e.src.AddFuel(t, 200)
	reqID := "req-unsigned"
	ok, err := e.st.Claim(e.ctx, store.Candidate{Outpoint: fr.Outpoint, Satoshis: fr.Satoshis, FuelScript: hex.EncodeToString(fr.LockingScript),
		FuelBeef: hex.EncodeToString(fr.Beef), DerivationPrefix: fr.DerivationPrefix, DerivationSuffix: fr.DerivationSuffix}, reqID, requester(t), assetID, 0, 60)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = e.st.ReleaseReserving(e.ctx, reqID, true)
	require.NoError(t, err)
	require.NoError(t, e.src.Detach(e.ctx, fr.Outpoint))
	e.chk.set(fr.Outpoint, true, nil)
	e.tick(t)
	require.Equal(t, 1, e.chk.calls[fr.Outpoint])
	e.c.add(Rule2WatchMaxGap * 2)
	e.tick(t)
	require.Equal(t, 1, e.chk.calls[fr.Outpoint])
}

// With WithRequestPrune the tick deletes nonce rows past the keep window, so
// fuel_requests does not grow without bound.
func TestPrune_OldNoncesAreDeleted(t *testing.T) {
	e := newEnv(t)
	e.sw = New(e.st, e.src, e.chk, e.ov, e.c.now, e.logger(), WithPoolWatch(poolBasket, 0, 60, 1000), WithRequestPrune(10*time.Minute))
	q := store.Quotas{MaxOutstanding: 9, DailyPairs: 9, PairsPerMinute: 9, GlobalDailyPairs: 1000, InFlightTTL: 60}
	v, err := e.st.BeginRequest(e.ctx, "n-old", requester(t), e.c.now().Unix(), 1, q)
	require.NoError(t, err)
	require.Equal(t, store.VerdictOK, v)

	e.c.add(10*time.Minute + time.Second)
	e.tick(t)
	v, err = e.st.BeginRequest(e.ctx, "n-old", requester(t), e.c.now().Unix(), 1, q)
	require.NoError(t, err)
	require.Equal(t, store.VerdictOK, v, "the pruned nonce row is gone")
}

// A row that leaves the watch and comes back (late submit, then eviction)
// restarts the back-off: the evicted signed tx is most likely to be broadcast
// right after the eviction, not a day later.
func TestRule2_WatchRestartsAfterReentry(t *testing.T) {
	e := newEnv(t)
	req, fr := e.released(t, requester(t))
	op := fr.Outpoint
	e.chk.set(op, true, nil)
	for range 20 {
		e.tick(t)
		e.c.add(Rule2WatchMaxGap)
	}
	require.Equal(t, int64(Rule2WatchMaxGap/time.Second), e.row(t, req, op).RecheckGap)

	txid := randTxid(t)
	ref, err := e.st.Consume(e.ctx, txid, []store.ConsumeItem{{Outpoint: op, RequestID: req}})
	require.NoError(t, err)
	require.Nil(t, ref)
	n, err := e.st.ReleaseEvicted(e.ctx, txid, []string{op})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	e.tick(t) // needs_recheck: checked at once, found unspent
	r := e.row(t, req, op)
	require.False(t, r.NeedsRecheck)
	require.Equal(t, int64(Rule2WatchMinGap/time.Second), r.RecheckGap, "the back-off starts over")
	require.Equal(t, e.c.now().Add(Rule2WatchMinGap).Unix(), r.RecheckAt)
}
