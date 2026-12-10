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
// nothing is compensated, since the transaction may still be mined.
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
}

// /arc-ingest through New(app): a REJECTED callback evicts only once Arcade's GET /tx/{txid} confirms it.
func TestArcIngestOnTheRealStackEvictsOnlyAfterArcadeConfirms(t *testing.T) {
	f, arc := newArcadeFlowApp(t, "mandala3_test_arc_flow_confirm")
	dep, topic := f.deploy(t, "USD")
	iss := mandalatest.Issue(t, dep, 0, mandalatest.Issuer, mandalatest.Holder, 100)
	f.mustPost(t, iss, topic)
	t1 := mandalatest.Transfer(t, iss, 1, mandalatest.Receiver, 100)
	f.mustPost(t, t1, topic)

	// Unknown to Arcade: retryable, nothing evicted.
	if code, body := f.arcIngest(t, t1.Txid, "REJECTED"); code != http.StatusServiceUnavailable || f.evictedAt(t, t1.Txid) != "" {
		t.Fatalf("unconfirmable: %d %v (evictedAt %q), want 503 and no eviction", code, body, f.evictedAt(t, t1.Txid))
	}

	arc.set(func(a *stubArcade) { a.status[t1.Txid] = "MINED" })
	if code, body := f.arcIngest(t, t1.Txid, "REJECTED"); code != http.StatusOK || body["message"] != "Terminal status not confirmed by Arcade; transaction kept" {
		t.Fatalf("mined: %d %v", code, body)
	}
	if f.evictedAt(t, t1.Txid) != "" {
		t.Fatal("a transaction Arcade reports mined was evicted")
	}

	arc.set(func(a *stubArcade) { a.status[t1.Txid] = "REJECTED" })
	if code, body := f.arcIngest(t, t1.Txid, "REJECTED"); code != http.StatusOK || body["message"] != "Terminal transaction status processed" {
		t.Fatalf("confirmed: %d %v", code, body)
	}
	if f.evictedAt(t, t1.Txid) == "" {
		t.Fatal("a confirmed rejection was not evicted")
	}
	if live, err := f.app.EngineStore.IsUnspent(context.Background(), topic, iss.Txid, 1); err != nil || !live {
		t.Fatalf("the evicted transfer's input is not live again (%v)", err)
	}
}
