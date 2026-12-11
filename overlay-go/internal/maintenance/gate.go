// Package maintenance holds the per-topic submit/maintenance locks (Locks) and the shared/exclusive Gate each key is
// built from (a port of overlay/src/maintenanceGate.ts; F/p2-parity row 1).
//
// A Gate is shared/exclusive. Shared slots overlap; an exclusive section waits for them to drain and, while it waits,
// holds back new ones (writer preference, so a busy topic cannot starve maintenance of that topic). Ending an exclusive
// section hands off to every shared acquisition queued at that moment: they all get in before the next exclusive
// section starts (finding F3), so back-to-back sections (a sweep's batches, the balance repair's) cannot starve
// submits either. Unlike the TS
// overlay, Go submits really run concurrently (v1.3.7 Submit takes no lock), so the shared slots genuinely overlap.
// A Gate is NOT re-entrant: never take it again while holding it.
//
// The overlay no longer has one gate for everything (finding P1): Locks keys a Gate per topic name, so a submit
// waits only for maintenance or an eviction on a topic it names. Locks documents the lock order.
package maintenance

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// DefaultDrainTimeout is TS DEFAULT_DRAIN_TIMEOUT_MS (60_000).
const DefaultDrainTimeout = 60 * time.Second

// BusyError is TS MaintenanceBusyError: an exclusive section could not start
// within the drain timeout; fn was not run.
type BusyError struct{ InFlight int }

// Error returns fmt.Sprintf("maintenance gate busy: %d in-flight submit(s) did not drain", e.InFlight).
func (e *BusyError) Error() string {
	return fmt.Sprintf("maintenance gate busy: %d in-flight submit(s) did not drain", e.InFlight)
}

// errDrainTimedOut is internal: the drain timer fired while Exclusive waited.
var errDrainTimedOut = errors.New("maintenance: drain timeout")

// Gate is a shared/exclusive gate with writer preference and a bounded drain.
type Gate struct {
	mu               sync.Mutex
	inFlight         int
	exclusiveActive  bool
	exclusiveWaiting int
	sharedWaiting    int    // shared acquisitions queued
	nextTicket       uint64 // the ticket the next queued shared acquisition takes
	turnBefore       uint64 // queued shared acquisitions with a ticket below this have their turn
	turnPending      int    // how many of those have not yet got in or given up; no exclusive starts meanwhile
	drainTimeout     time.Duration
	changed          chan struct{} // closed and replaced on every state change that can unblock a waiter
}

// NewGate returns a Gate whose Exclusive gives up after drainTimeout (<= 0 -> DefaultDrainTimeout).
func NewGate(drainTimeout time.Duration) *Gate {
	if drainTimeout <= 0 {
		drainTimeout = DefaultDrainTimeout
	}
	return &Gate{drainTimeout: drainTimeout, changed: make(chan struct{})}
}

// broadcastLocked wakes every waiter; callers hold g.mu.
func (g *Gate) broadcastLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// Enter takes a shared slot. It waits while an exclusive section is active or waiting (writer preference);
// ctx done -> ctx.Err(). release is idempotent.
func (g *Gate) Enter(ctx context.Context) (release func(), err error) {
	if err := g.acquireShared(ctx, nil); err != nil {
		return nil, err
	}
	return onceFunc(g.releaseShared), nil
}

// Exclusive waits for every shared slot to drain, then runs fn alone. After drainTimeout it returns
// &BusyError{InFlight: n} WITHOUT running fn; ctx done -> ctx.Err(). Not re-entrant.
func (g *Gate) Exclusive(ctx context.Context, fn func(context.Context) error) error {
	expired, stop := deadline(g.drainTimeout)
	defer stop()
	if err := g.acquireExclusive(ctx, expired); err != nil {
		return err
	}
	defer g.releaseExclusive()
	return fn(ctx)
}

