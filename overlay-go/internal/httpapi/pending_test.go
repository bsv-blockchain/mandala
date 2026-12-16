package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
)

func pendingOnly(ids ...string) TokenPending {
	return func(id string) bool {
		for _, p := range ids {
			if p == id {
				return true
			}
		}
		return false
	}
}

func postLookup(t *testing.T, f interface {
	Test(*http.Request, ...int) (*http.Response, error)
}, service string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/lookup", bytes.NewBufferString(fmt.Sprintf(`{"service":%q,"query":{}}`, service)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode
}

// Finding F2: until a token's first refold since boot has run, its lookups and its :tokenId reads answer a retryable
// 503 rather than serve state a crash may have left stale; other tokens are served.
func TestReadsOfAPendingTokenAnswer503(t *testing.T) {
	lk := &stubLookuper{answer: &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}}
	st := &tokStubStore{}
	f := newServer(nil, lk, st, nil, WithTokenHosting(tokHosting(tokA, tokB)), WithTokenPending(pendingOnly(tokA)))

	pendingLookup, _ := mandala.TokenLookup(tokA)
	otherLookup, _ := mandala.TokenLookup(tokB)
	if code := postLookup(t, f, pendingLookup); code != http.StatusServiceUnavailable {
		t.Fatalf("lookup on the pending token: %d, want 503", code)
	}
	if lk.gotService != "" {
		t.Fatalf("the pending token's lookup reached the engine (%s)", lk.gotService)
	}
	if code := postLookup(t, f, otherLookup); code != http.StatusOK {
		t.Fatalf("lookup on another token: %d, want 200", code)
	}
	for _, route := range tokIDRoutes {
		code, _, body := tokGet(t, f, fmt.Sprintf(route, tokA), nil)
		if code != http.StatusServiceUnavailable || !strings.Contains(string(body), "retry") {
			t.Fatalf("%s on the pending token: %d %s, want 503 retry", route, code, body)
		}
		if code, _, body := tokGet(t, f, fmt.Sprintf(route, tokB), nil); code == http.StatusServiceUnavailable {
			t.Fatalf("%s on another token: %d %s", route, code, body)
		}
	}
}

// New(app) wires the owner index's pending set into the reads.
func TestNewHoldsReadsOfATokenPendingItsRefold(t *testing.T) {
	f := newFlowApp(t, "mandala3_test_httpapi_pending_reads")
	dep, _ := f.deploy(t, "PND")
	id := dep.Txid + "_0"
	f.app.OwnerIndex.MarkPending([]string{id})
	resp := doRequest(t, f.srv, httptest.NewRequest(http.MethodGet, "/admin/asset-state/"+id, nil))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("asset-state of a pending token: %d, want 503", resp.StatusCode)
	}
	service, _ := mandala.TokenLookup(id)
	if code := postLookup(t, f.srv, service); code != http.StatusServiceUnavailable {
		t.Fatalf("lookup of a pending token: %d, want 503", code)
	}
	f.app.OwnerIndex.RunOnce(context.Background())
	resp = doRequest(t, f.srv, httptest.NewRequest(http.MethodGet, "/admin/asset-state/"+id, nil))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("asset-state after the refold: %d, want 200", resp.StatusCode)
	}
}
