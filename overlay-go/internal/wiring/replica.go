package wiring

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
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

// DefaultInstanceID is the hostname and 8 random hex digits: unique per process, so a restarted process never
// renews the lease of the one it replaced (OVERLAY_INSTANCE_ID overrides it, and must then be unique per replica).
func DefaultInstanceID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "overlay"
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return host + "-" + hex.EncodeToString(b)
}

// Tenure is one stretch of this replica being the writer. It is valid until its local deadline (measured on the
// monotonic clock from before the renewal that last extended it was sent, plus TTL minus one renewal interval) or until
// the replica ends it, whichever comes first; Done closes when the replica ends it.
type Tenure struct {
	epoch  int64
	ctx    context.Context
	cancel context.CancelFunc
	base   time.Time    // a monotonic reading; until is measured from it
	until  atomic.Int64 // nanoseconds after base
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
	// acquired runs when a new epoch is granted, before the replica becomes the writer: it marks the pending set.
	acquired func(ctx context.Context) error
	// begin runs when the replica becomes the writer: topic sync, registry repair, maintenance start.
	begin func(ctx context.Context) error
	// end stops the writer's maintenance and waits for it. Idempotent.
	end func()
	// pending is the holder's pending set, published with each renewal.
	pending func() []string
	// syncTopics registers every token topic Mongo knows (the poll).
	syncTopics func(ctx context.Context) error
}

// Replica is the writer lease on the host side (owner decision: one writer, every replica reads). It renews or takes
// the lease every renewal interval; the holder of a live epoch becomes the writer (Tenure), every other replica is a
// reader. Readers poll the token topics and read the writer's pending set from the lease document.
//
// Fencing. A writer stops at its local deadline: TTL minus one renewal interval after it SENT the last renewal Mongo
// granted, so one missed renewal is tolerated and the second stops it. Mongo grants that renewal no earlier than it was
// sent and sets its expiry TTL after, on Mongo's clock; another replica can take the lease only after that expiry, and
// then waits the takeover delay (a TTL) before it admits anything or starts maintenance, unless the lease was released
// (Close releases only after its maintenance and its requests have stopped). Ending a tenure cancels the ctx of every
// request it admitted and halts its maintenance, and a submit re-checks Valid before its engine call. So the old
// writer's last write starts at least a renewal interval before the expiry and has a TTL more to land before the new
// writer's first.
//
// Clock assumptions: expiry is judged only on Mongo's clock, which must not step forward by more than a renewal
// interval within a TTL; each replica measures its own tenure on its monotonic clock, which must not run slower than
// Mongo's by more than a renewal interval per TTL (a third, at the 3:1 minimum) and must keep counting while the
// process is paused (true on Linux for a stopped or descheduled process, not for a suspended host). Wall clocks of the
// replicas are never compared.
type Replica struct {
	lease    *lease.Store
	id       string
	ttl      time.Duration
	renew    time.Duration
	takeover time.Duration
	poll     time.Duration
	h        replicaHooks
	logf     func(string, ...any)

	transMu sync.Mutex // serializes begin and end

	mu             sync.Mutex
	started        bool
	epoch          int64     // the epoch this replica holds (0 = none)
	tenure         *Tenure   // non-nil while the writer
	candidateSince time.Time // when the held epoch was granted or the last tenure ended
	mustWait       bool      // the takeover delay applies before the next tenure
	unprepared     bool      // a tenure of the held epoch ended: acquired must run again before the next one
	readerPending  map[string]bool
	stopLoop       context.CancelFunc
	loops          sync.WaitGroup
}

func newReplica(ls *lease.Store, id string, ttl, renew, poll time.Duration, h replicaHooks, logf func(string, ...any)) *Replica {
	return &Replica{lease: ls, id: id, ttl: ttl, renew: renew, takeover: ttl, poll: poll, h: h, logf: logf, readerPending: map[string]bool{}}
}

// ID is this replica's instance id.
func (r *Replica) ID() string { return r.id }

