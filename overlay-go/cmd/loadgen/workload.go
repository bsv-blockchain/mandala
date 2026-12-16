package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
)

const (
	shapeChain  = "chain"  // each transfer spends the previous one's change: a hot coin, its unmined ancestry grows
	shapeFanout = "fanout" // each transfer spends its own coin from a setup fan-out: many holders, shallow ancestry

	chainMined   = "mined"   // every built tx gets a fake merkle proof: each BEEF is the tx plus two proven parents
	chainUnmined = "unmined" // nothing is ever mined: each BEEF carries the worker's whole chain so far
)

// kitTB lets the mandalatest kit (written against testing.TB) run in a binary: Fatal panics with kitError, which
// build recovers into an error. Only Helper, Fatal and Fatalf are used by the kit.
type kitTB struct{ testing.TB }

type kitError string

func (kitTB) Helper()                   {}
func (kitTB) Fatal(a ...any)            { panic(kitError(fmt.Sprint(a...))) }
func (kitTB) Fatalf(f string, a ...any) { panic(kitError(fmt.Sprintf(f, a...))) }
func (kitTB) Logf(string, ...any)       {}
func (kitTB) Errorf(f string, a ...any) { panic(kitError(fmt.Sprintf(f, a...))) }

func build(fn func(testing.TB) *mandalatest.Built) (b *mandalatest.Built, err error) {
	defer func() {
		if r := recover(); r != nil {
			if ke, ok := r.(kitError); ok {
				err = fmt.Errorf("build: %s", string(ke))
				return
			}
			panic(r)
		}
	}()
	return fn(kitTB{}), nil
}

// fakeHeights hands out block heights far above the kit's funding heights (1000+n), one per mined tx: AtomicBEEF
// refuses two different roots at one height.
var fakeHeights atomic.Uint32

func init() { fakeHeights.Store(5_000_000) }

// mine gives tx a single-leaf merkle proof at a fresh height, as if it had just been mined alone in a block, and
// hands the proof to the mock miner (if any) to deliver at its next block.
func (c config) mine(tx *transaction.Transaction) error {
	isTxid := true
	tx.MerklePath = transaction.NewMerklePath(fakeHeights.Add(1), [][]*transaction.PathElement{{{Offset: 0, Hash: tx.TxID(), Txid: &isTxid}}})
	if c.Mock == nil {
		return nil
	}
	return c.Mock.register(tx) // its block root, for the overlay's SPV; the miner gets the proof on release
}

// settle mines a setup tx right after it is admitted and, when the overlay takes callbacks (CallbackToken), delivers
// its MINED callback at once, before anything spends it: the overlay then stores it as proven, so the transactions
// built on it do not carry an unproven setup chain, and the proof has no descendants to propagate to.
func (c config) settle(tx *transaction.Transaction) error {
	if err := c.mine(tx); err != nil {
		return err
	}
	if c.Mock == nil {
		return nil
	}
	if c.CallbackToken == "" {
		c.Mock.release(tx)
		return nil
	}
	return c.Mock.settle(c.URL, c.CallbackToken, tx, c.cbPhase)
}

func newHolder(name string) mandalatest.Party {
	priv, err := ec.NewPrivateKey()
	if err != nil {
		panic(err)
	}
	return mandalatest.Party{Name: name, Priv: priv, Identity: priv.PubKey().ToDERHex()}
}

// remittance is a fresh 1Color remittance pair: base64 of 16 random bytes each, as the wallet module makes them.
func remittance() *mandalatest.ColorRemittance {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return &mandalatest.ColorRemittance{Prefix: base64.StdEncoding.EncodeToString(b[:16]), Suffix: base64.StdEncoding.EncodeToString(b[16:])}
}

// job is one prepared submit.
type job struct {
	b      *mandalatest.Built
	topics []string
	want   map[string][]uint32 // topic -> outputsToAdmit the STEAK must carry
	body   []byte
}

