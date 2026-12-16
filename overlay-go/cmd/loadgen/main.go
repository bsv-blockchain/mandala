// Command loadgen measures the overlay from a user's side: it deploys tokens, issues one coin per worker, signs
// chains of holder transfers (1 input, 2 outputs, the wallet module's outputs-only envelope under p color
// derivations) and submits them closed-loop to POST /submit, counting a transfer as processed when the overlay
// answers 200 with a STEAK that admits both outputs and carries the BRC-207 admission signature.
//
// The overlay under test must trust the kit's issuer and use the kit's overlay key:
//
//	SERVER_PRIVATE_KEY=0a0a…0a (32 bytes of 0x0a)  MANDALA_ISSUER_KEYS='["035ab4689e…f18c30"]'
//
// With -mock-arcade the generator also serves a mock Arcade + Chaintracks; point the overlay's ARCADE_URL at it to
// include broadcast latency and full SPV (one header lookup per BUMP). Without it, run the overlay with no
// ARCADE_URL (scripts-only SPV, no broadcast). See overlay-go/perf/README.md.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
)

type config struct {
	URL          string
	Workers      int
	TxsPerWorker int
	Tokens       int
	Chain        string
	Shape        string // shapeChain or shapeFanout
	FanoutMax    int    // outputs per fan-out tx
	PostIssues   int
	Duration     time.Duration

	Mock          *mockArcade
	ArcadeLatency time.Duration
	// BlockInterval > 0 runs the mock miner: every interval it sends MINED callbacks with merkle paths to the
	// overlay's /arc-ingest for every broadcast tx it holds a proof for (chain=mined), CallbackConcurrency at a time.
	BlockInterval       time.Duration
	CallbackConcurrency int
	// CallbackToken is the overlay's ARCADE_CALLBACK_TOKEN: with it, setup txs are settled (their MINED callback
	// delivered) right after admission.
	CallbackToken string
	cbPhase       *phase

	PprofURL       string
	ProfileDir     string
	ProfileDelay   time.Duration
	ProfileSeconds int
	TraceSeconds   int

	MongoURL     string
	Node         string
	MongoProfile bool // profile every Mongo op of the transfer phase (slow; use a short run)

	OverlayPID  int    // with MongoCgroup: the transfer phase's server CPU and disk writes per transfer
	MongoCgroup string // e.g. /sys/fs/cgroup/system.slice/docker-<id>.scope
}

func (c config) prepare(tx *transaction.Transaction) error {
	if c.Mock == nil {
		return nil
	}
	return c.Mock.register(tx)
}

// Report is the JSON written to -out.
type Report struct {
	Config struct {
		URL           string `json:"url"`
		Workers       int    `json:"workers"`
		TxsPerWorker  int    `json:"txsPerWorker"`
		Tokens        int    `json:"tokens"`
		Chain         string `json:"chain"`
		Shape         string `json:"shape"`
		ArcadeLatency string `json:"arcadeLatency"`
	} `json:"config"`
	BuildMsPerTx float64                `json:"buildMsPerTx"`
	PhaseOrder   []string               `json:"phaseOrder"`
	Phases       map[string]PhaseReport `json:"phases"`
	Mongo        *mongoReport           `json:"mongo,omitempty"`
	Arcade       *struct {
		Broadcasts    int64 `json:"broadcasts"`
		HeaderLookups int64 `json:"headerLookups"`
	} `json:"arcade,omitempty"`
	Profiles *profileReport `json:"profiles,omitempty"`
	MongoOps []opShape      `json:"mongoOps,omitempty"`
	// Resources is the server cost of the transfer phase alone (setup excluded).
	Resources *ResourceReport `json:"resources,omitempty"`
}

