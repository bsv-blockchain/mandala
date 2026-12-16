package wiring

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/sirdeggen/mandala/overlay-go/internal/brc162"
	"github.com/sirdeggen/mandala/overlay-go/internal/maintenance"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
)

// Deterministic error classes: the readiness text carries type names only, never messages (which may carry hosts or
// credentials).
type refoldBoom struct{}

func (refoldBoom) Error() string { return "refold boom" }

type reconcileBoom struct{}

func (*reconcileBoom) Error() string { return "reconcile boom at mongodb://user:secret@db" }

type genericBoom[T any] struct{}

func (genericBoom[T]) Error() string { return "generic boom" }

// The fake's tokens: A is registered (its topic is in Topics), B only has history.
var (
	fakeA      = strings.Repeat("a", 64) + "_0"
	fakeB      = strings.Repeat("b", 64) + "_0"
	fakeTopicA = mandala.TokenTopicOfTxid(strings.Repeat("a", 64))
	fakeTopicB = mandala.TokenTopicOfTxid(strings.Repeat("b", 64))
)

// short names a fake token or topic in the call log: "a", "b", "tm_a", "kyc".
func short(s string) string {
	switch s {
	case fakeA:
		return "a"
	case fakeB:
		return "b"
	case fakeTopicA:
		return "tm_a"
	case fakeTopicB:
		return "tm_b"
	case mandala.KYCTopic:
		return "kyc"
	}
	return s
}

// ownerIndexFake records, in order, the calls OwnerIndexMaintenance makes. Each step enters the section it is given
// first, as the real one does, and records itself inside it.
type ownerIndexFake struct {
	mu           sync.Mutex
	calls        []string
	ids          []string
	idsErr       error
	refoldErr    map[string]error
	since        map[string]string // token id -> the since its last refold was given
	results      map[string]mandala.ReconcileResult
	reconcileErr map[string]error
	topics       []string
	onRefold     func(id string)
	onReconcile  func(topic string)
	swept        int
	sweepErr     error
	rebuilt      mandala.BalanceRebuild
	rebuildErr   error
	onSweep      func(id string)
	onRebuild    func()

	supplyRebuilt   mandala.SupplyRebuild
	supplyErr       error
	onRebuildSupply func()
}

func newOwnerIndexFake() *ownerIndexFake {
	return &ownerIndexFake{
		ids: []string{fakeA, fakeB}, topics: []string{fakeTopicA, mandala.KYCTopic},
		refoldErr: map[string]error{}, since: map[string]string{}, results: map[string]mandala.ReconcileResult{}, reconcileErr: map[string]error{},
	}
}

func (f *ownerIndexFake) record(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

func (f *ownerIndexFake) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *ownerIndexFake) deps(locks *maintenance.Locks) OwnerIndexDeps {
	return OwnerIndexDeps{
		Locks: locks,
		TokenIDsWithHistory: func(context.Context) ([]string, error) {
			f.record("ids")
			return f.ids, f.idsErr
		},
		RefoldToken: func(ctx context.Context, id, since string, exclusive mandala.Section) (string, error) {
			f.mu.Lock()
			f.since[id] = since
			f.mu.Unlock()
			err := exclusive(ctx, func(context.Context) error {
				f.record("refold " + short(id))
				if f.onRefold != nil {
					f.onRefold(id)
				}
				return f.refoldErr[id]
			})
			return "stamp-" + short(id), err
		},
		Reconcile: func(ctx context.Context, topic string, shared mandala.Section) (mandala.ReconcileResult, error) {
			err := shared(ctx, func(context.Context) error {
				f.record("reconcile " + short(topic))
				if f.onReconcile != nil {
					f.onReconcile(topic)
				}
				return f.reconcileErr[topic]
			})
			if err != nil {
				return mandala.ReconcileResult{}, err
			}
			return f.results[topic], nil
		},
		Topics: func() []string { return f.topics },
		Logf:   func(string, ...any) {},
		SweepOwnerIndex: func(ctx context.Context, id string, exclusive mandala.Section) (int, error) {
			err := exclusive(ctx, func(context.Context) error {
				f.record("sweep " + short(id))
				if f.onSweep != nil {
					f.onSweep(id)
				}
				return f.sweepErr
			})
			return f.swept, err
		},
		RebuildBalances: func(ctx context.Context, quiesce mandala.Section) (mandala.BalanceRebuild, error) {
			err := quiesce(ctx, func(context.Context) error {
				f.record("rebuild balances")
				if f.onRebuild != nil {
					f.onRebuild()
				}
				return f.rebuildErr
			})
			return f.rebuilt, err
		},
		RebuildSupply: func(ctx context.Context, exclusive func(tokenID string) mandala.Section) (mandala.SupplyRebuild, error) {
			err := exclusive(fakeA)(ctx, func(context.Context) error {
				f.record("rebuild supply " + short(fakeA))
				if f.onRebuildSupply != nil {
					f.onRebuildSupply()
				}
				return f.supplyErr
			})
			return f.supplyRebuilt, err
		},
	}
}

func testLocks() *maintenance.Locks { return maintenance.NewLocks(time.Second) }

func delayOf(m *OwnerIndexMaintenance) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nextDelay()
}

// fullRun is the call log of a clean run over the fake.
var fullRun = []string{"ids", "refold a", "refold b", "sweep a", "rebuild balances", "rebuild supply a", "reconcile tm_a", "reconcile kyc"}

