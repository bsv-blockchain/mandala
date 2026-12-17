package wiring

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirdeggen/mandala/overlay-go/internal/lease"
	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

// spyLease wraps the real lease store: it can fail Acquire, slow its answer, lose one answer, and records the start of
// every granted Acquire and every Release.
type spyLease struct {
	inner      *lease.Store
	fail       atomic.Bool
	loseNext   atomic.Bool
	slowAnswer time.Duration

	mu       sync.Mutex
	grants   []spyGrant // every granted Acquire
	releases []spyRelease
}

type spyGrant struct{ sent, answered time.Time }

type spyRelease struct {
	at    time.Time
	clean bool
}

func (s *spyLease) Acquire(ctx context.Context, h lease.Holder, epoch int64, pending []string) (lease.Grant, bool, error) {
	start := time.Now()
	if s.fail.Load() {
		return lease.Grant{}, false, errors.New("spy: acquire fails")
	}
	g, ok, err := s.inner.Acquire(ctx, h, epoch, pending)
	if err == nil && ok && s.loseNext.CompareAndSwap(true, false) {
		return lease.Grant{}, false, errors.New("spy: the answer was lost")
	}
	time.Sleep(s.slowAnswer)
	if err == nil && ok {
		s.mu.Lock()
		s.grants = append(s.grants, spyGrant{start, time.Now()})
		s.mu.Unlock()
	}
	return g, ok, err
}

func (s *spyLease) Publish(ctx context.Context, h lease.Holder, epoch int64, pending []string) error {
	return s.inner.Publish(ctx, h, epoch, pending)
}

func (s *spyLease) Release(ctx context.Context, h lease.Holder, epoch int64, clean bool) error {
	s.mu.Lock()
	s.releases = append(s.releases, spyRelease{time.Now(), clean})
	s.mu.Unlock()
	return s.inner.Release(ctx, h, epoch, clean)
}

func (s *spyLease) Read(ctx context.Context) (lease.State, bool, error) { return s.inner.Read(ctx) }

// deadline is when a tenure that began with the first grant must end: each grant answered before the running
// deadline moves it to its send time + span.
func (s *spyLease) deadline(span time.Duration) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	var d time.Time
	for i, g := range s.grants {
		if i == 0 || g.answered.Before(d) {
			d = g.sent.Add(span)
		}
	}
	return d
}

// hookLog records the hooks a test replica ran.
type hookLog struct {
	mu        sync.Mutex
	acquired  []time.Time
	begins    int
	endStarts []time.Time
	endEnds   []time.Time
	logs      []string
}

func (l *hookLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.logs = append(l.logs, fmt.Sprintf(format, args...))
}

