package wiring

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirdeggen/mandala/overlay-go/internal/lease"
)

// Replica defaults (OVERLAY_LEASE_TTL, OVERLAY_LEASE_RENEW_INTERVAL; the topic poll has no variable).
const (
	DefaultLeaseTTL           = 15 * time.Second
	DefaultLeaseRenewInterval = 5 * time.Second
	DefaultTopicPollInterval  = 5 * time.Second
)

// The roles /health/ready reports.
const (
	RoleWriter = "writer"
	RoleReader = "reader"
)

var instanceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// ValidInstanceID reports whether id can name a replica: 1 to 128 characters of letters, digits, '.', '_', ':' and
// '-', starting with a letter or digit (so an unexpanded "$(POD_NAME)" or "$HOSTNAME" is refused at boot).
func ValidInstanceID(id string) bool { return instanceIDPattern.MatchString(id) }

// DefaultInstanceID is the hostname: stable across a restart of the same container or pod (a Kubernetes pod name is
// unique), so a restarted replica reclaims its own lease early instead of waiting out a TTL and the takeover delay
// (Replica). A hostname that is not a ValidInstanceID reads "overlay". Two processes on one host must set
// OVERLAY_INSTANCE_ID apart.
func DefaultInstanceID() string {
	host, err := os.Hostname()
	if err != nil || !ValidInstanceID(host) {
		return "overlay"
	}
	return host
}

// Tenure is one stretch of this replica being the writer. It is valid until its local deadline (measured on the
// monotonic clock from before the renewal that last extended it was sent, plus TTL minus one renewal interval) or until
// the replica ends it, whichever comes first; Done closes when the replica ends it. A tenure admits writes only once
// its begin hook has finished (ready).
type Tenure struct {
	epoch  int64
	ctx    context.Context
	cancel context.CancelFunc
	base   time.Time    // a monotonic reading; until is measured from it
	until  atomic.Int64 // nanoseconds after base
	ready  atomic.Bool  // the begin hook finished: the tenure admits writes
	timer  *time.Timer  // ends the tenure at its deadline; guarded by Replica.mu
}

// Epoch is the lease epoch the tenure holds.
func (t *Tenure) Epoch() int64 { return t.epoch }

// Done closes when the tenure has ended (lost, refused, past its deadline, or Close).
func (t *Tenure) Done() <-chan struct{} { return t.ctx.Done() }

// Valid reports whether the tenure still holds: not ended, and its local deadline not passed. It is the check a
// request makes before it writes, so a replica whose deadline timer has not fired yet (a paused process) still stops.
func (t *Tenure) Valid() bool {
	return t.ctx.Err() == nil && time.Since(t.base) < time.Duration(t.until.Load())
}

// replicaHooks are what a Replica does on the App's behalf.
type replicaHooks struct {
	// acquired runs when a new epoch is granted, and again before a later tenure under the same epoch, before the
	// replica becomes the writer: it marks the pending set.
	acquired func(ctx context.Context) error
	// begin runs when the replica becomes the writer (topic sync, repairs, maintenance start). Its ctx ends with the
	// tenure; renewals go on meanwhile, so it may run past one tenure span.
	begin func(ctx context.Context) error
	// end stops the writer's maintenance and waits for it. Idempotent.
	end func()
	// pending is the holder's pending set, published with each renewal.
	pending func() []string
	// syncTopics registers every token topic Mongo knows (the poll).
	syncTopics func(ctx context.Context) error
}

// leaseStore is the lease document (*lease.Store); tests wrap it.
type leaseStore interface {
	Acquire(ctx context.Context, h lease.Holder, epoch int64, pending []string) (lease.Grant, bool, error)
	Publish(ctx context.Context, h lease.Holder, epoch int64, pending []string) error
	Release(ctx context.Context, h lease.Holder, epoch int64, clean bool) error
	Read(ctx context.Context) (lease.State, bool, error)
}

