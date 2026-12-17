package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/gofiber/fiber/v2"

	"github.com/sirdeggen/mandala/overlay-go/internal/lease"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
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

// F1: Fiber matches routes case-insensitively and without strict trailing slashes, so the gate sits on the write
// routes themselves: every spelling that reaches a write route is refused on a reader.
func TestWriterGate_PathVariantsOfWriteRoutesAreGated(t *testing.T) {
	sub := &stubSubmitter{steak: overlay.Steak{}}
	merkle := &stubMerkleProofHandler{}
	app := newServer(sub, &stubLookuper{}, &stubAdminStore{}, nil, WithWriterLease(fakeLease{}), WithArcade(merkle, "tok", nil))
	beef, _ := submitBeef(t, 0x13)
	for _, path := range []string{"/submit/", "/Submit", "/SUBMIT/"} {
		req := submitBeefReq(beef)
		req.URL.Path = path
		requireNotWriter(t, doRequest(t, app, req), "POST "+path)
	}
	if sub.gotCtx != nil {
		t.Fatal("a path variant reached the engine on a reader")
	}
	for _, path := range []string{"/arc-ingest/", "/Arc-Ingest", "/ARC-INGEST/"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"txid":"`+sampleTxidHex+`","txStatus":"REJECTED"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok")
		requireNotWriter(t, doRequest(t, app, req), "POST "+path)
	}
	for _, path := range []string{"/Admin/registry", "/admin/registry/", "/ADMIN/Registry/"} {
		requireNotWriter(t, doRequest(t, app, httptest.NewRequest(http.MethodPost, path, nil)), "POST "+path)
	}
}

// F7: a path variant of an identity-bearing admin route gets the same narrowed CORS as the canonical path.
func TestAdminCORS_PathVariantsAreNarrowed(t *testing.T) {
	app := newServer(&stubSubmitter{}, &stubLookuper{}, &stubAdminStore{}, nil, WithAdminCORSOrigins([]string{"https://console.example"}))
	for _, path := range []string{"/admin/registry", "/Admin/Registry", "/admin/registry/", "/ADMIN/ACTIVITY/", "/Admin/Admission/" + sampleTxidHex} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Origin", "https://evil.example")
		resp := doRequest(t, app, req)
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" || resp.Header.Get("Access-Control-Allow-Private-Network") != "" {
			t.Fatalf("GET %s from a disallowed origin: Allow-Origin %q, Private-Network %q; want both unset", path, got,
				resp.Header.Get("Access-Control-Allow-Private-Network"))
		}
	}
}

// F4: /arc-ingest on a writer whose tenure ended (fence lost before or after the engine, or the ctx cancelled) answers
// a retryable 503 so Arcade re-delivers, never a final 400.
func TestArcIngest_LostFenceAnswers503(t *testing.T) {
	txid, _ := chainhash.NewHashFromHex(sampleTxidHex)
	body := `{"txid":"` + sampleTxidHex + `","txStatus":"MINED","merklePath":"` + samplePathHex(t, txid) + `"}`
	post := func(app *fiber.App) *http.Response {
		req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok")
		return doRequest(t, app, req)
	}
	// fence lost before the engine: the gate's check passes, the next one fails
	merkle := &stubMerkleProofHandler{}
	resp := post(newServer(&stubSubmitter{}, &stubLookuper{}, nil, nil, WithWriterLease(fakeLease{tenure: newFakeTenure(1)}), WithArcade(merkle, "tok", nil)))
	if resp.StatusCode != http.StatusServiceUnavailable || merkle.calls != 0 {
		t.Fatalf("fence lost before the proof: %d (engine calls %d), want 503 and no call", resp.StatusCode, merkle.calls)
	}
	// fence lost while the engine ran (its error is the cut-off write, not a bad proof)
	merkle = &stubMerkleProofHandler{err: errors.New("write cut off")}
	resp = post(newServer(&stubSubmitter{}, &stubLookuper{}, nil, nil, WithWriterLease(fakeLease{tenure: newFakeTenure(2)}), WithArcade(merkle, "tok", nil)))
	if resp.StatusCode != http.StatusServiceUnavailable || merkle.calls != 1 {
		t.Fatalf("fence lost during the proof: %d (engine calls %d), want 503", resp.StatusCode, merkle.calls)
	}
	// a cancelled ctx with the fence still read valid
	merkle = &stubMerkleProofHandler{err: context.Canceled}
	resp = post(newServer(&stubSubmitter{}, &stubLookuper{}, nil, nil, WithWriterLease(fakeLease{tenure: newFakeTenure(1 << 20)}), WithArcade(merkle, "tok", nil)))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a cancelled proof: %d, want 503", resp.StatusCode)
	}
	// any other handler error on a valid tenure is a retryable 503 (#45: a store fault or a block the chain tracker
	// does not know yet), so Arcade re-delivers; it is not the notWriter answer
	merkle = &stubMerkleProofHandler{err: errors.New("bad proof")}
	resp = post(newServer(&stubSubmitter{}, &stubLookuper{}, nil, nil, WithWriterLease(fakeLease{tenure: newFakeTenure(1 << 20)}), WithArcade(merkle, "tok", nil)))
	if body := string(readRawBody(t, resp)); resp.StatusCode != http.StatusServiceUnavailable || strings.Contains(body, notWriterDescription) {
		t.Fatalf("a failed proof on the writer: %d %s, want 503 without %q", resp.StatusCode, body, notWriterDescription)
	}
}

