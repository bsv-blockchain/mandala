package wiring

// The eviction worker on the real engine: what Arcade must say, and for how long, before a queued transaction is
// evicted; what stops it; and how a recorded decision is resumed.

import (
	"context"
	"errors"
	"fmt"
	"github.com/sirdeggen/mandala/overlay-go/internal/maintenance"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/sirdeggen/mandala/overlay-go/internal/arcade"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
)

// fakeArcade answers the worker's status queries from a per-txid table (a missing txid is ErrNotFound), or fails
// every query with err; it counts queries per txid.
type fakeArcade struct {
	mu      sync.Mutex
	status  map[string]arcade.TxStatus
	err     error
	errs    map[string]error // per-txid failure, ahead of status
	queries map[string]int
	onQuery func(txid string) // runs after the answer is chosen, outside the lock
}

func newFakeArcade() *fakeArcade {
	return &fakeArcade{status: map[string]arcade.TxStatus{}, errs: map[string]error{}, queries: map[string]int{}}
}

func (f *fakeArcade) fail(txid string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.errs, txid)
		return
	}
	f.errs[txid] = err
}

func (f *fakeArcade) set(txid, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[txid] = arcade.TxStatus{Txid: txid, TxStatus: status}
}

func (f *fakeArcade) query(_ context.Context, txid string) (arcade.TxStatus, error) {
	if f.onQuery != nil {
		defer f.onQuery(txid)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries[txid]++
	if f.err != nil {
		return arcade.TxStatus{}, f.err
	}
	if err := f.errs[txid]; err != nil {
		return arcade.TxStatus{}, err
	}
	s, ok := f.status[txid]
	if !ok {
		return arcade.TxStatus{}, arcade.ErrNotFound
	}
	return s, nil
}

// testClock is the worker's now().
type testClock struct{ t time.Time }

func (c *testClock) now() time.Time          { return c.t }
func (c *testClock) advance(d time.Duration) { c.t = c.t.Add(d) }

var workerCfg = EvictionWorkerConfig{
	SettleDelay: 10 * time.Minute,
	MaxAge:      48 * time.Hour,
	MinBackoff:  time.Minute,
	MaxBackoff:  30 * time.Minute,
	MaxClosure:  100,
	Batch:       20,
}

func workerFor(app *App, arc *fakeArcade, clock *testClock) *EvictionWorker {
	return newEvictionWorker(app.Store, app.EngineStore, evictDeps{es: app.EngineStore, store: app.Store}, arc.query, workerCfg, clock.now, func(string, ...any) {})
}

// chain admits a deploy, an issue to the holder and A (the issue's coin to the receiver); with descendant it also
// admits B spending A.0.
func chain(t *testing.T, app *App, withDescendant bool) (a, b *mandalatest.Built, topic string) {
	a, b, _, topic = chainWithIssue(t, app, withDescendant)
	return a, b, topic
}

func chainWithIssue(t *testing.T, app *App, withDescendant bool) (a, b, iss *mandalatest.Built, topic string) {
	t.Helper()
	dep, topic := hostDeploy(t, app, "USD")
	iss = mandalatest.Issue(t, dep, 0, mandalatest.Issuer, mandalatest.Holder, 100)
	admitAsHost(t, app, iss, topic)
	a = mandalatest.Transfer(t, iss, 1, mandalatest.Receiver, 100)
	admitAsHost(t, app, a, topic)
	if withDescendant {
		b = mandalatest.Transfer(t, a, 0, mandalatest.Holder, 100)
		admitAsHost(t, app, b, topic)
	}
	return a, b, iss, topic
}

func pendingOf(t *testing.T, app *App, txid string) *mandala.PendingEviction {
	t.Helper()
	p, err := app.Store.GetPendingEviction(context.Background(), txid)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

var workerT0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// One Rejected read is not enough: the second must come at least the settle delay later.
func TestWorkerEvictsAfterTwoRejectedReadsASettleDelayApart(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_settle")
	ctx := context.Background()
	a, _, _ := chain(t, app, false)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	arc.set(a.Txid, "REJECTED")
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}

	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) != "" {
		t.Fatal("evicted on the first Rejected read")
	}
	clock.advance(workerCfg.SettleDelay - time.Second)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) != "" || arc.queries[a.Txid] != 1 {
		t.Fatalf("evicted (or re-asked: %d queries) before the settle delay", arc.queries[a.Txid])
	}
	clock.advance(time.Second)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) == "" {
		t.Fatal("not evicted after two Rejected reads a settle delay apart")
	}
	if p := pendingOf(t, app, a.Txid); p != nil {
		t.Fatalf("entry left after the eviction: %+v", p)
	}
}