func TestOwnerIndexRefoldsSweepsRebuildsThenReconcilesEveryTopic(t *testing.T) {
	f := newOwnerIndexFake()
	m := NewOwnerIndexMaintenance(f.deps(testLocks()))
	if s, msg := m.Readiness(); s != "degraded" || msg != "owner index not yet reconciled" {
		t.Fatalf("before the first run: %q %q", s, msg)
	}
	m.RunOnce(context.Background())
	if got := f.seen(); !reflect.DeepEqual(got, fullRun) {
		t.Fatalf("calls = %v, want %v", got, fullRun)
	}
	if st := m.Status(); !st.Ran || st.LastError != "" || len(st.Unrepairable) != 0 || st.LastRunAt.IsZero() {
		t.Fatalf("status = %+v", st)
	}
	if s, msg := m.Readiness(); s != "ok" || msg != "" {
		t.Fatalf("readiness = %q %q, want ok", s, msg)
	}
	select {
	case <-m.FirstRun():
	default:
		t.Fatal("FirstRun is not closed after the first run")
	}
}

// Finding P1: each step holds only its own section. A refold or a sweep holds its token's topic exclusively and no
// other; a reconcile holds its topic shared; only the balance rewrite quiesces.
func TestOwnerIndexStepsHoldOnlyTheirOwnSection(t *testing.T) {
	f := newOwnerIndexFake()
	locks := testLocks()
	var bad []string
	check := func(step string, ok bool) {
		if !ok {
			bad = append(bad, step)
		}
	}
	f.onRefold = func(id string) {
		mine, other := fakeTopicA, fakeTopicB
		if id == fakeB {
			mine, other = fakeTopicB, fakeTopicA
		}
		check("refold "+short(id), locks.Busy(mine) && !locks.Held(other) && !locks.Quiescing())
	}
	f.onSweep = func(string) { check("sweep", locks.Busy(fakeTopicA) && !locks.Held(fakeTopicB) && !locks.Quiescing()) }
	f.onRebuild = func() { check("rebuild", locks.Quiescing() && !locks.Held(fakeTopicA)) }
	f.onReconcile = func(topic string) {
		check("reconcile "+short(topic), locks.Held(topic) && !locks.Busy(topic) && !locks.Quiescing())
	}
	NewOwnerIndexMaintenance(f.deps(locks)).RunOnce(context.Background())
	if len(bad) != 0 {
		t.Fatalf("step(s) ran under the wrong section: %v", bad)
	}
}

// Finding P1, the point of it all: while maintenance holds token A's topic, a submit on token B gets in at once, and
// only submits on A wait.
func TestOwnerIndexMaintenanceOnOneTokenDoesNotBlockSubmitsOnAnother(t *testing.T) {
	f := newOwnerIndexFake()
	locks := maintenance.NewLocks(5 * time.Second)
	inside, proceed := make(chan struct{}), make(chan struct{})
	f.onRefold = func(id string) {
		if id == fakeA {
			close(inside)
			<-proceed
		}
	}
	m := NewOwnerIndexMaintenance(f.deps(locks))
	done := make(chan struct{})
	go func() {
		m.RunOnce(context.Background())
		close(done)
	}()
	<-inside
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	release, err := locks.Shared(ctx, []string{fakeTopicB, mandala.KYCTopic})
	if err != nil {
		t.Fatalf("a submit on B waited for maintenance on A: %v", err)
	}
	release()
	if release, err := locks.Shared(ctx, []string{fakeTopicA}); err == nil {
		release()
		t.Fatal("a submit on A ran beside A's refold")
	}
	close(proceed)
	<-done
	if got := f.seen(); !reflect.DeepEqual(got, fullRun) {
		t.Fatalf("calls = %v, want %v", got, fullRun)
	}
}

func TestOwnerIndexReadinessSummaries(t *testing.T) {
	kyc := mandala.KYCTopic
	cases := []struct {
		name         string
		setup        func(f *ownerIndexFake)
		status       string
		message      string
		unrepairable []string
		reconciled   bool
	}{
		{"clean", func(*ownerIndexFake) {}, "ok", "", []string{}, true},
		{"unrepairable rows", func(f *ownerIndexFake) {
			f.results[fakeTopicA] = mandala.ReconcileResult{Scanned: 3, Unrepairable: []string{"x.0"}}
			f.results[kyc] = mandala.ReconcileResult{Scanned: 1, Unrepairable: []string{"y.1"}}
		}, "degraded", "2 owner index rows unrepairable", []string{"x.0", "y.1"}, true},
		{"a refold fault still reconciles", func(f *ownerIndexFake) { f.refoldErr[fakeA] = refoldBoom{} },
			"degraded", "refold failed for 1 token(s) (refoldBoom)", []string{}, true},
		{"a reconcile fault names topic and class only", func(f *ownerIndexFake) { f.reconcileErr[kyc] = &reconcileBoom{} },
			"degraded", "reconcile " + kyc + " failed (reconcileBoom)", []string{}, true},
		{"both", func(f *ownerIndexFake) {
			f.refoldErr[fakeB] = refoldBoom{}
			f.reconcileErr[fakeTopicA] = &reconcileBoom{}
		}, "degraded", "refold failed for 1 token(s) (refoldBoom); reconcile " + fakeTopicA + " failed (reconcileBoom)", []string{}, true},
		{"the token listing fails the run", func(f *ownerIndexFake) { f.idsErr = errors.New("mongo down") },
			"degraded", "owner index run failed (errorString)", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newOwnerIndexFake()
			c.setup(f)
			m := NewOwnerIndexMaintenance(f.deps(testLocks()))
			m.RunOnce(context.Background())
			s, msg := m.Readiness()
			if s != c.status || msg != c.message {
				t.Fatalf("readiness = %q %q, want %q %q", s, msg, c.status, c.message)
			}
			if strings.Contains(msg, "secret") || strings.Contains(msg, "mongodb://") {
				t.Fatalf("readiness leaks an error message: %q", msg)
			}
			if c.unrepairable != nil && !reflect.DeepEqual(m.Status().Unrepairable, c.unrepairable) {
				t.Fatalf("unrepairable = %v, want %v", m.Status().Unrepairable, c.unrepairable)
			}
			if got := slices.Contains(f.seen(), "reconcile kyc"); got != c.reconciled {
				t.Fatalf("reconciled = %v, want %v (calls %v)", got, c.reconciled, f.seen())
			}
		})
	}
}

