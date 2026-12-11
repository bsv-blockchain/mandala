package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/gofiber/fiber/v2"
)

// stubMerkleProofHandler is a MerkleProofHandler test double: it records
// what it was called with and returns a canned error, so tests never need a
// real engine.
type stubMerkleProofHandler struct {
	err error

	calls    int
	gotCtx   context.Context
	gotTxid  *chainhash.Hash
	gotProof *transaction.MerklePath
}

func (s *stubMerkleProofHandler) HandleNewMerkleProof(ctx context.Context, txid *chainhash.Hash, proof *transaction.MerklePath) error {
	s.calls++
	s.gotCtx = ctx
	s.gotTxid = txid
	s.gotProof = proof
	return s.err
}

func newArcIngestApp(h MerkleProofHandler, callbackToken string) *fiber.App {
	return newArcIngestAppEvict(h, callbackToken, nil)
}

// newArcIngestAppEvict mounts /arc-ingest over q (a nil *stubQueue wires no queue).
func newArcIngestAppEvict(h MerkleProofHandler, callbackToken string, q *stubQueue) *fiber.App {
	f := fiber.New()
	var queue EvictionQueue
	if q != nil {
		queue = q
	}
	registerArcIngestRoutes(f, h, callbackToken, queue)
	return f
}

// stubQueue records Enqueue calls and answers Evicted from a canned flag.
type stubQueue struct {
	err        error
	evicted    bool
	evictedErr error

	calls     int
	gotTxids  []string
	gotStatus []string
	asked     int
}

func (q *stubQueue) Enqueue(_ context.Context, txid, status string) error {
	q.calls++
	q.gotTxids = append(q.gotTxids, txid)
	q.gotStatus = append(q.gotStatus, status)
	return q.err
}

func (q *stubQueue) Evicted(context.Context, string) (bool, error) {
	q.asked++
	return q.evicted, q.evictedErr
}

// samplePathHex builds a trivial single-leaf MerklePath and returns its hex
// encoding — enough to round-trip through transaction.NewMerklePathFromHex
// without needing a real block.
func samplePathHex(t *testing.T, txid *chainhash.Hash) string {
	t.Helper()
	isTxid := true
	mp := transaction.NewMerklePath(100, [][]*transaction.PathElement{
		{{Offset: 0, Hash: txid, Txid: &isTxid}},
	})
	return mp.Hex()
}

// A full 64-hex txid: /arc-ingest refuses anything else before touching any
// store (as the TS route does).
const sampleTxidHex = "0000000000000000000000000000000000000000000000000000000000000abc"

func TestArcIngestBadTokenRejected(t *testing.T) {
	h := &stubMerkleProofHandler{}
	app := newArcIngestApp(h, "expected-token")

	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer wrong-token")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if h.calls != 0 {
		t.Fatalf("handler called %d times, want 0", h.calls)
	}
}

func TestArcIngestMissingTokenRejected(t *testing.T) {
	h := &stubMerkleProofHandler{}
	app := newArcIngestApp(h, "expected-token")

	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`"}`))
	req.Header.Set("Content-Type", "application/json")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestArcIngestGoodBearerTokenWithProof(t *testing.T) {
	h := &stubMerkleProofHandler{}
	app := newArcIngestApp(h, "expected-token")

	txid, err := chainhash.NewHashFromHex(sampleTxidHex)
	if err != nil {
		t.Fatalf("NewHashFromHex: %v", err)
	}
	pathHex := samplePathHex(t, txid)

	body := `{"txid":"` + sampleTxidHex + `","merklePath":"` + pathHex + `","blockHeight":100}`
	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer expected-token")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if h.calls != 1 {
		t.Fatalf("handler called %d times, want 1", h.calls)
	}
	if h.gotTxid == nil || h.gotTxid.String() != txid.String() {
		t.Fatalf("gotTxid = %v, want %v", h.gotTxid, txid)
	}
	if h.gotProof == nil {
		t.Fatal("gotProof is nil, want the parsed merkle path")
	}
}

func TestArcIngestGoodXCallbackTokenHeader(t *testing.T) {
	h := &stubMerkleProofHandler{}
	app := newArcIngestApp(h, "expected-token")

	txid, err := chainhash.NewHashFromHex(sampleTxidHex)
	if err != nil {
		t.Fatalf("NewHashFromHex: %v", err)
	}
	pathHex := samplePathHex(t, txid)

	body := `{"txid":"` + sampleTxidHex + `","merklePath":"` + pathHex + `"}`
	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-callback-token", "expected-token")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if h.calls != 1 {
		t.Fatalf("handler called %d times, want 1", h.calls)
	}
}

