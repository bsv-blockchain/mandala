package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
	"github.com/sirdeggen/mandala/overlay-go/internal/wiring"
)

// fakeTenure is a writer tenure: valid while valid > 0 (each Valid call spends one), ended when done is closed.
type fakeTenure struct {
	valid atomic.Int32
	done  chan struct{}
}

func newFakeTenure(validChecks int32) *fakeTenure {
	t := &fakeTenure{done: make(chan struct{})}
	t.valid.Store(validChecks)
	return t
}

func (t *fakeTenure) Done() <-chan struct{} { return t.done }
func (t *fakeTenure) Valid() bool           { return t.valid.Add(-1) >= 0 }

// fakeLease is a replica's lease: the writer when tenure is set, else a reader.
type fakeLease struct{ tenure WriterTenure }

func (l fakeLease) Admit() (WriterTenure, bool) { return l.tenure, l.tenure != nil }
func (l fakeLease) Role() string {
	if l.tenure != nil {
		return wiring.RoleWriter
	}
	return wiring.RoleReader
}

func requireNotWriter(t *testing.T, resp *http.Response, what string) {
	t.Helper()
	body := decodeJSON(t, resp)
	if resp.StatusCode != http.StatusServiceUnavailable || body["code"] != CodeUnavailable || body["retryable"] != true ||
		body["description"] != "not the writer; retry" || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("%s on a reader: %d %v (Retry-After %q), want 503 ERR_UNAVAILABLE retryable \"not the writer; retry\"",
			what, resp.StatusCode, body, resp.Header.Get("Retry-After"))
	}
}

// A reader answers every write (/submit, /arc-ingest, a mutating /admin route) with a retryable 503 before anything
// else runs, and serves the reads.
func TestWriterGate_ReaderRefusesWritesAndServesReads(t *testing.T) {
	sub := &stubSubmitter{steak: overlay.Steak{}}
	look := &stubLookuper{answer: &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}}
	app := newServer(sub, look, nil, nil, WithWriterLease(fakeLease{}), WithArcade(&stubMerkleProofHandler{}, "tok", nil))

	beef, _ := submitBeef(t, 0x11)
	requireNotWriter(t, doRequest(t, app, submitBeefReq(beef)), "POST /submit")
	if sub.gotCtx != nil {
		t.Fatal("the reader ran the submit")
	}
	arc := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+strings.Repeat("a", 64)+`","txStatus":"MINED"}`))
	arc.Header.Set("Content-Type", "application/json")
	arc.Header.Set("Authorization", "Bearer tok")
	requireNotWriter(t, doRequest(t, app, arc), "POST /arc-ingest")
	requireNotWriter(t, doRequest(t, app, httptest.NewRequest(http.MethodPost, "/admin/registry", nil)), "POST /admin/registry")

	if resp := doRequest(t, app, lookupRequest(`{"service":"ls_mandala","query":{}}`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /lookup on a reader: %d %s", resp.StatusCode, readRawBody(t, resp))
	}
	if resp := doRequest(t, app, httptest.NewRequest(http.MethodGet, "/admin/tokens", nil)); resp.StatusCode == http.StatusServiceUnavailable {
		t.Fatalf("GET /admin/tokens on a reader: %d", resp.StatusCode)
	}
}

// The writer admits; a submit whose tenure ended after the gate admitted it is refused before the engine runs (the
// fence re-check), and one in the engine when the tenure ends sees its ctx cancelled.
func TestWriterGate_FenceAndCancelOnLoss(t *testing.T) {
	beef, _ := submitBeef(t, 0x12)

	sub := &stubSubmitter{steak: overlay.Steak{testTopicA: {}}}
	app := newServer(sub, &stubLookuper{}, nil, nil, WithWriterLease(fakeLease{tenure: newFakeTenure(10)}))
	if resp := doRequest(t, app, submitBeefReq(beef)); resp.StatusCode != http.StatusOK || sub.gotCtx == nil {
		t.Fatalf("the writer's submit: %d %s", resp.StatusCode, readRawBody(t, resp))
	}

	sub = &stubSubmitter{steak: overlay.Steak{testTopicA: {}}}
	app = newServer(sub, &stubLookuper{}, nil, nil, WithWriterLease(fakeLease{tenure: newFakeTenure(1)})) // the gate's check only
	requireNotWriter(t, doRequest(t, app, submitBeefReq(beef)), "a submit whose tenure ended before the engine")
	if sub.gotCtx != nil {
		t.Fatal("the engine ran after the tenure ended")
	}

	tenure := newFakeTenure(10)
	blocking := &blockingSubmitter{entered: make(chan struct{})}
	app = newServer(blocking, &stubLookuper{}, nil, nil, WithWriterLease(fakeLease{tenure: tenure}))
	go func() {
		<-blocking.entered
		close(tenure.done)
	}()
	done := make(chan *http.Response, 1)
	go func() { done <- doRequest(t, app, submitBeefReq(beef)) }()
	select {
	case resp := <-done:
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("a submit cut by the end of the tenure: %d %s", resp.StatusCode, readRawBody(t, resp))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the end of the tenure did not cancel the submit in the engine")
	}
}