// Replica is the writer lease on the host side (owner decision: one writer, every replica reads). It renews or takes
// the lease every renewal interval; the holder of a live epoch becomes the writer (Tenure), every other replica is a
// reader. Readers poll the token topics and read the writer's pending set from the lease document.
//
// Fencing. A writer stops at its local deadline: TTL minus one renewal interval after it SENT the last renewal Mongo
// granted, so one missed renewal is tolerated and the second stops it. Mongo grants that renewal no earlier than it was
// sent and sets its expiry TTL after, on Mongo's clock; another replica can take the lease only after that expiry, and
// then waits the takeover delay (a TTL) before it admits anything or starts maintenance, unless the lease was released
// cleanly: Close(drained) releases cleanly only when the listener drained in time and this replica owed no takeover
// delay itself; otherwise it frees the lease marked not released, and the next holder waits. Ending a tenure cancels
// the ctx of every request it admitted and halts its maintenance, and a write re-checks Valid before it commits. So the
// old writer's last write starts at least a renewal interval before the expiry and has a TTL more to land before the
// new writer's first.
//
// Restarts. The instance id is the hostname by default, stable across a restart; each process also draws a random
// nonce. A process whose id holds the lease under another nonce (its predecessor) takes it once the lease has not been
// renewed for TTL minus one renewal interval, the span after which that predecessor has stopped on its own clock even
// if it were still alive, and owes no takeover delay. Two live processes with one id (a misconfiguration) cannot renew
// each other's grant; one takes over from the other only when that one stopped renewing, but then without the delay,
// so the stopped one's cut-off writes are not covered: give every replica its own id.
//
// Clock assumptions: expiry is judged only on Mongo's clock, which must not step forward by more than a renewal
// interval within a TTL; each replica measures its own tenure on its monotonic clock, which must not run slower than
// Mongo's by more than a renewal interval per TTL (a third, at the 3:1 minimum) and must keep counting while the
// process is paused (true on Linux for a stopped or descheduled process, not for a suspended host). Wall clocks of the
// replicas are never compared.
type Replica struct {
	lease    leaseStore
	me       lease.Holder
	ttl      time.Duration
	renew    time.Duration
	takeover time.Duration
	poll     time.Duration
	h        replicaHooks
	logf     func(string, ...any)

	// transMu serializes the hooks that move maintenance: begin, end and acquired. Lock order: transMu, then mu.
	transMu sync.Mutex

	mu             sync.Mutex
	started        bool
	epoch          int64     // the epoch this replica holds (0 = none)
	tenure         *Tenure   // non-nil from beginTenure until the tenure ends (ready once begin finished)
	candidateSince time.Time // when the held epoch was granted or the last tenure ended
	mustWait       bool      // the takeover delay applies before the next tenure
	unprepared     bool      // acquired must run (again) before the next tenure
	readerAll      bool      // no live writer has published for its epoch: every token is pending
	readerPending  map[string]bool
	stopLoop       context.CancelFunc
	loops          sync.WaitGroup
}

func newReplica(ls leaseStore, id string, ttl, renew, poll time.Duration, h replicaHooks, logf func(string, ...any)) *Replica {
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	return &Replica{lease: ls, me: lease.Holder{Name: id, Nonce: hex.EncodeToString(nonce)}, ttl: ttl, renew: renew, takeover: ttl,
		poll: poll, h: h, logf: logf, readerAll: true, readerPending: map[string]bool{}}
}

// ID is this replica's instance id.
func (r *Replica) ID() string { return r.me.Name }

// Started reports whether Start has run: before it the replica takes no lease and gates nothing (an App that is never
// started runs no maintenance either; cmd/overlay always starts before it listens).
func (r *Replica) Started() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.started
}

// Tenure returns the current tenure if this replica is the writer (begin finished) and it is still valid, else nil.
func (r *Replica) Tenure() *Tenure {
	r.mu.Lock()
	t := r.tenure
	r.mu.Unlock()
	if t == nil || !t.ready.Load() || !t.Valid() {
		return nil
	}
	return t
}

