package httpapi

// /submit and /arc-ingest on the real v3 stack with Arcade configured: wiring.Build's default Arcade broadcaster and
// status client against a stub Arcade, behind New(app).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

// stubArcade answers POST /tx with broadcastStatus and GET /tx/{txid} with status[txid] (404 when unset).
type stubArcade struct {
	mu              sync.Mutex
	broadcastStatus string
	status          map[string]string
	queries         int
}

func (a *stubArcade) set(f func(a *stubArcade)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f(a)
}

func (a *stubArcade) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/tx":
		_ = json.NewEncoder(w).Encode(map[string]string{"txStatus": a.broadcastStatus})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/tx/"):
		a.queries++
		txid := strings.TrimPrefix(r.URL.Path, "/tx/")
		s, ok := a.status[txid]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"txid": txid, "txStatus": s})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

const flowCallbackToken = "flow-callback-token"

func newArcadeFlowApp(t *testing.T, nodeName string) (*flowApp, *stubArcade) {
	t.Helper()
	arc := &stubArcade{broadcastStatus: "SEEN_ON_NETWORK", status: map[string]string{}}
	srv := httptest.NewServer(arc)
	t.Cleanup(srv.Close)
	testmongo.DB(t, nodeName+"_lookup_services")
	cfg := flowConfig(nodeName)
	cfg.ArcadeURL = srv.URL
	cfg.ArcadeCallbackToken = flowCallbackToken
	cfg.EvictionSettleDelay = time.Millisecond
	return openFlowApp(t, cfg), arc
}

func (f *flowApp) arcIngest(t *testing.T, txid, txStatus string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+txid+`","txStatus":"`+txStatus+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-callback-token", flowCallbackToken)
	resp := doRequest(t, f.srv, req)
	return resp.StatusCode, decodeJSON(t, resp)
}

func (f *flowApp) evictedAt(t *testing.T, txid string) string {
	t.Helper()
	rec, err := f.app.Store.GetAdmission(context.Background(), txid)
	if err != nil {
		t.Fatal(err)
	}
	if rec == nil {
		return ""
	}
	return rec.EvictedAt
}

// A synchronous broadcast answering DOUBLE_SPEND_ATTEMPTED is not a broadcast failure: the submit is admitted and
// nothing is compensated, since the transaction may still be mined; it is queued for a re-check, since Arcade may never
// call back with the rejection that could follow.
func TestSubmitStandsWhenArcadeAnswersDoubleSpendAttempted(t *testing.T) {
	f, arc := newArcadeFlowApp(t, "mandala3_test_arc_flow_dsa")
	dep, topic := f.deploy(t, "USD")
	iss := mandalatest.Issue(t, dep, 0, mandalatest.Issuer, mandalatest.Holder, 100)
	f.mustPost(t, iss, topic)

	arc.set(func(a *stubArcade) { a.broadcastStatus = "DOUBLE_SPEND_ATTEMPTED" })
	t1 := mandalatest.Transfer(t, iss, 1, mandalatest.Receiver, 100)
	f.mustPost(t, t1, topic)

	if by, err := f.app.EngineStore.SpendStateOf(context.Background(), topic, iss.Txid, 1); err != nil || by != t1.Txid {
		t.Fatalf("the input is spent by %q (%v), want the admitted transfer", by, err)
	}
	if rec, err := f.app.Store.GetAdmission(context.Background(), t1.Txid); err != nil || !rec.Admitted() {
		t.Fatalf("admission record %+v (%v), want a final admission", rec, err)
	}
	if p, err := f.app.Store.GetPendingEviction(context.Background(), t1.Txid); err != nil || p == nil || p.Source != "broadcast" || p.FirstStatus != "DOUBLE_SPEND_ATTEMPTED" {
		t.Fatalf("pending entry %+v (%v), want one queued by the broadcast", p, err)
	}
}

// /arc-ingest through New(app): a REJECTED callback only queues; the worker evicts after two REJECTED reads of
// Arcade's GET /tx/{txid} a settle delay apart.
func TestArcIngestOnTheRealStackEvictsOnlyAfterArcadeConfirms(t *testing.T) {
	f, arc := newArcadeFlowApp(t, "mandala3_test_arc_flow_confirm")
	ctx := context.Background()
	dep, topic := f.deploy(t, "USD")
	iss := mandalatest.Issue(t, dep, 0, mandalatest.Issuer, mandalatest.Holder, 100)
	f.mustPost(t, iss, topic)
	t1 := mandalatest.Transfer(t, iss, 1, mandalatest.Receiver, 100)
	f.mustPost(t, t1, topic)

	if code, body := f.arcIngest(t, t1.Txid, "REJECTED"); code != http.StatusOK || body["message"] != "Terminal status queued for confirmation" {
		t.Fatalf("callback: %d %v", code, body)
	}
	if f.evictedAt(t, t1.Txid) != "" {
		t.Fatal("the callback evicted on its own say-so")
	}

	// Unknown to Arcade: undecided, kept.
	f.app.Evictions.RunOnce(ctx)
	if f.evictedAt(t, t1.Txid) != "" {
		t.Fatal("evicted a transaction Arcade does not know")
	}

	arc.set(func(a *stubArcade) { a.status[t1.Txid] = "REJECTED" })
	forceDue(t, f, t1.Txid)
	f.app.Evictions.RunOnce(ctx)
	time.Sleep(5 * time.Millisecond)
	forceDue(t, f, t1.Txid)
	f.app.Evictions.RunOnce(ctx)
	if f.evictedAt(t, t1.Txid) == "" {
		t.Fatal("not evicted after two REJECTED reads a settle delay apart")
	}
	if live, err := f.app.EngineStore.IsUnspent(ctx, topic, iss.Txid, 1); err != nil || !live {
		t.Fatalf("the evicted transfer's input is not live again (%v)", err)
	}
}

// forceDue makes txid's pending entry due now (the worker backs off undecided entries by minutes).
func forceDue(t *testing.T, f *flowApp, txid string) {
	t.Helper()
	p, err := f.app.Store.GetPendingEviction(context.Background(), txid)
	if err != nil || p == nil {
		t.Fatalf("no pending entry for %s (%v)", txid, err)
	}
	p.NextCheckAt = time.Now().Add(-time.Second)
	if err := f.app.Store.SavePendingEviction(context.Background(), *p); err != nil {
		t.Fatal(err)
	}
}