func TestArcIngestNoTokenConfiguredSkipsCheck(t *testing.T) {
	h := &stubMerkleProofHandler{}
	app := newArcIngestApp(h, "")

	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`"}`))
	req.Header.Set("Content-Type", "application/json")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusAccepted {
		t.Fatalf("status = %d, want 202 (no proof, no token configured)", resp.StatusCode)
	}
}

func TestArcIngestNoProofReturns202(t *testing.T) {
	h := &stubMerkleProofHandler{}
	app := newArcIngestApp(h, "")

	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`","txStatus":"SENT_TO_NETWORK"}`))
	req.Header.Set("Content-Type", "application/json")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusAccepted {
		t.Fatalf("status = %d, want 202", resp.StatusCode)
	}
	if h.calls != 0 {
		t.Fatalf("handler called %d times, want 0", h.calls)
	}
}

// With no queue wired a terminal status is log-only: acknowledged 200, never sent to the proof handler.
func TestArcIngestTerminalStatusReturns200WithoutProofHandling(t *testing.T) {
	h := &stubMerkleProofHandler{}
	app := newArcIngestApp(h, "")

	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`","txStatus":"REJECTED"}`))
	req.Header.Set("Content-Type", "application/json")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200 for terminal status", resp.StatusCode)
	}
	if h.calls != 0 {
		t.Fatalf("handler called %d times, want 0", h.calls)
	}
}

// A final rejection is only queued for the eviction worker (never evicted on the callback's say-so) and answered 200
// at once, with the §9.12 txid / txStatus / reason; the proof handler is never involved.
func TestArcIngestTerminalStatusIsQueued(t *testing.T) {
	h := &stubMerkleProofHandler{}
	q := &stubQueue{}
	app := newArcIngestAppEvict(h, "", q)

	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`","txStatus":"REJECTED","extraInfo":"fee too low"}`))
	req.Header.Set("Content-Type", "application/json")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if q.calls != 1 || q.gotTxids[0] != sampleTxidHex || q.gotStatus[0] != "REJECTED" {
		t.Fatalf("Enqueue calls = %d %v %v, want one with the txid and status", q.calls, q.gotTxids, q.gotStatus)
	}
	if h.calls != 0 {
		t.Fatalf("proof handler called %d times, want 0", h.calls)
	}
	body := decodeJSON(t, resp)
	data, _ := body["data"].(map[string]any)
	want := map[string]any{"txid": sampleTxidHex, "txStatus": "REJECTED", "reason": "REJECTED fee too low"}
	if body["status"] != "success" || body["message"] != "Terminal status queued for confirmation" || len(data) != len(want) {
		t.Fatalf("body = %v", body)
	}
	for k, v := range want {
		if data[k] != v {
			t.Fatalf("data[%q] = %v, want %v", k, data[k], v)
		}
	}
}

// A queue that cannot record the report answers 503 so Arcade re-delivers: the report must not be lost.
func TestArcIngestQueueFailureIs503(t *testing.T) {
	for _, status := range []string{"REJECTED", "DOUBLE_SPEND_ATTEMPTED"} {
		q := &stubQueue{err: errors.New("mongo down")}
		app := newArcIngestAppEvict(&stubMerkleProofHandler{}, "", q)
		req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`","txStatus":"`+status+`"}`))
		req.Header.Set("Content-Type", "application/json")
		resp := doRequest(t, app, req)
		if resp.StatusCode != fiber.StatusServiceUnavailable {
			t.Fatalf("%s: status = %d, want 503", status, resp.StatusCode)
		}
		if body := decodeJSON(t, resp); body["status"] != "error" {
			t.Fatalf("%s: body = %v", status, body)
		}
	}
}

// An in-flight status is neither queued nor evicted.
func TestArcIngestNonTerminalStatusDoesNotEvict(t *testing.T) {
	q := &stubQueue{}
	app := newArcIngestAppEvict(&stubMerkleProofHandler{}, "", q)

	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`","txStatus":"SENT_TO_NETWORK"}`))
	req.Header.Set("Content-Type", "application/json")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusAccepted {
		t.Fatalf("status = %d, want 202", resp.StatusCode)
	}
	if q.calls != 0 {
		t.Fatalf("Enqueue calls = %d, want 0", q.calls)
	}
}