// Role is RoleWriter while Tenure is non-nil, else RoleReader ("" before Start).
func (r *Replica) Role() string {
	if !r.Started() {
		return ""
	}
	if r.Tenure() != nil {
		return RoleWriter
	}
	return RoleReader
}

// Holding reports whether this replica holds a lease epoch (the writer, or about to become it).
func (r *Replica) Holding() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.epoch != 0
}

// ReaderPending reports whether a reader holds topic's token back: the lease is not live, or its epoch has not
// published its pending set yet (every token is pending then), or the published set holds topic.
func (r *Replica) ReaderPending(topic string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.readerAll || r.readerPending[topic]
}

// Start runs the first lease step (alone on the database, the replica is the writer when Start returns: it waits for
// that tenure's begin hook), then the renewal loop and the topic poll. An error is the first step's acquired or begin
// hook failing.
func (r *Replica) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return nil
	}
	r.started = true
	r.mu.Unlock()
	begun, err := r.step(ctx)
	if err != nil {
		return err
	}
	loopCtx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.stopLoop = cancel
	r.mu.Unlock()
	r.loops.Add(2)
	go r.every(loopCtx, r.renew, func(ctx context.Context) {
		if _, err := r.step(ctx); err != nil {
			r.logf("ALERT replica %s: preparing to write failed, lease given back: %v", r.me.Name, err)
		}
	})
	go r.every(loopCtx, r.poll, func(ctx context.Context) {
		if err := r.h.syncTopics(ctx); err != nil {
			r.logf("replica %s: token topic poll failed: %v", r.me.Name, err)
		}
	})
	if begun != nil {
		if err := <-begun; err != nil {
			return err
		}
	}
	return nil
}

func (r *Replica) every(ctx context.Context, d time.Duration, fn func(context.Context)) {
	defer r.loops.Done()
	tick := time.NewTicker(d)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			fn(ctx)
		}
	}
}

// step renews or takes the lease once and moves the role accordingly. When it starts a tenure it returns the channel
// the begin hook reports on. It returns an error only when the acquired hook failed (the lease is then given back).
func (r *Replica) step(ctx context.Context) (<-chan error, error) {
	sendAt := time.Now()
	r.mu.Lock()
	epoch := r.epoch
	r.mu.Unlock()
	var pending []string
	if epoch != 0 {
		pending = r.h.pending()
	}
	// A grant that takes longer than a tenure's span is worthless (its deadline would already have passed).
	callCtx, cancel := context.WithTimeout(ctx, r.ttl-r.renew)
	g, ok, err := r.lease.Acquire(callCtx, r.me, epoch, pending)
	cancel()
	if err != nil {
		// Not an answer: keep what we hold; the tenure's own deadline stops the writer if this goes on.
		r.logf("replica %s: lease renewal failed: %v", r.me.Name, err)
		return nil, nil
	}
	if !ok {
		if epoch != 0 {
			r.logf("replica %s: lease epoch %d taken by another replica; now a reader", r.me.Name, epoch)
			r.endTenure(nil)
			r.mu.Lock()
			r.epoch = 0
			r.mu.Unlock()
		}
		r.readLease(ctx)
		return nil, nil
	}

	r.mu.Lock()
	reprepare := r.unprepared
	mustWait := r.mustWait
	r.mu.Unlock()
	if g.Epoch != epoch || reprepare {
		if g.Epoch != epoch && epoch != 0 {
			r.endTenure(nil)
		}
		wait := mustWait
		if g.Epoch != epoch {
			wait = r.owesDelay(g)
		}
		// Under transMu: an end of the last tenure (the deadline timer's) must have halted its maintenance before the
		// pending set is marked again, or a cut-off run could clear what this marks.
		r.transMu.Lock()
		err := r.h.acquired(ctx)
		r.transMu.Unlock()
		if err != nil {
			r.giveBack(g.Epoch, !wait)
			return nil, fmt.Errorf("lease epoch %d: %w", g.Epoch, err)
		}
		if err := r.lease.Publish(ctx, r.me, g.Epoch, r.h.pending()); err != nil {
			r.logf("replica %s: publishing the pending set failed (the next renewal retries): %v", r.me.Name, err)
		}
		r.mu.Lock()
		if g.Epoch != epoch {
			r.epoch, r.candidateSince, r.mustWait = g.Epoch, time.Now(), wait
		}
		r.unprepared = false
		r.mu.Unlock()
		if g.Epoch != epoch && wait {
			r.logf("replica %s: took lease epoch %d from %s (not released); writer in %s", r.me.Name, g.Epoch, g.PrevHolder, r.takeover)
		}
	}

	r.mu.Lock()
	t := r.tenure
	if t != nil {
		if t.Valid() {
			t.until.Store(int64(sendAt.Sub(t.base) + r.ttl - r.renew))
			t.timer.Reset(time.Until(sendAt.Add(r.ttl - r.renew)))
		}
		r.mu.Unlock()
		return nil, nil
	}
	if r.mustWait && time.Since(r.candidateSince) < r.takeover {
		r.mu.Unlock()
		return nil, nil
	}
	r.mu.Unlock()
	return r.beginTenure(g.Epoch, sendAt), nil
}

