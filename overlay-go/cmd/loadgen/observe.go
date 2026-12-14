package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type profileReport struct {
	Dir           string    `json:"dir"`
	Files         []string  `json:"files"`
	Errors        []string  `json:"errors,omitempty"`
	WindowStart   time.Time `json:"windowStart"`
	WindowEnd     time.Time `json:"windowEnd"`
	WindowCovered bool      `json:"windowCovered"` // false: the transfer phase ended inside the window (idle time profiled)
}

// captureProfiles waits cfg.ProfileDelay, then fetches CPU, mutex, block and allocs delta profiles over the same
// cfg.ProfileSeconds window, one goroutine snapshot per second (a wall-clock view of where requests wait), and an
// optional execution trace.
func captureProfiles(ctx context.Context, cfg config) *profileReport {
	rep := &profileReport{Dir: cfg.ProfileDir}
	if err := os.MkdirAll(cfg.ProfileDir, 0o755); err != nil {
		rep.Errors = append(rep.Errors, err.Error())
		return rep
	}
	select {
	case <-time.After(cfg.ProfileDelay):
	case <-ctx.Done():
		return rep
	}
	sec := cfg.ProfileSeconds
	rep.WindowStart = time.Now()
	client := &http.Client{Timeout: time.Duration(sec+60) * time.Second}
	var mu sync.Mutex
	var wg sync.WaitGroup
	fetch := func(path, file string) {
		defer wg.Done()
		err := func() error {
			resp, err := client.Get(strings.TrimRight(cfg.PprofURL, "/") + path)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				b, _ := io.ReadAll(resp.Body)
				return fmt.Errorf("%s: %d %s", path, resp.StatusCode, truncate(string(b), 200))
			}
			f, err := os.Create(filepath.Join(cfg.ProfileDir, file))
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(f, resp.Body)
			return err
		}()
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			rep.Errors = append(rep.Errors, err.Error())
			return
		}
		rep.Files = append(rep.Files, file)
	}
	for _, p := range []struct{ path, file string }{
		{fmt.Sprintf("/debug/pprof/profile?seconds=%d", sec), "cpu.pb.gz"},
		{fmt.Sprintf("/debug/pprof/mutex?seconds=%d", sec), "mutex.pb.gz"},
		{fmt.Sprintf("/debug/pprof/block?seconds=%d", sec), "block.pb.gz"},
		{fmt.Sprintf("/debug/pprof/allocs?seconds=%d", sec), "allocs.pb.gz"},
	} {
		wg.Add(1)
		go fetch(p.path, p.file)
	}
	if cfg.TraceSeconds > 0 {
		wg.Add(1)
		go fetch(fmt.Sprintf("/debug/pprof/trace?seconds=%d", cfg.TraceSeconds), "trace.out")
	}
	for i := 0; i < sec; i++ {
		wg.Add(1)
		go fetch("/debug/pprof/goroutine", fmt.Sprintf("goroutine-%02d.pb.gz", i))
		time.Sleep(time.Second)
	}
	wg.Wait()
	rep.WindowEnd = rep.WindowStart.Add(time.Duration(sec) * time.Second)
	sort.Strings(rep.Files)
	return rep
}

// mongoSnapshot is serverStatus counters plus the node database's per-collection sizes.
type mongoSnapshot struct {
	counters    map[string]int64
	collections map[string]collStat
}

type collStat struct {
	Count      int64 `json:"count"`
	Size       int64 `json:"size"`
	Storage    int64 `json:"storageSize"`
	IndexBytes int64 `json:"totalIndexSize"`
}

type mongoReport struct {
	PerTx       map[string]float64  `json:"perTx"`       // serverStatus counter deltas per admitted transfer
	Collections map[string]collStat `json:"collections"` // at the end of the transfer phase
	BytesPerTx  float64             `json:"bytesPerTx"`  // growth of data size (all collections) per transfer
	IndexPerTx  float64             `json:"indexBytesPerTx"`
	// per collection, growth per transfer: documents and data bytes
	DocsPerTxBy  map[string]float64 `json:"docsPerTxByCollection"`
	BytesPerTxBy map[string]float64 `json:"bytesPerTxByCollection"`
}

