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

// Retention runs enginestore's PruneSettled on an interval with the horizon tip - depth. It takes no maintenance
// gate: it only deletes spent outputs whose spender is proven depth blocks deep (and confirmed by the chain tracker),
// which no submit, eviction or refold writes or needs (enginestore/retention.go lists every reader).
type Retention struct {
	depth uint32
	tip   func(ctx context.Context) (uint32, error)
	prune func(ctx context.Context, horizon uint32) (int, error)
	logf  func(format string, args ...any)

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// NewRetention builds the runner; tip is the chain tracker's CurrentHeight, prune one whole pass at a horizon (the
// engine store's PruneSettled with the chain tracker's root check).
func NewRetention(depth uint32, tip func(context.Context) (uint32, error), prune func(context.Context, uint32) (int, error), logf func(string, ...any)) *Retention {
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
	n, err := r.prune(ctx, horizon)
	if err != nil {
		return n, fmt.Errorf("retention: prune below %d: %w", horizon, err)
	}
	return n, nil
}

// Start runs a pass every interval until Stop. A second Start replaces the first.
func (r *Retention) Start(interval time.Duration) {
	r.Stop()
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.cancel, r.done = cancel, done
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if ctx.Err() != nil { // a tick and Stop raced: Stop wins
				return
			}
			n, err := r.RunOnce(ctx)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				r.logf("[mandala] engine retention error: %v", err)
			case n > 0:
				r.logf("[mandala] engine retention pruned %d settled spent output(s)", n)
			}
		}
	}()
}

// Stop cancels a pass in flight, ends the interval and waits for the goroutine. Idempotent.
func (r *Retention) Stop() {
	r.mu.Lock()
	cancel, done := r.cancel, r.done
	r.cancel, r.done = nil, nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}