// A token whose topic cannot be taken in time (a hung submit on A) faults A's refold and sweep alone: B still
// refolds, the rebuild is skipped as after any sweep fault, A's topic is still reconciled (a shared section beside the
// submit), and the next run comes sooner.
func TestOwnerIndexBusyTokenFaultsOnlyThatToken(t *testing.T) {
	ctx := context.Background()
	f := newOwnerIndexFake()
	locks := maintenance.NewLocks(30 * time.Millisecond)
	release, err := locks.Shared(ctx, []string{fakeTopicA})
	if err != nil {
		t.Fatal(err)
	}
	m := NewOwnerIndexMaintenance(f.deps(locks))
	m.MarkPending([]string{fakeA, fakeB})
	m.RunOnce(ctx)
	release()
	if st := m.Status(); !st.Ran || st.LastError != "refold failed for 1 token(s) (BusyError); sweep failed for 1 token(s) (BusyError)" {
		t.Fatalf("status = %+v", st)
	}
	if got, want := f.seen(), []string{"ids", "refold b", "reconcile tm_a", "reconcile kyc"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	if !m.Pending(fakeTopicA) || m.Pending(fakeTopicB) {
		t.Fatalf("pending A %v B %v; want A still pending (its refold never ran), B not", m.Pending(fakeTopicA), m.Pending(fakeTopicB))
	}
	if d := delayOf(m); d != OwnerIndexRetryBase {
		t.Fatalf("next delay = %v, want %v", d, OwnerIndexRetryBase)
	}
	m.RunOnce(ctx)
	if s, _ := m.Readiness(); s != "ok" || delayOf(m) != OwnerIndexInterval || m.Pending(fakeTopicA) {
		t.Fatalf("after recovery: readiness %q, delay %v, A pending %v", s, delayOf(m), m.Pending(fakeTopicA))
	}
}

// The refold is incremental: each token's next refold gets the stamp its last one returned, and a token pending since
// boot stops being pending once its refold ran, faulted or not; a pending token with no history left is let go too.
func TestOwnerIndexRefoldIsIncrementalAndClearsPending(t *testing.T) {
	ctx := context.Background()
	f := newOwnerIndexFake()
	f.refoldErr[fakeB] = refoldBoom{}
	m := NewOwnerIndexMaintenance(f.deps(testLocks()))
	gone := strings.Repeat("c", 64) + "_0"
	m.MarkPending([]string{fakeA, fakeB, gone, "not-a-token"})
	for _, id := range []string{fakeA, fakeB, gone} {
		topic, _ := mandala.TokenTopic(id)
		if !m.Pending(topic) {
			t.Fatalf("%s not pending after MarkPending", short(id))
		}
	}
	m.RunOnce(ctx)
	if f.since[fakeA] != "" || f.since[fakeB] != "" {
		t.Fatalf("first run since = %v, want \"\" for every token", f.since)
	}
	for _, id := range []string{fakeA, fakeB, gone} {
		topic, _ := mandala.TokenTopic(id)
		if m.Pending(topic) {
			t.Fatalf("%s still pending after the first run", short(id))
		}
	}
	m.RunOnce(ctx)
	if f.since[fakeA] != "stamp-a" || f.since[fakeB] != "" {
		t.Fatalf("second run since = %v, want A's last stamp and \"\" for B (its refold faulted)", f.since)
	}
}

// Finding F4: a token stops being pending as soon as its own refold has run, not when the whole refold phase ends, so
// a slow token A does not hold submits on B that is already done.
func TestOwnerIndexClearsEachTokenAsItsRefoldEnds(t *testing.T) {
	ctx := context.Background()
	f := newOwnerIndexFake()
	m := NewOwnerIndexMaintenance(f.deps(testLocks()))
	m.MarkPending([]string{fakeA, fakeB})
	var aDuringB bool
	f.onRefold = func(id string) {
		if id == fakeB {
			aDuringB = m.Pending(fakeTopicA)
		}
	}
	m.RunOnce(ctx)
	if aDuringB {
		t.Fatal("A was still pending while B refolded, after A's refold had returned")
	}
}

// Finding F9: a refold that a cancelled run never let finish keeps its token pending (Close mid-boot must not let
// submits onto an un-refolded token).
func TestOwnerIndexCancelledRefoldKeepsThePending(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := newOwnerIndexFake()
	locks := testLocks()
	release, err := locks.Shared(context.Background(), []string{fakeTopicA})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	m := NewOwnerIndexMaintenance(f.deps(locks))
	m.MarkPending([]string{fakeA})
	go func() {
		waitForCond(t, "A's refold to wait for its topic", func() bool { return locks.Busy(fakeTopicA) })
		cancel()
	}()
	m.RunOnce(ctx)
	if !m.Pending(fakeTopicA) {
		t.Fatal("A is no longer pending, though its refold was cancelled before it ran")
	}
}

func TestOwnerIndexFailuresCountUntilARunSucceeds(t *testing.T) {
	ctx := context.Background()
	f := newOwnerIndexFake()
	f.idsErr = errors.New("mongo down")
	m := NewOwnerIndexMaintenance(f.deps(testLocks()))
	m.RunOnce(ctx)
	m.RunOnce(ctx)
	if d := delayOf(m); d != 2*OwnerIndexRetryBase {
		t.Fatalf("after two failures: delay %v, want 20s", d)
	}
	f.idsErr = nil
	m.RunOnce(ctx)
	if d := delayOf(m); d != OwnerIndexInterval {
		t.Fatalf("after a success: delay %v, want the interval", d)
	}
}

func TestOwnerIndexBackoffTable(t *testing.T) {
	m := NewOwnerIndexMaintenance(newOwnerIndexFake().deps(testLocks()))
	for _, c := range []struct {
		failures int
		interval time.Duration
		want     time.Duration
	}{
		{0, OwnerIndexInterval, OwnerIndexInterval},
		{1, OwnerIndexInterval, 10 * time.Second},
		{2, OwnerIndexInterval, 20 * time.Second},
		{3, OwnerIndexInterval, 40 * time.Second},
		{8, OwnerIndexInterval, 1280 * time.Second},
		{9, OwnerIndexInterval, OwnerIndexInterval},
		{40, OwnerIndexInterval, OwnerIndexInterval},
		{1, 50 * time.Millisecond, 50 * time.Millisecond},
	} {
		m.mu.Lock()
		m.failures, m.interval = c.failures, c.interval
		got := m.nextDelay()
		m.mu.Unlock()
		if got != c.want {
			t.Errorf("failures %d interval %v: delay %v, want %v", c.failures, c.interval, got, c.want)
		}
	}
}

// The refold takes its token's topic exclusively, so it waits for a submit already holding it.
func TestOwnerIndexRefoldWaitsForAnInFlightSubmit(t *testing.T) {
	f := newOwnerIndexFake()
	locks := maintenance.NewLocks(5 * time.Second)
	release, err := locks.Shared(context.Background(), []string{fakeTopicA})
	if err != nil {
		t.Fatal(err)
	}
	m := NewOwnerIndexMaintenance(f.deps(locks))
	done := make(chan struct{})
	go func() {
		m.RunOnce(context.Background())
		close(done)
	}()
	waitForCond(t, "the refold to queue on A", func() bool { return locks.Busy(fakeTopicA) })
	if got := f.seen(); !reflect.DeepEqual(got, []string{"ids"}) {
		t.Fatalf("the refold ran beside an in-flight submit: %v", got)
	}
	release()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the run never finished after the submit drained")
	}
	if got := f.seen(); !reflect.DeepEqual(got, fullRun) {
		t.Fatalf("calls = %v, want %v", got, fullRun)
	}
}