// blockingSubmitter waits in Submit until its ctx ends.
type blockingSubmitter struct{ entered chan struct{} }

func (b *blockingSubmitter) Submit(ctx context.Context, _ overlay.TaggedBEEF, _ engine.SumbitMode, _ engine.OnSteakReady) (overlay.Steak, error) {
	close(b.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (b *blockingSubmitter) HasTopicManager(string) bool { return true }

// /health/ready reports the role and stays ready on a reader (the owner-index check is the writer's, so a reader skips
// it); /health/writer is 200 on the writer only, for an ingress or probe that routes writes.
func TestHealth_ReportsTheRole(t *testing.T) {
	degraded := func() (string, string) { return "degraded", "owner index not yet reconciled" }
	cases := []struct {
		name   string
		lease  fakeLease
		ready  string
		writer int
	}{
		{"writer", fakeLease{tenure: newFakeTenure(1 << 20)}, `{"status":"degraded","role":"writer","checks":[{"name":"mandala-owner-index","status":"degraded","message":"owner index not yet reconciled"}]}`, 200},
		{"reader", fakeLease{}, `{"status":"ok","role":"reader"}`, 503},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app := newServer(&stubSubmitter{}, &stubLookuper{}, nil, nil, WithReadiness(degraded), WithWriterLease(c.lease))
			resp := doRequest(t, app, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
			if got := strings.TrimSpace(string(readRawBody(t, resp))); resp.StatusCode != 200 || got != c.ready {
				t.Fatalf("/health/ready: %d %s, want 200 %s", resp.StatusCode, got, c.ready)
			}
			resp = doRequest(t, app, httptest.NewRequest(http.MethodGet, "/health/writer", nil))
			if body := decodeJSON(t, resp); resp.StatusCode != c.writer || body["role"] != c.name {
				t.Fatalf("/health/writer: %d %v, want %d with role %s", resp.StatusCode, body, c.writer, c.name)
			}
		})
	}
}

// Two replicas on one database, end to end: the first is the writer, the second a reader whose topic poll is an hour
// away. A deploy admitted through the writer is served by the reader's /lookup and :tokenId routes at once (the
// unknown-topic miss re-checks Mongo), and the reader refuses the next submit with a retryable 503.
func TestReplicas_DeployOnTheWriterIsServedByTheReader(t *testing.T) {
	const node = "mandala3_test_httpapi_replicas"
	testmongo.DB(t, node+"_lookup_services")
	cfgA, cfgB := flowConfig(node), flowConfig(node)
	cfgA.InstanceID, cfgB.InstanceID = "a", "b"
	cfgB.TopicPollInterval = time.Hour
	writer, reader := openFlowApp(t, cfgA), openFlowApp(t, cfgB)
	for _, f := range []*flowApp{writer, reader} {
		if err := f.app.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if writer.app.Replica.Role() != wiring.RoleWriter || reader.app.Replica.Role() != wiring.RoleReader {
		t.Fatalf("roles %q %q", writer.app.Replica.Role(), reader.app.Replica.Role())
	}

	dep, topic := writer.deploy(t, "REP")
	id := dep.Txid + "_0"
	if reader.app.Tokens.Hosted(id) {
		t.Fatal("the reader polled; the test needs the miss path")
	}
	req := httptest.NewRequest(http.MethodPost, "/lookup", bytes.NewBufferString(`{"service":"ls_color_`+id+`","query":{"type":"color-admission","version":1,"assetId":"`+id+`","topic":"`+topic+`","outpoints":["`+dep.Txid+`.0"]}}`))
	req.Header.Set("Content-Type", "application/json")
	resp := doRequest(t, reader.srv, req)
	raw := readRawBody(t, resp)
	var answer struct {
		Outputs []json.RawMessage `json:"outputs"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &answer) != nil || len(answer.Outputs) == 0 {
		t.Fatalf("the reader's lookup of the new token: %d %s", resp.StatusCode, raw)
	}
	resp = doRequest(t, reader.srv, httptest.NewRequest(http.MethodGet, "/admin/asset-state/"+id, nil))
	if resp.StatusCode == http.StatusNotFound {
		t.Fatalf("the reader's asset-state of the new token: %d %s", resp.StatusCode, readRawBody(t, resp))
	}

	issue := mandalatest.Issue(t, dep, 0, mandalatest.Issuer, mandalatest.Holder, 1000)
	status, body := reader.post(t, issue, topic)
	if status != http.StatusServiceUnavailable || body["code"] != CodeUnavailable || body["retryable"] != true {
		t.Fatalf("a submit on the reader: %d %v", status, body)
	}
	writer.mustPost(t, issue, topic)
}