func (m *mongoReport) perTxLine() string {
	keys := make([]string, 0, len(m.PerTx))
	for k := range m.PerTx {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys)+2)
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%.1f", k, m.PerTx[k]))
	}
	parts = append(parts, fmt.Sprintf("dataBytes=%.0f", m.BytesPerTx), fmt.Sprintf("indexBytes=%.0f", m.IndexPerTx))
	return strings.Join(parts, " ")
}

func snapshotMongo(ctx context.Context, uri, node string) (*mongoSnapshot, error) {
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var st bson.Raw
	if err := client.Database("admin").RunCommand(ctx, bson.D{{Key: "serverStatus", Value: 1}}).Decode(&st); err != nil {
		return nil, err
	}
	snap := &mongoSnapshot{counters: map[string]int64{}, collections: map[string]collStat{}}
	addDoc := func(prefix string, path ...string) {
		doc, ok := st.Lookup(path...).DocumentOK()
		if !ok {
			return
		}
		elems, _ := doc.Elements()
		for _, e := range elems {
			if n, ok := rawInt(e.Value()); ok {
				snap.counters[prefix+e.Key()] = n
			}
		}
	}
	addDoc("op.", "opcounters")
	addDoc("doc.", "metrics", "document")
	if n, ok := rawInt(st.Lookup("metrics", "queryExecutor", "scanned")); ok {
		snap.counters["scan.keys"] = n
	}
	if n, ok := rawInt(st.Lookup("metrics", "queryExecutor", "scannedObjects")); ok {
		snap.counters["scan.docs"] = n
	}
	if node != "" {
		db := client.Database(node + "_lookup_services")
		names, err := db.ListCollectionNames(ctx, bson.D{})
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			var cs bson.Raw
			if err := db.RunCommand(ctx, bson.D{{Key: "collStats", Value: n}}).Decode(&cs); err != nil {
				continue
			}
			get := func(k string) int64 { v, _ := rawInt(cs.Lookup(k)); return v }
			snap.collections[n] = collStat{Count: get("count"), Size: get("size"), Storage: get("storageSize"), IndexBytes: get("totalIndexSize")}
		}
	}
	return snap, nil
}

func diffMongo(a, b *mongoSnapshot, txs int) *mongoReport {
	r := &mongoReport{PerTx: map[string]float64{}, Collections: b.collections, DocsPerTxBy: map[string]float64{}, BytesPerTxBy: map[string]float64{}}
	if txs == 0 {
		return r
	}
	for k, v := range b.counters {
		if d := v - a.counters[k]; d != 0 {
			r.PerTx[k] = float64(d) / float64(txs)
		}
	}
	var dSize, dIdx int64
	for n, c := range b.collections {
		dSize += c.Size - a.collections[n].Size
		dIdx += c.IndexBytes - a.collections[n].IndexBytes
		if d := c.Count - a.collections[n].Count; d != 0 {
			r.DocsPerTxBy[n] = float64(d) / float64(txs)
		}
		if d := c.Size - a.collections[n].Size; d != 0 {
			r.BytesPerTxBy[n] = float64(d) / float64(txs)
		}
	}
	r.BytesPerTx = float64(dSize) / float64(txs)
	r.IndexPerTx = float64(dIdx) / float64(txs)
	return r
}

func rawInt(v bson.RawValue) (int64, bool) {
	switch v.Type {
	case bson.TypeInt32:
		return int64(v.Int32()), true
	case bson.TypeInt64:
		return v.Int64(), true
	case bson.TypeDouble:
		return int64(v.Double()), true
	}
	return 0, false
}

// opShape is one kind of Mongo operation seen by the profiler: collection, op and the shape of its filter/update
// (field names and operators, values elided), with its count per admitted transfer.
type opShape struct {
	Coll         string  `json:"coll"`
	Op           string  `json:"op"`
	Shape        string  `json:"shape"`
	Count        int     `json:"count"`
	PerTx        float64 `json:"perTx"`
	MillisAvg    float64 `json:"millisAvg"`
	DocsExamined float64 `json:"docsExaminedAvg"`
	KeysExamined float64 `json:"keysExaminedAvg"`
	PlanSummary  string  `json:"planSummary,omitempty"`
}

