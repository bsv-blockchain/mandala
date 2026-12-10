package wiring

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"
)

const (
	// MinRetentionDepth is the smallest ENGINE_RETENTION_DEPTH accepted: retention may only drop what no reorg the
	// node expects to survive can bring back (enginestore/retention.go).
	MinRetentionDepth = 100
	// RetentionInterval is the period of the retention pass.
	RetentionInterval = 10 * time.Minute
	// retentionBatch bounds one PruneSettledOutputs call; a pass repeats until one comes up short.
	retentionBatch = 500
)

var retentionDepthPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,9})$`)

// ParseRetentionDepth reads ENGINE_RETENTION_DEPTH (P5): blank or "0" is off; otherwise a canonical decimal of at
// least MinRetentionDepth blocks, and only with ARCADE_URL set, because the depth is counted from Chaintracks' tip
// (without Arcade the node has no tip: its fallback tracker reports 0).
func ParseRetentionDepth(raw, arcadeURL string) (uint32, error) {
	if raw == "" || raw == "0" {
		return 0, nil
	}
	n, err := strconv.ParseUint(raw, 10, 32)
	if !retentionDepthPattern.MatchString(raw) || err != nil {
		return 0, fmt.Errorf("ENGINE_RETENTION_DEPTH must be a block count, got %q", raw)
	}
	if n < MinRetentionDepth {
		return 0, fmt.Errorf("ENGINE_RETENTION_DEPTH must be at least %d blocks (or 0 to disable), got %d", MinRetentionDepth, n)
	}
	if arcadeURL == "" {
		return 0, errors.New("ENGINE_RETENTION_DEPTH needs ARCADE_URL: the depth is counted from the Chaintracks tip")
	}
	return uint32(n), nil
}

// Retention runs enginestore's PruneSettledOutputs on an interval with the horizon tip - depth. It takes no
// maintenance gate: it only deletes spent outputs whose spender is proven depth blocks deep, which no submit,
// eviction or refold writes or needs (enginestore/retention.go lists every reader).
type Retention struct {
	depth uint32
	tip   func(ctx context.Context) (uint32, error)
	prune func(ctx context.Context, horizon uint32, limit int) (int, error)
	logf  func(format string, args ...any)

	mu   sync.Mutex
	stop chan struct{}
	done chan struct{}
}

// NewRetention builds the runner; tip is the chain tracker's CurrentHeight, prune the engine store's
// PruneSettledOutputs.
func NewRetention(depth uint32, tip func(context.Context) (uint32, error), prune func(context.Context, uint32, int) (int, error), logf func(string, ...any)) *Retention {
	return &Retention{depth: depth, tip: tip, prune: prune, logf: logf}
}

// RunOnce prunes everything settled below tip - depth and returns how many output documents went. An unknown tip or
// a chain no longer than depth prunes nothing.
func (r *Retention) RunOnce(ctx context.Context) (int, error) {
	tip, err := r.tip(ctx)
	if err != nil {
		return 0, fmt.Errorf("retention: chain tip: %w", err)
	}
	if tip <= r.depth {
		return 0, nil
	}
	horizon := tip - r.depth
	total := 0
	for {
		n, err := r.prune(ctx, horizon, retentionBatch)
		total += n
		if err != nil {
			return total, fmt.Errorf("retention: prune below %d: %w", horizon, err)
		}
		if n < retentionBatch || ctx.Err() != nil {
			return total, ctx.Err()
		}
	}
}

// Start runs a pass every interval until Stop. A second Start replaces the first.
func (r *Retention) Start(interval time.Duration) {
	r.Stop()
	r.mu.Lock()
	defer r.mu.Unlock()
	stop, done := make(chan struct{}), make(chan struct{})
	r.stop, r.done = stop, done
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				n, err := r.RunOnce(context.Background())
				if err != nil {
					r.logf("[mandala] engine retention error: %v", err)
				} else if n > 0 {
					r.logf("[mandala] engine retention pruned %d settled spent output(s)", n)
				}
			}
		}
	}()
}

// Stop ends the interval and waits for a pass in flight. Idempotent.
func (r *Retention) Stop() {
	r.mu.Lock()
	stop, done := r.stop, r.done
	r.stop, r.done = nil, nil
	r.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
}