// Block evidence (MINED, a block hash) drops the entry. SEEN and undecided reads keep it, restart the settle clock and
// back off: a transaction the network holds can still be rejected, and Arcade may never call back again.
func TestWorkerKeepsTheTransactionOnEvidenceOrDoubt(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_evidence")
	ctx := context.Background()
	a, _, _ := chain(t, app, false)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}

	arc.set(a.Txid, "REJECTED")
	w.RunOnce(ctx)
	clock.advance(workerCfg.SettleDelay)
	arc.set(a.Txid, "DOUBLE_SPEND_ATTEMPTED")
	w.RunOnce(ctx)
	if p := pendingOf(t, app, a.Txid); p == nil || !p.RejectedSince.IsZero() {
		t.Fatalf("an undecided read must keep the entry and restart the settle clock: %+v", p)
	}
	arc.set(a.Txid, "REJECTED")
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) != "" {
		t.Fatal("evicted on one Rejected read after an undecided one")
	}
	clock.advance(workerCfg.SettleDelay)
	arc.set(a.Txid, "SEEN_ON_NETWORK")
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) != "" {
		t.Fatal("evicted a transaction Arcade sees on the network")
	}
	p := pendingOf(t, app, a.Txid)
	if p == nil || p.Exhausted || !p.RejectedSince.IsZero() || !p.NextCheckAt.After(clock.t) || p.LastStatus != "SEEN_ON_NETWORK" {
		t.Fatalf("after a SEEN read: %+v, want it kept, settle clock reset, re-checked later", p)
	}
	clock.advance(time.Hour)
	arc.set(a.Txid, "MINED")
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) != "" {
		t.Fatal("evicted a mined transaction")
	}
	if p := pendingOf(t, app, a.Txid); p != nil {
		t.Fatalf("entry kept after block evidence: %+v", p)
	}
}

// A SEEN transaction is polled until block evidence, or the maximum age (alert).
func TestWorkerGivesUpASeenTransactionAtTheMaximumAge(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_seen_max_age")
	ctx := context.Background()
	a, _, _ := chain(t, app, false)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	arc.set(a.Txid, "SEEN_ON_NETWORK")
	w.RunOnce(ctx)
	if p := pendingOf(t, app, a.Txid); p == nil || p.Exhausted {
		t.Fatalf("entry %+v, want it kept", p)
	}
	clock.advance(workerCfg.MaxAge + time.Minute)
	w.RunOnce(ctx)
	if p := pendingOf(t, app, a.Txid); p == nil || !p.Exhausted {
		t.Fatalf("entry %+v, want it abandoned at the maximum age", p)
	}
	if evictedAt(t, app, a.Txid) != "" {
		t.Fatal("evicted a SEEN transaction")
	}
}

// A failing query (an Arcade outage) backs off and is retried, past the maximum age too: it says nothing about the
// transaction. An entry Arcade keeps answering undecided gives up at the maximum age (alert) and is never due again,
// and nothing is evicted.
func TestWorkerBacksOffAndGivesUpUndecided(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_backoff")
	ctx := context.Background()
	a, _, _ := chain(t, app, false)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	arc.err = errors.New("dial tcp: timeout")
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	w.RunOnce(ctx)
	if p := pendingOf(t, app, a.Txid); p == nil || !p.NextCheckAt.Equal(workerT0.Add(workerCfg.MinBackoff)) || p.LastError == "" {
		t.Fatalf("after a failed query: %+v, want a retry at +MinBackoff with the error recorded", p)
	}
	clock.advance(workerCfg.MaxAge + time.Minute)
	w.RunOnce(ctx)
	if p := pendingOf(t, app, a.Txid); p == nil || p.Exhausted {
		t.Fatalf("entry %+v, want an outage past the maximum age retried, not abandoned", p)
	}
	arc.err = nil
	arc.set(a.Txid, "SENT_TO_NETWORK")
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	p := pendingOf(t, app, a.Txid)
	if p == nil || !p.Exhausted {
		t.Fatalf("entry %+v, want it exhausted", p)
	}
	if due, _ := app.Store.DuePendingEvictions(ctx, clock.t.Add(1000*time.Hour), 10); len(due) != 0 {
		t.Fatalf("an exhausted entry is still due: %+v", due)
	}
	if evictedAt(t, app, a.Txid) != "" {
		t.Fatal("evicted without a confirmed rejection")
	}
}

// forceDue makes txid's entry due at now, as if the worker had been told to look early.
func forceDue(t *testing.T, app *App, txid string, now time.Time) {
	t.Helper()
	if _, err := app.Mongo.Collection(mandala.PendingEvictionsCollection).UpdateOne(context.Background(),
		bson.D{{Key: "txid", Value: txid}}, bson.D{{Key: "$set", Value: bson.D{{Key: "nextCheckAt", Value: now}}}}); err != nil {
		t.Fatal(err)
	}
}

// Two Rejected reads less than the settle delay apart do not decide, however the second came to be read.
func TestWorkerDoesNotDecideInsideTheSettleDelay(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_inside_delay")
	ctx := context.Background()
	a, _, _ := chain(t, app, false)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	arc.set(a.Txid, "REJECTED")
	w.RunOnce(ctx)
	clock.advance(time.Minute)
	forceDue(t, app, a.Txid, clock.t)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) != "" {
		t.Fatal("decided on two Rejected reads a minute apart")
	}
	if p := pendingOf(t, app, a.Txid); p == nil || !p.NextCheckAt.Equal(workerT0.Add(workerCfg.SettleDelay)) {
		t.Fatalf("entry %+v, want the next check at the end of the settle delay", p)
	}
}

