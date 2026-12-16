package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// mockArcade stands in for Arcade (POST /tx) and its Chaintracks (/chaintracks/v2/...). Broadcasts answer
// SEEN_ON_NETWORK after a fixed latency; header lookups answer the merkle roots the load generator registered
// for the fake block heights its transactions claim, so the overlay runs full SPV against it.
type mockArcade struct {
	srv     *http.Server
	addr    string
	latency time.Duration

	mu     sync.RWMutex
	roots  map[uint32]string // height -> merkle root (chainhash display hex)
	height uint32

	broadcasts    atomic.Int64
	headerLookups atomic.Int64

	// the miner: proofs the generator gave its txs, and broadcast txids waiting for the next block
	proofs    map[string]*transaction.MerklePath // txid -> proof
	delivered map[string]bool                    // settled at once (setup txs): the miner skips them
	pending   []pendingTx
	miner     *miner
}

type pendingTx struct{ txid, token string }

// miner turns broadcasts into MINED callbacks to the overlay's /arc-ingest every interval, as Arcade does when a
// block lands: one POST per mined tx, at most concurrency at a time, each recorded in ph.
type miner struct {
	target      string // overlay /arc-ingest URL
	interval    time.Duration
	concurrency int
	ph          *phase
	client      *http.Client
	stop        chan struct{}
	done        chan struct{}
}

func startMockArcade(addr string, latency time.Duration) (*mockArcade, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("mock arcade: %w", err)
	}
	m := &mockArcade{addr: ln.Addr().String(), latency: latency, roots: map[uint32]string{}, proofs: map[string]*transaction.MerklePath{}, delivered: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tx", m.handleTx)
	mux.HandleFunc("GET /chaintracks/v2/height", m.handleHeight)
	mux.HandleFunc("GET /chaintracks/v2/header/height/{h}", m.handleHeader)
	m.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = m.srv.Serve(ln) }()
	return m, nil
}

func (m *mockArcade) URL() string          { return "http://" + m.addr }
func (m *mockArcade) Close() error         { return m.srv.Close() }
func (m *mockArcade) Broadcasts() int64    { return m.broadcasts.Load() }
func (m *mockArcade) HeaderLookups() int64 { return m.headerLookups.Load() }

func (m *mockArcade) handleTx(w http.ResponseWriter, r *http.Request) {
	m.broadcasts.Add(1)
	var body struct {
		RawTx string `json:"rawTx"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if tx, err := transaction.NewTransactionFromHex(body.RawTx); err == nil {
		m.mu.Lock()
		m.pending = append(m.pending, pendingTx{txid: tx.TxID().String(), token: r.Header.Get("X-CallbackToken")})
		m.mu.Unlock()
	}
	if m.latency > 0 {
		time.Sleep(m.latency)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"txStatus":"SEEN_ON_NETWORK"}`))
}

func (m *mockArcade) handleHeight(w http.ResponseWriter, _ *http.Request) {
	m.mu.RLock()
	h := m.height
	m.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"height":%d}`, h)
}

func (m *mockArcade) handleHeader(w http.ResponseWriter, r *http.Request) {
	m.headerLookups.Add(1)
	h, err := strconv.ParseUint(r.PathValue("h"), 10, 32)
	if err != nil {
		http.Error(w, "bad height", http.StatusBadRequest)
		return
	}
	m.mu.RLock()
	root, ok := m.roots[uint32(h)]
	m.mu.RUnlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"height":%d,"hash":"%s","merkleRoot":"%s"}`, h, strings.Repeat("0", 64), root)
}