// discoverer is a TokenDiscovery that registers ids into hosted on a hit, or fails.
type discoverer struct {
	known  map[string]bool
	hosted map[string]bool
	err    error
	calls  atomic.Int32
}

func (d *discoverer) discover(_ context.Context, id string) (bool, error) {
	d.calls.Add(1)
	if d.err != nil {
		return false, d.err
	}
	if d.known[id] {
		d.hosted[id] = true
	}
	return d.hosted[id], nil
}

func (d *discoverer) hosting(id string) bool { return d.hosted[id] }

// H4/H6: a token Mongo knows but this replica does not host yet is found on the miss: its :tokenId routes and its
// /submit are served, not refused as unknown.
func TestTokenMissIsReCheckedInMongo(t *testing.T) {
	d := &discoverer{known: map[string]bool{tokA: true}, hosted: map[string]bool{}}
	st := &tokStubStore{}
	f := newServer(nil, nil, st, nil, WithTokenHosting(d.hosting), WithTokenDiscovery(d.discover))
	if code, _, body := tokGet(t, f, fmt.Sprintf("/admin/asset-state/%s", tokA), nil); code == http.StatusNotFound {
		t.Fatalf(":tokenId route of a token Mongo knows: %d %s", code, body)
	}

	d = &discoverer{known: map[string]bool{tokA: true}, hosted: map[string]bool{}}
	topic, _ := mandala.TokenTopic(tokA)
	sub := &stubSubmitter{steak: overlay.Steak{topic: {}}, hasTopic: func(name string) bool { return name != topic || d.hosted[tokA] }}
	app := newServer(sub, &stubLookuper{}, nil, nil, WithTokenDiscovery(d.discover))
	beef, _ := submitBeef(t, 0x14)
	if resp := doRequest(t, app, submitTopicsReq(beef, topic)); resp.StatusCode != http.StatusOK || sub.gotCtx == nil {
		t.Fatalf("submit naming a token Mongo knows: %d %s", resp.StatusCode, readRawBody(t, resp))
	}
}

