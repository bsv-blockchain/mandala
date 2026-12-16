package wiring

import (
	"context"
	"errors"
	"testing"
	"time"
)

func fakeRetention(depth uint32, tip uint32, tipErr error) (*Retention, *[]uint32) {
	horizons := &[]uint32{}
	r := NewRetention(depth,
		func(context.Context) (uint32, error) { return tip, tipErr },
		func(_ context.Context, horizon uint32) (int, error) {
			*horizons = append(*horizons, horizon)
			return 7, nil
		},
		func(string, ...any) {})
	return r, horizons
}

func TestRetentionPrunesBelowTipMinusDepth(t *testing.T) {
	r, horizons := fakeRetention(1000, 5000, nil)
	n, err := r.RunOnce(context.Background())
	if err != nil || n != 7 {
		t.Fatalf("pruned %d err %v", n, err)
	}
	if len(*horizons) != 1 || (*horizons)[0] != 4000 {
		t.Fatalf("horizons %v, want [4000]", *horizons)
	}
}

func TestRetentionDoesNothingWithoutADeepEnoughOrKnownTip(t *testing.T) {
	for name, c := range map[string]struct {
		tip uint32
		err error
	}{"tip unknown": {0, errors.New("chaintracks down")}, "chain shorter than depth": {1000, nil}, "tip zero": {0, nil}} {
		r, horizons := fakeRetention(1000, c.tip, c.err)
		n, err := r.RunOnce(context.Background())
		if n != 0 || len(*horizons) != 0 {
			t.Fatalf("%s: pruned %d in %d passes", name, n, len(*horizons))
		}
		if (c.err != nil) != (err != nil) {
			t.Fatalf("%s: err %v", name, err)
		}
	}
}

// F3: Stop cancels a pass in flight and returns promptly; no pass starts after Stop.
func TestRetentionStopCancelsAPassInFlight(t *testing.T) {
	inPass := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	r := NewRetention(10,
		func(context.Context) (uint32, error) { return 100, nil },
		func(ctx context.Context, _ uint32) (int, error) {
			select {
			case inPass <- struct{}{}:
			default:
			}
			<-ctx.Done() // a long backlog: only cancellation ends it
			cancelled <- struct{}{}
			return 0, ctx.Err()
		},
		func(string, ...any) {})
	r.Start(time.Millisecond)
	select {
	case <-inPass:
	case <-time.After(2 * time.Second):
		t.Fatal("the interval never started a pass")
	}
	stopped := make(chan struct{})
	go func() { r.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop waited out a pass instead of cancelling it")
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("the pass in flight never saw its context cancelled")
	}
	r.Stop() // idempotent
}