// register records the merkle root of every proven transaction in tx's ancestry (tx included).
func (m *mockArcade) register(tx *transaction.Transaction) error {
	seen := map[*transaction.Transaction]bool{}
	var walk func(*transaction.Transaction) error
	walk = func(t *transaction.Transaction) error {
		if t == nil || seen[t] {
			return nil
		}
		seen[t] = true
		if t.MerklePath != nil {
			root, err := t.MerklePath.ComputeRoot(t.TxID())
			if err != nil {
				return fmt.Errorf("mock arcade: merkle root of %s: %w", t.TxID(), err)
			}
			m.mu.Lock()
			m.roots[t.MerklePath.BlockHeight] = root.String()
			if t.MerklePath.BlockHeight > m.height {
				m.height = t.MerklePath.BlockHeight
			}
			m.mu.Unlock()
			return nil // a proven tx ends the BEEF ancestry
		}
		for _, in := range t.Inputs {
			if err := walk(in.SourceTransaction); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(tx)
}

// release hands tx's proof (tx must carry its MerklePath) to the miner once the overlay has admitted tx. The
// overlay broadcasts inside /submit before it commits, so a proof delivered earlier finds no outputs and is lost.
func (m *mockArcade) release(tx *transaction.Transaction) {
	m.mu.Lock()
	m.proofs[tx.TxID().String()] = tx.MerklePath
	m.mu.Unlock()
}

// startMiner mines every interval until stopMiner. Without proofs (unmined chains) a broadcast is never mined.
func (m *mockArcade) startMiner(overlayURL string, interval time.Duration, concurrency int, ph *phase) {
	m.miner = &miner{
		target: strings.TrimRight(overlayURL, "/") + "/arc-ingest", interval: interval, concurrency: max(1, concurrency), ph: ph,
		client: &http.Client{Timeout: 5 * time.Minute}, stop: make(chan struct{}), done: make(chan struct{}),
	}
	go func() {
		defer close(m.miner.done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				m.mineBlock()
			case <-m.miner.stop:
				m.mineBlock() // the last block: everything broadcast so far
				return
			}
		}
	}()
}

// stopMiner mines a final block and waits for its callbacks.
func (m *mockArcade) stopMiner() {
	if m.miner == nil {
		return
	}
	close(m.miner.stop)
	<-m.miner.done
	m.miner = nil
}

func (m *mockArcade) mineBlock() {
	m.mu.Lock()
	batch := m.pending
	m.pending = nil
	type cb struct {
		p     pendingTx
		proof *transaction.MerklePath
	}
	var cbs []cb
	for _, p := range batch {
		if m.delivered[p.txid] {
			continue
		}
		if proof, ok := m.proofs[p.txid]; ok {
			cbs = append(cbs, cb{p, proof})
			delete(m.proofs, p.txid)
		} else {
			m.pending = append(m.pending, p) // not admitted yet, or never mined (unmined chains)
		}
	}
	m.mu.Unlock()
	mn := m.miner
	if mn.concurrency == 1 { // in broadcast order, one at a time, each logged: Arcade's ordered delivery
		for i, c := range cbs {
			dur, e := postCallback(mn.client, mn.target, c.p.token, c.p.txid, c.proof)
			mn.ph.add(dur, e, 0)
			log.Printf("arc-ingest %d/%d %s: %s %s", i+1, len(cbs), c.p.txid[:12], dur.Round(time.Microsecond), e)
		}
		return
	}
	sem := make(chan struct{}, mn.concurrency)
	var wg sync.WaitGroup
	for _, c := range cbs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			dur, e := postCallback(mn.client, mn.target, c.p.token, c.p.txid, c.proof)
			mn.ph.add(dur, e, 0)
		}()
	}
	wg.Wait()
}

// settle delivers tx's MINED callback now (tx must carry its proof) and keeps the miner from sending it again.
func (m *mockArcade) settle(overlayURL, token string, tx *transaction.Transaction, ph *phase) error {
	txid := tx.TxID().String()
	m.mu.Lock()
	delete(m.proofs, txid)
	m.delivered[txid] = true
	m.mu.Unlock()
	dur, e := postCallback(settleClient, strings.TrimRight(overlayURL, "/")+"/arc-ingest", token, txid, tx.MerklePath)
	ph.add(dur, e, 0)
	if e != "" {
		return fmt.Errorf("settle %s: %s", txid, e)
	}
	return nil
}

var settleClient = &http.Client{Timeout: 5 * time.Minute}

// postCallback POSTs one MINED status with its merkle path to the overlay's /arc-ingest, as Arcade does.
func postCallback(client *http.Client, target, token, txid string, proof *transaction.MerklePath) (time.Duration, string) {
	body, _ := json.Marshal(map[string]any{"txid": txid, "merklePath": proof.Hex(), "blockHeight": proof.BlockHeight, "txStatus": "MINED"})
	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(string(body)))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return time.Since(start), "transport: " + err.Error()
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	dur := time.Since(start)
	if resp.StatusCode != http.StatusOK {
		return dur, fmt.Sprintf("%d %s", resp.StatusCode, truncate(string(b), 120))
	}
	return dur, ""
}
