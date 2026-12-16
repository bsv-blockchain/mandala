package main

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// recorder holds every phase of one run, in start order.
type recorder struct {
	mu     sync.Mutex
	order  []string
	phases map[string]*phase
}

func newRecorder() *recorder { return &recorder{phases: map[string]*phase{}} }

func (r *recorder) phase(name string) *phase {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := &phase{name: name, start: time.Now(), errors: map[string]int{}}
	r.order = append(r.order, name)
	r.phases[name] = p
	return p
}

// phase collects one phase's submits: latency, outcome and BEEF size per request, and completions per second.
type phase struct {
	name  string
	start time.Time
	end   time.Time

	mu        sync.Mutex
	lat       []time.Duration // successful submits only
	errors    map[string]int
	failed    int
	beefBytes int64
	beefMax   int
	perSecond []int
}

func (p *phase) add(d time.Duration, errClass string, beefLen int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sec := int(time.Since(p.start) / time.Second)
	for len(p.perSecond) <= sec {
		p.perSecond = append(p.perSecond, 0)
	}
	if errClass != "" {
		p.failed++
		p.errors[errClass]++
		return
	}
	p.perSecond[sec]++
	p.lat = append(p.lat, d)
	p.beefBytes += int64(beefLen)
	p.beefMax = max(p.beefMax, beefLen)
}

func (p *phase) finish() {
	p.mu.Lock()
	p.end = time.Now()
	p.mu.Unlock()
}

// PhaseReport is one phase in the JSON report.
type PhaseReport struct {
	OK         int            `json:"ok"`
	Failed     int            `json:"failed"`
	Errors     map[string]int `json:"errors,omitempty"`
	ElapsedSec float64        `json:"elapsedSec"`
	TPS        float64        `json:"tps"`
	LatencyMs  Latency        `json:"latencyMs"`
	BeefAvg    float64        `json:"beefBytesAvg"`
	BeefMax    int            `json:"beefBytesMax"`
	PerSecond  []int          `json:"perSecond,omitempty"`
}

// Latency is a set of percentiles in milliseconds.
type Latency struct {
	Mean float64 `json:"mean"`
	P50  float64 `json:"p50"`
	P90  float64 `json:"p90"`
	P99  float64 `json:"p99"`
	Max  float64 `json:"max"`
}

func (p *phase) report() PhaseReport {
	p.mu.Lock()
	defer p.mu.Unlock()
	end := p.end
	if end.IsZero() {
		end = time.Now()
	}
	el := end.Sub(p.start).Seconds()
	r := PhaseReport{OK: len(p.lat), Failed: p.failed, Errors: p.errors, ElapsedSec: el, BeefMax: p.beefMax, PerSecond: p.perSecond}
	if len(p.errors) == 0 {
		r.Errors = nil
	}
	if el > 0 {
		r.TPS = float64(len(p.lat)) / el
	}
	if len(p.lat) > 0 {
		r.BeefAvg = float64(p.beefBytes) / float64(len(p.lat))
		r.LatencyMs = latencyOf(p.lat)
	}
	return r
}

func latencyOf(ds []time.Duration) Latency {
	s := slices.Clone(ds)
	slices.Sort(s)
	ms := func(d time.Duration) float64 { return math.Round(float64(d)/1e4) / 100 }
	pct := func(q float64) time.Duration { return s[min(len(s)-1, int(math.Ceil(q*float64(len(s))))-1)] }
	var sum time.Duration
	for _, d := range s {
		sum += d
	}
	return Latency{Mean: ms(sum / time.Duration(len(s))), P50: ms(pct(0.50)), P90: ms(pct(0.90)), P99: ms(pct(0.99)), Max: ms(s[len(s)-1])}
}

// summary is the human-readable table of every phase.
func (r *Report) summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "shape=%s chain=%s workers=%d txs/worker=%d tokens=%d arcadeLatency=%s build=%.2fms/tx\n",
		r.Config.Shape, r.Config.Chain, r.Config.Workers, r.Config.TxsPerWorker, r.Config.Tokens, r.Config.ArcadeLatency, r.BuildMsPerTx)
	fmt.Fprintf(&b, "%-11s %7s %6s %8s %9s %8s %8s %8s %8s %9s\n", "phase", "ok", "fail", "tps", "mean ms", "p50", "p90", "p99", "max", "beef avg")
	for _, name := range r.PhaseOrder {
		p := r.Phases[name]
		fmt.Fprintf(&b, "%-11s %7d %6d %8.1f %9.2f %8.2f %8.2f %8.2f %8.2f %9.0f\n", name, p.OK, p.Failed, p.TPS,
			p.LatencyMs.Mean, p.LatencyMs.P50, p.LatencyMs.P90, p.LatencyMs.P99, p.LatencyMs.Max, p.BeefAvg)
		keys := make([]string, 0, len(p.Errors))
		for k := range p.Errors {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "    %5d × %s\n", p.Errors[k], k)
		}
	}
	if r.Mongo != nil {
		fmt.Fprintf(&b, "mongo per admitted transfer: %s\n", r.Mongo.perTxLine())
	}
	if len(r.MongoOps) > 0 {
		fmt.Fprintf(&b, "mongo ops per admitted transfer, by shape:\n")
		for _, o := range r.MongoOps {
			fmt.Fprintf(&b, "  %5.2f  %-26s %-18s docs=%-5.1f keys=%-5.1f %s %s\n", o.PerTx, o.Coll, o.Op, o.DocsExamined, o.KeysExamined, o.PlanSummary, truncate(o.Shape, 160))
		}
	}
	if x := r.Resources; x != nil {
		fmt.Fprintf(&b, "server cost per transfer (transfer phase only): overlay %.2f ms CPU (%.1f cores avg), mongo %.2f ms CPU (%.1f cores avg), mongo disk writes %.1f KiB\n",
			x.OverlayCPUMsPerTx, x.OverlayCoresAverage, x.MongoCPUMsPerTx, x.MongoCoresAverage, x.MongoWriteKiBPerTx)
	}
	if r.Arcade != nil {
		fmt.Fprintf(&b, "arcade: %d broadcasts, %d header lookups\n", r.Arcade.Broadcasts, r.Arcade.HeaderLookups)
	}
	return b.String()
}