func run(ctx context.Context, cfg config) (*Report, error) {
	if cfg.Tokens < 1 {
		cfg.Tokens = 1
	}
	if cfg.Chain == "" {
		cfg.Chain = chainMined
	}
	if cfg.Chain != chainMined && cfg.Chain != chainUnmined {
		return nil, fmt.Errorf("chain must be %q or %q", chainMined, chainUnmined)
	}
	if cfg.Shape == "" {
		cfg.Shape = shapeChain
	}
	if err := checkCgroup(cfg.MongoCgroup); err != nil {
		return nil, err
	}
	if cfg.Shape != shapeChain && cfg.Shape != shapeFanout {
		return nil, fmt.Errorf("shape must be %q or %q", shapeChain, shapeFanout)
	}
	s := newSubmitter(cfg.URL, cfg.Workers)
	rec := newRecorder()
	rep := &Report{Phases: map[string]PhaseReport{}}
	rep.Config.URL, rep.Config.Workers, rep.Config.TxsPerWorker, rep.Config.Tokens, rep.Config.Chain =
		cfg.URL, cfg.Workers, cfg.TxsPerWorker, cfg.Tokens, cfg.Chain
	rep.Config.Shape = cfg.Shape
	rep.Config.ArcadeLatency = "none"
	if cfg.Mock != nil {
		rep.Config.ArcadeLatency = cfg.Mock.latency.String()
	}

	if cfg.Mock != nil && (cfg.CallbackToken != "" || cfg.BlockInterval > 0) {
		cfg.cbPhase = rec.phase("arc-ingest")
		defer cfg.cbPhase.finish()
	}
	if cfg.BlockInterval > 0 {
		if cfg.Mock == nil {
			return nil, fmt.Errorf("block interval needs the mock Arcade")
		}
		if cfg.Chain != chainMined {
			return nil, fmt.Errorf("block interval needs chain=%s: an unmined chain has no proofs to deliver", chainMined)
		}
		cfg.Mock.startMiner(cfg.URL, cfg.BlockInterval, cfg.CallbackConcurrency, cfg.cbPhase)
		defer cfg.Mock.stopMiner()
	}
	tokens, workers, err := setup(ctx, cfg, s, rec)
	if err != nil {
		return nil, err
	}
	log.Printf("setup done: %d token(s), %d coin(s) issued", len(tokens), len(workers))
	if cfg.Shape == shapeFanout {
		if err := fanout(ctx, cfg, s, workers, rec.phase("fanout")); err != nil {
			return nil, err
		}
		log.Printf("fan-out done: %d coin(s) per worker", cfg.TxsPerWorker)
	}

	buildAvg, err := prebuild(cfg, workers)
	if err != nil {
		return nil, err
	}
	rep.BuildMsPerTx = float64(buildAvg) / 1e6
	log.Printf("built %d transfers (%.2f ms/tx client-side)", len(workers)*cfg.TxsPerWorker, rep.BuildMsPerTx)

	var before *mongoSnapshot
	if cfg.MongoURL != "" {
		if before, err = snapshotMongo(ctx, cfg.MongoURL, cfg.Node); err != nil {
			log.Printf("mongo stats off: %v", err)
		}
	}
	if cfg.MongoProfile {
		if err := startMongoProfile(ctx, cfg.MongoURL, cfg.Node); err != nil {
			return nil, fmt.Errorf("mongo profile: %w", err)
		}
	}
	resBefore := readResources(cfg.OverlayPID, cfg.MongoCgroup)
	ph := rec.phase("transfer")
	profDone := make(chan *profileReport, 1)
	if cfg.PprofURL != "" {
		go func() { profDone <- captureProfiles(ctx, cfg) }()
	} else {
		profDone <- nil
	}
	fire(ctx, cfg, s, workers, ph)
	transferEnd := time.Now()
	if cfg.OverlayPID > 0 || cfg.MongoCgroup != "" {
		tr := ph.report()
		rep.Resources = diffResources(resBefore, readResources(cfg.OverlayPID, cfg.MongoCgroup), tr.OK, tr.ElapsedSec)
	}
	if before != nil {
		if after, err := snapshotMongo(ctx, cfg.MongoURL, cfg.Node); err == nil {
			rep.Mongo = diffMongo(before, after, ph.report().OK)
		}
	}
	if cfg.MongoProfile {
		ops, err := collectMongoProfile(ctx, cfg.MongoURL, cfg.Node, ph.report().OK)
		if err != nil {
			return nil, fmt.Errorf("mongo profile: %w", err)
		}
		rep.MongoOps = ops
	}
	if p := <-profDone; p != nil {
		p.WindowCovered = windowCovered(p.WindowEnd, transferEnd)
		rep.Profiles = p
	}

	if cfg.PostIssues > 0 {
		pi := rec.phase("post-issue")
		for i := 0; i < cfg.PostIssues; i++ {
			if _, err := issueOnce(ctx, cfg, s, tokens[0], newHolder(fmt.Sprintf("late-%d", i)), pi); err != nil {
				log.Printf("post-issue %d: %v", i, err)
				break
			}
		}
		pi.finish()
	}

	if cfg.Mock != nil {
		cfg.Mock.stopMiner() // the last block, so arc-ingest is complete in the report
	}
	if cfg.cbPhase != nil {
		cfg.cbPhase.finish()
	}
	for _, name := range rec.order {
		rep.PhaseOrder = append(rep.PhaseOrder, name)
		rep.Phases[name] = rec.phases[name].report()
	}
	if cfg.Mock != nil {
		rep.Arcade = &struct {
			Broadcasts    int64 `json:"broadcasts"`
			HeaderLookups int64 `json:"headerLookups"`
		}{cfg.Mock.Broadcasts(), cfg.Mock.HeaderLookups()}
	}
	return rep, nil
}