// Started reports whether Start has run: before it the replica takes no lease and gates nothing (an App that is never
// started runs no maintenance either; cmd/overlay always starts before it listens).
func (r *Replica) Started() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.started
}

// Tenure returns the current tenure if this replica is the writer and it is still valid, else nil.
func (r *Replica) Tenure() *Tenure {
	r.mu.Lock()
	t := r.tenure
	r.mu.Unlock()
	if t == nil || !t.Valid() {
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

// Holding reports whether this replica holds a lease epoch (the writer, or waiting the takeover delay to become it).
func (r *Replica) Holding() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.epoch != 0
}

// ReaderPending reports whether the writer's published pending set, as last read, holds topic.
func (r *Replica) ReaderPending(topic string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.readerPending[topic]
}

// Start runs the first lease step synchronously (alone on the database, the replica is the writer when Start returns),
// then the renewal loop and the topic poll. An error is the first step's acquired or begin hook failing.
func (r *Replica) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return nil
	}
	r.started = true
	r.mu.Unlock()
	if err := r.step(ctx); err != nil {
		return err
	}
	loopCtx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.stopLoop = cancel
	r.mu.Unlock()
	r.loops.Add(2)
	go r.every(loopCtx, r.renew, func(ctx context.Context) {
		if err := r.step(ctx); err != nil {
			r.logf("replica %s: becoming the writer failed, lease given back: %v", r.id, err)
		}
	})
	go r.every(loopCtx, r.poll, func(ctx context.Context) {
		if err := r.h.syncTopics(ctx); err != nil {
			r.logf("replica %s: token topic poll failed: %v", r.id, err)
		}
	})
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