// owesDelay reports whether a new grant must wait the takeover delay: the lease was held and not released cleanly,
// unless its previous holder was an earlier process of this replica's own id (another nonce: that process is gone, or
// stopped on its own clock before the reclaim span let this one in).
func (r *Replica) owesDelay(g lease.Grant) bool {
	if g.PrevHolder == "" || g.PrevReleased {
		return false
	}
	return g.PrevHolder != r.me.Name || g.PrevNonce == r.me.Nonce
}

// beginTenure makes the replica the writer of epoch, valid from sendAt (the send time of the renewal that granted it).
// The begin hook runs in the background with the tenure's ctx, while renewals extend the tenure; the tenure admits
// writes only when it has finished. A begin that fails, or outlives its tenure, is an ALERT and gives the lease back
// marked not released, so a writer emerges on a later step (here or elsewhere).
func (r *Replica) beginTenure(epoch int64, sendAt time.Time) <-chan error {
	tctx, cancel := context.WithCancel(context.Background())
	t := &Tenure{epoch: epoch, ctx: tctx, cancel: cancel, base: sendAt}
	t.until.Store(int64(r.ttl - r.renew))
	r.mu.Lock()
	if r.epoch != epoch || r.tenure != nil || !t.Valid() {
		r.mu.Unlock()
		cancel()
		return nil
	}
	r.tenure = t
	t.timer = time.AfterFunc(time.Until(sendAt.Add(r.ttl-r.renew)), func() { r.endTenure(t) })
	r.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		began := time.Now()
		r.transMu.Lock()
		err := r.h.begin(tctx)
		ready := false
		if err == nil {
			r.mu.Lock()
			if r.tenure == t && t.Valid() {
				t.ready.Store(true)
				ready = true
			}
			r.mu.Unlock()
		}
		r.transMu.Unlock()
		took := time.Since(began)
		switch {
		case err != nil:
			r.logf("ALERT replica %s: becoming the writer (lease epoch %d) failed after %s; lease given back: %v", r.me.Name, epoch, took, err)
			r.endTenure(t)
			r.giveBack(epoch, false)
			err = fmt.Errorf("lease epoch %d: %w", epoch, err)
		case !ready:
			r.logf("ALERT replica %s: the tenure of lease epoch %d ended before it could start writing (begin took %s)", r.me.Name, epoch, took)
		default:
			r.logf("replica %s: writer (lease epoch %d, ready in %s)", r.me.Name, epoch, took)
		}
		done <- err
	}()
	return done
}