// Arcade not knowing the transaction is not a rejection, however often it says so.
func TestWorkerDoesNotTreatNotFoundAsRejected(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_not_found")
	ctx := context.Background()
	a, _, _ := chain(t, app, false)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		w.RunOnce(ctx)
		clock.advance(workerCfg.SettleDelay)
	}
	if evictedAt(t, app, a.Txid) != "" {
		t.Fatal("evicted a transaction Arcade does not know")
	}
	if p := pendingOf(t, app, a.Txid); p == nil || !p.RejectedSince.IsZero() || p.LastStatus != "NOT_FOUND" {
		t.Fatalf("entry %+v, want it undecided with lastStatus NOT_FOUND", p)
	}
}

// A failed status query restarts the settle clock: the read in between is unknown.
func TestWorkerRestartsTheSettleClockOnAFailedQuery(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_query_reset")
	ctx := context.Background()
	a, _, _ := chain(t, app, false)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	arc.set(a.Txid, "REJECTED")
	w.RunOnce(ctx)
	clock.advance(workerCfg.SettleDelay)
	arc.err = errors.New("dial tcp: timeout")
	w.RunOnce(ctx)
	if p := pendingOf(t, app, a.Txid); p == nil || !p.RejectedSince.IsZero() {
		t.Fatalf("entry %+v, want the settle clock reset", p)
	}
	arc.err = nil
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) != "" {
		t.Fatal("decided across a failed query")
	}
}

// A report that lands while a pass holds the entry is never lost: the pass's write (an abandon, a drop, a settle-clock
// reset) is refused, and the next pass reads the entry again. A reset that did not land restarts the settle clock all
// the same, so the next Rejected read is a first one.
func TestWorkerNeverOverwritesANewReport(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_cas")
	ctx := context.Background()
	a, _, _ := chain(t, app, false)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	report := func(string) {
		if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
			t.Error(err)
		}
	}

	// Abandon at the maximum age.
	arc.set(a.Txid, "SENT_TO_NETWORK")
	clock.advance(workerCfg.MaxAge + time.Minute)
	arc.onQuery = report
	w.RunOnce(ctx)
	if p := pendingOf(t, app, a.Txid); p == nil || p.Exhausted {
		t.Fatalf("entry %+v, want the abandon refused", p)
	}
	// Drop on block evidence.
	arc.set(a.Txid, "MINED")
	w.RunOnce(ctx)
	if p := pendingOf(t, app, a.Txid); p == nil {
		t.Fatal("entry dropped over a newer report")
	}
}

// The settle clock never survives a non-Rejected read whose reset did not land (here a report refused it; a store
// fault does the same): the next Rejected read starts the clock again instead of deciding.
func TestWorkerRestartsTheSettleClockWhenAResetIsLost(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_lost_reset")
	ctx := context.Background()
	a, _, _ := chain(t, app, false)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	arc.set(a.Txid, "REJECTED")
	w.RunOnce(ctx)
	clock.advance(workerCfg.SettleDelay)
	arc.set(a.Txid, "SEEN_ON_NETWORK")
	arc.onQuery = func(string) {
		if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
			t.Error(err)
		}
	}
	w.RunOnce(ctx)
	arc.onQuery = nil
	if p := pendingOf(t, app, a.Txid); p == nil || p.RejectedSince.IsZero() {
		t.Fatalf("precondition: the reset was meant to be lost: %+v", p)
	}
	arc.set(a.Txid, "REJECTED")
	clock.advance(time.Minute)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) != "" {
		t.Fatal("decided across a SEEN read whose reset was lost")
	}
	if p := pendingOf(t, app, a.Txid); p == nil || !p.RejectedSince.Equal(clock.t) {
		t.Fatalf("entry %+v, want the settle clock restarted at %v", p, clock.t)
	}
	clock.advance(workerCfg.SettleDelay)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) == "" {
		t.Fatal("not evicted after a clean settle")
	}
}

// settleRejected runs the worker through two Rejected reads of txid a settle delay apart.
func settleRejected(ctx context.Context, w *EvictionWorker, arc *fakeArcade, clock *testClock, txid string) {
	arc.set(txid, "REJECTED")
	w.RunOnce(ctx)
	clock.advance(workerCfg.SettleDelay)
	w.RunOnce(ctx)
}

// The root is rejected but a descendant carries a stored merkle proof: the whole cascade is abandoned (alert), the
// entry gives up, and nothing is evicted.
func TestWorkerAbortsWhenADescendantHasAProof(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_proof")
	ctx := context.Background()
	a, b, topic := chain(t, app, true)
	if _, err := app.Mongo.Collection("engineOutputs").UpdateMany(ctx, bson.D{{Key: "txid", Value: b.Txid}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "merkleState", Value: uint8(1)}}}}); err != nil { // engine.MerkleStateValidated
		t.Fatal(err)
	}
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	settleRejected(ctx, w, arc, clock, a.Txid)
	assertNothingEvicted(t, app, topic, a, b)
	if p := pendingOf(t, app, a.Txid); p == nil || !p.Exhausted || p.Decided() {
		t.Fatalf("entry %+v, want it abandoned undecided", p)
	}
}

