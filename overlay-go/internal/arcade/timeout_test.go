package arcade

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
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

// A timeout after the request was sent is outcome-unknown: Arcade may have relayed the transaction, so /submit must
// not unmark its inputs. It is still a *transaction.BroadcastFailure (the engine returns it as Submit's error), but
// not a definite one.
func TestBroadcastTimeoutIsOutcomeUnknown(t *testing.T) {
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
	if failure == nil || !IsBroadcastFailureErr(failure) || IsDefiniteBroadcastFailure(failure) {
		t.Fatalf("failure = %v, want an outcome-unknown broadcast failure", failure)
	}
	var bf *transaction.BroadcastFailure
	if !errors.As(failure, &bf) || bf.Code != CodeOutcomeUnknown {
		t.Fatalf("failure = %#v, want code %s", failure, CodeOutcomeUnknown)
	}
}

// Only Arcade's explicit answer is definite: a 4xx, or a 2xx carrying a terminal txStatus. A 5xx (Arcade or a gateway
// in front of it failing, possibly after relaying) and a transport error are outcome-unknown.
func TestBroadcastFailureClassification(t *testing.T) {
	for _, c := range []struct {
		name     string
		status   int
		body     string
		definite bool
	}{
		{"terminal status on 200", 200, `{"txStatus":"REJECTED","extraInfo":"bad script"}`, true},
		{"double spend on 200", 200, `{"txStatus":"DOUBLE_SPEND_ATTEMPTED"}`, true},
		{"4xx", 422, `{"detail":"malformed"}`, true},
		{"5xx", 503, `{"detail":"busy"}`, false},
		{"gateway timeout", 504, ``, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			_, f := NewBroadcaster(srv.URL, "", "", "", nil).Broadcast(simpleTx(t))
			if f == nil {
				t.Fatal("want a failure")
			}
			if got := IsDefiniteBroadcastFailure(f); got != c.definite {
				t.Fatalf("definite = %v, want %v (failure %+v)", got, c.definite, f)
			}
		})
	}
	// Refused before anything was sent: definite.
	if _, f := NewBroadcaster("://bad url", "", "", "", nil).Broadcast(simpleTx(t)); f == nil || !IsDefiniteBroadcastFailure(f) {
		t.Fatalf("unsendable request: %v, want a definite failure", f)
	}
	if IsDefiniteBroadcastFailure(errors.New("mongo down")) {
		t.Fatal("a non-broadcast error is not a definite broadcast failure")
	}
}

// The engine budget is computed from the client timeouts it must cover.
func TestEngineBudget(t *testing.T) {
	if SubmitReserve != DefaultBroadcastTimeout+CommitMargin || EngineBudget != DefaultChaintracksTimeout+SubmitReserve || CommitMargin <= 0 {
		t.Fatalf("SubmitReserve %v EngineBudget %v", SubmitReserve, EngineBudget)
	}
}

// Verification may not eat into the reserve the broadcast and the commit need: a header lookup under a submit's
// deadline is cut SubmitReserve before it, and refused outright once less than that remains.
func TestChaintracksLeavesTheSubmitReserve(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := NewChaintracks(srv.URL, "/v2", nil)
	root := mustHash(t, "00000000000000000000000000000000000000000000000000000000000abc")

	ctx, cancel := context.WithTimeout(context.Background(), SubmitReserve-time.Second)
	defer cancel()
	if _, err := c.IsValidRootForHeight(ctx, root, 1); !errors.Is(err, ErrSubmitBudget) || hits != 0 {
		t.Fatalf("err = %v, hits = %d; want ErrSubmitBudget without a request", err, hits)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), SubmitReserve+100*time.Millisecond)
	defer cancel2()
	start := time.Now()
	if _, err := c.IsValidRootForHeight(ctx2, root, 1); err == nil {
		t.Fatal("want an error from the hung lookup")
	}
	if left := time.Until(mustDeadline(t, ctx2)); left < SubmitReserve-time.Second || time.Since(start) > 5*time.Second {
		t.Fatalf("lookup returned with %v left (after %v), want the reserve intact", left, time.Since(start))
	}
}

func mustDeadline(t *testing.T, ctx context.Context) time.Time {
	t.Helper()
	d, ok := ctx.Deadline()
	if !ok {
		t.Fatal("no deadline")
	}
	return d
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
	// IsValidRootForHeight under a short deadline is TestChaintracksLeavesTheSubmitReserve's case.
	if _, err := c.CurrentHeight(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}