// deadline returns a channel closed after d (closed, not sent on, so every wait that shares it sees it) and a stop.
func deadline(d time.Duration) (expired <-chan struct{}, stop func()) {
	ch := make(chan struct{})
	t := time.AfterFunc(d, func() { close(ch) })
	return ch, func() { t.Stop() }
}

// acquireShared waits for a shared slot (writer preference). A nil expired waits on ctx alone; a closed one returns
// errDrainTimedOut.
func (g *Gate) acquireShared(ctx context.Context, expired <-chan struct{}) error {
	g.mu.Lock()
	if !g.exclusiveActive && g.exclusiveWaiting == 0 {
		g.inFlight++
		g.mu.Unlock()
		return nil
	}
	ticket := g.nextTicket
	g.nextTicket++
	g.sharedWaiting++
	leave := func() { // under g.mu
		g.sharedWaiting--
		if ticket < g.turnBefore {
			if g.turnPending--; g.turnPending == 0 {
				g.broadcastLocked()
			}
		}
	}
	for g.exclusiveActive || (g.exclusiveWaiting > 0 && ticket >= g.turnBefore) {
		ch := g.changed
		g.mu.Unlock()
		var stop error
		select {
		case <-ch:
		case <-expired:
			stop = errDrainTimedOut
		case <-ctx.Done():
			stop = ctx.Err()
		}
		g.mu.Lock()
		if stop != nil {
			leave()
			g.mu.Unlock()
			return stop
		}
	}
	leave()
	g.inFlight++
	g.mu.Unlock()
	return nil
}

func (g *Gate) releaseShared() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inFlight--
	if g.inFlight == 0 {
		g.broadcastLocked()
	}
}

// acquireExclusive waits for the shared slots to drain and for any other exclusive section to end, holding new
// shared slots back meanwhile. A closed expired returns &BusyError{InFlight: n}; ctx done -> ctx.Err(); either way
// the writer preference is lifted again.
func (g *Gate) acquireExclusive(ctx context.Context, expired <-chan struct{}) error {
	g.mu.Lock()
	g.exclusiveWaiting++
	for g.exclusiveActive || g.inFlight > 0 || g.turnPending > 0 {
		ch := g.changed
		g.mu.Unlock()
		var stop error
		select {
		case <-ch:
		case <-expired:
			stop = errDrainTimedOut
		case <-ctx.Done():
			stop = ctx.Err()
		}
		g.mu.Lock()
		if stop != nil && (g.exclusiveActive || g.inFlight > 0 || g.turnPending > 0) {
			inFlight := g.inFlight
			g.exclusiveWaiting--
			g.broadcastLocked() // queued Enters may proceed now
			g.mu.Unlock()
			if errors.Is(stop, errDrainTimedOut) {
				return &BusyError{InFlight: inFlight}
			}
			return stop
		}
	}
	g.exclusiveWaiting--
	g.exclusiveActive = true
	g.mu.Unlock()
	return nil
}

// releaseExclusive ends the section and gives every shared acquisition queued now its turn (turnPending is 0 here:
// no exclusive section starts while it is not).
func (g *Gate) releaseExclusive() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.exclusiveActive = false
	g.turnBefore, g.turnPending = g.nextTicket, g.sharedWaiting
	g.broadcastLocked()
}

// idle reports whether nothing holds or waits for the gate.
func (g *Gate) idle() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inFlight == 0 && !g.exclusiveActive && g.exclusiveWaiting == 0 && g.sharedWaiting == 0
}

// onceFunc wraps release so that only its first call runs.
func onceFunc(release func()) func() {
	var once sync.Once
	return func() { once.Do(release) }
}

// Busy reports whether an exclusive section is active or waiting, i.e. whether
// Enter would block now. (TS `busy` is `shared > 0 || exclusiveActive` and is
// read only by tests; the Go tests need "maintenance has asked for the gate"
// to sequence races without sleeps, which this definition gives.)
func (g *Gate) Busy() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.exclusiveActive || g.exclusiveWaiting > 0
}
