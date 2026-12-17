package maintenance

// Per-key locks (finding P1): a section on one token topic never waits for, or holds back, work on another.

import (
	"context"
	"errors"
	"testing"
	"time"
)

func mustShared(t *testing.T, l *Locks, keys ...string) func() {
	t.Helper()
	release, err := l.Shared(context.Background(), keys)
	if err != nil {
		t.Fatalf("Shared(%v): %v", keys, err)
	}
	return release
}

func mustExclusive(t *testing.T, l *Locks, keys ...string) func() {
	t.Helper()
	release, err := l.Exclusive(context.Background(), keys)
	if err != nil {
		t.Fatalf("Exclusive(%v): %v", keys, err)
	}
	return release
}

// entries is the number of live per-key entries (test-only).
func (l *Locks) entries() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.keys)
}

// An exclusive section on X neither waits for a shared holder of Y nor stops a new shared slot on Y, and a queued
// exclusive on X (writer preference) holds back only X.
func TestLocksKeysAreIndependent(t *testing.T) {
	l := NewLocks(5 * time.Second)
	y := mustShared(t, l, "Y")
	x := mustExclusive(t, l, "X") // does not wait for Y's holder
	mustShared(t, l, "Y")()       // Y is not held back by X's exclusive
	x()
	y()

	inX := mustShared(t, l, "X")
	queued := make(chan error, 1)
	go func() {
		release, err := l.Exclusive(context.Background(), []string{"X"})
		if err == nil {
			release()
		}
		queued <- err
	}()
	waitFor(t, "the exclusive on X to queue", func() bool { return l.Busy("X") })
	mustShared(t, l, "Y")() // a queued exclusive on X does not hold back Y
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if release, err := l.Shared(ctx, []string{"X"}); err == nil {
		release()
		t.Fatal("a new shared slot on X got in past the queued exclusive (writer preference)")
	}
	inX()
	if err := <-queued; err != nil {
		t.Fatal(err)
	}
}

// Keys are taken in one canonical order whatever order the caller names them in, so a shared {B, A} and an exclusive
// {A, B} never deadlock; duplicates are taken once.
func TestLocksCanonicalOrderNeverDeadlocks(t *testing.T) {
	l := NewLocks(2 * time.Second)
	for range 200 {
		done := make(chan error, 2)
		go func() {
			release, err := l.Shared(context.Background(), []string{"B", "A", "B"})
			if err == nil {
				release()
			}
			done <- err
		}()
		go func() {
			release, err := l.Exclusive(context.Background(), []string{"A", "B"})
			if err == nil {
				release()
			}
			done <- err
		}()
		for range 2 {
			if err := <-done; err != nil {
				t.Fatalf("deadlock or timeout: %v", err)
			}
		}
	}
	if n := l.entries(); n != 0 {
		t.Fatalf("%d key entries left after every holder released, want 0", n)
	}
}

// A shared wait is bounded: a hung exclusive on X turns a submit on X into a *WaitError naming X, and every key the
// submit took before X is released again.
func TestLocksSharedWaitIsBoundedAndReleasesWhatItTook(t *testing.T) {
	l := NewLocks(30 * time.Millisecond)
	hung := mustExclusive(t, l, "X")
	_, err := l.Shared(context.Background(), []string{"A", "X"})
	var we *WaitError
	if !errors.As(err, &we) || we.Key != "X" {
		t.Fatalf("Shared = %v, want *WaitError{Key: X}", err)
	}
	mustExclusive(t, l, "A")() // A was released when X timed out
	hung()
}