// The root is settled rejected but Arcade still reports a descendant SEEN: nothing is evicted and the entry backs off,
// past the maximum age too (only block evidence abandons a settled rejection); once Arcade lets go of the descendant,
// the closure is evicted.
func TestWorkerBacksOffWhileArcadeSeesADescendant(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_desc_seen")
	ctx := context.Background()
	a, b, topic := chain(t, app, true)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	arc.set(b.Txid, "SEEN_ON_NETWORK")
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	settleRejected(ctx, w, arc, clock, a.Txid)
	assertNothingEvicted(t, app, topic, a, b)
	if p := pendingOf(t, app, a.Txid); p == nil || p.Exhausted || p.Decided() || !p.NextCheckAt.After(clock.t) {
		t.Fatalf("entry %+v, want it pending, undecided, re-checked later", p)
	}
	clock.advance(workerCfg.MaxAge)
	w.RunOnce(ctx)
	assertNothingEvicted(t, app, topic, a, b)
	if p := pendingOf(t, app, a.Txid); p == nil || p.Exhausted {
		t.Fatalf("entry %+v, want a settled rejection kept past the maximum age", p)
	}
	arc.set(b.Txid, "REJECTED")
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) == "" || evictedAt(t, app, b.Txid) == "" {
		t.Fatal("the closure was not evicted once Arcade let go of the descendant")
	}
}

// Block evidence for a descendant abandons the eviction (alert), nothing evicted.
func TestWorkerAbortsWhenADescendantIsMined(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_desc_mined")
	ctx := context.Background()
	a, b, topic := chain(t, app, true)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	arc.set(b.Txid, "MINED")
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	settleRejected(ctx, w, arc, clock, a.Txid)
	assertNothingEvicted(t, app, topic, a, b)
	if p := pendingOf(t, app, a.Txid); p == nil || !p.Exhausted {
		t.Fatalf("entry %+v, want it abandoned", p)
	}
}

// A settled rejection whose descendant check fails (an outage, a busy gate) decides nothing and is retried, past the
// maximum age too.
func TestWorkerNeverGivesUpASettledRejectionOnAFault(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_settled_fault")
	ctx := context.Background()
	a, b, topic := chain(t, app, true)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	arc.fail(b.Txid, errors.New("503 from arcade"))
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	clock.advance(workerCfg.MaxAge)
	settleRejected(ctx, w, arc, clock, a.Txid)
	assertNothingEvicted(t, app, topic, a, b)
	if p := pendingOf(t, app, a.Txid); p == nil || p.Exhausted || p.Decided() || !strings.Contains(p.LastError, b.Txid) {
		t.Fatalf("entry %+v, want it pending past the maximum age with the descendant's error", p)
	}
	arc.fail(b.Txid, nil)
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) == "" {
		t.Fatal("not evicted once the descendant check went through")
	}
}

func assertNothingEvicted(t *testing.T, app *App, topic string, txs ...*mandalatest.Built) {
	t.Helper()
	for _, tx := range txs {
		if evictedAt(t, app, tx.Txid) != "" {
			t.Fatalf("%s was evicted", tx.Txid)
		}
		if ops, _ := app.EngineStore.FindOutputsByTxid(context.Background(), tx.Txid); len(ops) == 0 {
			t.Fatalf("%s lost its outputs", tx.Txid)
		}
	}
	_ = topic
}

// breakRestoreOf puts an undecodable journal row under iss.1 (A's input), so A's restore fails after its descendants
// are evicted; the returned func removes it.
func breakRestoreOf(t *testing.T, app *App, iss *mandalatest.Built) func() {
	t.Helper()
	ctx := context.Background()
	owners := app.Mongo.Collection(mandala.OwnersCollection)
	junkTopic := mandala.TokenTopicOfTxid(strings.Repeat("e", 64))
	if _, err := owners.InsertOne(ctx, bson.D{
		{Key: "txid", Value: iss.Txid}, {Key: "outputIndex", Value: int64(1)}, {Key: "topic", Value: junkTopic},
		{Key: "tokenId", Value: strings.Repeat("e", 64) + "_0"}, {Key: "role", Value: "value"}, {Key: "amount", Value: 1.5},
		{Key: "identityKey", Value: mandalatest.Holder.Identity}, {Key: "createdAt", Value: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := owners.DeleteOne(ctx, bson.D{{Key: "topic", Value: junkTopic}}); err != nil {
			t.Fatal(err)
		}
	}
}

// Once decided, the closure is recorded before the first evictOnce; a run that fails part-way is resumed from that
// record on the next pass, whatever Arcade says by then, and without asking it.
func TestWorkerResumesARecordedDecisionWithoutAskingArcade(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_resume")
	ctx := context.Background()
	a, b, iss, _ := chainWithIssue(t, app, true)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	arc.set(b.Txid, "REJECTED")
	var logs []string
	w := newEvictionWorker(app.Store, app.EngineStore, evictDeps{es: app.EngineStore, store: app.Store}, arc.query, workerCfg, clock.now,
		func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) })
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	unbreak := breakRestoreOf(t, app, iss)
	// Decided past the maximum age: a decided entry never gives up.
	clock.advance(workerCfg.MaxAge)
	settleRejected(ctx, w, arc, clock, a.Txid)
	p := pendingOf(t, app, a.Txid)
	if p == nil || !p.Decided() || len(p.Closure) != 2 || p.Closure[0] != b.Txid || p.Closure[1] != a.Txid {
		t.Fatalf("entry %+v, want the decision recorded with closure [B A]", p)
	}
	if evictedAt(t, app, b.Txid) == "" || evictedAt(t, app, a.Txid) != "" {
		t.Fatal("want B evicted and A not, after the failed run")
	}

	if p.Exhausted {
		t.Fatalf("a decided entry gave up: %+v", p)
	}
	if !slices.ContainsFunc(logs, func(l string) bool { return strings.HasPrefix(l, "ALERT eviction: decided eviction of "+a.Txid) }) {
		t.Fatalf("no alert for the failed decided eviction: %q", logs)
	}

	// Arcade has since moved on (or forgotten the tx); the recorded decision is finished regardless.
	unbreak()
	arc.set(a.Txid, "SEEN_ON_NETWORK")
	asked := arc.queries[a.Txid]
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) == "" {
		t.Fatal("the recorded decision was not finished")
	}
	if arc.queries[a.Txid] != asked {
		t.Fatal("a recorded decision asked Arcade again")
	}
	if p := pendingOf(t, app, a.Txid); p != nil {
		t.Fatalf("entry left after the eviction completed: %+v", p)
	}
	if h, r := balanceOf(t, app, mandalatest.Holder), balanceOf(t, app, mandalatest.Receiver); h != 100 || r != 0 {
		t.Fatalf("balances holder %d receiver %d, want 100 / 0", h, r)
	}
}