// startMongoProfile turns the profiler on (level 2, every op) for the node database with a fresh 512 MiB
// system.profile. Profiling slows Mongo down: use it on a short, dedicated run.
func startMongoProfile(ctx context.Context, uri, node string) error {
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return err
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	db := client.Database(node + "_lookup_services")
	if err := db.RunCommand(ctx, bson.D{{Key: "profile", Value: 0}}).Err(); err != nil {
		return err
	}
	_ = db.Collection("system.profile").Drop(ctx)
	if err := db.CreateCollection(ctx, "system.profile", options.CreateCollection().SetCapped(true).SetSizeInBytes(512<<20)); err != nil {
		return err
	}
	return db.RunCommand(ctx, bson.D{{Key: "profile", Value: 2}}).Err()
}

// collectMongoProfile turns the profiler off and groups what it saw.
func collectMongoProfile(ctx context.Context, uri, node string, txs int) ([]opShape, error) {
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	db := client.Database(node + "_lookup_services")
	if err := db.RunCommand(ctx, bson.D{{Key: "profile", Value: 0}}).Err(); err != nil {
		return nil, err
	}
	// the capped collection drops its oldest entries once full: counts per transfer would then be too low
	var st bson.Raw
	if err := db.RunCommand(ctx, bson.D{{Key: "collStats", Value: "system.profile"}}).Decode(&st); err != nil {
		return nil, err
	}
	size, _ := rawInt(st.Lookup("size"))
	maxSize, _ := rawInt(st.Lookup("maxSize"))
	if maxSize > 0 && size >= maxSize*95/100 {
		return nil, fmt.Errorf("system.profile is full (%d of %d bytes): it dropped ops, so run fewer transfers with -mongo-profile", size, maxSize)
	}
	cur, err := db.Collection("system.profile").Find(ctx, bson.D{})
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	type agg struct {
		opShape
		millis, docs, keys int64
	}
	groups := map[string]*agg{}
	for cur.Next(ctx) {
		d := cur.Current
		ns, _ := d.Lookup("ns").StringValueOK()
		coll := ns[strings.IndexByte(ns, '.')+1:]
		if name := commandName(d); strings.HasPrefix(coll, "system.") || name == "profile" || name == "collStats" || name == "listCollections" {
			continue // the profiler's own and the generator's snapshot commands
		}
		op, _ := d.Lookup("op").StringValueOK()
		shape := opShapeOf(op, d)
		if op == "command" {
			op = "command:" + commandName(d)
		}
		key := coll + "|" + op + "|" + shape
		g := groups[key]
		if g == nil {
			g = &agg{opShape: opShape{Coll: coll, Op: op, Shape: shape}}
			g.PlanSummary, _ = d.Lookup("planSummary").StringValueOK()
			groups[key] = g
		}
		g.Count++
		m, _ := rawInt(d.Lookup("millis"))
		de, _ := rawInt(d.Lookup("docsExamined"))
		ke, _ := rawInt(d.Lookup("keysExamined"))
		g.millis, g.docs, g.keys = g.millis+m, g.docs+de, g.keys+ke
	}
	out := make([]opShape, 0, len(groups))
	for _, g := range groups {
		s := g.opShape
		if txs > 0 {
			s.PerTx = float64(s.Count) / float64(txs)
		}
		s.MillisAvg = float64(g.millis) / float64(s.Count)
		s.DocsExamined = float64(g.docs) / float64(s.Count)
		s.KeysExamined = float64(g.keys) / float64(s.Count)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out, cur.Err()
}

func commandName(d bson.Raw) string {
	cmd, ok := d.Lookup("command").DocumentOK()
	if !ok {
		return ""
	}
	elems, _ := cmd.Elements()
	if len(elems) == 0 {
		return ""
	}
	return elems[0].Key()
}

// opShapeOf is the filter (and update) of a profiled op with values elided.
func opShapeOf(op string, d bson.Raw) string {
	cmd, _ := d.Lookup("command").DocumentOK()
	var parts []string
	for _, k := range []string{"filter", "q", "query", "u", "update", "pipeline", "projection", "sort"} {
		v := cmd.Lookup(k)
		if v.Type == 0 {
			continue
		}
		parts = append(parts, k+"="+shapeOf(v))
	}
	if op == "command" && len(parts) == 0 {
		return commandName(d)
	}
	return strings.Join(parts, " ")
}

func shapeOf(v bson.RawValue) string {
	switch v.Type {
	case bson.TypeEmbeddedDocument:
		doc := v.Document()
		elems, _ := doc.Elements()
		ks := make([]string, 0, len(elems))
		for _, e := range elems {
			ks = append(ks, e.Key()+":"+shapeOf(e.Value()))
		}
		return "{" + strings.Join(ks, ",") + "}"
	case bson.TypeArray:
		vals, _ := v.Array().Values()
		if len(vals) == 0 {
			return "[]"
		}
		// a pipeline or $and/$or keeps every stage; a value list keeps one element's shape
		if vals[0].Type == bson.TypeEmbeddedDocument {
			ss := make([]string, 0, len(vals))
			for _, x := range vals {
				ss = append(ss, shapeOf(x))
			}
			return "[" + strings.Join(ss, ",") + "]"
		}
		return "[" + shapeOf(vals[0]) + "…]"
	default:
		return "?"
	}
}

// resources reads cumulative CPU seconds of the overlay process (/proc/<pid>/stat utime+stime) and of the Mongo
// container (its cgroup cpu.stat), and the container's disk write bytes (cgroup io.stat). Zero when unreadable.
type resources struct {
	overlayCPU, mongoCPU float64
	mongoWrite           float64
}

func readResources(pid int, cgroup string) resources {
	var r resources
	if pid > 0 {
		if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
			// fields after the ")" that ends comm: state is field 3, utime 14, stime 15
			s := string(b)
			if i := strings.LastIndexByte(s, ')'); i >= 0 {
				f := strings.Fields(s[i+1:])
				if len(f) > 13 {
					var ut, st float64
					fmt.Sscan(f[11], &ut)
					fmt.Sscan(f[12], &st)
					r.overlayCPU = (ut + st) / 100 // USER_HZ is 100 on Linux
				}
			}
		}
	}
	if cgroup != "" {
		if b, err := os.ReadFile(filepath.Join(cgroup, "cpu.stat")); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				var usec float64
				if _, err := fmt.Sscanf(line, "usage_usec %f", &usec); err == nil {
					r.mongoCPU = usec / 1e6
				}
			}
		}
		if b, err := os.ReadFile(filepath.Join(cgroup, "io.stat")); err == nil {
			for _, f := range strings.Fields(string(b)) {
				var w float64
				if _, err := fmt.Sscanf(f, "wbytes=%f", &w); err == nil {
					r.mongoWrite += w
				}
			}
		}
	}
	return r
}

