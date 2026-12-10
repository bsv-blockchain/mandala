package wiring

// The eviction worker on the real engine: what Arcade must say, and for how long, before a queued transaction is
// evicted; what stops it; and how a recorded decision is resumed.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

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
	queries map[string]int
	onQuery func(txid string) // runs after the answer is chosen, outside the lock
}

func newFakeArcade() *fakeArcade {
	return &fakeArcade{status: map[string]arcade.TxStatus{}, queries: map[string]int{}}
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

// Positive evidence (SEEN_*, MINED, a block hash) drops the entry; an undecided read restarts the settle clock.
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
	if p := pendingOf(t, app, a.Txid); p != nil {
		t.Fatalf("entry kept after positive evidence: %+v", p)
	}
}

// A failing query backs off and is retried; an entry still undecided at the maximum age gives up (alert) and is never
// due again, and nothing is evicted.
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

// The root is rejected but Arcade sees a descendant on the network: same abort.
func TestWorkerAbortsWhenArcadeSeesADescendant(t *testing.T) {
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
	if p := pendingOf(t, app, a.Txid); p == nil || !p.Exhausted {
		t.Fatalf("entry %+v, want it abandoned", p)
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

// Once decided, the closure is recorded before the first evictOnce; a run that fails part-way is resumed from that
// record on the next pass, whatever Arcade says by then, and without asking it.
func TestWorkerResumesARecordedDecisionWithoutAskingArcade(t *testing.T) {
	app := evictionApp(t, "mandala3_test_worker_resume")
	ctx := context.Background()
	a, b, iss, _ := chainWithIssue(t, app, true)
	arc, clock := newFakeArcade(), &testClock{t: workerT0}
	arc.set(b.Txid, "REJECTED")
	w := workerFor(app, arc, clock)
	if err := w.Enqueue(ctx, a.Txid, "REJECTED"); err != nil {
		t.Fatal(err)
	}
	// An undecodable journal row under A's input breaks A's restore, after B is evicted.
	owners := app.Mongo.Collection(mandala.OwnersCollection)
	junkTopic := mandala.TokenTopicOfTxid(strings.Repeat("e", 64))
	if _, err := owners.InsertOne(ctx, bson.D{
		{Key: "txid", Value: iss.Txid}, {Key: "outputIndex", Value: int64(1)}, {Key: "topic", Value: junkTopic},
		{Key: "tokenId", Value: strings.Repeat("e", 64) + "_0"}, {Key: "role", Value: "value"}, {Key: "amount", Value: 1.5},
		{Key: "identityKey", Value: mandalatest.Holder.Identity}, {Key: "createdAt", Value: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
	settleRejected(ctx, w, arc, clock, a.Txid)
	p := pendingOf(t, app, a.Txid)
	if p == nil || !p.Decided() || len(p.Closure) != 2 || p.Closure[0] != b.Txid || p.Closure[1] != a.Txid {
		t.Fatalf("entry %+v, want the decision recorded with closure [B A]", p)
	}
	if evictedAt(t, app, b.Txid) == "" || evictedAt(t, app, a.Txid) != "" {
		t.Fatal("want B evicted and A not, after the failed run")
	}

	// Arcade has since moved on (or forgotten the tx); the recorded decision is finished regardless.
	if _, err := owners.DeleteOne(ctx, bson.D{{Key: "topic", Value: junkTopic}}); err != nil {
		t.Fatal(err)
	}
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
	if p := pendingOf(t, app, a.Txid); p == nil || p.Decided() || p.Exhausted {
		t.Fatalf("entry %+v, want it still pending and undecided", p)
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