// A spender the engine no longer names (marks released, consumedBy empty: a burn, or an eviction that failed
// part-way) is still in the closure through its admission record's restore snapshot.
func TestEvictionClosureFindsASpenderTheEngineForgot(t *testing.T) {
	app := evictionApp(t, "mandala3_test_closure_restore")
	ctx := context.Background()
	a, b, topic := chain(t, app, true)
	if _, err := app.EngineStore.UnmarkSpentBySpendTxid(ctx, b.Txid); err != nil {
		t.Fatal(err)
	}
	if err := app.EngineStore.UpdateConsumedBy(ctx, outpointOf(a.Tx, 0), topic, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := app.EngineStore.SpendersOf(ctx, a.Txid); err != nil || len(got) != 0 {
		t.Fatalf("precondition: the engine still names %v (%v)", got, err)
	}
	closure, err := evictionClosure(ctx, evictDeps{es: app.EngineStore, store: app.Store}, a.Txid, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(closure) != 2 || closure[0] != b.Txid || closure[1] != a.Txid {
		t.Fatalf("closure = %v, want [B A]", closure)
	}
}

// A transaction with a stored merkle proof is never evicted, directly or as part of a closure.
func TestEvictTxRefusesATransactionWithAProof(t *testing.T) {
	app := evictionApp(t, "mandala3_test_evict_proof_guard")
	ctx := context.Background()
	a, b, topic := chain(t, app, true)
	if _, err := app.Mongo.Collection("engineOutputs").UpdateMany(ctx, bson.D{{Key: "txid", Value: b.Txid}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "merkleState", Value: uint8(1)}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.EvictTx(ctx, a.Txid); !errors.Is(err, errOnChainEvidence) {
		t.Fatalf("err = %v, want errOnChainEvidence", err)
	}
	assertNothingEvicted(t, app, topic, a, b)
}

// The decision is durable before anything is evicted: when it cannot be recorded, nothing is evicted, and a later pass
// decides again.
func TestWorkerEvictsNothingWhenTheDecisionCannotBeRecorded(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_record_first")
	ctx := context.Background()
	a, b, topic := chain(t, app, true)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	// The queue refuses any document carrying a closure.
	setValidator := func(v bson.D) {
		t.Helper()
		if err := app.Mongo.RunCommand(ctx, bson.D{{Key: "collMod", Value: mandala.PendingEvictionsCollection}, {Key: "validator", Value: v}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	setValidator(bson.D{{Key: "closure", Value: bson.D{{Key: "$exists", Value: false}}}})
	settleRejected(ctx, w, arc, clock, a.Txid)
	assertNothingEvicted(t, app, topic, a, b)
	if p := pendingOf(t, app, a.Txid); p == nil || p.Decided() || p.Exhausted || !p.DecidedAt.IsZero() {
		t.Fatalf("entry %+v, want it still pending and undecided (no decidedAt either)", p)
	}

	setValidator(bson.D{})
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) == "" || evictedAt(t, app, b.Txid) == "" {
		t.Fatal("the next pass did not decide and evict")
	}
}

// A descendant admitted after the worker checked the closure with Arcade (before it took the locks) is not evicted
// unchecked: the run changes nothing, and the next pass checks the grown closure and evicts all of it.
func TestWorkerRefusesAClosureThatGrewAfterTheCheck(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_closure_grew")
	ctx := context.Background()
	a, b, topic := chain(t, app, true)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	arc.set(a.Txid, "REJECTED")
	w.RunOnce(ctx)
	clock.advance(workerCfg.SettleDelay)

	var c *mandalatest.Built
	arc.onQuery = func(txid string) {
		if txid == b.Txid && c == nil {
			c = mandalatest.Transfer(t, b, 0, mandalatest.Receiver, 100)
			admitAsHost(t, app, c, topic)
		}
	}
	w.RunOnce(ctx)
	if c == nil {
		t.Fatal("the descendant check did not run")
	}
	assertNothingEvicted(t, app, topic, a, b, c)
	if p := pendingOf(t, app, a.Txid); p == nil || p.Decided() || p.Exhausted {
		t.Fatalf("entry %+v, want it pending and undecided", p)
	}

	if arc.queries[c.Txid] != 0 {
		t.Fatal("precondition: C was not checked yet")
	}
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	if arc.queries[c.Txid] == 0 {
		t.Fatal("the grown closure was evicted without checking C")
	}
	for _, tx := range []*mandalatest.Built{a, b, c} {
		if evictedAt(t, app, tx.Txid) == "" {
			t.Fatalf("%s not evicted on the next pass", tx.Txid)
		}
	}
}

// A closure over MaxClosure descendants is abandoned with an alert rather than evicted under the submit gate in one go.
func TestWorkerAbandonsAClosureOverTheCap(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_cap")
	ctx := context.Background()
	a, b, topic := chain(t, app, true)
	c := mandalatest.Transfer(t, b, 0, mandalatest.Receiver, 100)
	admitAsHost(t, app, c, topic)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	cfg := workerCfg
	cfg.MaxClosure = 1
	w := newEvictionWorker(app.Store, app.EngineStore, evictDeps{es: app.EngineStore, store: app.Store}, arc.query, cfg, clock.now, func(string, ...any) {})
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	settleRejected(ctx, w, arc, clock, a.Txid)
	assertNothingEvicted(t, app, topic, a, b, c)
	if p := pendingOf(t, app, a.Txid); p == nil || !p.Exhausted || !strings.Contains(p.LastError, "cap") {
		t.Fatalf("entry %+v, want it abandoned over the cap", p)
	}
}

// A recorded decision that finds a new descendant under the locks records the grown closure before evicting it, so a
// failure after that is resumed with the newcomer in the record.
func TestWorkerRecordsAClosureThatGrewAfterTheDecision(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_finish_grew")
	ctx := context.Background()
	a, b, iss, topic := chainWithIssue(t, app, true)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	unbreak := breakRestoreOf(t, app, iss)
	settleRejected(ctx, w, arc, clock, a.Txid)
	if p := pendingOf(t, app, a.Txid); p == nil || len(p.Closure) != 2 || evictedAt(t, app, b.Txid) == "" {
		t.Fatalf("precondition: decided [B A] with B evicted: %+v", p)
	}
	// B's eviction gave A.0 back; C spends it.
	c := mandalatest.Transfer(t, a, 0, mandalatest.Holder, 100)
	admitAsHost(t, app, c, topic)
	// The grown closure is recorded before C is touched: while it cannot be recorded, C is not evicted.
	setValidator := func(v bson.D) {
		t.Helper()
		if err := app.Mongo.RunCommand(ctx, bson.D{{Key: "collMod", Value: mandala.PendingEvictionsCollection}, {Key: "validator", Value: v}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	setValidator(bson.D{{Key: "closure.2", Value: bson.D{{Key: "$exists", Value: false}}}})
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	if evictedAt(t, app, c.Txid) != "" {
		t.Fatal("C was evicted before the grown closure was recorded")
	}
	setValidator(bson.D{})
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	p := pendingOf(t, app, a.Txid)
	if p == nil || len(p.Closure) != 3 || p.Closure[0] != c.Txid || p.Closure[2] != a.Txid {
		t.Fatalf("entry %+v, want the closure [C B A] recorded", p)
	}
	unbreak()
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	for _, tx := range []*mandalatest.Built{a, b, c} {
		if evictedAt(t, app, tx.Txid) == "" {
			t.Fatalf("%s not evicted", tx.Txid)
		}
	}
}

// setProof stores a validated proof (root, height) on every output of txid; an empty root stores the state alone.
func setProof(t *testing.T, app *App, txid, root string, height uint32) {
	t.Helper()
	set := bson.D{{Key: "merkleState", Value: uint8(1)}} // engine.MerkleStateValidated
	if root != "" {
		set = append(set, bson.E{Key: "merkleRoot", Value: root}, bson.E{Key: "blockHeight", Value: height})
	}
	if _, err := app.Mongo.Collection("engineOutputs").UpdateMany(context.Background(), bson.D{{Key: "txid", Value: txid}},
		bson.D{{Key: "$set", Value: set}}); err != nil {
		t.Fatal(err)
	}
}

// A proof that lands on a recorded closure's member stops the decided eviction for good (alert, operator repair).
func TestWorkerAbandonsADecidedEvictionOnAProof(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_finish_proof")
	ctx := context.Background()
	a, b, iss, _ := chainWithIssue(t, app, true)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	unbreak := breakRestoreOf(t, app, iss)
	settleRejected(ctx, w, arc, clock, a.Txid)
	if p := pendingOf(t, app, a.Txid); p == nil || !p.Decided() || evictedAt(t, app, b.Txid) == "" {
		t.Fatalf("precondition: decided with B evicted: %+v", p)
	}
	unbreak()
	setProof(t, app, a.Txid, "", 0)
	clock.advance(time.Hour)
	w.RunOnce(ctx)
	if evictedAt(t, app, a.Txid) != "" {
		t.Fatal("evicted a transaction with a stored proof")
	}
	if p := pendingOf(t, app, a.Txid); p == nil || !p.Exhausted || !strings.Contains(p.LastError, "part-way") {
		t.Fatalf("entry %+v, want it abandoned part-way", p)
	}
}

// A provisional admission record alone (a submit that failed before the engine took anything in, a refused competing
// spend) is no descendant: it neither joins the closure nor counts toward the cap. Junk submits naming T's outputs
// therefore cannot block T's eviction.
func TestEvictionIgnoresARecordWithoutAnEngineFootprint(t *testing.T) {
	app := evictionApp(t, "mandala3_test_closure_footprint")
	ctx := context.Background()
	a, b, _ := chain(t, app, true)
	for i := range 3 {
		junk := strings.Repeat(fmt.Sprint(i+1), 64)
		if err := app.Store.RecordAdmission(ctx, mandala.AdmissionRecord{Txid: junk, Topics: []string{mandala.MandalaTopic},
			Restore: &mandala.RestoreSnapshot{SpentOutpoints: []string{a.Txid + ".0"}}, Pending: true}); err != nil {
			t.Fatal(err)
		}
	}
	closure, err := evictionClosure(ctx, evictDeps{es: app.EngineStore, store: app.Store}, a.Txid, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(closure, []string{b.Txid, a.Txid}) {
		t.Fatalf("closure = %v, want [B A]", closure)
	}

	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	cfg := workerCfg
	cfg.MaxClosure = 1
	w := newEvictionWorker(app.Store, app.EngineStore, evictDeps{es: app.EngineStore, store: app.Store}, arc.query, cfg, clock.now, func(string, ...any) {})
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	settleRejected(ctx, w, arc, clock, a.Txid)
	if evictedAt(t, app, a.Txid) == "" || evictedAt(t, app, b.Txid) == "" {
		t.Fatalf("not evicted: %+v", pendingOf(t, app, a.Txid))
	}
}

// fakeTracker answers IsValidRootForHeight from a table of valid roots, or fails with err.
type fakeTracker struct {
	valid map[string]bool
	err   error
}

func (f fakeTracker) IsValidRootForHeight(_ context.Context, root *chainhash.Hash, _ uint32) (bool, error) {
	return f.valid[root.String()], f.err
}

func (fakeTracker) CurrentHeight(context.Context) (uint32, error) { return 0, nil }

// A stored proof is on-chain evidence only while the chain tracker still accepts its root: one a reorg disowned does
// not block the eviction, and a tracker that cannot answer stops it (retry), never counts as either.
func TestEvictTxRevalidatesAStoredProof(t *testing.T) {
	root := strings.Repeat("ab", 32)
	for _, c := range []struct {
		name    string
		tracker fakeTracker
		want    func(error) bool
	}{
		{"valid", fakeTracker{valid: map[string]bool{root: true}}, func(err error) bool { return errors.Is(err, errOnChainEvidence) }},
		{"disowned", fakeTracker{valid: map[string]bool{}}, func(err error) bool { return err == nil }},
		{"tracker down", fakeTracker{err: errors.New("chaintracks down")}, func(err error) bool { return err != nil && !errors.Is(err, errOnChainEvidence) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			app := evictionApp(t, "mandala3_test_evict_revalidate_"+strings.ReplaceAll(c.name, " ", "_"))
			ctx := context.Background()
			a, b, topic := chain(t, app, true)
			setProof(t, app, b.Txid, root, 900)
			d := evictDeps{es: app.EngineStore, store: app.Store, tracker: c.tracker}
			_, err := evictTx(d)(ctx, a.Txid, nil, nil)
			if !c.want(err) {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				assertNothingEvicted(t, app, topic, a, b)
			} else if evictedAt(t, app, a.Txid) == "" || evictedAt(t, app, b.Txid) == "" {
				t.Fatal("a disowned proof still blocked the eviction")
			}
		})
	}
}

// A proof that lands after the closure was checked is caught before the member is touched: the run stops there,
// leaves first, so nothing above it is evicted. A stop after a member was evicted is an alert.
func TestEvictTxRechecksEachMemberForAProof(t *testing.T) {
	for _, c := range []struct {
		name       string
		proven     func(a, b *mandalatest.Built) string
		bEvicted   bool
		wantsAlert bool
	}{
		{"leaf", func(a, b *mandalatest.Built) string { return b.Txid }, false, false},
		{"root", func(a, b *mandalatest.Built) string { return a.Txid }, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			app := evictionApp(t, "mandala3_test_evict_member_recheck_"+c.name)
			ctx := context.Background()
			a, b, _ := chain(t, app, true)
			var logs strings.Builder
			log.SetOutput(&logs)
			defer log.SetOutput(os.Stderr)
			plan := func(context.Context, []string) error {
				setProof(t, app, c.proven(a, b), "", 0)
				return nil
			}
			_, err := evictTx(evictDeps{es: app.EngineStore, store: app.Store})(ctx, a.Txid, nil, plan)
			if !errors.Is(err, errOnChainEvidence) {
				t.Fatalf("err = %v, want errOnChainEvidence", err)
			}
			if evictedAt(t, app, a.Txid) != "" || (evictedAt(t, app, b.Txid) != "") != c.bEvicted {
				t.Fatalf("A evicted %v, B evicted %v; want A kept, B evicted %v", evictedAt(t, app, a.Txid) != "", evictedAt(t, app, b.Txid) != "", c.bEvicted)
			}
			if strings.Contains(logs.String(), "ALERT") != c.wantsAlert {
				t.Fatalf("log = %q, want an alert: %v", logs.String(), c.wantsAlert)
			}
		})
	}
}

// The repair for an evicted transaction (a terminal status re-POSTed for it): its eviction steps run again on the next
// pass, without asking Arcade, and put right what a step left behind.
func TestWorkerRerunsTheEvictionOfAnEvictedTransaction(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_repair")
	ctx := context.Background()
	a, _, topic := chain(t, app, false)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	settleRejected(ctx, w, arc, clock, a.Txid)
	if evictedAt(t, app, a.Txid) == "" {
		t.Fatal("precondition: A evicted")
	}
	// A step left something behind (here: the applied record).
	if err := app.EngineStore.InsertAppliedTransaction(ctx, &overlay.AppliedTransaction{Txid: a.Tx.TxID(), Topic: topic}); err != nil {
		t.Fatal(err)
	}
	asked := arc.queries[a.Txid]
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	if p := pendingOf(t, app, a.Txid); p == nil || !p.Decided() {
		t.Fatalf("entry %+v, want the repair queued as a decided entry", p)
	}
	clock.advance(time.Minute)
	w.RunOnce(ctx)
	if got, err := app.EngineStore.AppliedTopics(ctx, a.Txid); err != nil || len(got) != 0 {
		t.Fatalf("applied topics after the repair = %v, %v; want none", got, err)
	}
	if arc.queries[a.Txid] != asked {
		t.Fatal("the repair asked Arcade")
	}
	if p := pendingOf(t, app, a.Txid); p != nil {
		t.Fatalf("entry left after the repair: %+v", p)
	}
}

// The worker's evictions take the per-topic locks: its closure's topic exclusively, and nothing a submit on another
// token holds.
func TestWorkerEvictsUnderThePerTopicLocks(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_locks")
	ctx := context.Background()
	a, _, topic := chain(t, app, false)
	_, other := hostDeploy(t, app, "EUR")
	locks := maintenance.NewLocks(5 * time.Second)
	submit, err := locks.Shared(ctx, []string{other}) // in flight on another token for the whole eviction
	if err != nil {
		t.Fatal(err)
	}
	defer submit()
	var held []string
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	w := newEvictionWorker(app.Store, app.EngineStore, evictDeps{es: app.EngineStore, store: app.Store, locks: locks,
		locked: func(keys []string) {
			held = keys
			if !locks.Busy(topic) {
				t.Error("the closure's topic is not held exclusively")
			}
		}}, arc.query, workerCfg, clock.now, func(string, ...any) {})
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	settleRejected(ctx, w, arc, clock, a.Txid)
	if evictedAt(t, app, a.Txid) == "" {
		t.Fatal("not evicted")
	}
	if !slices.Contains(held, topic) || slices.Contains(held, other) {
		t.Fatalf("locked %v, want %s and not %s", held, topic, other)
	}
}

// W18: Halt stops the chain, cancels the pass in flight and returns only once it has: a writer whose tenure ended
// never evicts afterwards.
func TestWorkerHaltCancelsAndWaitsForThePassInFlight(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_halt")
	ctx := context.Background()
	entered, released := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var returned atomic.Bool
	query := func(qctx context.Context, txid string) (arcade.TxStatus, error) {
		once.Do(func() { close(entered) })
		<-qctx.Done()
		<-released
		returned.Store(true)
		return arcade.TxStatus{}, qctx.Err()
	}
	w := newEvictionWorker(app.Store, app.EngineStore, evictDeps{es: app.EngineStore, store: app.Store}, query, workerCfg, time.Now, func(string, ...any) {})
	if err := w.Enqueue(ctx, strings.Repeat("e1", 32), "REJECTED"); err != nil {
		t.Fatal(err)
	}
	w.Start(time.Millisecond)
	<-entered
	halted := make(chan struct{})
	go func() {
		w.Halt()
		close(halted)
	}()
	select {
	case <-halted:
		t.Fatal("Halt returned while the pass was still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(released) // the query saw its ctx cancelled (it could not get here otherwise)
	<-halted
	if !returned.Load() {
		t.Fatal("Halt returned before the pass did")
	}
	if w.armed() {
		t.Fatal("the chain is still armed after Halt")
	}
}

// F17: a pass whose ctx is cancelled stops at the next entry instead of handling the rest of its batch.
func TestWorkerPassStopsAtCancellation(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_pass_cancel")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var queries atomic.Int32
	query := func(context.Context, string) (arcade.TxStatus, error) {
		queries.Add(1)
		cancel()
		return arcade.TxStatus{}, arcade.ErrNotFound
	}
	w := newEvictionWorker(app.Store, app.EngineStore, evictDeps{es: app.EngineStore, store: app.Store}, query, workerCfg, time.Now, func(string, ...any) {})
	for _, fill := range []string{"e2", "e3", "e4"} {
		if err := w.Enqueue(context.Background(), strings.Repeat(fill, 32), "REJECTED"); err != nil {
			t.Fatal(err)
		}
	}
	w.RunOnce(ctx)
	if n := queries.Load(); n != 1 {
		t.Fatalf("a cancelled pass queried Arcade %d times, want 1", n)
	}
}
