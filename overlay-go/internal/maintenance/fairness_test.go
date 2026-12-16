package maintenance

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// sharedWaiting reports how many Shared calls are queued on g.
func (g *Gate) sharedWaitingNow() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sharedWaiting
}

func (l *Locks) gateOf(key string) *Gate {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.keys[key]; e != nil {
		return e.gate
	}
	return nil
}

// Finding F3: a shared waiter queued while an exclusive section runs gets its turn before the next exclusive section,
// even when the releasing goroutine asks again at once (a sweep's batch loop).
func TestGateHandsOffToQueuedSharedBeforeTheNextExclusive(t *testing.T) {
	l := NewLocks(5 * time.Second)
	ctx := context.Background()
	release, err := l.Exclusive(ctx, []string{"T"})
	if err != nil {
		t.Fatal(err)
	}
	var entered atomic.Bool
	done := make(chan error, 1)
	go func() {
		r, err := l.Shared(ctx, []string{"T"})
		if err == nil {
			entered.Store(true)
			r()
		}
		done <- err
	}()
	waitFor(t, "the shared waiter to queue", func() bool { g := l.gateOf("T"); return g != nil && g.sharedWaitingNow() == 1 })
	release()
	if err := l.WithExclusive(ctx, []string{"T"}, func(context.Context) error {
		if !entered.Load() {
			t.Error("the next exclusive section started before the queued shared waiter had its turn")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The same for the quiesce: a submit queued behind one balance-repair batch gets in before the next.
func TestQuiesceHandsOffToQueuedSubmitsBeforeTheNextBatch(t *testing.T) {
	l := NewLocks(5 * time.Second)
	ctx := context.Background()
	release, err := l.Quiesce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var entered atomic.Bool
	done := make(chan error, 1)
	go func() {
		r, err := l.Shared(ctx, []string{"other"})
		if err == nil {
			entered.Store(true)
			r()
		}
		done <- err
	}()
	waitFor(t, "the submit to queue at the quiesce", func() bool { return l.quiesce.sharedWaitingNow() == 1 })
	release()
	if err := l.WithQuiesce(ctx, func(context.Context) error {
		if !entered.Load() {
			t.Error("the next quiesce started before the queued submit had its turn")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A queued shared waiter that gives up (its wait times out) does not leave the next exclusive section waiting for a
// turn nobody takes.
func TestGateHandOffSurvivesAWaiterThatLeaves(t *testing.T) {
	l := NewLocks(5 * time.Second)
	ctx := context.Background()
	release, err := l.Exclusive(ctx, []string{"T"})
	if err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := l.Shared(wctx, []string{"T"})
		done <- err
	}()
	waitFor(t, "the shared waiter to queue", func() bool { g := l.gateOf("T"); return g != nil && g.sharedWaitingNow() == 1 })
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled waiter got in")
	}
	release()
	short, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if err := l.WithExclusive(short, []string{"T"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("the next exclusive section after a waiter left: %v", err)
	}
}

// The review's starvation repro (F3), as an assertion: back-to-back 2 ms exclusive sections on T (a sweep's batches)
// let eight waiting submits in within a few sections, not after hundreds; likewise back-to-back quiesces.
func TestBackToBackSectionsDoNotStarveSubmits(t *testing.T) {
	const batches, submits, bound = 300, 8, 10
	l := NewLocks(60 * time.Second)
	var sections atomic.Int64
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < batches; i++ {
			_ = l.WithExclusive(context.Background(), []string{"T"}, func(context.Context) error {
				if i == 0 {
					close(started)
				}
				sections.Add(1)
				time.Sleep(2 * time.Millisecond)
				return nil
			})
		}
	}()
	<-started
	got := make(chan int64, submits)
	for range submits {
		go func() {
			at := sections.Load()
			release, err := l.Shared(context.Background(), []string{"T"})
			if err != nil {
				got <- -1
				return
			}
			got <- sections.Load() - at
			release()
		}()
	}
	for range submits {
		if n := <-got; n < 0 || n > bound {
			t.Errorf("a submit got in after %d exclusive sections (of %d), want at most %d", n, batches, bound)
		}
	}
	<-done

	sections.Store(0)
	quiesced := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for i := 0; i < batches; i++ {
			_ = l.WithQuiesce(context.Background(), func(context.Context) error {
				if i == 0 {
					close(quiesced)
				}
				sections.Add(1)
				time.Sleep(2 * time.Millisecond)
				return nil
			})
		}
	}()
	<-quiesced
	at := sections.Load()
	release, err := l.Shared(context.Background(), []string{"other"})
	if err != nil {
		t.Fatal(err)
	}
	if n := sections.Load() - at; n > bound {
		t.Errorf("a submit on another token got in after %d quiesce sections, want at most %d", n, bound)
	}
	release()
	<-finished
}

// Finding F5: a hung submit on A must not hold every other submit for the quiesce's whole wait. The quiesce tries
// briefly, lets everything queued in, backs off and tries again; after a few tries it gives up (BusyError).
func TestQuiesceAgainstAHungSubmitStallsOthersOnlyBriefly(t *testing.T) {
	l := NewLocks(30 * time.Second)
	ctx := context.Background()
	hung, err := l.Shared(ctx, []string{"A"})
	if err != nil {
		t.Fatal(err)
	}
	defer hung()
	quiesced := make(chan error, 1)
	start := time.Now()
	go func() {
		release, err := l.Quiesce(ctx)
		if err == nil {
			release()
		}
		quiesced <- err
	}()
	waitFor(t, "the quiesce to wait", l.Quiescing)
	t0 := time.Now()
	release, err := l.Shared(ctx, []string{"B"})
	if err != nil {
		t.Fatalf("a submit on B behind the quiesce: %v", err)
	}
	release()
	if waited := time.Since(t0); waited > 2*QuiesceTry {
		t.Fatalf("a submit on B waited %v behind a quiesce that cannot start, want at most %v", waited, 2*QuiesceTry)
	}
	err = <-quiesced
	var busy *BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("Quiesce = %v, want *BusyError", err)
	}
	if took := time.Since(start); took > quiesceAttempts*(QuiesceTry+quiesceBackoff)+time.Second {
		t.Fatalf("Quiesce gave up after %v", took)
	}
}
