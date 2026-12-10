package httpapi

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
)

func envOf(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

// S3/P6: the documented defaults, and every variable's parse rule.
func TestLimitsFromEnvDefaults(t *testing.T) {
	got, err := LimitsFromEnv(envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := Limits{
		BodyLimit:       4 << 20,
		MaxConnections:  512,
		RequestTimeout:  30 * time.Second,
		SubmitPerMinute: 120,
		LookupPerMinute: 1200,
	}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(DefaultLimits(), want) {
		t.Fatalf("LimitsFromEnv(empty) = %+v, DefaultLimits() = %+v, want %+v", got, DefaultLimits(), want)
	}
}

func TestLimitsFromEnvParses(t *testing.T) {
	got, err := LimitsFromEnv(envOf(map[string]string{
		"HTTP_BODY_LIMIT_BYTES":        "1048576",
		"HTTP_MAX_CONNECTIONS":         "64",
		"HTTP_REQUEST_TIMEOUT":         "5s",
		"RATE_LIMIT_SUBMIT_PER_MINUTE": "0",
		"RATE_LIMIT_LOOKUP_PER_MINUTE": "10",
		"TRUSTED_PROXY_HEADER":         "X-Real-IP",
		"TRUSTED_PROXIES":              "10.0.0.0/8, 192.168.1.7",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := Limits{
		BodyLimit: 1 << 20, MaxConnections: 64, RequestTimeout: 5 * time.Second, SubmitPerMinute: 0, LookupPerMinute: 10,
		ProxyHeader: "X-Real-IP", TrustedProxies: []string{"10.0.0.0/8", "192.168.1.7"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestLimitsFromEnvRejects(t *testing.T) {
	for _, c := range []struct {
		name    string
		vars    map[string]string
		wantErr string
	}{
		{"body limit zero", map[string]string{"HTTP_BODY_LIMIT_BYTES": "0"}, `HTTP_BODY_LIMIT_BYTES must be a positive integer, got "0"`},
		{"body limit junk", map[string]string{"HTTP_BODY_LIMIT_BYTES": "4MB"}, `HTTP_BODY_LIMIT_BYTES must be a positive integer, got "4MB"`},
		{"connections negative", map[string]string{"HTTP_MAX_CONNECTIONS": "-1"}, `HTTP_MAX_CONNECTIONS must be a positive integer, got "-1"`},
		{"timeout without unit", map[string]string{"HTTP_REQUEST_TIMEOUT": "30"}, `HTTP_REQUEST_TIMEOUT must be a positive Go duration (e.g. 30s), got "30"`},
		{"timeout zero", map[string]string{"HTTP_REQUEST_TIMEOUT": "0s"}, `HTTP_REQUEST_TIMEOUT must be a positive Go duration (e.g. 30s), got "0s"`},
		{"rate negative", map[string]string{"RATE_LIMIT_SUBMIT_PER_MINUTE": "-5"}, `RATE_LIMIT_SUBMIT_PER_MINUTE must be a non-negative integer (0 disables it), got "-5"`},
		{"rate junk", map[string]string{"RATE_LIMIT_LOOKUP_PER_MINUTE": "lots"}, `RATE_LIMIT_LOOKUP_PER_MINUTE must be a non-negative integer (0 disables it), got "lots"`},
		{"header without proxies", map[string]string{"TRUSTED_PROXY_HEADER": "X-Real-IP"}, "TRUSTED_PROXY_HEADER and TRUSTED_PROXIES must be set together"},
		{"proxies without header", map[string]string{"TRUSTED_PROXIES": "10.0.0.1"}, "TRUSTED_PROXY_HEADER and TRUSTED_PROXIES must be set together"},
		{"proxy not an address", map[string]string{"TRUSTED_PROXY_HEADER": "X-Real-IP", "TRUSTED_PROXIES": "10.0.0.1,ingress"}, `TRUSTED_PROXIES[1] must be an IP address or CIDR, got "ingress"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := LimitsFromEnv(envOf(c.vars)); err == nil || err.Error() != c.wantErr {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
		})
	}
}

// S3: the server applies the body limit, the read/write/idle timeouts and the connection cap.
func TestServerAppliesLimits(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxConnections = 7
	app := newServer(&stubSubmitter{}, &stubLookuper{}, nil, nil, WithLimits(lim))
	cfg := app.Config()
	if cfg.BodyLimit != lim.BodyLimit || cfg.Concurrency != 7 ||
		cfg.ReadTimeout != readTimeout || cfg.WriteTimeout != writeTimeout || cfg.IdleTimeout != idleTimeout ||
		readTimeout <= 0 || writeTimeout <= 0 || idleTimeout <= 0 {
		t.Fatalf("config = body %d conc %d read %v write %v idle %v", cfg.BodyLimit, cfg.Concurrency, cfg.ReadTimeout, cfg.WriteTimeout, cfg.IdleTimeout)
	}
	// newServer without WithLimits gets the defaults, never Fiber's unbounded zero values.
	if cfg := newServer(&stubSubmitter{}, &stubLookuper{}, nil, nil).Config(); cfg.BodyLimit != DefaultLimits().BodyLimit || cfg.ReadTimeout != readTimeout {
		t.Fatalf("default config = body %d read %v", cfg.BodyLimit, cfg.ReadTimeout)
	}
}

func TestBodyOverTheLimitIs413(t *testing.T) {
	lim := DefaultLimits()
	lim.BodyLimit = 1024
	stub := &stubSubmitter{steak: overlay.Steak{}}
	app := newServer(stub, nil, nil, nil, WithLimits(lim))

	// Over a real listener: fasthttp writes the 413, then ServeConn reports the error, which app.Test surfaces.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Listener(ln) }()
	t.Cleanup(func() { _ = app.Shutdown() })
	post := func(n int) int {
		req, _ := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/submit", bytes.NewReader(bytes.Repeat([]byte{1}, n)))
		req.Header.Set("X-Topics", `["tm_mandala"]`)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %d bytes: %v", n, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := post(2048); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", got)
	}
	if stub.gotCtx != nil {
		t.Fatal("Submit ran on an oversized body")
	}
	if got := post(1000); got != http.StatusOK {
		t.Fatalf("status = %d under the limit, want 200", got)
	}
}

// panicSubmitter panics inside the engine call, as hostile BEEF reaching an interpreter bug would.
type panicSubmitter struct{ stubSubmitter }

func (p *panicSubmitter) Submit(context.Context, overlay.TaggedBEEF, engine.SumbitMode, engine.OnSteakReady) (overlay.Steak, error) {
	panic("mongo: secret internal detail")
}

// S3: a panic answers 500 without its text and the process keeps serving; the maintenance-gate slot is released.
func TestPanicIsRecovered(t *testing.T) {
	gate := &countingGate{}
	app := newServer(&panicSubmitter{}, &stubLookuper{}, nil, nil, WithSubmitGate(gate))

	resp := doRequest(t, app, submitReq([]byte{0x01}))
	raw := string(readRawBody(t, resp))
	if resp.StatusCode != http.StatusInternalServerError || strings.Contains(raw, "secret") || !strings.Contains(raw, `"code":"ERR_UNAVAILABLE"`) {
		t.Fatalf("status %d body %s, want 500 ERR_UNAVAILABLE without the panic text", resp.StatusCode, raw)
	}
	if gate.held() != 0 {
		t.Fatalf("gate slots held after the panic = %d, want 0", gate.held())
	}
	if resp := doRequest(t, app, httptest.NewRequest(http.MethodGet, "/nope", nil)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("server stopped serving after a panic: %d", resp.StatusCode)
	}
}

// countingGate is a SubmitGate that counts held slots.
type countingGate struct {
	mu sync.Mutex
	n  int
}

func (g *countingGate) Enter(context.Context) (func(), error) {
	g.mu.Lock()
	g.n++
	g.mu.Unlock()
	return func() { g.mu.Lock(); g.n--; g.mu.Unlock() }, nil
}

func (g *countingGate) held() int { g.mu.Lock(); defer g.mu.Unlock(); return g.n }

func lookupOK() *stubLookuper {
	return &stubLookuper{answer: &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}}
}

const okLookupBody = `{"service":"ls_mandala","query":{}}`

// S3: /submit and /lookup are rate limited per client; the refusal is a typed, retryable 429.
func TestRateLimitPerClient(t *testing.T) {
	lim := DefaultLimits()
	lim.LookupPerMinute, lim.SubmitPerMinute = 1, 1
	app := newServer(&stubSubmitter{steak: overlay.Steak{}}, lookupOK(), nil, nil, WithLimits(lim))

	if resp := doRequest(t, app, lookupRequest(okLookupBody)); resp.StatusCode != http.StatusOK {
		t.Fatalf("first lookup = %d, want 200", resp.StatusCode)
	}
	resp := doRequest(t, app, lookupRequest(okLookupBody))
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("second lookup = %d (Retry-After %q), want 429 with Retry-After", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if body := decodeJSON(t, resp); body["status"] != "error" || body["code"] != CodeUnavailable || body["retryable"] != true {
		t.Fatalf("429 body = %v", body)
	}
	// /submit has its own budget.
	if resp := doRequest(t, app, submitReq([]byte{1})); resp.StatusCode != http.StatusOK {
		t.Fatalf("first submit = %d, want 200", resp.StatusCode)
	}
	if resp := doRequest(t, app, submitReq([]byte{1})); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second submit = %d, want 429", resp.StatusCode)
	}
	// Zero disables a limiter.
	lim.LookupPerMinute = 0
	app = newServer(&stubSubmitter{}, lookupOK(), nil, nil, WithLimits(lim))
	for i := 0; i < 3; i++ {
		if resp := doRequest(t, app, lookupRequest(okLookupBody)); resp.StatusCode != http.StatusOK {
			t.Fatalf("lookup %d with the limiter off = %d", i, resp.StatusCode)
		}
	}
}

func lookupFrom(clientIP string) *http.Request {
	req := lookupRequest(okLookupBody)
	req.Header.Set("X-Real-IP", clientIP)
	return req
}

// S3: the client address comes from a proxy header only when configured and only from a trusted peer; by default a
// client-supplied header is ignored (it would let anyone pick a fresh budget per request).
func TestRateLimitClientAddress(t *testing.T) {
	for _, c := range []struct {
		name       string
		header     string
		proxies    []string
		wantSecond int
	}{
		{"proxy header ignored by default", "", nil, http.StatusTooManyRequests},
		{"untrusted peer's header ignored", "X-Real-IP", []string{"10.0.0.1"}, http.StatusTooManyRequests},
		{"trusted peer's header names the client", "X-Real-IP", []string{"0.0.0.0"}, http.StatusOK}, // app.Test's peer is 0.0.0.0
	} {
		t.Run(c.name, func(t *testing.T) {
			lim := DefaultLimits()
			lim.LookupPerMinute = 1
			lim.ProxyHeader, lim.TrustedProxies = c.header, c.proxies
			app := newServer(&stubSubmitter{}, lookupOK(), nil, nil, WithLimits(lim))
			if resp := doRequest(t, app, lookupFrom("203.0.113.1")); resp.StatusCode != http.StatusOK {
				t.Fatalf("first = %d", resp.StatusCode)
			}
			if resp := doRequest(t, app, lookupFrom("203.0.113.2")); resp.StatusCode != c.wantSecond {
				t.Fatalf("second client = %d, want %d", resp.StatusCode, c.wantSecond)
			}
		})
	}
}

// deadlineLookuper reports whether its context carried a deadline.
type deadlineLookuper struct {
	stubLookuper
	hadDeadline bool
}

func (d *deadlineLookuper) Lookup(ctx context.Context, q *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	_, d.hadDeadline = ctx.Deadline()
	return &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}, nil
}

// P6: /lookup runs under the request deadline.
func TestLookupRunsUnderTheRequestDeadline(t *testing.T) {
	l := &deadlineLookuper{}
	app := newServer(&stubSubmitter{}, l, nil, nil)
	if resp := doRequest(t, app, lookupRequest(okLookupBody)); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if !l.hadDeadline {
		t.Fatal("Lookup ran without a deadline")
	}
}

// blockingGate holds every submit until its context ends, like a gate behind a long exclusive section.
type blockingGate struct{}

func (blockingGate) Enter(ctx context.Context) (func(), error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// P6: a submit queued behind the maintenance gate is shed at the request deadline with a retryable 503, instead of
// waiting without bound.
func TestQueuedSubmitIsShedAtTheDeadline(t *testing.T) {
	lim := DefaultLimits()
	lim.RequestTimeout = 50 * time.Millisecond
	app := newServer(&stubSubmitter{}, nil, nil, nil, WithLimits(lim), WithSubmitGate(blockingGate{}))

	start := time.Now()
	resp := doRequest(t, app, submitReq([]byte{1}))
	if resp.StatusCode != http.StatusServiceUnavailable || time.Since(start) > 5*time.Second {
		t.Fatalf("status = %d after %v, want 503 near the deadline", resp.StatusCode, time.Since(start))
	}
	if body := decodeJSON(t, resp); body["code"] != CodeUnavailable || body["retryable"] != true {
		t.Fatalf("body = %v", body)
	}
}

// slowBroadcastSubmitter outlives the request deadline, then fails the broadcast, as a hung Arcade does once the
// broadcaster's client timeout fires.
type slowBroadcastSubmitter struct {
	stubSubmitter
	delay   time.Duration
	ctxErr  error
	hasDead bool
}

func (s *slowBroadcastSubmitter) Submit(ctx context.Context, _ overlay.TaggedBEEF, _ engine.SumbitMode, _ engine.OnSteakReady) (overlay.Steak, error) {
	_, s.hasDead = ctx.Deadline()
	time.Sleep(s.delay)
	s.ctxErr = ctx.Err()
	return nil, &transaction.BroadcastFailure{Code: "500", Description: "context deadline exceeded (Client.Timeout exceeded while awaiting headers)"}
}

// ctxCompensation records the context its compensation ran with.
type ctxCompensation struct {
	calls  int
	ctxErr error
}

func (c *ctxCompensation) prepare(context.Context, []byte, []string) (func(context.Context) error, *mandala.RestoreSnapshot, error) {
	return func(ctx context.Context) error {
		c.calls++
		c.ctxErr = ctx.Err()
		return nil
	}, nil, nil
}

// P6/S10: the engine call and the broadcast-failure compensation never run on the request deadline's leftovers. A
// timed-out broadcast that ends after the request deadline still runs the compensation on a live context, so the
// inputs the engine marked spent are restored (a cancelled context would fail every compensation write).
func TestTimedOutBroadcastStillCompensatesAfterTheRequestDeadline(t *testing.T) {
	lim := DefaultLimits()
	lim.RequestTimeout = 50 * time.Millisecond
	comp := &ctxCompensation{}
	sub := &slowBroadcastSubmitter{delay: 120 * time.Millisecond}
	app := newServer(sub, nil, nil, nil, WithLimits(lim), WithBroadcastCompensation(comp.prepare))

	resp := doRequest(t, app, submitReq([]byte{1}))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	if body := decodeJSON(t, resp); body["code"] != CodeUnavailable || body["retryable"] != true {
		t.Fatalf("body = %v", body)
	}
	if !sub.hasDead {
		t.Fatal("the engine call has no deadline of its own")
	}
	if comp.calls != 1 || comp.ctxErr != nil {
		t.Fatalf("compensation calls = %d, ctx err = %v; want 1 call on a live context", comp.calls, comp.ctxErr)
	}
}
