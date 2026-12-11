package maintenance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// SectionTimeout bounds the work a maintenance step or an eviction does while it holds its keys (WithShared,
// WithExclusive and WithQuiesce give fn a ctx with this deadline), so a hung step stalls its own keys for at most this
// long; every step is sized (a page, a batch, a write) to finish well inside it.
const SectionTimeout = 5 * time.Minute

// QuiesceTry is the longest one Quiesce try holds new acquisitions back (less when the Locks timeout is shorter);
// quiesceBackoff is the pause between tries, in which everything queued gets in; after quiesceAttempts tries Quiesce
// gives up (finding F5: one hung submit must not stall every token for a whole lock timeout).
const (
	QuiesceTry      = time.Second
	quiesceBackoff  = 2 * time.Second
	quiesceAttempts = 3
)

// WaitError is a shared acquisition that gave up: Key was held or claimed exclusively (an eviction or a maintenance
// step on that token) for longer than the Locks timeout. Nothing is held when it is returned; the caller retries.
type WaitError struct{ Key string }

// Error returns fmt.Sprintf("maintenance holds %s; retry", e.Key).
func (e *WaitError) Error() string { return fmt.Sprintf("maintenance holds %s; retry", e.Key) }

// quiesceKey names the quiesce guard in a WaitError.
const quiesceKey = "the whole overlay"

// Locks are shared/exclusive locks keyed by topic name (finding P1: the one overlay-wide gate stopped every submit
// for every maintenance step and every eviction). Each key is a Gate with writer preference, so a queued exclusive
// on one token topic holds back new submits on that topic only. Under every key sits one quiesce guard: Shared and
// Exclusive take it shared first, and Quiesce takes it exclusively, which waits for every holder of every key; only
// the balance repair (an identity's balance sums rows across tokens) uses it.
//
// Lock order: the quiesce guard, then the keys in ascending byte order, all inside one Shared or Exclusive call,
// which sorts and dedupes the keys itself. Every wait goes to a strictly later lock, so no cycle can form. A holder
// never calls Shared, Exclusive or Quiesce again until it has released (Locks are not re-entrant). A submit takes the
// TokenTopics registrar mutex while holding its shared keys, never the reverse.
//
// Every wait is bounded by the timeout given to NewLocks: a shared wait returns *WaitError, an exclusive wait
// *BusyError; either way whatever the call had already taken is released. While it waits for a later key, a call keeps
// the earlier keys it holds. Quiesce makes short tries instead (see Quiesce). Per-key state lives only while some
// call holds or waits for the key, so arbitrary topic names cannot grow it.
type Locks struct {
	mu      sync.Mutex
	keys    map[string]*lockEntry
	quiesce *Gate
	timeout time.Duration
}

type lockEntry struct {
	gate *Gate
	refs int
}

// NewLocks returns Locks whose every wait gives up after timeout (<= 0 -> DefaultDrainTimeout).
func NewLocks(timeout time.Duration) *Locks {
	if timeout <= 0 {
		timeout = DefaultDrainTimeout
	}
	return &Locks{keys: map[string]*lockEntry{}, quiesce: NewGate(timeout), timeout: timeout}
}

func (l *Locks) ref(key string) *Gate {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.keys[key]
	if e == nil {
		e = &lockEntry{gate: NewGate(l.timeout)}
		l.keys[key] = e
	}
	e.refs++
	return e.gate
}

func (l *Locks) unref(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.keys[key]
	e.refs--
	if e.refs == 0 {
		delete(l.keys, key)
	}
}

// canonical is keys sorted and deduped: the one order every call takes them in.
func canonical(keys []string) []string {
	out := slices.Clone(keys)
	slices.Sort(out)
	return slices.Compact(out)
}

// Shared takes a shared slot on every key (a submit names its topics). release is idempotent.
func (l *Locks) Shared(ctx context.Context, keys []string) (release func(), err error) {
	return l.acquire(ctx, keys, false)
}