// F12: a Mongo fault in the re-check answers a retryable 503 on /lookup, /submit and the :tokenId routes, never
// unknown-topic or 404.
func TestTokenReCheckFaultAnswers503(t *testing.T) {
	d := &discoverer{err: errors.New("mongo down"), hosted: map[string]bool{}}
	lk := &stubLookuper{answer: &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}}
	f := newServer(&stubSubmitter{hasTopic: func(string) bool { return false }}, lk, &tokStubStore{}, nil,
		WithTokenHosting(d.hosting), WithTokenDiscovery(d.discover))
	service, _ := mandala.TokenLookup(tokA)
	if code := postLookup(t, f, service); code != http.StatusServiceUnavailable {
		t.Fatalf("lookup with a failing re-check: %d, want 503", code)
	}
	for _, route := range tokIDRoutes {
		if code, _, body := tokGet(t, f, fmt.Sprintf(route, tokA), nil); code != http.StatusServiceUnavailable {
			t.Fatalf("%s with a failing re-check: %d %s, want 503", route, code, body)
		}
	}
	topic, _ := mandala.TokenTopic(tokA)
	beef, _ := submitBeef(t, 0x15)
	resp := doRequest(t, f, submitTopicsReq(beef, topic))
	if body := decodeJSON(t, resp); resp.StatusCode != http.StatusServiceUnavailable || body["retryable"] != true {
		t.Fatalf("submit with a failing re-check: %d %v, want a retryable 503", resp.StatusCode, body)
	}
}

// H9: the server holds a token's reads on the replica's view (App.TokenPending): a reader, while the live writer has
// not published its pending set, answers a token's lookup with a retryable 503 even though its own owner index holds
// nothing back.
func TestReplicas_ReaderHoldsReadsUntilTheWriterPublishes(t *testing.T) {
	const node = "mandala3_test_httpapi_reader_hold"
	db := testmongo.DB(t, node+"_lookup_services")
	ls, err := lease.New(db, time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ls.Acquire(context.Background(), lease.Holder{Name: "x", Nonce: "n"}, 0, nil); err != nil || !ok {
		t.Fatalf("x could not take the lease: %v %v", ok, err)
	}
	cfg := flowConfig(node)
	cfg.InstanceID = "b"
	reader := openFlowApp(t, cfg)
	if err := reader.app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reader.app.Replica.Role() != wiring.RoleReader {
		t.Fatalf("role %q, want reader", reader.app.Replica.Role())
	}
	service, _ := mandala.TokenLookup(strings.Repeat("c3", 32) + "_0")
	req := httptest.NewRequest(http.MethodPost, "/lookup", bytes.NewBufferString(`{"service":"`+service+`","query":{}}`))
	req.Header.Set("Content-Type", "application/json")
	resp := doRequest(t, reader.srv, req)
	if body := decodeJSON(t, resp); resp.StatusCode != http.StatusServiceUnavailable || body["retryable"] != true {
		t.Fatalf("a reader's token lookup before the writer published: %d %v, want a retryable 503", resp.StatusCode, body)
	}
}

// failingSubmitter ends the tenure while the engine runs, then reports a broadcast failure.
type failingSubmitter struct{ tenure *fakeTenure }

func (f *failingSubmitter) Submit(ctx context.Context, _ overlay.TaggedBEEF, _ engine.SumbitMode, _ engine.OnSteakReady) (overlay.Steak, error) {
	f.tenure.valid.Store(0)
	close(f.tenure.done)
	<-ctx.Done()
	return nil, &transaction.BroadcastFailure{Code: "REJECTED", Description: "terminal"}
}

func (f *failingSubmitter) HasTopicManager(string) bool { return true }

// F6: the broadcast-failure compensation runs on a ctx detached from the request (a tenure's end cancels the request,
// not the compensation) and is handed the fence, so a writer whose tenure ended hands it off instead of writing.
func TestSubmit_CompensationIsDetachedAndFenced(t *testing.T) {
	comp := &stubCompensation{}
	tenure := newFakeTenure(1 << 20)
	app := newServer(&failingSubmitter{tenure: tenure}, nil, nil, nil, WithBroadcastCompensation(comp.prepare), WithWriterLease(fakeLease{tenure: tenure}))
	resp := doRequest(t, app, submitReq([]byte{0xde, 0xad, 0xbe, 0xef}))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", resp.StatusCode)
	}
	if comp.compensateCalls != 1 || comp.gotCtxErr != nil || comp.gotFence {
		t.Fatalf("compensation calls %d, ctx err %v, fence %v; want one call on a live ctx with the fence lost",
			comp.compensateCalls, comp.gotCtxErr, comp.gotFence)
	}
}
