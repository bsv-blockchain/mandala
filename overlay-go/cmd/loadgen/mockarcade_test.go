package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// fakeOverlay counts the MINED callbacks posted to its /arc-ingest.
func fakeOverlay(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/arc-ingest" {
			n.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func testTx(t *testing.T) *transaction.Transaction {
	t.Helper()
	tx := transaction.NewTransaction()
	ls, err := script.NewFromHex("51")
	if err != nil {
		t.Fatal(err)
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: ls})
	return tx
}

// broadcast POSTs tx to the mock as the overlay's broadcaster does.
func broadcast(t *testing.T, m *mockArcade, tx *transaction.Transaction) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, m.URL()+"/tx", strings.NewReader(`{"rawTx":"`+tx.Hex()+`"}`))
	req.Header.Set("X-CallbackToken", "tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func newTestMock(t *testing.T) *mockArcade {
	t.Helper()
	m, err := startMockArcade("127.0.0.1:0", 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// The overlay broadcasts inside /submit, before it commits the tx: a proof delivered in that gap finds no outputs
// and is lost. The miner may only deliver a proof once the generator has seen the tx admitted (release).
func TestMinerDeliversOnlyReleasedProofs(t *testing.T) {
	overlay, callbacks := fakeOverlay(t)
	m := newTestMock(t)
	cfg := config{Mock: m}
	tx := testTx(t)
	if err := cfg.mine(tx); err != nil {
		t.Fatal(err)
	}
	broadcast(t, m, tx)
	m.startMiner(overlay.URL, time.Hour, 1, newRecorder().phase("arc-ingest"))
	m.mineBlock()
	if got := callbacks.Load(); got != 0 {
		t.Fatalf("callbacks before release = %d, want 0", got)
	}
	m.release(tx)
	m.mineBlock()
	m.stopMiner()
	if got := callbacks.Load(); got != 1 {
		t.Fatalf("callbacks after release = %d, want 1", got)
	}
}

// settle delivers a setup tx's proof at once; the miner must never deliver it again.
func TestSettleDeliversOnce(t *testing.T) {
	overlay, callbacks := fakeOverlay(t)
	m := newTestMock(t)
	rec := newRecorder()
	cfg := config{URL: overlay.URL, Mock: m, CallbackToken: "tok", cbPhase: rec.phase("arc-ingest")}
	tx := testTx(t)
	m.startMiner(overlay.URL, time.Hour, 1, cfg.cbPhase)
	broadcast(t, m, tx)
	if err := cfg.settle(tx); err != nil {
		t.Fatal(err)
	}
	m.mineBlock()
	m.stopMiner()
	if got := callbacks.Load(); got != 1 {
		t.Fatalf("callbacks = %d, want 1", got)
	}
}

func TestWindowCovered(t *testing.T) {
	end := time.Now()
	if windowCovered(time.Time{}, end) {
		t.Fatal("no profile taken (zero window end) must not count as covered")
	}
	if !windowCovered(end.Add(-time.Second), end) {
		t.Fatal("window ending before the transfer phase ends is covered")
	}
	if windowCovered(end.Add(time.Second), end) {
		t.Fatal("window ending after the transfer phase ends is not covered")
	}
}

func TestCheckCgroup(t *testing.T) {
	if err := checkCgroup(""); err != nil {
		t.Fatalf("empty cgroup is off, got %v", err)
	}
	if err := checkCgroup(t.TempDir()); err == nil {
		t.Fatal("a dir without cpu.stat must be refused, not read as zero Mongo CPU")
	}
}
