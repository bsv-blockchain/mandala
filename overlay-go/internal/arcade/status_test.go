package arcade

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const statusTxid = "00000000000000000000000000000000000000000000000000000000000000ab"

func statusServer(t *testing.T, status int, body string) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	var reqs []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, r.Clone(r.Context()))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &reqs
}

func TestTxStatusGetsTheTxFromArcade(t *testing.T) {
	srv, reqs := statusServer(t, http.StatusOK,
		`{"txid":"`+strings.ToUpper(statusTxid)+`","txStatus":"MINED","blockHash":"bh","blockHeight":7,"merklePath":"fe00","extraInfo":"x","competingTxs":null,"timestamp":"t"}`)
	c := NewStatusClient(srv.URL+"/", "secret-key", nil)

	got, err := c.Status(context.Background(), statusTxid)
	if err != nil {
		t.Fatal(err)
	}
	want := TxStatus{Txid: statusTxid, TxStatus: "MINED", ExtraInfo: "x", BlockHash: "bh", MerklePath: "fe00"}
	if got != want {
		t.Fatalf("status = %+v, want %+v", got, want)
	}
	r := (*reqs)[0]
	if r.Method != http.MethodGet || r.URL.Path != "/tx/"+statusTxid {
		t.Fatalf("request = %s %s, want GET /tx/%s", r.Method, r.URL.Path, statusTxid)
	}
	if r.Header.Get("Authorization") != "Bearer secret-key" {
		t.Fatalf("Authorization = %q", r.Header.Get("Authorization"))
	}
}

// Anything but a 200 naming the asked-for txid is a failure to confirm, never an answer.
func TestTxStatusFailsClosed(t *testing.T) {
	cases := map[string]struct {
		code int
		body string
	}{
		"unknown to Arcade": {http.StatusNotFound, `{"error":"not found"}`},
		"server error":      {http.StatusInternalServerError, `{"error":"boom"}`},
		"not JSON":          {http.StatusOK, `<html>`},
		"another txid":      {http.StatusOK, `{"txid":"` + strings.Repeat("c", 64) + `","txStatus":"REJECTED"}`},
		"no txid":           {http.StatusOK, `{"txStatus":"REJECTED"}`},
	}
	for name, tc := range cases {
		srv, _ := statusServer(t, tc.code, tc.body)
		if got, err := NewStatusClient(srv.URL, "", nil).Status(context.Background(), statusTxid); err == nil {
			t.Errorf("%s: status %+v with no error", name, got)
		}
	}
}

func TestTxStatusDefaultClientHasATimeout(t *testing.T) {
	if c := NewStatusClient("http://arcade", "", nil); c.client.Timeout <= 0 {
		t.Fatalf("default client timeout = %v, want a bound", c.client.Timeout)
	}
}

// Eviction needs Arcade to say the transaction is finally rejected AND to hold no sign it was mined.
func TestTxStatusFinallyRejected(t *testing.T) {
	cases := []struct {
		s    TxStatus
		want bool
	}{
		{TxStatus{TxStatus: "REJECTED"}, true},
		{TxStatus{TxStatus: "invalid"}, true},
		{TxStatus{TxStatus: "MALFORMED"}, true},
		{TxStatus{TxStatus: "REJECTED", MerklePath: "fe00"}, false},
		{TxStatus{TxStatus: "REJECTED", BlockHash: "bh"}, false},
		{TxStatus{TxStatus: "MINED"}, false},
		{TxStatus{TxStatus: "IMMUTABLE"}, false},
		{TxStatus{TxStatus: "DOUBLE_SPEND_ATTEMPTED"}, false},
		{TxStatus{TxStatus: "MINED_IN_STALE_BLOCK"}, false},
		{TxStatus{TxStatus: "SEEN_ON_NETWORK"}, false},
		{TxStatus{TxStatus: ""}, false},
	}
	for _, c := range cases {
		if got := c.s.FinallyRejected(); got != c.want {
			t.Errorf("%+v.FinallyRejected() = %v, want %v", c.s, got, c.want)
		}
	}
}
