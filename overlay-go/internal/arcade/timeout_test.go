package arcade

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// hungServer never answers until the test ends, like an Arcade or Chaintracks node that accepted the connection and
// stalled.
func hungServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv
}

// S10: neither client may fall back to http.DefaultClient, which has no timeout.
func TestDefaultClientsHaveTimeouts(t *testing.T) {
	b := NewBroadcaster("https://arcade.example", "", "", "", nil)
	if b.client == http.DefaultClient || b.client.Timeout != DefaultBroadcastTimeout || DefaultBroadcastTimeout <= 0 {
		t.Fatalf("broadcaster client timeout = %v, want %v", b.client.Timeout, DefaultBroadcastTimeout)
	}
	c := NewChaintracks("https://arcade.example/chaintracks", "/v2", nil)
	if c.client == http.DefaultClient || c.client.Timeout != DefaultChaintracksTimeout || DefaultChaintracksTimeout <= 0 {
		t.Fatalf("chaintracks client timeout = %v, want %v", c.client.Timeout, DefaultChaintracksTimeout)
	}
}

// A timed-out broadcast is a *transaction.BroadcastFailure, so /submit classifies it as a broadcast failure and runs
// the compensation (IsBroadcastFailureErr), rather than a generic fault that leaves the inputs marked spent.
func TestBroadcastTimeoutIsABroadcastFailure(t *testing.T) {
	srv := hungServer(t)
	b := NewBroadcaster(srv.URL, "", "", "", &http.Client{Timeout: 50 * time.Millisecond})
	done := make(chan struct{})
	var failure error
	go func() {
		defer close(done)
		_, f := b.Broadcast(simpleTx(t))
		if f != nil {
			failure = f
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Broadcast did not return after the client timeout")
	}
	if failure == nil || !IsBroadcastFailureErr(failure) {
		t.Fatalf("failure = %v, want a *transaction.BroadcastFailure", failure)
	}
}

// BroadcastCtx honours the caller's deadline even with a client that has no timeout of its own.
func TestBroadcastCtxHonoursTheCallerDeadline(t *testing.T) {
	srv := hungServer(t)
	b := NewBroadcaster(srv.URL, "", "", "", &http.Client{})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, f := b.BroadcastCtx(ctx, simpleTx(t))
	if f == nil || !IsBroadcastFailureErr(f) {
		t.Fatalf("failure = %v, want a broadcast failure", f)
	}
}

func TestChaintracksHonoursTheCallerDeadline(t *testing.T) {
	srv := hungServer(t)
	c := NewChaintracks(srv.URL, "/v2", &http.Client{})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.IsValidRootForHeight(ctx, mustHash(t, "00000000000000000000000000000000000000000000000000000000000abc"), 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if _, err := c.CurrentHeight(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}