// step renews or takes the lease once and moves the role accordingly. It returns an error only when the replica got a
// new epoch or tried to become the writer and a hook failed (the lease is then given back).
func (r *Replica) step(ctx context.Context) error {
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
	g, ok, err := r.lease.Acquire(callCtx, r.id, epoch, pending)
	cancel()
	if err != nil {
		// Not an answer: keep what we hold; the tenure's own deadline stops the writer if this goes on.
		r.logf("replica %s: lease renewal failed: %v", r.id, err)
		return nil
	}
	if !ok {
		if epoch != 0 {
			r.logf("replica %s: lease epoch %d taken by another replica; now a reader", r.id, epoch)
			r.endTenure(nil)
			r.mu.Lock()
			r.epoch = 0
			r.mu.Unlock()
		}
		r.readPending(ctx)
		return nil
	}
	r.mu.Lock()
	reprepare := r.unprepared
	r.mu.Unlock()
	if g.Epoch != epoch || reprepare {
		if g.Epoch != epoch && epoch != 0 {
			r.endTenure(nil)
		}
		// Under transMu: an end of the last tenure (the deadline timer's) must have halted its maintenance before the
		// pending set is marked again, or a cut-off run could clear what this marks.
		r.transMu.Lock()
		err := r.h.acquired(ctx)
		r.transMu.Unlock()
		if err != nil {
			r.giveBack(g.Epoch)
			return fmt.Errorf("lease epoch %d: %w", g.Epoch, err)
		}
		if err := r.lease.Publish(ctx, r.id, g.Epoch, r.h.pending()); err != nil {
			r.logf("replica %s: publishing the pending set failed (the next renewal retries): %v", r.id, err)
		}
		wait := g.PrevHolder != "" && !g.PrevReleased
		r.mu.Lock()
		if g.Epoch != epoch {
			r.epoch, r.candidateSince, r.mustWait = g.Epoch, time.Now(), wait
		}
		r.unprepared = false
		r.mu.Unlock()
		if g.Epoch != epoch && wait {
			r.logf("replica %s: took lease epoch %d from %s (not released); writer in %s", r.id, g.Epoch, g.PrevHolder, r.takeover)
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
		return nil
	}
	if r.mustWait && time.Since(r.candidateSince) < r.takeover {
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()
	return r.beginTenure(ctx, g.Epoch, sendAt)
}

// beginTenure makes the replica the writer of epoch, valid from sendAt (the send time of the renewal that last
// granted it).
func (r *Replica) beginTenure(ctx context.Context, epoch int64, sendAt time.Time) error {
	tctx, cancel := context.WithCancel(context.Background())
	t := &Tenure{epoch: epoch, ctx: tctx, cancel: cancel, base: sendAt}
	t.until.Store(int64(r.ttl - r.renew))
	r.transMu.Lock()
	defer r.transMu.Unlock()
	if err := r.h.begin(ctx); err != nil {
		cancel()
		r.h.end()
		r.giveBack(epoch)
		return fmt.Errorf("lease epoch %d: %w", epoch, err)
	}
	r.mu.Lock()
	if r.epoch != epoch || !t.Valid() {
		r.mu.Unlock()
		cancel()
		r.h.end()
		return nil
	}
	r.tenure = t
	t.timer = time.AfterFunc(time.Until(sendAt.Add(r.ttl-r.renew)), func() { r.endTenure(t) })
	r.mu.Unlock()
	r.logf("replica %s: writer (lease epoch %d)", r.id, epoch)
	return nil
}

// endTenure ends the current tenure (only if it is t, when t is non-nil): the requests it admitted see their ctx
// cancelled, the maintenance is halted, and a later tenure must wait the takeover delay and, even under the same
// epoch, mark the pending set again first (the ended tenure's cut-off writes are a crash like any other).
func (r *Replica) endTenure(t *Tenure) {
	r.mu.Lock()
	cur := r.tenure
	if cur == nil || (t != nil && cur != t) {
		r.mu.Unlock()
		return
	}
	r.tenure = nil
	cur.cancel()
	cur.timer.Stop()
	r.candidateSince, r.mustWait, r.unprepared = time.Now(), true, true
	r.mu.Unlock()
	r.logf("replica %s: no longer the writer (lease epoch %d)", r.id, cur.epoch)
	r.transMu.Lock()
	r.h.end()
	r.transMu.Unlock()
}

// giveBack releases epoch after a failed hook so the next step (here or on another replica) can take it at once.
func (r *Replica) giveBack(epoch int64) {
	r.mu.Lock()
	if r.epoch == epoch {
		r.epoch = 0
	}
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), r.renew)
	defer cancel()
	if err := r.lease.Release(ctx, r.id, epoch); err != nil {
		r.logf("replica %s: giving lease epoch %d back failed (it expires): %v", r.id, epoch, err)
	}
}

// readPending refreshes the reader's view of the writer's pending set.
func (r *Replica) readPending(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, r.ttl-r.renew)
	defer cancel()
	st, found, err := r.lease.Read(ctx)
	if err != nil {
		r.logf("replica %s: reading the lease failed: %v", r.id, err)
		return
	}
	view := make(map[string]bool, len(st.Pending))
	if found {
		for _, topic := range st.Pending {
			view[topic] = true
		}
	}
	r.mu.Lock()
	r.readerPending = view
	r.mu.Unlock()
}

// Close stops the loops, ends the tenure (maintenance halted) and releases the lease, so another replica takes it at
// once. Callers stop serving requests first (cmd/overlay shuts the listener down before it closes the App), so a
// released lease has nothing of this replica's still writing. Idempotent.
func (r *Replica) Close() {
	r.mu.Lock()
	stop := r.stopLoop
	r.stopLoop = nil
	r.mu.Unlock()
	if stop != nil {
		stop()
	}
	r.loops.Wait()
	r.endTenure(nil)
	r.mu.Lock()
	epoch := r.epoch
	r.epoch = 0
	r.mu.Unlock()
	if epoch != 0 {
		r.transMu.Lock()
		r.h.end() // a holder waiting the takeover delay has no maintenance running; harmless
		r.transMu.Unlock()
		r.giveBack(epoch)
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