func newJob(b *mandalatest.Built, want map[string][]uint32) job {
	topics := make([]string, 0, len(want))
	for t := range want {
		topics = append(topics, t)
	}
	slices.Sort(topics)
	return job{b: b, topics: topics, want: want, body: mandalatest.SubmitBody(b)}
}

type submitter struct {
	url    string
	client *http.Client
}

func newSubmitter(url string, conns int) *submitter {
	tr := &http.Transport{MaxIdleConns: conns * 2, MaxIdleConnsPerHost: conns * 2, MaxConnsPerHost: 0, IdleConnTimeout: 90 * time.Second}
	return &submitter{url: url, client: &http.Client{Transport: tr, Timeout: 5 * time.Minute}}
}

// submit POSTs j and checks the STEAK: 200, and per wanted topic the expected outputsToAdmit and an admission
// signature on every tm_color_* topic. It returns a short error class on failure.
func (s *submitter) submit(ctx context.Context, j job) (time.Duration, string) {
	hdr, _ := json.Marshal(j.topics)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url+"/submit", bytes.NewReader(j.body))
	if err != nil {
		return 0, "request: " + err.Error()
	}
	req.Header.Set("X-Topics", string(hdr))
	req.Header.Set("x-includes-off-chain-values", "true")
	req.Header.Set("Content-Type", "application/octet-stream")
	start := time.Now()
	resp, err := s.client.Do(req)
	if err != nil {
		return time.Since(start), "transport: " + err.Error()
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	dur := time.Since(start)
	if err != nil {
		return dur, "read: " + err.Error()
	}
	if resp.StatusCode != http.StatusOK {
		return dur, fmt.Sprintf("%d %s", resp.StatusCode, truncate(string(body), 120))
	}
	var steak map[string]struct {
		OutputsToAdmit     []uint32 `json:"outputsToAdmit"`
		AdmissionSignature string   `json:"admissionSignature"`
	}
	if err := json.Unmarshal(body, &steak); err != nil {
		return dur, "steak: " + truncate(string(body), 120)
	}
	for topic, want := range j.want {
		got, ok := steak[topic]
		if !ok || !slices.Equal(got.OutputsToAdmit, want) {
			return dur, fmt.Sprintf("steak %s outputsToAdmit=%v want %v", short(topic), got.OutputsToAdmit, want)
		}
		if mandala.IsColorTopic(topic) && got.AdmissionSignature == "" {
			return dur, "steak " + short(topic) + ": no admission signature"
		}
	}
	return dur, ""
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func short(topic string) string {
	if len(topic) > 20 {
		return topic[:20] + "…"
	}
	return topic
}

// token is one deployed token and its live authority.
type token struct {
	topic string
	id    string
	auth  *mandalatest.Built // current authority tx; the authority is output 0
}

// worker is one holder with one coin chain: each transfer pays 1 unit to partner and returns the change to holder.
type worker struct {
	tok     *token
	holder  mandalatest.Party
	partner mandalatest.Party
	coin    *mandalatest.Built // tx holding the holder's coin
	vout    uint32
	coins   []coinRef // shape fanout: one coin per transfer
	jobs    []job
}

type coinRef struct {
	b    *mandalatest.Built
	vout uint32
}

const fanoutCoin = 1000

// fanout splits every worker's coin into TxsPerWorker coins of fanoutCoin units, at most FanoutMax per tx (each
// fan-out spends the previous one's change), submitting the fan-outs of different workers in parallel.
func fanout(ctx context.Context, cfg config, s *submitter, workers []*worker, ph *phase) error {
	per := cfg.FanoutMax
	if per <= 0 {
		per = 8
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(workers))
	for _, w := range workers {
		wg.Add(1)
		go func(w *worker) {
			defer wg.Done()
			src, vout := w.coin, w.vout
			for need := cfg.TxsPerWorker; need > 0; {
				k := min(need, per)
				amt := src.Outs[vout].Amount
				outs := make([]mandalatest.Out, 0, k+1)
				want := make([]uint32, 0, k+1)
				for i := 0; i <= k; i++ {
					a := uint64(fanoutCoin)
					if i == k {
						a = amt - uint64(k)*fanoutCoin // change
					}
					outs = append(outs, mandalatest.Out{Owner: w.holder, Prover: w.holder, TokenID: w.tok.id, Amount: a, Color: remittance()})
					want = append(want, uint32(i))
				}
				in := []mandalatest.In{{Src: src, Vout: vout}}
				tx, err := build(func(t testing.TB) *mandalatest.Built {
					return mandalatest.BuildWith(t, in, outs, nil, mandalatest.BuildOptions{OutputsOnlyEnvelope: true})
				})
				if err == nil {
					err = cfg.prepare(tx.Tx)
				}
				if err != nil {
					errs <- err
					return
				}
				dur, e := s.submit(ctx, newJob(tx, map[string][]uint32{w.tok.topic: want}))
				ph.add(dur, e, len(tx.Beef))
				if e != "" {
					errs <- fmt.Errorf("fanout: %s", e)
					return
				}
				if err := cfg.settle(tx.Tx); err != nil {
					errs <- err
					return
				}
				for i := 0; i < k; i++ {
					w.coins = append(w.coins, coinRef{tx, uint32(i)})
				}
				src, vout, need = tx, uint32(k), need-k
			}
			w.coin, w.vout = src, vout
		}(w)
	}
	wg.Wait()
	ph.finish()
	close(errs)
	return <-errs
}

const issueAmount = 1_000_000_000

// setup deploys cfg.Tokens tokens and issues one coin per worker (serial, as the authority chain requires),
// recording both phases in rec.
func setup(ctx context.Context, cfg config, s *submitter, rec *recorder) ([]*token, []*worker, error) {
	issuer := mandalatest.Issuer
	tokens := make([]*token, cfg.Tokens)
	ph := rec.phase("deploy")
	for i := range tokens {
		// A random label makes every run's deploys unique: the kit's funding coins repeat across processes, so a fixed
		// payload would rebuild an earlier run's deploy and its authority would already be spent.
		label := "perf " + remittance().Prefix
		dep, err := build(func(t testing.TB) *mandalatest.Built {
			return mandalatest.DeployWithPayload(t, issuer, mandalatest.DeployPayload(fmt.Sprintf("T%d", i), 2, label))
		})
		if err != nil {
			return nil, nil, err
		}
		tm := mandala.TokenTopicOfTxid(dep.Txid)
		if err := cfg.prepare(dep.Tx); err != nil {
			return nil, nil, err
		}
		dur, e := s.submit(ctx, newJob(dep, map[string][]uint32{mandala.MandalaTopic: {0}, tm: {0}}))
		ph.add(dur, e, len(dep.Beef))
		if e != "" {
			return nil, nil, fmt.Errorf("deploy %d: %s", i, e)
		}
		if err := cfg.settle(dep.Tx); err != nil { // setup txs are always mined so later BEEFs stay small
			return nil, nil, err
		}
		tokens[i] = &token{topic: tm, id: mandalatest.TokenIDOf(dep, 0), auth: dep}
	}
	ph.finish()

	workers := make([]*worker, cfg.Workers)
	ph = rec.phase("issue")
	for i := range workers {
		tok := tokens[i%len(tokens)]
		w := &worker{tok: tok, holder: newHolder(fmt.Sprintf("holder-%d", i)), partner: newHolder(fmt.Sprintf("partner-%d", i))}
		iss, err := issueOnce(ctx, cfg, s, tok, w.holder, ph)
		if err != nil {
			return nil, nil, fmt.Errorf("issue %d: %w", i, err)
		}
		w.coin, w.vout = iss, 1
		workers[i] = w
	}
	ph.finish()
	return tokens, workers, nil
}

// issueOnce spends tok's authority into a new authority plus issueAmount to holder, submits it, and advances tok.
func issueOnce(ctx context.Context, cfg config, s *submitter, tok *token, holder mandalatest.Party, ph *phase) (*mandalatest.Built, error) {
	authVout := uint32(0)
	iss, err := build(func(t testing.TB) *mandalatest.Built {
		return mandalatest.IssueTo(t, tok.auth, authVout, mandalatest.Issuer, holder, issueAmount, remittance())
	})
	if err != nil {
		return nil, err
	}
	if err := cfg.prepare(iss.Tx); err != nil {
		return nil, err
	}
	dur, e := s.submit(ctx, newJob(iss, map[string][]uint32{tok.topic: {0, 1}}))
	ph.add(dur, e, len(iss.Beef))
	if e != "" {
		return nil, fmt.Errorf("%s", e)
	}
	if err := cfg.settle(iss.Tx); err != nil {
		return nil, err
	}
	tok.auth = iss
	return iss, nil
}

// prebuild signs every worker's chain of cfg.TxsPerWorker holder transfers in parallel (the holder-module shape:
// outputs-only envelope, p color derivations). Returns the mean client-side build time per tx.
func prebuild(cfg config, workers []*worker) (time.Duration, error) {
	var total atomic.Int64
	var firstErr error
	var mu sync.Mutex
	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		sem <- struct{}{}
		go func(w *worker) {
			defer wg.Done()
			defer func() { <-sem }()
			src, vout := w.coin, w.vout
			for k := 0; k < cfg.TxsPerWorker; k++ {
				if cfg.Shape == shapeFanout {
					src, vout = w.coins[k].b, w.coins[k].vout
				}
				amt := src.Outs[vout].Amount
				start := time.Now()
				tx, err := build(func(t testing.TB) *mandalatest.Built {
					return mandalatest.BuildWith(t, []mandalatest.In{{Src: src, Vout: vout}}, []mandalatest.Out{
						{Owner: w.partner, Prover: w.holder, TokenID: w.tok.id, Amount: 1, Color: remittance()},
						{Owner: w.holder, Prover: w.holder, TokenID: w.tok.id, Amount: amt - 1, Color: remittance()},
					}, nil, mandalatest.BuildOptions{OutputsOnlyEnvelope: true})
				})
				total.Add(int64(time.Since(start)))
				if err == nil {
					err = cfg.prepare(tx.Tx)
				}
				if err == nil && cfg.Chain == chainMined {
					err = cfg.mine(tx.Tx)
				}
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
				w.jobs = append(w.jobs, newJob(tx, map[string][]uint32{w.tok.topic: {0, 1}}))
				src, vout = tx, 1
			}
			w.coin, w.vout = src, vout
		}(w)
	}
	wg.Wait()
	n := len(workers) * cfg.TxsPerWorker
	if n == 0 {
		return 0, firstErr
	}
	return time.Duration(total.Load() / int64(n)), firstErr
}

// fire runs every worker's chain closed-loop (each worker waits for its previous submit), stopping a worker at its
// first failure (its later txs spend the failed one) and every worker at cfg.Duration when set.
func fire(ctx context.Context, cfg config, s *submitter, workers []*worker, ph *phase) {
	if cfg.Duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.Duration)
		defer cancel()
	}
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		go func(w *worker) {
			defer wg.Done()
			for _, j := range w.jobs {
				if ctx.Err() != nil {
					return
				}
				dur, e := s.submit(ctx, j)
				if e != "" && ctx.Err() != nil {
					return // cut off by the duration, not a server failure
				}
				ph.add(dur, e, len(j.b.Beef))
				if e != "" {
					return
				}
				if cfg.Mock != nil && cfg.Chain == chainMined {
					cfg.Mock.release(j.b.Tx) // admitted: the next block may carry it
				}
			}
		}(w)
	}
	wg.Wait()
	ph.finish()
}