// A doubtful status (double-spend attempt, stale block, orphan) is queued for a re-check, since Arcade may never
// deliver the rejection that follows, and answered 202 before the proof branch: a stale-block merkle path is never
// ingested.
func TestArcIngestDoubtfulStatusesAreQueuedAndNeverProven(t *testing.T) {
	for _, body := range []string{
		`{"txid":"` + sampleTxidHex + `","txStatus":"DOUBLE_SPEND_ATTEMPTED","competingTxs":["` + strings.Repeat("d", 64) + `"]}`,
		`{"txid":"` + sampleTxidHex + `","txStatus":"MINED_IN_STALE_BLOCK","merklePath":"` + strings.Repeat("ab", 40) + `"}`,
		`{"txid":"` + sampleTxidHex + `","txStatus":"SEEN_IN_ORPHAN_MEMPOOL"}`,
		`{"txid":"` + sampleTxidHex + `","txStatus":"SEEN_ON_NETWORK","extraInfo":"seen orphaned parent"}`,
	} {
		h, q := &stubMerkleProofHandler{}, &stubQueue{}
		app := newArcIngestAppEvict(h, "", q)
		req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp := doRequest(t, app, req)
		if resp.StatusCode != fiber.StatusAccepted || q.calls != 1 || h.calls != 0 {
			t.Errorf("%s: status %d, queued %d, proofs %d; want 202, queued once, no proof", body, resp.StatusCode, q.calls, h.calls)
		}
	}
}

// extraInfo naming an orphan makes a callback doubtful only when it carries no proof: a MINED (or any) answer with a
// merkle path goes to proof ingest, because Arcade delivers each status once and the proof would otherwise be lost.
func TestArcIngestOrphanExtraInfoWithAProofIsStillProven(t *testing.T) {
	txid, _ := chainhash.NewHashFromHex(sampleTxidHex)
	for _, status := range []string{"MINED", "SEEN_ON_NETWORK"} {
		h, q := &stubMerkleProofHandler{}, &stubQueue{}
		app := newArcIngestAppEvict(h, "", q)
		body := `{"txid":"` + sampleTxidHex + `","txStatus":"` + status + `","extraInfo":"orphan","merklePath":"` + samplePathHex(t, txid) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp := doRequest(t, app, req)
		if resp.StatusCode != fiber.StatusOK || h.calls != 1 || q.calls != 0 {
			t.Errorf("%s: status %d, proofs %d, queued %d; want 200, proven once, not queued", status, resp.StatusCode, h.calls, q.calls)
		}
	}
}

// A MINED report (or any merkle path) for a transaction this overlay evicted is an alert: the eviction was wrong and
// needs an operator (nothing un-evicts automatically). The proof is still handed on as before.
func TestArcIngestMinedAfterEvictionAlerts(t *testing.T) {
	var logs strings.Builder
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)

	txid, _ := chainhash.NewHashFromHex(sampleTxidHex)
	h, q := &stubMerkleProofHandler{}, &stubQueue{evicted: true}
	app := newArcIngestAppEvict(h, "", q)
	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`","txStatus":"MINED","merklePath":"`+samplePathHex(t, txid)+`"}`))
	req.Header.Set("Content-Type", "application/json")
	if resp := doRequest(t, app, req); resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if q.asked != 1 || h.calls != 1 {
		t.Fatalf("evicted asked %d, proofs %d; want 1 and 1", q.asked, h.calls)
	}
	if !strings.Contains(logs.String(), "ALERT") || !strings.Contains(logs.String(), sampleTxidHex) {
		t.Fatalf("log = %q, want an ALERT naming the txid", logs.String())
	}

	logs.Reset()
	q.evicted = false
	req = httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`","txStatus":"MINED","merklePath":"`+samplePathHex(t, txid)+`"}`))
	req.Header.Set("Content-Type", "application/json")
	if resp := doRequest(t, app, req); resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if strings.Contains(logs.String(), "ALERT") {
		t.Fatalf("an alert for a transaction that was not evicted: %q", logs.String())
	}
}

