package mandala

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/sirdeggen/mandala/overlay-go/internal/amount"
)

// P8: /admin/admin-summary is one aggregate over the token's history rows: Σ positive delta, Σ |negative delta|,
// row count (a token's history holds one row per (txid, outputIndex): the unique index). Exact past 2^64; a total
// beyond the storage range is an error.
func TestSummarizeAdminHistoryAggregates(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t)
	tok, other, empty := stHex(0xaa)+"_0", stHex(0xbb)+"_0", stHex(0xcc)+"_0"
	for i, e := range []AdminHistoryEntry{
		stHistory(tok, stHex(1), 0, "issue", 1, 0, 1),
		stHistory(tok, stHex(2), 0, "redeem", 2, 0, 2),
		stHistory(tok, stHex(3), 0, "pause", 3, 0, 3),
		stHistory(tok, stHex(4), 0, "reissue", 4, 0, 4),
		stHistory(tok, stHex(5), 0, "issue", 5, 0, 5),
		stHistory(other, stHex(6), 0, "issue", 6, 0, 6),
	} {
		e.Delta = []Amount{amount.FromUint64(math.MaxUint64), amt(-200), amt(0), amt(50), amount.FromUint64(math.MaxUint64), amt(9)}[i]
		if _, err := s.AppendAdminHistory(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.SummarizeAdminHistory(ctx, tok)
	if err != nil || got.TotalIssued.String() != "36893488147419103280" || got.TotalRedeemed.String() != "200" || got.ActionCount != 5 {
		t.Fatalf("summary = %+v, %v", got, err)
	}
	if got, err := s.SummarizeAdminHistory(ctx, empty); err != nil || !got.TotalIssued.IsZero() || !got.TotalRedeemed.IsZero() || got.ActionCount != 0 {
		t.Fatalf("no history = %+v, %v", got, err)
	}
	max, _ := amount.FromBig(amount.MaxStorable())
	for i, d := range []Amount{max, amt(1)} {
		e := stHistory(empty, stHex(byte(0x10+i)), 0, "issue", 1, int64(i), int64(10+i))
		e.Delta = d
		if _, err := s.AppendAdminHistory(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.SummarizeAdminHistory(ctx, empty); err == nil {
		t.Fatalf("a total beyond 10^34-1 = %+v, want an error", got)
	}
	plan := winningPlan(t, db, bson.D{{Key: "aggregate", Value: AdminHistoryCollection}, {Key: "pipeline", Value: adminSummaryPipeline(tok)}, {Key: "cursor", Value: bson.D{}}})
	if !strings.Contains(strings.Join(plan, " "), "IXSCAN:tokenId_1") || strings.Contains(strings.Join(plan, " "), "COLLSCAN") {
		t.Fatalf("summary plan %v: want an IXSCAN of a tokenId index", plan)
	}
}

// Review P2-4: a history row whose delta is not a Decimal128 (old-format data: a double, an int, a string, or no
// delta) fails the summary, as the per-row decode did, instead of being summed or counted as 0.
func TestSummarizeAdminHistoryFailsOnANonDecimalDelta(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t)
	for i, bad := range []any{float64(5), int32(5), int64(5), "5", nil} {
		tok := stHex(byte(0xa0+i)) + "_0"
		if _, err := s.AppendAdminHistory(ctx, stHistory(tok, stHex(1), 0, "issue", 1, 0, 1)); err != nil {
			t.Fatal(err)
		}
		e := stHistory(tok, stHex(2), 0, "issue", 1, 0, 2)
		if _, err := s.AppendAdminHistory(ctx, e); err != nil {
			t.Fatal(err)
		}
		update := bson.D{{Key: "$set", Value: bson.D{{Key: "delta", Value: bad}}}}
		if bad == nil {
			update = bson.D{{Key: "$unset", Value: bson.D{{Key: "delta", Value: ""}}}}
		}
		if _, err := db.Collection(AdminHistoryCollection).UpdateOne(ctx, bson.D{{Key: "tokenId", Value: tok}, {Key: "txid", Value: stHex(2)}}, update); err != nil {
			t.Fatal(err)
		}
		if got, err := s.SummarizeAdminHistory(ctx, tok); err == nil {
			t.Errorf("delta %T(%v): summary = %+v, want an error", bad, bad, got)
		}
	}
}

// The full-history route streams the rows in fold order from a cursor; a callback error stops the walk.
func TestEachAdminHistoryWalksInFoldOrder(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t)
	tok := stHex(0xaa) + "_0"
	for _, e := range []AdminHistoryEntry{
		stHistory(tok, stHex(3), 0, "pause", 9, 0, 3),
		stHistory(tok, stHex(1), 0, "issue", 1, 2, 1),
		stHistory(tok, stHex(2), 0, "unpause", 1, 2, 2),
		stHistory(stHex(0xbb)+"_0", stHex(4), 0, "issue", 1, 0, 4),
	} {
		if _, err := s.AppendAdminHistory(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	want, err := s.FindAdminHistory(ctx, tok, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []AdminHistoryEntry
	if err := s.EachAdminHistory(ctx, tok, func(e AdminHistoryEntry) error { got = append(got, e); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !sameJSON(got, want) {
		t.Fatalf("walk = %+v, want %+v", got, want)
	}
	stop := errors.New("stop")
	n := 0
	if err := s.EachAdminHistory(ctx, tok, func(AdminHistoryEntry) error { n++; return stop }); !errors.Is(err, stop) || n != 1 {
		t.Fatalf("stop = %v after %d rows", err, n)
	}
	requireIndexServed(t, "EachAdminHistory", winningPlan(t, db, findCmd(AdminHistoryCollection, bson.D{{Key: "tokenId", Value: tok}}, adminFoldSort, 0, 0)), "tokenId_1_height_1_offset_1_admitSeq_1")
}
