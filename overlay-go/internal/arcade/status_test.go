package arcade

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
		"server error": {http.StatusInternalServerError, `{"error":"boom"}`},
		"not JSON":     {http.StatusOK, `<html>`},
		"another txid": {http.StatusOK, `{"txid":"` + strings.Repeat("c", 64) + `","txStatus":"REJECTED"}`},
		"no txid":      {http.StatusOK, `{"txStatus":"REJECTED"}`},
	}
	for name, tc := range cases {
		srv, _ := statusServer(t, tc.code, tc.body)
		if got, err := NewStatusClient(srv.URL, "", nil).Status(context.Background(), statusTxid); err == nil {
			t.Errorf("%s: status %+v with no error", name, got)
		}
	}
}

// A txid Arcade does not know is its own answer (ErrNotFound), not a transport fault.
func TestTxStatusNotFound(t *testing.T) {
	srv, _ := statusServer(t, http.StatusNotFound, `{"error":"not found"}`)
	if _, err := NewStatusClient(srv.URL, "", nil).Status(context.Background(), statusTxid); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	srv, _ = statusServer(t, http.StatusInternalServerError, `{}`)
	if _, err := NewStatusClient(srv.URL, "", nil).Status(context.Background(), statusTxid); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("a 500 = %v, want an error that is not ErrNotFound", err)
	}
}

// The default client fails fast: well under Arcade's 10 s webhook timeout.
func TestTxStatusDefaultClientHasATimeout(t *testing.T) {
	if c := NewStatusClient("http://arcade", "", nil); c.client.Timeout <= 0 || c.client.Timeout > 3*time.Second {
		t.Fatalf("default client timeout = %v, want (0, 3s]", c.client.Timeout)
	}
}

// Classification is by status first. Rejected: a final-rejection status (whatever extraInfo says) with no block
// fields. Mined: block evidence (a block hash or merkle path on any status but MINED_IN_STALE_BLOCK, or MINED,
// IMMUTABLE, STUMP_PROCESSING). Seen: the network holds it (SEEN_* that is not an orphan, ACCEPTED_BY_NETWORK) but
// nothing says it is in a block. Everything else, a stale-block answer with block fields included, is Undecided.
func TestTxStatusVerdict(t *testing.T) {
	cases := []struct {
		s    TxStatus
		want Verdict
	}{
		{TxStatus{TxStatus: "REJECTED"}, Rejected},
		{TxStatus{TxStatus: "invalid"}, Rejected},
		{TxStatus{TxStatus: "MALFORMED"}, Rejected},
		{TxStatus{TxStatus: "REJECTED", ExtraInfo: "orphan transaction"}, Rejected},
		{TxStatus{TxStatus: "REJECTED", MerklePath: "fe00"}, Mined},
		{TxStatus{TxStatus: "REJECTED", BlockHash: "bh"}, Mined},
		{TxStatus{TxStatus: "MINED"}, Mined},
		{TxStatus{TxStatus: "MINED", ExtraInfo: "orphan"}, Mined},
		{TxStatus{TxStatus: "IMMUTABLE"}, Mined},
		{TxStatus{TxStatus: "STUMP_PROCESSING"}, Mined},
		{TxStatus{TxStatus: "SEEN_ON_NETWORK", BlockHash: "bh"}, Mined},
		{TxStatus{TxStatus: "SEEN_ON_NETWORK"}, Seen},
		{TxStatus{TxStatus: "SEEN_MULTIPLE_NODES"}, Seen},
		{TxStatus{TxStatus: "ACCEPTED_BY_NETWORK"}, Seen},
		{TxStatus{TxStatus: "SEEN_IN_ORPHAN_MEMPOOL"}, Undecided},
		{TxStatus{TxStatus: "SEEN_ON_NETWORK", ExtraInfo: "orphan"}, Undecided},
		{TxStatus{TxStatus: "MINED_IN_STALE_BLOCK"}, Undecided},
		{TxStatus{TxStatus: "MINED_IN_STALE_BLOCK", BlockHash: "bh", MerklePath: "fe00"}, Undecided},
		{TxStatus{TxStatus: "DOUBLE_SPEND_ATTEMPTED"}, Undecided},
		{TxStatus{TxStatus: "PENDING_RETRY"}, Undecided},
		{TxStatus{TxStatus: "SENT_TO_NETWORK"}, Undecided},
		{TxStatus{TxStatus: "RECEIVED"}, Undecided},
		{TxStatus{TxStatus: ""}, Undecided},
	}
	for _, c := range cases {
		if got := c.s.Verdict(); got != c.want {
			t.Errorf("%+v.Verdict() = %v, want %v", c.s, got, c.want)
		}
	}
}

// Doubtful statuses are the non-final ones that may still end in a rejection: re-checked, never evicted on sight.
// extraInfo naming an orphan makes doubtful only a status that is neither terminal nor mined.
func TestIsDoubtfulStatus(t *testing.T) {
	cases := []struct {
		status, extra string
		want          bool
	}{
		{"DOUBLE_SPEND_ATTEMPTED", "", true},
		{"MINED_IN_STALE_BLOCK", "", true},
		{"SEEN_IN_ORPHAN_MEMPOOL", "", true},
		{"SEEN_ON_NETWORK", "seen orphaned parent", true},
		{"SEEN_ON_NETWORK", "", false},
		{"MINED", "", false},
		{"MINED", "orphan", false},
		{"IMMUTABLE", "orphan", false},
		{"REJECTED", "", false},
		{"REJECTED", "orphan", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := IsDoubtfulStatus(c.status, c.extra); got != c.want {
			t.Errorf("IsDoubtfulStatus(%q, %q) = %v, want %v", c.status, c.extra, got, c.want)
		}
	}
}
