package mandala

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// planStages lists every "stage" of an explain's winning plan with its index name ("" for none), depth first. It walks
// the whole document, so it reads the classic (inputStage/inputStages) and the SBE (queryPlan) layouts alike.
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

// winningPlan runs explain (queryPlanner) of cmd and returns its winning plan's stages. For an aggregate the plan
// sits under stages[0].$cursor on some servers, so the whole explain output is walked minus rejectedPlans.
func winningPlan(t *testing.T, db *mongo.Database, cmd bson.D) []string {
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
			switch e.Key() {
			case "rejectedPlans":
				continue
			case "winningPlan":
				stages = append(stages, planStages(e.Value())...)
			default:
				switch e.Value().Type {
				case bson.TypeEmbeddedDocument:
					walk(e.Value().Document())
				case bson.TypeArray:
					vals, _ := e.Value().Array().Values()
					for _, v := range vals {
						if v.Type == bson.TypeEmbeddedDocument {
							walk(v.Document())
						}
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

// requireIndexServed: the plan scans index (IXSCAN on it) and has no in-memory SORT and no COLLSCAN.
func requireIndexServed(t *testing.T, what string, stages []string, index string) {
	t.Helper()
	joined := strings.Join(stages, " ")
	if !strings.Contains(joined, "IXSCAN:"+index) {
		t.Fatalf("%s: plan %v does not scan index %s", what, stages, index)
	}
	for _, s := range stages {
		if strings.HasPrefix(s, "SORT:") || strings.HasPrefix(s, "COLLSCAN:") {
			t.Fatalf("%s: plan %v has a %s stage", what, stages, s)
		}
	}
}

func findCmd(coll string, filter, sort bson.D, skip, limit int64) bson.D {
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

// seedTokenRows stores n value rows of tokenID over n/2 txids, so the planner has data to choose on.
func seedTokenRows(t *testing.T, s *Store, tokenID string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		txid := strings.Repeat(fmt.Sprintf("%02x", i/2+1), 32)
		if _, err := s.StoreTokenIfAbsent(context.Background(), stToken(txid, uint32(i%2), tokenID, amt(1), stKeyA)); err != nil {
			t.Fatal(err)
		}
	}
}

const tokenRowsIndex = "tokenId_1_txid_1_outputIndex_1"

// P3: every page over a token's value rows is served by {tokenId, txid, outputIndex}: no in-memory sort, so a page
// costs its size (plus, for the /lookup skip, the skipped index keys), not a sort of every row of the token.
func TestTokenRowPagesAreIndexServed(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t)
	tok, other := stHex(0xaa)+"_0", stHex(0xbb)+"_0"
	seedTokenRows(t, s, tok, 20)
	seedTokenRows(t, s, other, 4)

	// FindTokensByTokenID, with and without evicted outpoints, with the /lookup skip.
	base, err := s.liveTokenFilter(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	requireIndexServed(t, "FindTokensByTokenID", winningPlan(t, db, findCmd(TokensCollection, base, tokenRowsSort, 5, 10)), tokenRowsIndex)
	st := DefaultAssetState(tok, nil)
	st.EvictedOutpoints = []string{stHex(1) + ".0", stHex(2) + ".1"}
	if err := s.PutAssetState(ctx, st); err != nil {
		t.Fatal(err)
	}
	evicted, err := s.liveTokenFilter(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	requireIndexServed(t, "FindTokensByTokenID minus evicted", winningPlan(t, db, findCmd(TokensCollection, evicted, tokenRowsSort, 5, 10)), tokenRowsIndex)

	// ListTokenRowsByTokenID: the keyset page after an outpoint.
	after := &Outpoint{Txid: stHex(3), OutputIndex: 0}
	requireIndexServed(t, "ListTokenRowsByTokenID", winningPlan(t, db, findCmd(TokensCollection, tokenRowsAfter(bson.D{{Key: "tokenId", Value: tok}}, after), tokenRowsSort, 0, 4)), tokenRowsIndex)
}

// The keyset page: strictly after the cursor, in (txid, outputIndex) order, the cursor's own later siblings
// included, nothing of another token; nil starts at the beginning.
func TestListTokenRowsByTokenIDPagesByKeyset(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)
	tok, other := stHex(0xaa)+"_0", stHex(0xbb)+"_0"
	for _, r := range []TokenRecord{
		stToken(stHex(2), 0, tok, amt(1), stKeyA),
		stToken(stHex(1), 1, tok, amt(2), stKeyA),
		stToken(stHex(1), 0, tok, amt(3), stKeyA),
		stToken(stHex(1), 2, tok, amt(3), stKeyA),
		stToken(stHex(3), 0, tok, amt(4), stKeyA),
		stToken(stHex(4), 0, other, amt(5), stKeyA),
	} {
		if _, err := s.StoreTokenIfAbsent(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	st := DefaultAssetState(tok, nil)
	st.EvictedOutpoints = []string{stHex(1) + ".1"} // listed all the same: the sweep must see a dead evicted row
	if err := s.PutAssetState(ctx, st); err != nil {
		t.Fatal(err)
	}
	var got []string
	var after *Outpoint
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("the keyset did not advance")
		}
		page, err := s.ListTokenRowsByTokenID(ctx, tok, 2, after)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page {
			got = append(got, fmt.Sprintf("%s.%d", r.Txid[:2], r.OutputIndex))
		}
		if len(page) < 2 {
			break
		}
		last := page[len(page)-1]
		after = &Outpoint{Txid: last.Txid, OutputIndex: last.OutputIndex}
	}
	if strings.Join(got, ",") != "01.0,01.1,01.2,02.0,03.0" {
		t.Fatalf("keyset pages = %v", got)
	}
	all, err := s.ListTokenRowsByTokenID(ctx, tok, 0, nil)
	if err != nil || len(all) != 5 {
		t.Fatalf("limit 0 = %d rows, %v; want all 5", len(all), err)
	}
}