func TestArcIngestMissingTxidIsBadRequest(t *testing.T) {
	h := &stubMerkleProofHandler{}
	app := newArcIngestApp(h, "")

	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

// P2-9: a failure to apply a proof (a store fault, a lagging chain tracker) is retryable: 503 with a fixed text, so
// Arcade re-delivers instead of dropping the proof, and the cause is logged, not sent.
func TestArcIngestHandlerErrorIs503(t *testing.T) {
	h := &stubMerkleProofHandler{err: errors.New("connection(mongodb:27017) closed")}
	app := newArcIngestApp(h, "")

	txid, err := chainhash.NewHashFromHex(sampleTxidHex)
	if err != nil {
		t.Fatalf("NewHashFromHex: %v", err)
	}
	pathHex := samplePathHex(t, txid)
	body := `{"txid":"` + sampleTxidHex + `","merklePath":"` + pathHex + `"}`
	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	if body := decodeJSON(t, resp); body["message"] != "failed to apply merkle proof" {
		t.Fatalf("body = %v", body)
	}
}

// TestArcIngestRouteAbsentWhenArcadeDisabled proves newServer only mounts
// /arc-ingest when the caller opts in — Task 16's wiring gates this on
// App.ArcadeEnabled.
func TestArcIngestRouteAbsentWhenArcadeDisabled(t *testing.T) {
	app := newServer(&stubSubmitter{}, &stubLookuper{}, nil, nil)

	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`"}`))
	req.Header.Set("Content-Type", "application/json")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusNotFound {
		t.Fatalf("status = %d, want 404 when Arcade is disabled", resp.StatusCode)
	}
}

func TestArcIngestRoutePresentWhenArcadeEnabled(t *testing.T) {
	h := &stubMerkleProofHandler{}
	app := newServer(&stubSubmitter{}, &stubLookuper{}, nil, nil, WithArcade(h, "callback-token", nil))

	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`","txStatus":"SENT_TO_NETWORK"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer callback-token")

	resp := doRequest(t, app, req)
	if resp.StatusCode == fiber.StatusNotFound {
		t.Fatal("status = 404, want the route to be registered when Arcade is enabled with a callback token")
	}
}

// FIX E, second half: /arc-ingest must NOT be mounted without a callback
// token. Eviction now restores a transaction's inputs and permanently voids
// its σ_I, so an unauthenticated terminal-status callback is an unwind
// primitive for anyone who can reach the node. An empty token used to mean
// "skip the token check" (OverlayExpress's default) and left the route wide
// open; it now means the route does not exist, while the rest of the node
// serves normally.
func TestArcIngestRouteAbsentWhenCallbackTokenIsEmpty(t *testing.T) {
	h := &stubMerkleProofHandler{}
	evict := &stubQueue{}
	app := newServer(&stubSubmitter{}, &stubLookuper{}, nil, nil, WithArcade(h, "", evict))

	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`","txStatus":"REJECTED"}`))
	req.Header.Set("Content-Type", "application/json")

	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusNotFound {
		t.Fatalf("status = %d, want 404 when the Arcade callback token is empty", resp.StatusCode)
	}
	if evict.calls != 0 {
		t.Fatalf("eviction ran %d times through an unmounted route", evict.calls)
	}

	// The rest of the node still serves.
	health := doRequest(t, app, httptest.NewRequest(http.MethodGet, "/health", nil))
	if health.StatusCode != fiber.StatusOK {
		t.Fatalf("/health = %d, want the node to keep serving everything else", health.StatusCode)
	}
}

// Wire contract §9.12 parity with overlay/src/eviction.ts: a txid that is not
// 64 hex characters is refused 400 with the TS message before any eviction or
// proof ingestion runs, on the terminal and the proof path alike.
func TestArcIngestRefusesATxidThatIsNot64Hex(t *testing.T) {
	cases := map[string]string{
		"too short":   strings.Repeat("ab", 31),
		"too long":    strings.Repeat("ab", 32) + "0",
		"not hex":     strings.Repeat("zz", 32),
		"an outpoint": strings.Repeat("ab", 32) + ".0",
		"padded":      " " + strings.Repeat("ab", 32),
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			h := &stubMerkleProofHandler{}
			ev := &stubQueue{}
			app := newArcIngestAppEvict(h, "", ev)
			for _, body := range []string{
				`{"txid":"` + bad + `","txStatus":"REJECTED"}`,
				`{"txid":"` + bad + `","txStatus":"MINED","merklePath":"deadbeef"}`,
			} {
				req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				resp := doRequest(t, app, req)
				if resp.StatusCode != fiber.StatusBadRequest {
					t.Fatalf("status = %d, want 400", resp.StatusCode)
				}
				got := decodeJSON(t, resp)
				if got["status"] != "error" || got["message"] != "Provider callback txid must be 64 hex characters" {
					t.Fatalf("body = %v", got)
				}
			}
			if ev.calls != 0 || h.calls != 0 {
				t.Fatalf("evict calls = %d, proof calls = %d; want none", ev.calls, h.calls)
			}
		})
	}
}