// waitForCond polls cond every millisecond for up to 5 s.
func waitForCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestOwnerIndexRunOnceDedupsAnInFlightRun(t *testing.T) {
	f := newOwnerIndexFake()
	entered, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.onRefold = func(string) {
		once.Do(func() { close(entered) })
		<-unblock
	}
	m := NewOwnerIndexMaintenance(f.deps(testLocks()))
	done := make(chan struct{})
	go func() {
		m.RunOnce(context.Background())
		close(done)
	}()
	<-entered
	start := time.Now()
	m.RunOnce(context.Background())
	if time.Since(start) > time.Second {
		t.Fatal("a second RunOnce waited for the in-flight run instead of returning")
	}
	close(unblock)
	<-done
	ids := 0
	for _, c := range f.seen() {
		if c == "ids" {
			ids++
		}
	}
	if ids != 1 {
		t.Fatalf("token listing ran %d times, want 1", ids)
	}
}

func TestOwnerIndexErrorClasses(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{refoldBoom{}, "refoldBoom"},
		{&reconcileBoom{}, "reconcileBoom"},
		{errors.New("x"), "errorString"},
		{fmt.Errorf("wrap: %w", refoldBoom{}), "wrapError"},
		{&maintenance.BusyError{InFlight: 1}, "BusyError"},
		{context.DeadlineExceeded, "deadlineExceededError"},
		{genericBoom[int]{}, "Error"},
	} {
		if got := errorClass(c.err); got != c.want {
			t.Errorf("errorClass(%T) = %q, want %q", c.err, got, c.want)
		}
	}
	many := []error{refoldBoom{}, &reconcileBoom{}, errors.New("x"), fmt.Errorf("w: %w", refoldBoom{}),
		&maintenance.BusyError{}, context.DeadlineExceeded, genericBoom[int]{}, refoldBoom{}}
	if got, want := errorClasses(many), "BusyError, Error, deadlineExceededError, errorString, reconcileBoom, +2 more"; got != want {
		t.Fatalf("errorClasses = %q, want %q", got, want)
	}
}