// Exclusive takes every key exclusively (an eviction, a maintenance step on one token). release is idempotent.
func (l *Locks) Exclusive(ctx context.Context, keys []string) (release func(), err error) {
	return l.acquire(ctx, keys, true)
}

func (l *Locks) acquire(ctx context.Context, keys []string, exclusive bool) (func(), error) {
	expired, stop := deadline(l.timeout)
	defer stop()
	if err := l.quiesce.acquireShared(ctx, expired); err != nil {
		return nil, waitError(err, quiesceKey)
	}
	var undo []func()
	releaseAll := func() {
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
		l.quiesce.releaseShared()
	}
	for _, key := range canonical(keys) {
		g := l.ref(key)
		var err error
		if exclusive {
			err = g.acquireExclusive(ctx, expired)
		} else {
			err = g.acquireShared(ctx, expired)
		}
		if err != nil {
			l.unref(key)
			releaseAll()
			return nil, waitError(err, key)
		}
		if exclusive {
			undo = append(undo, func() { g.releaseExclusive(); l.unref(key) })
		} else {
			undo = append(undo, func() { g.releaseShared(); l.unref(key) })
		}
	}
	return onceFunc(releaseAll), nil
}

// waitError turns a timed-out shared wait into *WaitError; *BusyError and ctx errors pass through.
func waitError(err error, key string) error {
	if errors.Is(err, errDrainTimedOut) {
		return &WaitError{Key: key}
	}
	return err
}

// Quiesce waits until nothing holds any key and holds every new Shared or Exclusive back until release. It is the
// overlay-wide stop: only a repair that must see every writer at rest uses it, and only briefly. It never holds new
// acquisitions back for long (finding F5): each try waits at most min(QuiesceTry, the Locks timeout), then lets
// everything queued in and backs off; after quiesceAttempts tries it returns *BusyError. A holder that does not
// drain (a hung submit) therefore stalls other topics for a try at a time, and the caller retries on its next run.
func (l *Locks) Quiesce(ctx context.Context) (release func(), err error) {
	try := min(QuiesceTry, l.timeout)
	for attempt := range quiesceAttempts {
		if attempt > 0 {
			select {
			case <-time.After(quiesceBackoff):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		expired, stop := deadline(try)
		err = l.quiesce.acquireExclusive(ctx, expired)
		stop()
		if err == nil {
			return onceFunc(l.quiesce.releaseExclusive), nil
		}
		var busy *BusyError
		if !errors.As(err, &busy) {
			return nil, err
		}
	}
	return nil, err
}

// WithShared runs fn holding keys shared, with a SectionTimeout deadline.
func (l *Locks) WithShared(ctx context.Context, keys []string, fn func(context.Context) error) error {
	release, err := l.Shared(ctx, keys)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, SectionTimeout)
	defer cancel()
	return fn(ctx)
}

// WithExclusive runs fn holding keys exclusively, with a SectionTimeout deadline.
func (l *Locks) WithExclusive(ctx context.Context, keys []string, fn func(context.Context) error) error {
	release, err := l.Exclusive(ctx, keys)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, SectionTimeout)
	defer cancel()
	return fn(ctx)
}

// WithQuiesce runs fn inside Quiesce, with a SectionTimeout deadline.
func (l *Locks) WithQuiesce(ctx context.Context, fn func(context.Context) error) error {
	release, err := l.Quiesce(ctx)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, SectionTimeout)
	defer cancel()
	return fn(ctx)
}

// Busy reports whether key is held exclusively or an exclusive waits for it, i.e. whether a new shared slot on key
// would wait now (tests sequence races on it without sleeps).
func (l *Locks) Busy(key string) bool {
	l.mu.Lock()
	e := l.keys[key]
	l.mu.Unlock()
	return e != nil && e.gate.Busy()
}

// Held reports whether anything holds or waits for key.
func (l *Locks) Held(key string) bool {
	l.mu.Lock()
	e := l.keys[key]
	l.mu.Unlock()
	return e != nil && !e.gate.idle()
}

// Quiescing reports whether a quiesce is active or waiting.
func (l *Locks) Quiescing() bool { return l.quiesce.Busy() }