// An upper-case txid is accepted and lowercased before anything uses it, as
// on TS — the admission record is keyed by the lowercase txid.
func TestArcIngestLowercasesTheTxid(t *testing.T) {
	ev := &stubQueue{}
	app := newArcIngestAppEvict(&stubMerkleProofHandler{}, "", ev)
	upper := strings.ToUpper(strings.Repeat("ab", 32))
	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+upper+`","txStatus":"REJECTED"}`))
	req.Header.Set("Content-Type", "application/json")
	resp := doRequest(t, app, req)
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if len(ev.gotTxids) != 1 || ev.gotTxids[0] != strings.Repeat("ab", 32) {
		t.Fatalf("queued %v, want the lowercase txid", ev.gotTxids)
	}
	data, _ := decodeJSON(t, resp)["data"].(map[string]any)
	if data["txid"] != strings.Repeat("ab", 32) {
		t.Fatalf("data.txid = %v, want lowercase", data["txid"])
	}
}

// The reason is bounded to 256 UTF-16 code units, as on TS (whose engine
// refuses a reason over 1024 UTF-8 bytes). 256 units is at most 768 bytes.
func TestArcIngestBoundsTheReasonTo256UTF16Units(t *testing.T) {
	for name, extra := range map[string]string{
		"ascii":          strings.Repeat("x", 2000),
		"astral (emoji)": strings.Repeat("\U0001F600", 1000),
		"bmp multi-byte": strings.Repeat("é", 2000),
	} {
		t.Run(name, func(t *testing.T) {
			app := newArcIngestAppEvict(&stubMerkleProofHandler{}, "", &stubQueue{})
			payload, _ := json.Marshal(map[string]string{"txid": sampleTxidHex, "txStatus": "REJECTED", "extraInfo": extra})
			req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(string(payload)))
			req.Header.Set("Content-Type", "application/json")
			resp := doRequest(t, app, req)
			if resp.StatusCode != fiber.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			data, _ := decodeJSON(t, resp)["data"].(map[string]any)
			reason, _ := data["reason"].(string)
			if !strings.HasPrefix(reason, "REJECTED ") {
				t.Fatalf("reason = %q, want it to start with the status", reason)
			}
			if n := len(utf16.Encode([]rune(reason))); n > 256 {
				t.Fatalf("reason is %d UTF-16 units, want <= 256", n)
			}
			if len(reason) > 1024 {
				t.Fatalf("reason is %d UTF-8 bytes, want <= 1024", len(reason))
			}
		})
	}
}

// The cut keeps a surrogate pair that ends exactly on the bound, and drops
// only a high surrogate whose low half fell past it.
func TestEvictionReasonCutRespectsSurrogatePairs(t *testing.T) {
	// "R " is 2 units and each emoji 2 more, so 127 emoji end exactly on 256.
	r := evictionReason("R", strings.Repeat("\U0001F600", 200))
	if want := "R " + strings.Repeat("\U0001F600", 127); r != want {
		t.Fatalf("reason = %q (%d units), want 127 whole emoji", r, len(utf16.Encode([]rune(r))))
	}
	if strings.ContainsRune(r, '\uFFFD') {
		t.Fatalf("reason carries a replacement character: %q", r)
	}
	// Odd alignment: "RX " is 3 units, so the 256th unit is a high surrogate.
	r = evictionReason("RX", strings.Repeat("\U0001F600", 200))
	if want := "RX " + strings.Repeat("\U0001F600", 126); r != want {
		t.Fatalf("reason = %q, want the split pair dropped (%d units)", r, len(utf16.Encode([]rune(r))))
	}
}

// With no extraInfo the reason is the status alone; with neither it is empty.
func TestArcIngestReasonWithoutExtraInfo(t *testing.T) {
	app := newArcIngestAppEvict(&stubMerkleProofHandler{}, "", &stubQueue{})
	req := httptest.NewRequest(http.MethodPost, "/arc-ingest", strings.NewReader(`{"txid":"`+sampleTxidHex+`","txStatus":"REJECTED"}`))
	req.Header.Set("Content-Type", "application/json")
	data, _ := decodeJSON(t, doRequest(t, app, req))["data"].(map[string]any)
	if data["reason"] != "REJECTED" {
		t.Fatalf("reason = %v, want REJECTED", data["reason"])
	}
}