func TestOwnerIndexStartRunsOnTheIntervalWithoutOverlapAndStopEndsIt(t *testing.T) {
	f := newOwnerIndexFake()
	var inflight, maxInflight, reconciles atomic.Int32
	f.onReconcile = func(string) {
		n := inflight.Add(1)
		for {
			cur := maxInflight.Load()
			if n <= cur || maxInflight.CompareAndSwap(cur, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		inflight.Add(-1)
		reconciles.Add(1)
	}
	m := NewOwnerIndexMaintenance(f.deps(testLocks()))
	m.Start(20 * time.Millisecond)
	if !m.armed() {
		t.Fatal("Start must arm a timer")
	}
	deadline := time.Now().Add(3 * time.Second)
	for reconciles.Load() < 6 {
		if time.Now().After(deadline) {
			t.Fatalf("only %d reconciles in 3 s", reconciles.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	m.Stop()
	time.Sleep(60 * time.Millisecond) // a run already in flight finishes
	n := reconciles.Load()
	time.Sleep(150 * time.Millisecond)
	if reconciles.Load() != n {
		t.Fatal("runs continued after Stop")
	}
	if maxInflight.Load() != 1 {
		t.Fatalf("runs overlapped (max %d in flight)", maxInflight.Load())
	}
	if m.armed() {
		t.Fatal("Stop must disarm the timer")
	}
}

// C10: every registered token topic plus KYC, sorted; tm_mandala is never reconciled (the registry never journals).
func TestOwnerIndexTopicsAreTheRegisteredTokensPlusKYC(t *testing.T) {
	eng := engine.NewEngine(&engine.Config{})
	tokens := NewTokenTopics(eng, nil, false, func(string) (engine.TopicManager, engine.LookupService, error) {
		return &probeTM{}, &probeLS{}, nil
	})
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, id := range []string{b + "_0", a + "_0"} {
		if ok, err := tokens.Ensure(id); err != nil || !ok {
			t.Fatalf("Ensure(%s): %v %v", id, ok, err)
		}
	}
	got := ownerIndexTopics(tokens)()
	if want := []string{mandala.TokenTopicOfTxid(a), mandala.TokenTopicOfTxid(b), mandala.KYCTopic}; !reflect.DeepEqual(got, want) {
		t.Fatalf("topics = %v, want %v", got, want)
	}
	if slices.Contains(got, mandala.MandalaTopic) {
		t.Fatal("tm_mandala must never be reconciled")
	}
}

// App.Start: the boot union registers the token first, then the boot run (in the background) refolds and reconciles
// its topic, and the interval is armed; Close disarms it.
func TestAppStartReconcilesTheBootUnionThenArmsTheInterval(t *testing.T) {
	app := buildV3App(t, v3Config("mandala3_test_wiring_ownerindex"))
	ctx := context.Background()
	if app.OwnerIndex == nil {
		t.Fatal("Build must wire the owner index")
	}
	if s, _ := app.OwnerIndex.Readiness(); s != "degraded" {
		t.Fatalf("readiness before Start = %q, want degraded", s)
	}
	dep := mandalatest.Deploy(t, mandalatest.Issuer, "USD")
	iss := mandalatest.Issue(t, dep, 0, mandalatest.Issuer, mandalatest.Holder, 100)
	tokenID, topic := dep.Txid+"_0", mandala.TokenTopicOfTxid(dep.Txid)
	if _, err := app.Store.StoreRegistryRecord(ctx, mandala.TokenRegistryRecord{
		TokenID: tokenID, DeployTxid: dep.Txid, Sym: "USD", Dec: 2, Label: "US Dollar", Issuer: mandalatest.Issuer.Identity, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	beef, _, _, err := transaction.ParseBeef(iss.Beef)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.EngineStore.InsertOutputs(ctx, topic, iss.Tx.TxID(), []uint32{0, 1}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := app.Store.RecordOwners(ctx, []mandala.OwnerRecord{
		{Txid: iss.Txid, OutputIndex: 0, Topic: topic, TokenID: tokenID, Role: brc162.RoleAuthority, IdentityKey: mandalatest.Issuer.Identity, CreatedAt: now},
		{Txid: iss.Txid, OutputIndex: 1, Topic: topic, TokenID: tokenID, Role: brc162.RoleValue, Amount: amt(100), IdentityKey: mandalatest.Holder.Identity, CreatedAt: now},
	}); err != nil {
		t.Fatal(err)
	}

	if err := app.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-app.OwnerIndex.FirstRun()
	if row, _ := app.Store.GetTokenRow(ctx, iss.Txid, 1); row == nil || row.Amount.Cmp(amt(100)) != 0 || row.IdentityKey != mandalatest.Holder.Identity {
		t.Fatalf("value row = %+v: the boot reconcile did not cover the topic the boot union registered", row)
	}
	if auth, _ := app.Store.GetAuthorityRow(ctx, iss.Txid, 0); auth == nil || auth.IdentityKey != mandalatest.Issuer.Identity {
		t.Fatalf("authority row = %+v", auth)
	}
	if st := app.OwnerIndex.Status(); !st.Ran || st.LastError != "" || len(st.Unrepairable) != 0 {
		t.Fatalf("status = %+v", st)
	}
	if s, msg := app.OwnerIndex.Readiness(); s != "ok" || msg != "" {
		t.Fatalf("readiness = %q %q", s, msg)
	}
	if !app.OwnerIndex.armed() {
		t.Fatal("Start must arm the interval")
	}
	app.Close()
	if app.OwnerIndex.armed() {
		t.Fatal("Close must stop the timer")
	}
}

// Finding P2: Start returns once the token topics are registered, without waiting for the boot run, so the listener
// starts at once. Until the run ends readiness is degraded, and a submit naming a token with admin history is refused
// (retryable) until that token's refold has run (so are its reads, httpapi's WithTokenPending); a submit on a token with
// no history is served meanwhile. Here the boot run is held up by an eviction holding A's topic.
func TestAppStartReturnsBeforeTheBootRunAndHoldsPendingTokens(t *testing.T) {
	app := buildV3App(t, v3Config("mandala3_test_wiring_boot_async"))
	ctx := context.Background()
	depA := mandalatest.Deploy(t, mandalatest.Issuer, "AAA")
	depB := mandalatest.Deploy(t, mandalatest.Issuer, "BBB")
	tokA, topicA := depA.Txid+"_0", mandala.TokenTopicOfTxid(depA.Txid)
	tokB, topicB := depB.Txid+"_0", mandala.TokenTopicOfTxid(depB.Txid)
	for _, r := range []mandala.TokenRegistryRecord{
		{TokenID: tokA, DeployTxid: depA.Txid, Sym: "AAA", Dec: 2, Label: "A", Issuer: mandalatest.Issuer.Identity, CreatedAt: time.Now()},
		{TokenID: tokB, DeployTxid: depB.Txid, Sym: "BBB", Dec: 2, Label: "B", Issuer: mandalatest.Issuer.Identity, CreatedAt: time.Now()},
	} {
		if _, err := app.Store.StoreRegistryRecord(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := mandala.EncodeAdminDetails(mandala.AdminDetails{Kind: "pause"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Store.AppendAdminHistory(ctx, mandala.AdminHistoryEntry{TokenID: tokA, Txid: strings.Repeat("5", 64), Kind: "pause",
		DetailsHex: fmt.Sprintf("%x", raw), Height: 1, AdmitSeq: 1, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	evicting, err := app.Locks.Exclusive(ctx, []string{topicA})
	if err != nil {
		t.Fatal(err)
	}

	if err := app.Start(ctx); err != nil { // returns although A's refold cannot start
		t.Fatalf("Start: %v", err)
	}
	if !app.Tokens.Hosted(tokA) || !app.Tokens.Hosted(tokB) {
		t.Fatal("the boot union must be registered before Start returns")
	}
	if s, msg := app.OwnerIndex.Readiness(); s != "degraded" || msg != "owner index not yet reconciled" {
		t.Fatalf("readiness during the boot run = %q %q", s, msg)
	}
	var pending *errTokenPending
	if _, err := app.SubmitGate.Enter(ctx, []string{topicA}); !errors.As(err, &pending) {
		t.Fatalf("a submit on A before its refold: %v, want *errTokenPending", err)
	}
	release, err := app.SubmitGate.Enter(ctx, []string{topicB})
	if err != nil {
		t.Fatalf("a submit on B (no history) waited for the boot run: %v", err)
	}
	release()

	evicting()
	<-app.OwnerIndex.FirstRun()
	if s, msg := app.OwnerIndex.Readiness(); s != "ok" {
		t.Fatalf("readiness after the boot run = %q %q", s, msg)
	}
	release, err = app.SubmitGate.Enter(ctx, []string{topicA})
	if err != nil {
		t.Fatalf("a submit on A after its refold: %v", err)
	}
	release()
	if st, _ := app.Store.GetAssetState(ctx, tokA); !st.IsPaused {
		t.Fatal("the boot run did not refold A")
	}
}

type sweepBoom struct{}

func (sweepBoom) Error() string { return "sweep boom" }

type rebuildBoom struct{}

func (rebuildBoom) Error() string { return "rebuild boom" }

// Rulings V-13 and V-11: after the refold loop the sweep runs per registered token and then the balance rebuild. Their
// counts and the unsafe identity keys are logged; an unsafe key never fails the run.
func TestOwnerIndexLogsTheSweepAndTheBalanceRebuild(t *testing.T) {
	f := newOwnerIndexFake()
	f.swept = 2
	f.rebuilt = mandala.BalanceRebuild{Changed: 3, Unsafe: []string{"02aa"}}
	f.supplyRebuilt = mandala.SupplyRebuild{Changed: 1, Unsafe: []string{"ff_0"}}
	var logs []string
	d := f.deps(testLocks())
	d.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	m := NewOwnerIndexMaintenance(d)
	m.RunOnce(context.Background())
	if got := f.seen(); !reflect.DeepEqual(got, fullRun) {
		t.Fatalf("calls = %v, want %v", got, fullRun)
	}
	for _, line := range []string{
		"[mandala] owner index sweep: 2 row(s) taken back",
		"[mandala] owner index balances: 3 rebuilt",
		"[mandala] owner index balance of 02aa exceeds the safe amount and was left as it is",
		"[mandala] owner index supply counters: 1 rebuilt",
		"[mandala] owner index supply of ff_0 exceeds the safe amount: its mints fail until it is back in range",
	} {
		if !slices.Contains(logs, line) {
			t.Fatalf("log %q missing from %q", line, logs)
		}
	}
	if s, msg := m.Readiness(); s != "ok" || msg != "" {
		t.Fatalf("readiness = %q %q, want ok (an unsafe balance never fails the run)", s, msg)
	}
}

// A sweep or balance-rebuild fault is recorded like a refold fault (V-11/V-13 "the refold's error class and retry
// backoff"): readiness carries the step and its class only, the run still reconciles every topic and counts as
// reconciled, and the next run comes sooner. A sweep fault skips the rebuild; a rebuild fault follows the sweep.
func TestOwnerIndexSweepAndRebuildFaultsStillReconcileAndBackOff(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		setup   func(f *ownerIndexFake)
		message string
		calls   []string
		logged  string
	}{
		{"sweep", func(f *ownerIndexFake) { f.sweepErr = sweepBoom{} }, "sweep failed for 1 token(s) (sweepBoom)",
			[]string{"ids", "refold a", "refold b", "sweep a", "reconcile tm_a", "reconcile kyc"},
			"[mandala] owner index error: sweep " + fakeA + ": sweepBoom: sweep boom"},
		{"rebuild", func(f *ownerIndexFake) { f.rebuildErr = rebuildBoom{} }, "balance rebuild failed (rebuildBoom)",
			fullRun,
			"[mandala] owner index error: balance rebuild: rebuildBoom: rebuild boom"},
		{"supply rebuild", func(f *ownerIndexFake) { f.supplyErr = rebuildBoom{} }, "supply rebuild failed (rebuildBoom)",
			fullRun,
			"[mandala] owner index error: supply rebuild: rebuildBoom: rebuild boom"},
		{"sweep after a refold fault", func(f *ownerIndexFake) {
			f.refoldErr[fakeA] = refoldBoom{}
			f.sweepErr = sweepBoom{}
		}, "refold failed for 1 token(s) (refoldBoom); sweep failed for 1 token(s) (sweepBoom)",
			[]string{"ids", "refold a", "refold b", "sweep a", "reconcile tm_a", "reconcile kyc"},
			"[mandala] owner index error: sweep " + fakeA + ": sweepBoom: sweep boom"},
		{"rebuild beside a reconcile fault", func(f *ownerIndexFake) {
			f.rebuildErr = rebuildBoom{}
			f.reconcileErr[fakeTopicA] = &reconcileBoom{}
		}, "balance rebuild failed (rebuildBoom); reconcile " + fakeTopicA + " failed (reconcileBoom)",
			fullRun,
			"[mandala] owner index error: balance rebuild: rebuildBoom: rebuild boom"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newOwnerIndexFake()
			c.setup(f)
			f.swept = 1
			var logs []string
			deps := f.deps(testLocks())
			deps.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
			m := NewOwnerIndexMaintenance(deps)
			m.RunOnce(ctx)
			if s, msg := m.Readiness(); s != "degraded" || msg != c.message {
				t.Fatalf("readiness = %q %q, want degraded %q", s, msg, c.message)
			}
			if got := f.seen(); !reflect.DeepEqual(got, c.calls) {
				t.Fatalf("calls = %v, want %v", got, c.calls)
			}
			if st := m.Status(); !st.Ran || st.LastRunAt.IsZero() || st.Unrepairable == nil {
				t.Fatalf("status = %+v, want a reconciled run", st)
			}
			for _, line := range []string{c.logged, "[mandala] owner index sweep: 1 row(s) taken back"} {
				if !slices.Contains(logs, line) {
					t.Fatalf("log %q missing from %q", line, logs)
				}
			}
			if d := delayOf(m); d != OwnerIndexRetryBase {
				t.Fatalf("next delay = %v, want %v", d, OwnerIndexRetryBase)
			}
			m.RunOnce(ctx)
			if d := delayOf(m); d != 2*OwnerIndexRetryBase {
				t.Fatalf("after two faulted runs: delay %v, want %v", d, 2*OwnerIndexRetryBase)
			}
			f.refoldErr, f.sweepErr, f.rebuildErr, f.supplyErr, f.reconcileErr = map[string]error{}, nil, nil, nil, map[string]error{}
			m.RunOnce(ctx)
			if s, _ := m.Readiness(); s != "ok" || delayOf(m) != OwnerIndexInterval {
				t.Fatalf("after recovery: readiness %q, delay %v", s, delayOf(m))
			}
		})
	}
}

// Both steps are required: a nil one is a wiring bug, refused at construction.
func TestNewOwnerIndexMaintenanceRequiresTheSweepAndTheBalanceRebuild(t *testing.T) {
	for _, c := range []struct {
		name string
		drop func(d *OwnerIndexDeps)
	}{
		{"SweepOwnerIndex", func(d *OwnerIndexDeps) { d.SweepOwnerIndex = nil }},
		{"RebuildBalances", func(d *OwnerIndexDeps) { d.RebuildBalances = nil }},
		{"RebuildSupply", func(d *OwnerIndexDeps) { d.RebuildSupply = nil }},
	} {
		d := newOwnerIndexFake().deps(testLocks())
		c.drop(&d)
		func() {
			defer func() {
				if r := recover(); r != "wiring: OwnerIndexDeps.SweepOwnerIndex, RebuildBalances and RebuildSupply are required" {
					t.Errorf("nil %s: recovered %v, want the required-deps panic", c.name, r)
				}
			}()
			NewOwnerIndexMaintenance(d)
		}()
	}
}

// Build wires V-13 and V-11: App.Start's boot run takes back the registered token's phantom row (debited), leaves an
// unregistered token's row alone, rebuilds the drifted balance from the rows, and then the reconcile credits the row
// it repairs.
func TestAppStartSweepsPhantomRowsAndRebuildsBalances(t *testing.T) {
	app := buildV3App(t, v3Config("mandala3_test_wiring_ownerindex_sweep"))
	ctx := context.Background()
	holder := mandalatest.Holder.Identity
	dep := mandalatest.Deploy(t, mandalatest.Issuer, "USD")
	iss := mandalatest.Issue(t, dep, 0, mandalatest.Issuer, mandalatest.Holder, 100)
	tokenID, topic := dep.Txid+"_0", mandala.TokenTopicOfTxid(dep.Txid)
	phantom, unhosted := strings.Repeat("9", 64), strings.Repeat("8", 64)
	if _, err := app.Store.StoreRegistryRecord(ctx, mandala.TokenRegistryRecord{
		TokenID: tokenID, DeployTxid: dep.Txid, Sym: "USD", Dec: 2, Label: "US Dollar", Issuer: mandalatest.Issuer.Identity, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	beef, _, _, err := transaction.ParseBeef(iss.Beef)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.EngineStore.InsertOutputs(ctx, topic, iss.Tx.TxID(), []uint32{0, 1}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := app.Store.RecordOwners(ctx, []mandala.OwnerRecord{
		{Txid: iss.Txid, OutputIndex: 0, Topic: topic, TokenID: tokenID, Role: brc162.RoleAuthority, IdentityKey: mandalatest.Issuer.Identity, CreatedAt: now},
		{Txid: iss.Txid, OutputIndex: 1, Topic: topic, TokenID: tokenID, Role: brc162.RoleValue, Amount: amt(100), IdentityKey: holder, CreatedAt: now},
	}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []mandala.TokenRecord{
		{Txid: phantom, OutputIndex: 0, TokenID: tokenID, Amount: amt(11), IdentityKey: holder, CreatedAt: now},
		{Txid: unhosted, OutputIndex: 0, TokenID: unhosted + "_0", Amount: amt(13), IdentityKey: holder, CreatedAt: now},
	} {
		if _, err := app.Store.StoreTokenIfAbsent(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.Store.AdjustBalance(ctx, holder, amt(999)); err != nil {
		t.Fatal(err)
	}

	if err := app.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-app.OwnerIndex.FirstRun()
	if row, err := app.Store.GetTokenRow(ctx, phantom, 0); err != nil || row != nil {
		t.Fatalf("phantom row = %+v (%v), want it taken back", row, err)
	}
	if row, err := app.Store.GetTokenRow(ctx, unhosted, 0); err != nil || row == nil {
		t.Fatalf("unregistered token's row = %+v (%v), want it untouched", row, err)
	}
	if row, err := app.Store.GetTokenRow(ctx, iss.Txid, 1); err != nil || row == nil || row.Amount.Cmp(amt(100)) != 0 {
		t.Fatalf("reconciled row = %+v (%v)", row, err)
	}
	if bal, err := app.Store.GetBalance(ctx, holder); err != nil || bal.Cmp(amt(13+100)) != 0 {
		t.Fatalf("holder balance = %d (%v), want 113 (rebuilt from the rows, then credited by the repair)", bal, err)
	}
	if s, msg := app.OwnerIndex.Readiness(); s != "ok" || msg != "" {
		t.Fatalf("readiness = %q %q", s, msg)
	}
}

// Finding F10: Build's own step dependencies run their writes inside the section they are given (a fake section here
// records where the writes happen): the sweep takes a phantom row inside it, the refold writes inside it.
func TestBuildStepsWriteInsideTheirSections(t *testing.T) {
	app := buildV3App(t, v3Config("mandala3_test_wiring_build_sections"))
	ctx := context.Background()
	tokenID := strings.Repeat("7", 64) + "_0"
	phantom := strings.Repeat("9", 64)
	if _, err := app.Store.StoreTokenIfAbsent(ctx, mandala.TokenRecord{Txid: phantom, OutputIndex: 0, TokenID: tokenID, Amount: amt(5),
		IdentityKey: mandalatest.Holder.Identity, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	entered := 0
	section := func(ctx context.Context, fn func(context.Context) error) error {
		entered++
		return fn(ctx)
	}
	n, err := app.OwnerIndex.d.SweepOwnerIndex(ctx, tokenID, section)
	if err != nil || n != 1 {
		t.Fatalf("sweep = %d (%v), want 1", n, err)
	}
	if entered == 0 {
		t.Fatal("Build's sweep took a row without entering its section")
	}

	raw, err := mandala.EncodeAdminDetails(mandala.AdminDetails{Kind: "pause"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Store.AppendAdminHistory(ctx, mandala.AdminHistoryEntry{TokenID: tokenID, Txid: strings.Repeat("5", 64), Kind: "pause",
		DetailsHex: fmt.Sprintf("%x", raw), Height: 1, AdmitSeq: 1, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	entered = 0
	if _, err := app.OwnerIndex.d.RefoldToken(ctx, tokenID, "", section); err != nil {
		t.Fatal(err)
	}
	if entered == 0 {
		t.Fatal("Build's refold wrote without entering its section")
	}
}

// W19: Halt cancels the run in flight and returns only once it has ended (a writer whose tenure ended must not refold
// on); Start arms it again with a fresh ctx.
func TestOwnerIndexHaltCancelsAndWaitsForTheRunInFlight(t *testing.T) {
	f := newOwnerIndexFake()
	d := f.deps(testLocks())
	entered, released := make(chan struct{}, 1), make(chan struct{})
	var returned atomic.Bool
	var blocking atomic.Bool
	blocking.Store(true)
	d.TokenIDsWithHistory = func(ctx context.Context) ([]string, error) {
		if !blocking.Load() {
			return nil, nil
		}
		entered <- struct{}{}
		<-ctx.Done()
		<-released
		returned.Store(true)
		return nil, ctx.Err()
	}
	m := NewOwnerIndexMaintenance(d)
	m.Start(time.Hour)
	<-entered
	halted := make(chan struct{})
	go func() {
		m.Halt()
		close(halted)
	}()
	select {
	case <-halted:
		t.Fatal("Halt returned while the run was still in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(released)
	<-halted
	if !returned.Load() || m.armed() {
		t.Fatalf("after Halt: run returned %v, armed %v; want returned and disarmed", returned.Load(), m.armed())
	}
	blocking.Store(false)
	m.Start(time.Hour)
	defer m.Close()
	if !m.armed() {
		t.Fatal("Start after Halt did not arm again")
	}
}

// Review P1-1: a supply counter that drifted after boot (a crash between a row write and its counter write) is healed
// by the next owner-index run, not only by the first boot.
func TestOwnerIndexRunHealsSupplyCounterDrift(t *testing.T) {
	app := buildV3App(t, v3Config("mandala3_test_wiring_supply_drift"))
	ctx := context.Background()
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	<-app.OwnerIndex.FirstRun() // Start runs the first pass in the background; RunOnce beside it would return at once
	tok := strings.Repeat("7", 64) + "_0"
	row := mandala.TokenRecord{Txid: strings.Repeat("6", 64), OutputIndex: 1, TokenID: tok, Amount: amt(42), IdentityKey: mandalatest.Holder.Identity, CreatedAt: time.Now()}
	if _, err := app.Mongo.Collection(mandala.TokensCollection).InsertOne(ctx, row); err != nil { // the counter write never happened
		t.Fatal(err)
	}
	app.OwnerIndex.RunOnce(ctx)
	if v, err := app.Store.CirculatingSupply(ctx, tok); err != nil || v.Int64() != 42 {
		t.Fatalf("after a maintenance run: %v, %v; want 42", v, err)
	}
}