func (l *hookLog) logged(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.logs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

type testReplicaOpts struct {
	begin    func(ctx context.Context) error
	acquired func(ctx context.Context) error
	endSleep time.Duration
}

func leaseDB(t *testing.T, name string) *lease.Store {
	t.Helper()
	db := testmongo.DB(t, name)
	// Created up front: the first insert creating it can outlast a test renewal interval under -race.
	if err := db.CreateCollection(context.Background(), lease.Collection); err != nil {
		t.Fatal(err)
	}
	ls, err := lease.New(db, testLeaseTTL, testLeaseTTL-testLeaseRenew)
	if err != nil {
		t.Fatal(err)
	}
	return ls
}

func newTestReplica(t *testing.T, ls *lease.Store, id string, o testReplicaOpts) (*Replica, *spyLease, *hookLog) {
	t.Helper()
	spy := &spyLease{inner: ls}
	hl := &hookLog{}
	h := replicaHooks{
		acquired: func(ctx context.Context) error {
			hl.mu.Lock()
			hl.acquired = append(hl.acquired, time.Now())
			hl.mu.Unlock()
			if o.acquired != nil {
				return o.acquired(ctx)
			}
			return nil
		},
		begin: func(ctx context.Context) error {
			hl.mu.Lock()
			hl.begins++
			hl.mu.Unlock()
			if o.begin != nil {
				return o.begin(ctx)
			}
			return nil
		},
		end: func() {
			hl.mu.Lock()
			hl.endStarts = append(hl.endStarts, time.Now())
			hl.mu.Unlock()
			time.Sleep(o.endSleep)
			hl.mu.Lock()
			hl.endEnds = append(hl.endEnds, time.Now())
			hl.mu.Unlock()
		},
		pending:    func() []string { return []string{} },
		syncTopics: func(context.Context) error { return nil },
	}
	r := newReplica(spy, id, testLeaseTTL, testLeaseRenew, time.Hour, h, hl.logf)
	t.Cleanup(func() { r.Close(true) })
	return r, spy, hl
}

func mustStart(t *testing.T, r *Replica) {
	t.Helper()
	if err := r.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

// The tenure lasts TTL minus one renewal interval from the moment the last granted renewal was SENT: a slow answer
// does not lengthen it, and neither does the renewal interval's margin.
func TestTenureEndsTTLMinusRenewAfterTheLastGrantedSend(t *testing.T) {
	r, spy, hl := newTestReplica(t, leaseDB(t, "mandala3_test_replica_deadline"), "a", testReplicaOpts{})
	spy.slowAnswer = 100 * time.Millisecond
	mustStart(t, r)
	ten := r.Tenure()
	if ten == nil {
		t.Fatal("not the writer")
	}
	time.Sleep(2 * testLeaseRenew)
	spy.fail.Store(true)
	time.Sleep(spy.slowAnswer + 30*time.Millisecond) // a renewal in flight finishes
	want := spy.deadline(testLeaseTTL - testLeaseRenew)
	<-ten.Done()
	ended := time.Now()
	if late := ended.Sub(want); late > 60*time.Millisecond || late < -20*time.Millisecond {
		t.Fatalf("the tenure ended %s after last send + TTL - renew, want within [-20ms, 60ms]; log %q", late, hl.logs)
	}
}

// A paused process whose deadline timer never fired stops anyway: Valid reads its own deadline.
func TestTenureValidChecksTheLocalDeadline(t *testing.T) {
	r, spy, _ := newTestReplica(t, leaseDB(t, "mandala3_test_replica_paused"), "a", testReplicaOpts{})
	mustStart(t, r)
	ten := r.Tenure()
	r.mu.Lock()
	ten.timer.Stop() // the timer of a paused process has not run
	r.mu.Unlock()
	spy.fail.Store(true)
	time.Sleep(20 * time.Millisecond)
	time.Sleep(time.Until(spy.deadline(testLeaseTTL - testLeaseRenew).Add(30 * time.Millisecond)))
	if ten.Valid() || r.Tenure() != nil {
		t.Fatal("a tenure past its local deadline still reads valid")
	}
}

// F3: a begin hook slower than a tenure span does not lose the tenure: renewals go on while it runs, and the replica
// becomes the writer when it ends. With the renewals failing it never does, and says so loudly.
func TestSlowBeginStillMakesAWriter(t *testing.T) {
	slow := func(ctx context.Context) error {
		select {
		case <-time.After(2 * testLeaseTTL):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r, _, hl := newTestReplica(t, leaseDB(t, "mandala3_test_replica_slowbegin"), "a", testReplicaOpts{begin: slow})
	mustStart(t, r)
	if r.Role() != RoleWriter {
		t.Fatalf("role after a slow begin = %q, want writer", r.Role())
	}
	if hl.begins != 1 {
		t.Fatalf("begin ran %d times", hl.begins)
	}

	r2, spy2, hl2 := newTestReplica(t, leaseDB(t, "mandala3_test_replica_slowbegin2"), "b", testReplicaOpts{begin: slow})
	go func() {
		time.Sleep(testLeaseRenew / 2)
		spy2.fail.Store(true)
	}()
	if err := r2.Start(context.Background()); err == nil {
		t.Fatal("Start with a begin that outlived its tenure returned nil")
	}
	if r2.Role() == RoleWriter || !hl2.logged("ALERT") {
		t.Fatalf("role %q, ALERT logged %v", r2.Role(), hl2.logged("ALERT"))
	}
}

// Close halts the maintenance before it frees the lease: the next writer never overlaps it.
func TestCloseReleasesOnlyAfterTheHalt(t *testing.T) {
	r, spy, hl := newTestReplica(t, leaseDB(t, "mandala3_test_replica_closeorder"), "a", testReplicaOpts{endSleep: 200 * time.Millisecond})
	mustStart(t, r)
	r.Close(true)
	hl.mu.Lock()
	defer hl.mu.Unlock()
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.releases) == 0 || len(hl.endEnds) == 0 || spy.releases[0].at.Before(hl.endEnds[0]) || !spy.releases[0].clean {
		t.Fatalf("releases %v, halts ended %v: want a clean release after the first halt ended", spy.releases, hl.endEnds)
	}
}

// F9/W11: after a tenure ends, the pending set is marked again only once the maintenance has halted.
func TestAcquiredWaitsForTheHalt(t *testing.T) {
	r, _, hl := newTestReplica(t, leaseDB(t, "mandala3_test_replica_halt_order"), "a", testReplicaOpts{endSleep: 3 * testLeaseRenew})
	mustStart(t, r)
	r.endTenure(r.Tenure())
	eventually(t, 2*time.Second, "the pending set is marked again", func() bool {
		hl.mu.Lock()
		defer hl.mu.Unlock()
		return len(hl.acquired) >= 2
	})
	hl.mu.Lock()
	defer hl.mu.Unlock()
	if hl.acquired[1].Before(hl.endEnds[0]) {
		t.Fatalf("acquired ran at %s, before the halt ended at %s", hl.acquired[1].Format("15:04:05.000"), hl.endEnds[0].Format("15:04:05.000"))
	}
}

// takeFor makes another process hold the lease (never renewing, never releasing): it expires after the TTL.
func takeFor(t *testing.T, ls *lease.Store, name string) {
	t.Helper()
	if _, ok, err := ls.Acquire(context.Background(), lease.Holder{Name: name, Nonce: "n"}, 0, nil); err != nil || !ok {
		t.Fatalf("%s could not take the lease: %v %v", name, ok, err)
	}
}

func leaseState(t *testing.T, ls *lease.Store) lease.State {
	t.Helper()
	st, _, err := ls.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// F2: a replica closed while it still owes the takeover delay frees the lease NOT released, so the next holder waits
// too; so does one whose acquired hook failed on such a takeover, and one whose listener did not drain in time. A
// writer that drained releases cleanly.
func TestReleaseIsCleanOnlyWhenNothingIsOwed(t *testing.T) {
	t.Run("closed during the takeover wait", func(t *testing.T) {
		ls := leaseDB(t, "mandala3_test_replica_owed_close")
		takeFor(t, ls, "x")
		r, _, _ := newTestReplica(t, ls, "b", testReplicaOpts{})
		mustStart(t, r)
		eventually(t, 3*testLeaseTTL, "b takes the expired lease", r.Holding)
		if r.Role() == RoleWriter {
			t.Fatal("b skipped the takeover delay")
		}
		r.Close(true)
		if st := leaseState(t, ls); st.Holder != "b" || st.Released || st.Live {
			t.Fatalf("lease after b closed = %+v, want freed by b and not released", st)
		}
	})
	t.Run("acquired hook failed on a takeover", func(t *testing.T) {
		ls := leaseDB(t, "mandala3_test_replica_owed_hook")
		takeFor(t, ls, "x")
		var failed atomic.Bool
		r, spy, _ := newTestReplica(t, ls, "b", testReplicaOpts{acquired: func(context.Context) error {
			if failed.CompareAndSwap(false, true) {
				return errors.New("transient")
			}
			return nil
		}})
		mustStart(t, r)
		eventually(t, 3*testLeaseTTL, "the failed hook gives the lease back", func() bool {
			spy.mu.Lock()
			defer spy.mu.Unlock()
			return len(spy.releases) > 0
		})
		spy.mu.Lock()
		clean := spy.releases[0].clean
		spy.mu.Unlock()
		if clean {
			t.Fatal("a takeover that owed the delay was given back clean")
		}
	})
	t.Run("drain timed out", func(t *testing.T) {
		ls := leaseDB(t, "mandala3_test_replica_owed_drain")
		r, _, _ := newTestReplica(t, ls, "a", testReplicaOpts{})
		mustStart(t, r)
		r.Close(false)
		if st := leaseState(t, ls); st.Released || st.Live {
			t.Fatalf("lease after an undrained close = %+v, want freed, not released", st)
		}
	})
	t.Run("drained writer", func(t *testing.T) {
		ls := leaseDB(t, "mandala3_test_replica_clean")
		r, _, hl := newTestReplica(t, ls, "a", testReplicaOpts{})
		mustStart(t, r)
		role := r.Role()
		r.Close(true)
		if st := leaseState(t, ls); !st.Released {
			t.Fatalf("lease after a drained writer (role %q) closed = %+v, want released; log %v", role, st, hl.logs)
		}
	})
}

// F5: a reader holds every token back while the lease is not live or its epoch has not published, and follows the
// published set otherwise.
func TestReaderHoldsEverythingWithoutALivePublishedWriter(t *testing.T) {
	ls := leaseDB(t, "mandala3_test_replica_reader_all")
	x := lease.Holder{Name: "x", Nonce: "n"}
	if _, _, err := ls.Acquire(context.Background(), x, 0, nil); err != nil {
		t.Fatal(err)
	}
	// b is never started: it only reads the lease (a started one would take x's lapsed lease itself).
	r, _, _ := newTestReplica(t, ls, "b", testReplicaOpts{})
	ctx := context.Background()
	r.readLease(ctx)
	if !r.ReaderPending("tm_any") {
		t.Fatal("epoch 1 has not published: the reader must hold every token")
	}
	if err := ls.Publish(ctx, x, 1, []string{"tm_p"}); err != nil {
		t.Fatal(err)
	}
	r.readLease(ctx)
	if r.ReaderPending("tm_any") || !r.ReaderPending("tm_p") {
		t.Fatal("the reader does not follow the published set of a live writer")
	}
	time.Sleep(testLeaseTTL + 50*time.Millisecond) // x stops renewing
	r.readLease(ctx)
	if !r.ReaderPending("tm_any") {
		t.Fatal("the lease lapsed: the reader must hold every token")
	}
}

// F17: a takeover whose answer was lost is taken up from the document on the next step, not left for a TTL.
func TestLostTakeoverAnswerIsTakenUp(t *testing.T) {
	ls := leaseDB(t, "mandala3_test_replica_lost_answer")
	r, spy, _ := newTestReplica(t, ls, "a", testReplicaOpts{})
	spy.loseNext.Store(true)
	start := time.Now()
	mustStart(t, r)
	eventually(t, 2*testLeaseTTL, "a becomes the writer", func() bool { return r.Role() == RoleWriter })
	if took := time.Since(start); took >= testLeaseTTL {
		t.Fatalf("a became the writer %s after a lost answer, want under the TTL", took)
	}
}

// F15: a restart under the same instance id (a new process, another nonce) takes its predecessor's lease once that
// predecessor stopped renewing for TTL minus one renewal interval, with no takeover delay; the predecessor's tenure has
// ended on its own clock by then.
func TestRestartWithTheSameIDReclaimsEarly(t *testing.T) {
	ls := leaseDB(t, "mandala3_test_replica_reclaim")
	old, _, _ := newTestReplica(t, ls, "a", testReplicaOpts{})
	mustStart(t, old)
	oldTenure := old.Tenure()
	old.mu.Lock()
	stop := old.stopLoop
	old.mu.Unlock()
	stop() // the old process stops renewing (it died)
	old.loops.Wait()
	died := time.Now()

	restarted, _, _ := newTestReplica(t, ls, "a", testReplicaOpts{})
	mustStart(t, restarted)
	eventually(t, 3*testLeaseTTL, "the restarted process writes", func() bool { return restarted.Role() == RoleWriter })
	if took := time.Since(died); took >= testLeaseTTL+testLeaseTTL/2 {
		t.Fatalf("the restart wrote %s after the old process died, want well under TTL + the takeover delay", took)
	}
	if oldTenure.Valid() {
		t.Fatal("the old process's tenure was still valid when the restart started writing")
	}
}

// F9: while endTenure waits for transMu (a hook in flight), the tenure is already cancelled (no admission), but the
// replica does not yet read as needing a new acquired run: no step can mark the pending set before the halt.
func TestEndTenureChangesStateOnlyUnderTransMu(t *testing.T) {
	r, _, _ := newTestReplica(t, leaseDB(t, "mandala3_test_replica_end_order"), "a", testReplicaOpts{})
	mustStart(t, r)
	ten := r.Tenure()
	r.transMu.Lock()
	ended := make(chan struct{})
	go func() {
		r.endTenure(ten)
		close(ended)
	}()
	select {
	case <-ten.Done():
	case <-time.After(time.Second):
		r.transMu.Unlock()
		t.Fatal("the tenure was not cancelled before endTenure waited for transMu")
	}
	time.Sleep(50 * time.Millisecond)
	r.mu.Lock()
	unprepared, cur := r.unprepared, r.tenure
	r.mu.Unlock()
	r.transMu.Unlock()
	<-ended
	if unprepared || cur != ten {
		t.Fatalf("before the halt: unprepared %v, tenure cleared %v; want neither", unprepared, cur != ten)
	}
}

// W23: a grant answered after its own tenure deadline (sent + TTL - renew) installs no tenure: begin never runs.
func TestGrantAnsweredPastItsDeadlineStartsNoTenure(t *testing.T) {
	r, spy, hl := newTestReplica(t, leaseDB(t, "mandala3_test_replica_late_grant"), "a", testReplicaOpts{})
	spy.slowAnswer = testLeaseTTL - testLeaseRenew + 50*time.Millisecond
	mustStart(t, r)
	time.Sleep(50 * time.Millisecond)
	hl.mu.Lock()
	begins := hl.begins
	hl.mu.Unlock()
	if begins != 0 || r.Role() == RoleWriter {
		t.Fatalf("begin ran %d times, role %q; want no tenure from a late grant", begins, r.Role())
	}
}
