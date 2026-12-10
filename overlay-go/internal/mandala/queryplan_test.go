package mandala

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

func winningPlan(t *testing.T, db *mongo.Database, cmd bson.D) []string {
	return testmongo.WinningPlan(t, db, cmd)
}

func requireIndexServed(t *testing.T, what string, stages []string, index string) {
	t.Helper()
	testmongo.RequireIndexServed(t, what, stages, index)
}

var findCmd = testmongo.FindCmd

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

// P8: the color-* admission read is one $in over the unique txid index, reading txid and evictedAt only.
func TestLiveAdmissionsIsOneIndexedRead(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t)
	for i, evicted := range []string{"", "2026-10-22T00:00:00.000Z"} {
		doc := bson.D{{Key: "txid", Value: stHex(byte(i + 1))}}
		if evicted != "" {
			doc = append(doc, bson.E{Key: "evictedAt", Value: evicted})
		}
		if _, err := db.Collection(AdmissionsCollection).InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.LiveAdmissions(ctx, []string{stHex(1), stHex(2), stHex(3)})
	if err != nil || fmt.Sprint(got) != fmt.Sprint(map[string]bool{stHex(1): true, stHex(2): false}) {
		t.Fatalf("LiveAdmissions = %v, %v", got, err)
	}
	requireIndexServed(t, "LiveAdmissions", winningPlan(t, db, findCmd(AdmissionsCollection, liveAdmissionsFilter([]string{stHex(1), stHex(2)}), nil, 0, 0)), "txid_1")
}