// An exclusive wait is bounded by the drain timeout (*BusyError) and frees what it took; ctx ends a wait at once.
func TestLocksExclusiveWaitIsBounded(t *testing.T) {
	l := NewLocks(30 * time.Millisecond)
	submit := mustShared(t, l, "B")
	_, err := l.Exclusive(context.Background(), []string{"A", "B"})
	var busy *BusyError
	if !errors.As(err, &busy) || busy.InFlight != 1 {
		t.Fatalf("Exclusive = %v, want *BusyError{InFlight: 1}", err)
	}
	mustShared(t, l, "A")() // A was released
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.Exclusive(ctx, []string{"B"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Exclusive with a done ctx = %v, want context.Canceled", err)
	}
	submit()
}

// Quiesce waits for every holder of every key, holds back every new acquisition while it waits and runs, and is
// bounded like any exclusive wait.
func TestLocksQuiesceExcludesEveryKey(t *testing.T) {
	l := NewLocks(5 * time.Second)
	x := mustShared(t, l, "X")
	got := make(chan func(), 1)
	go func() {
		release, err := l.Quiesce(context.Background())
		if err != nil {
			t.Error(err)
			got <- func() {}
			return
		}
		got <- release
	}()
	waitFor(t, "the quiesce to queue", l.Quiescing)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if release, err := l.Shared(ctx, []string{"Y"}); err == nil {
		release()
		t.Fatal("a shared slot on Y got in while a quiesce was queued")
	}
	select {
	case <-got:
		t.Fatal("the quiesce started beside a holder of X")
	default:
	}
	x()
	release := <-got
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	if r, err := l.Exclusive(ctx2, []string{"Z"}); err == nil {
		r()
		t.Fatal("an exclusive on Z ran inside a quiesce")
	}
	release()
	release() // idempotent
	mustExclusive(t, l, "Z")()

	short := NewLocks(30 * time.Millisecond)
	held := mustShared(t, short, "X")
	var busy *BusyError
	if _, err := short.Quiesce(context.Background()); !errors.As(err, &busy) {
		t.Fatalf("Quiesce = %v, want *BusyError", err)
	}
	mustShared(t, short, "Y")() // the failed quiesce lifted its writer preference
	held()
}

// Release is idempotent and an empty key set takes only the quiesce guard.
func TestLocksReleaseIsIdempotent(t *testing.T) {
	l := NewLocks(time.Second)
	r := mustShared(t, l, "X")
	r()
	r()
	mustExclusive(t, l, "X")()
	mustExclusive(t, l)()
	if n := l.entries(); n != 0 {
		t.Fatalf("%d entries left, want 0", n)
	}
}

// The section helpers hold the keys only while fn runs and pass fn's error through.
func TestLocksSections(t *testing.T) {
	l := NewLocks(time.Second)
	boom := errors.New("boom")
	err := l.WithExclusive(context.Background(), []string{"X"}, func(context.Context) error {
		if !l.Held("X") {
			t.Error("X not held inside WithExclusive")
		}
		return boom
	})
	if !errors.Is(err, boom) || l.Held("X") {
		t.Fatalf("WithExclusive = %v, held after = %v", err, l.Held("X"))
	}
	err = l.WithShared(context.Background(), []string{"Y"}, func(context.Context) error {
		if !l.Held("Y") {
			t.Error("Y not held inside WithShared")
		}
		return nil
	})
	if err != nil || l.Held("Y") {
		t.Fatalf("WithShared = %v, held after = %v", err, l.Held("Y"))
	}
}

// Finding F10: every With* section hands fn a ctx that ends SectionTimeout after the section starts, so a hung step
// stalls its keys for at most that long.
func TestLocksSectionsCarryTheSectionDeadline(t *testing.T) {
	l := NewLocks(time.Second)
	check := func(name string) func(context.Context) error {
		return func(ctx context.Context) error {
			deadline, ok := ctx.Deadline()
			if left := time.Until(deadline); !ok || left > SectionTimeout || left < SectionTimeout-10*time.Second {
				t.Errorf("%s: deadline %v (set %v), want about %v from now", name, left, ok, SectionTimeout)
			}
			return nil
		}
	}
	ctx := context.Background()
	if err := l.WithShared(ctx, []string{"X"}, check("WithShared")); err != nil {
		t.Fatal(err)
	}
	if err := l.WithExclusive(ctx, []string{"X"}, check("WithExclusive")); err != nil {
		t.Fatal(err)
	}
	if err := l.WithQuiesce(ctx, check("WithQuiesce")); err != nil {
		t.Fatal(err)
	}
}