// checkCgroup refuses a Mongo cgroup dir without cpu.stat (cgroup v1, another docker cgroup driver): reading it
// would report zero Mongo CPU and disk writes as if measured.
func checkCgroup(dir string) error {
	if dir == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, "cpu.stat")); err != nil {
		return fmt.Errorf("-mongo-cgroup: %w", err)
	}
	return nil
}

// windowCovered: the profile window ended inside the transfer phase. A zero end means no profile was taken.
func windowCovered(end, transferEnd time.Time) bool {
	return !end.IsZero() && !end.After(transferEnd)
}

// ResourceReport is the server cost of the transfer phase, per admitted transfer.
type ResourceReport struct {
	OverlayCPUMsPerTx   float64 `json:"overlayCpuMsPerTx"`
	MongoCPUMsPerTx     float64 `json:"mongoCpuMsPerTx"`
	MongoWriteKiBPerTx  float64 `json:"mongoWriteKiBPerTx"`
	OverlayCoresAverage float64 `json:"overlayCoresAvg"`
	MongoCoresAverage   float64 `json:"mongoCoresAvg"`
}

func diffResources(a, b resources, txs int, seconds float64) *ResourceReport {
	if txs == 0 || seconds == 0 {
		return nil
	}
	n := float64(txs)
	return &ResourceReport{
		OverlayCPUMsPerTx:   (b.overlayCPU - a.overlayCPU) * 1000 / n,
		MongoCPUMsPerTx:     (b.mongoCPU - a.mongoCPU) * 1000 / n,
		MongoWriteKiBPerTx:  (b.mongoWrite - a.mongoWrite) / 1024 / n,
		OverlayCoresAverage: (b.overlayCPU - a.overlayCPU) / seconds,
		MongoCoresAverage:   (b.mongoCPU - a.mongoCPU) / seconds,
	}
}
