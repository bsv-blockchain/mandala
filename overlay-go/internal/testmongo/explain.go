package testmongo

import (
	"context"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// planStages lists every "stage" under v as "<stage>:<indexName>" ("" for no index), depth first. It walks the
// whole document, so it reads the classic (inputStage/inputStages) and the SBE (queryPlan) layouts alike.
func planStages(v bson.RawValue) []string {
	var out []string
	switch v.Type {
	case bson.TypeEmbeddedDocument:
		doc := v.Document()
		if st, ok := doc.Lookup("stage").StringValueOK(); ok {
			name, _ := doc.Lookup("indexName").StringValueOK()
			out = append(out, st+":"+name)
		}
		elems, _ := doc.Elements()
		for _, e := range elems {
			out = append(out, planStages(e.Value())...)
		}
	case bson.TypeArray:
		vals, _ := v.Array().Values()
		for _, e := range vals {
			out = append(out, planStages(e)...)
		}
	}
	return out
}

// WinningPlan runs explain (queryPlanner) of cmd (a find, an aggregate, ...) and returns the stages of every winning
// plan in its output (an aggregate nests one per cursor stage), rejected plans left out.
func WinningPlan(t testing.TB, db *mongo.Database, cmd bson.D) []string {
	t.Helper()
	var raw bson.Raw
	err := db.RunCommand(context.Background(), bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: "queryPlanner"}}).Decode(&raw)
	if err != nil {
		t.Fatalf("explain %v: %v", cmd, err)
	}
	var stages []string
	var walk func(d bson.Raw)
	walk = func(d bson.Raw) {
		elems, _ := d.Elements()
		for _, e := range elems {
			switch {
			case e.Key() == "rejectedPlans":
			case e.Key() == "winningPlan":
				stages = append(stages, planStages(e.Value())...)
			case e.Value().Type == bson.TypeEmbeddedDocument:
				walk(e.Value().Document())
			case e.Value().Type == bson.TypeArray:
				vals, _ := e.Value().Array().Values()
				for _, v := range vals {
					if v.Type == bson.TypeEmbeddedDocument {
						walk(v.Document())
					}
				}
			}
		}
	}
	walk(raw)
	if len(stages) == 0 {
		t.Fatalf("explain %v: no winning plan in %s", cmd, raw)
	}
	return stages
}

// RequireIndexServed fails unless the plan scans index (an IXSCAN on it) with no in-memory SORT and no COLLSCAN.
func RequireIndexServed(t testing.TB, what string, stages []string, index string) {
	t.Helper()
	if !strings.Contains(strings.Join(stages, " "), "IXSCAN:"+index) {
		t.Fatalf("%s: plan %v does not scan index %s", what, stages, index)
	}
	for _, s := range stages {
		if strings.HasPrefix(s, "SORT:") || strings.HasPrefix(s, "COLLSCAN:") {
			t.Fatalf("%s: plan %v has a %s stage", what, stages, s)
		}
	}
}

// FindCmd is the find command an explain runs: filter, then sort, skip and limit when set.
func FindCmd(coll string, filter, sort bson.D, skip, limit int64) bson.D {
	cmd := bson.D{{Key: "find", Value: coll}, {Key: "filter", Value: filter}}
	if sort != nil {
		cmd = append(cmd, bson.E{Key: "sort", Value: sort})
	}
	if skip > 0 {
		cmd = append(cmd, bson.E{Key: "skip", Value: skip})
	}
	if limit > 0 {
		cmd = append(cmd, bson.E{Key: "limit", Value: limit})
	}
	return cmd
}