// endTenure ends the current tenure (only if it is t, when t is non-nil): the requests it admitted see their ctx
// cancelled at once, the maintenance is halted, and a later tenure must wait the takeover delay and, even under the
// same epoch, mark the pending set again first (the ended tenure's cut-off writes are a crash like any other). The
// state changes under transMu, so a step can mark the pending set only after the halt.
func (r *Replica) endTenure(t *Tenure) {
	r.mu.Lock()
	cur := r.tenure
	if cur == nil || (t != nil && cur != t) {
		r.mu.Unlock()
		return
	}
	cur.cancel() // stops admission and a begin in flight before the wait for transMu
	r.mu.Unlock()

	r.transMu.Lock()
	defer r.transMu.Unlock()
	r.mu.Lock()
	if r.tenure != cur {
		r.mu.Unlock()
		return
	}
	r.tenure = nil
	cur.timer.Stop()
	r.candidateSince, r.mustWait, r.unprepared = time.Now(), true, true
	r.mu.Unlock()
	r.logf("replica %s: no longer the writer (lease epoch %d)", r.me.Name, cur.epoch)
	r.h.end()
}

// giveBack frees epoch so the next step (here or on another replica) can take it at once; clean says whether the next
// holder may skip the takeover delay (lease.Store.Release).
func (r *Replica) giveBack(epoch int64, clean bool) {
	r.mu.Lock()
	if r.epoch == epoch {
		r.epoch = 0
	}
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), r.renew)
	defer cancel()
	if err := r.lease.Release(ctx, r.me, epoch, clean); err != nil {
		r.logf("replica %s: giving lease epoch %d back failed (it expires): %v", r.me.Name, epoch, err)
	}
}

// readLease refreshes a reader's view of the lease: the writer's pending set, or every token while no live writer has
// published for its epoch. A grant of this very process whose response was lost (the document names this id and nonce)
// is taken up: the replica holds that epoch again and prepares it on the next step.
func (r *Replica) readLease(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, r.ttl-r.renew)
	defer cancel()
	st, found, err := r.lease.Read(ctx)
	if err != nil {
		r.logf("replica %s: reading the lease failed: %v", r.me.Name, err)
		return
	}
	view := make(map[string]bool, len(st.Pending))
	for _, topic := range st.Pending {
		view[topic] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.readerPending = view
	r.readerAll = !found || !st.Live || st.PendingEpoch != st.Epoch
	if found && st.Live && st.Holder == r.me.Name && st.Nonce == r.me.Nonce && r.epoch == 0 {
		r.epoch, r.candidateSince, r.unprepared = st.Epoch, time.Now(), true
		r.mustWait = r.owesDelay(lease.Grant{Epoch: st.Epoch, PrevHolder: st.PrevHolder, PrevNonce: st.PrevNonce, PrevReleased: st.PrevReleased})
		r.logf("replica %s: lease epoch %d was granted to this process (the answer was lost); taking it up", r.me.Name, st.Epoch)
	}
}

// Close stops the loops, ends the tenure (maintenance halted) and frees the lease, so another replica can take it at
// once. drained says every request this replica admitted has ended (cmd/overlay: the listener shut down in time). The
// release is clean (the next holder skips the takeover delay) only if drained and this replica owed no takeover delay
// itself (it was the writer, or held a lease that needed no wait, with no begin in flight); otherwise the lease is
// freed marked not released.
// Idempotent.
func (r *Replica) Close(drained bool) {
	r.mu.Lock()
	stop := r.stopLoop
	r.stopLoop = nil
	r.mu.Unlock()
	if stop != nil {
		stop()
	}
	r.loops.Wait()
	r.mu.Lock()
	writing := r.tenure != nil && r.tenure.ready.Load()
	starting := r.tenure != nil && !writing // a begin in flight may leave cut-off repairs behind
	clean := drained && !starting && (writing || !r.mustWait)
	r.mu.Unlock()
	r.endTenure(nil)
	r.mu.Lock()
	epoch := r.epoch
	r.epoch = 0
	r.mu.Unlock()
	if epoch != 0 {
		r.transMu.Lock()
		r.h.end() // a holder waiting the takeover delay has no maintenance running; harmless
		r.transMu.Unlock()
		r.giveBack(epoch, clean)
	}
}

// sortedKeys is m's true keys, sorted (never nil).
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}