func main() {
	var cfg config
	var out, mockAddr string
	flag.StringVar(&cfg.URL, "url", "http://127.0.0.1:8081", "overlay base URL")
	flag.IntVar(&cfg.Workers, "workers", 16, "concurrent holders, each sending its own chain closed-loop")
	flag.IntVar(&cfg.TxsPerWorker, "txs", 50, "transfers per worker")
	flag.IntVar(&cfg.Tokens, "tokens", 1, "tokens to deploy; worker i uses token i%tokens")
	flag.StringVar(&cfg.Chain, "chain", chainMined, "mined: every tx is proven right away (small BEEF); unmined: nothing is mined (BEEF and ancestry grow per tx)")
	flag.StringVar(&cfg.Shape, "shape", shapeChain, "chain: each transfer spends the previous change (a hot coin whose unmined ancestry grows); fanout: each transfer spends its own coin from a setup fan-out (shallow ancestry)")
	flag.IntVar(&cfg.FanoutMax, "fanout-max", 8, "outputs per fan-out tx (shape fanout); a transfer's parent is this fan-out, so keep it holder-sized")
	flag.StringVar(&cfg.CallbackToken, "callback-token", "", "with -mock-arcade: the overlay's ARCADE_CALLBACK_TOKEN; setup txs are then settled (MINED callback) right after admission")
	flag.IntVar(&cfg.PostIssues, "post-issues", 10, "serial issues after the transfer phase (mint latency once history exists)")
	flag.DurationVar(&cfg.Duration, "duration", 0, "stop the transfer phase after this long (0 = run every built tx)")
	flag.StringVar(&mockAddr, "mock-arcade", "", "serve a mock Arcade + Chaintracks on this address (e.g. 127.0.0.1:3099)")
	flag.DurationVar(&cfg.ArcadeLatency, "arcade-latency", 0, "mock Arcade broadcast latency")
	flag.DurationVar(&cfg.BlockInterval, "block-interval", 0, "with -mock-arcade: mine and send MINED callbacks to /arc-ingest this often (0 = never; needs ARCADE_CALLBACK_TOKEN on the overlay)")
	flag.IntVar(&cfg.CallbackConcurrency, "callback-concurrency", 8, "parallel /arc-ingest callbacks per block")
	flag.StringVar(&cfg.PprofURL, "pprof", "", "overlay pprof base URL (e.g. http://127.0.0.1:6060) to profile the transfer phase")
	flag.StringVar(&cfg.ProfileDir, "profile-dir", "profiles", "where profiles are written")
	flag.DurationVar(&cfg.ProfileDelay, "profile-delay", 3*time.Second, "warm-up before profiling starts")
	flag.IntVar(&cfg.ProfileSeconds, "profile-seconds", 15, "profiling window")
	flag.IntVar(&cfg.TraceSeconds, "trace-seconds", 0, "also capture an execution trace this long (0 = off)")
	flag.StringVar(&cfg.MongoURL, "mongo", "", "Mongo URL for serverStatus/dbStats deltas (optional)")
	flag.StringVar(&cfg.Node, "node", "", "the overlay's NODE_NAME (for dbStats)")
	flag.BoolVar(&cfg.MongoProfile, "mongo-profile", false, "with -mongo and -node: profile every Mongo op of the transfer phase and group them by shape (slow: use a short run)")
	flag.IntVar(&cfg.OverlayPID, "overlay-pid", 0, "the overlay's pid: report its CPU per transfer (same host)")
	flag.StringVar(&cfg.MongoCgroup, "mongo-cgroup", "", "the Mongo container's cgroup dir: report its CPU and disk writes per transfer")
	flag.StringVar(&out, "out", "", "write the JSON report here")
	flag.Parse()

	if mandalatest.Overlay.Identity == "" {
		log.Fatal("kit not initialised")
	}
	if mockAddr != "" {
		m, err := startMockArcade(mockAddr, cfg.ArcadeLatency)
		if err != nil {
			log.Fatal(err)
		}
		defer m.Close()
		cfg.Mock = m
		log.Printf("mock Arcade on %s (latency %s)", m.URL(), cfg.ArcadeLatency)
	}
	rep, err := run(context.Background(), cfg)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(rep.summary())
	if out != "" {
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			log.Fatal(err)
		}
		b, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(out, b, 0o644); err != nil {
			log.Fatal(err)
		}
	}
}
