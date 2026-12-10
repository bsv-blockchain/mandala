package wiring

import (
	"context"
	"errors"
	"testing"
	"time"
)

type pruneCall struct {
	horizon uint32
	limit   int
}

func fakeRetention(depth uint32, tip uint32, tipErr error, prunable int) (*Retention, *[]pruneCall) {
	calls := &[]pruneCall{}
	left := prunable
	r := NewRetention(depth,
		func(context.Context) (uint32, error) { return tip, tipErr },
		func(_ context.Context, horizon uint32, limit int) (int, error) {
			*calls = append(*calls, pruneCall{horizon, limit})
			n := min(left, limit)
			left -= n
			return n, nil
		},
		func(string, ...any) {})
	return r, calls
}

func TestRetentionPrunesBelowTipMinusDepthUntilAPassComesUpShort(t *testing.T) {
	r, calls := fakeRetention(1000, 5000, nil, 2*retentionBatch+3)
	n, err := r.RunOnce(context.Background())
	if err != nil || n != 2*retentionBatch+3 {
		t.Fatalf("pruned %d err %v", n, err)
	}
	if len(*calls) != 3 {
		t.Fatalf("%d prune passes, want 3", len(*calls))
	}
	for _, c := range *calls {
		if c.horizon != 4000 || c.limit != retentionBatch {
			t.Fatalf("pass %+v, want horizon 4000 limit %d", c, retentionBatch)
		}
	}
}

func TestRetentionDoesNothingWithoutADeepEnoughOrKnownTip(t *testing.T) {
	for name, c := range map[string]struct {
		tip uint32
		err error
	}{"tip unknown": {0, errors.New("chaintracks down")}, "chain shorter than depth": {1000, nil}, "tip zero": {0, nil}} {
		r, calls := fakeRetention(1000, c.tip, c.err, 10)
		n, err := r.RunOnce(context.Background())
		if n != 0 || len(*calls) != 0 {
			t.Fatalf("%s: pruned %d in %d passes", name, n, len(*calls))
		}
		if (c.err != nil) != (err != nil) {
			t.Fatalf("%s: err %v", name, err)
		}
	}
}

func TestRetentionStartStop(t *testing.T) {
	ran := make(chan struct{}, 16)
	r := NewRetention(10,
		func(context.Context) (uint32, error) { return 100, nil },
		func(context.Context, uint32, int) (int, error) {
			select {
			case ran <- struct{}{}:
			default:
			}
			return 0, nil
		},
		func(string, ...any) {})
	r.Start(5 * time.Millisecond)
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("the interval never ran a pass")
	}
	r.Stop()
	r.Stop() // idempotent
}
