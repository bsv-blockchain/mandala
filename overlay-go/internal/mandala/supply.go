package mandala

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/sirdeggen/mandala/overlay-go/internal/amount"
)

// SupplyCollection holds the per-token supply counter: the sum of amount over every mandalaTokens row of the token,
// evicted (reissued) outpoints included, split over supplyShards documents keyed (tokenId, shard). Every row write
// adjusts it (StoreTokenIfAbsent and RepairOwnerRow on insert, TakeToken on delete), so a mint's storage-range check
// reads a few small documents instead of streaming every holder's row. The shard is the row's txid, so a
// transaction's rows share one document and concurrent submits of one token spread over the shards instead of
// serializing on one hot document.
//
// The counter and its row are two writes, like the balances: the insert or delete that wins is the one that adjusts,
// so concurrency never counts a row twice, but a crash or fault between the two leaves drift. RebuildSupply heals it:
// boot runs it once for a store that predates the counter (EnsureSupplyCounters), and every owner-index maintenance
// run (wiring.OwnerIndexMaintenance, after RebuildBalances) runs RebuildSupplyIn, one token's exclusive section at a time.
const SupplyCollection = "mandalaSupply"

const (
	supplyShards = 16
	// supplyBuiltID marks, in mandalaCounters, that the counters have been built from the rows once.
	supplyBuiltID = "supplyCountersBuilt"
)

// supplyShard spreads txids (uniform hex) over the shards by their last digit.
func supplyShard(txid string) int {
	if txid == "" {
		return 0
	}
	v, err := strconv.ParseUint(txid[len(txid)-1:], 16, 8)
	if err != nil {
		return 0
	}
	return int(v) % supplyShards
}

// adjustSupply adds delta to the token's counter shard of txid ($inc of a Decimal128, upsert).
func (s *Store) adjustSupply(ctx context.Context, tokenID, txid string, delta Amount) error {
	_, err := s.supply.UpdateOne(ctx, bson.D{{Key: "tokenId", Value: tokenID}, {Key: "shard", Value: supplyShard(txid)}},
		bson.D{{Key: "$inc", Value: bson.D{{Key: "supply", Value: delta}}}}, options.UpdateOne().SetUpsert(true))
	return err
}

// evictedRowsFilter selects the token's rows at its evicted outpoints (malformed entries ignored, txid lowercased, as
// liveTokenFilter leaves them out); ok=false when no entry names an outpoint.
func evictedRowsFilter(tokenID string, evicted []string) (bson.D, bool) {
	or := bson.A{}
	for _, op := range evicted {
		m := storeOutpointText.FindStringSubmatch(op)
		if m == nil {
			continue
		}
		vout, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil {
			continue
		}
		or = append(or, bson.D{{Key: "txid", Value: strings.ToLower(m[1])}, {Key: "outputIndex", Value: vout}})
	}
	if len(or) == 0 {
		return nil, false
	}
	return bson.D{{Key: "tokenId", Value: tokenID}, {Key: "$or", Value: or}}, true
}

// sumAmounts sums the amount of every document cur yields, exactly. An amount that is not a Decimal128 (an old-format
// store, or a rounded $inc) fails the read.
func sumAmounts(ctx context.Context, cur *mongo.Cursor, err error, field string) (*big.Int, error) {
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	sum := new(big.Int)
	for cur.Next(ctx) {
		raw := cur.Current.Lookup(field)
		var a Amount
		if err := a.UnmarshalBSONValue(byte(raw.Type), raw.Value); err != nil {
			return nil, err
		}
		sum.Add(sum, a.Big())
	}
	return sum, cur.Err()
}

// CirculatingSupply is the token's live supply exactly: its counter (every row) minus the rows at its evicted
// outpoints (a reissued coin keeps its row but left the supply). It reads the counter shards and one row per
// reissue, never the token's holders. It equals the sum over FindTokensByTokenID's rows.
func (s *Store) CirculatingSupply(ctx context.Context, tokenID string) (*big.Int, error) {
	cur, err := s.supply.Find(ctx, bson.D{{Key: "tokenId", Value: tokenID}}, options.Find().SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "supply", Value: 1}}))
	total, err := sumAmounts(ctx, cur, err, "supply")
	if err != nil {
		return nil, err
	}
	evicted, err := s.evictedOutpoints(ctx, tokenID)
	if err != nil {
		return nil, err
	}
	if filter, ok := evictedRowsFilter(tokenID, evicted); ok {
		cur, err := s.tokens.Find(ctx, filter, options.Find().SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "amount", Value: 1}}))
		out, err := sumAmounts(ctx, cur, err, "amount")
		if err != nil {
			return nil, err
		}
		total.Sub(total, out)
	}
	return total, nil
}

// SupplyRebuild is what one RebuildSupply run did.
type SupplyRebuild struct {
	Changed int      // tokens whose counter was rewritten
	Unsafe  []string // sorted token ids whose row sum exceeds amount.MaxStorable (10^34-1); their counters are poisoned
}

// supplyPoison is the counter of a token whose row sum is beyond the storage range: a NaN stays NaN under every $inc
// and never decodes, so CirculatingSupply fails closed for that token (a mint is refused) until a rebuild finds the
// rows back in range.
var supplyPoison, _ = bson.ParseDecimal128("NaN")

// RebuildSupply recomputes every token's counter from mandalaTokens: shard 0 holds the token's row sum and its
// other shards are removed; a token with counter documents and no rows reads 0. A token whose counter already sums
// to its rows is not rewritten. A sum beyond the storage range never fails the run: the token's counter is poisoned
// (supplyPoison) and listed in Unsafe. A row whose amount does not decode fails the run.
//
// It reads every row and then writes, so the caller must exclude every row writer: boot, before the listener. The
// owner-index maintenance runs RebuildSupplyIn instead, which locks one token at a time.
func (s *Store) RebuildSupply(ctx context.Context) (SupplyRebuild, error) {
	return s.RebuildSupplyIn(ctx, nil)
}

// RebuildSupplyIn is RebuildSupply beside live submits (finding P1). The scan of every row and counter runs with no
// lock and only nominates the tokens whose counter differs from their rows; each of those is then summed again and
// rewritten inside exclusive(tokenID), its topic's exclusive section, where no writer of its rows or counter runs. A
// token that a writer merely had in flight during the scan reads equal on the re-sum and is left as it is. A nil
// exclusive rewrites from the scan with no lock: the caller excludes every writer.
func (s *Store) RebuildSupplyIn(ctx context.Context, exclusive func(tokenID string) Section) (SupplyRebuild, error) {
	res := SupplyRebuild{Unsafe: []string{}}
	want, have, err := s.supplySums(ctx, bson.D{})
	if err != nil {
		return res, err
	}
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if exclusive == nil {
			if err := s.rewriteSupply(ctx, id, want[id], have, &res); err != nil {
				return res, err
			}
			continue
		}
		if _, err := amount.FromBig(want[id]); err == nil {
			if h, ok := have[id]; ok && h != nil && h.Cmp(want[id]) == 0 {
				continue // in step at the scan: no lock taken
			}
		}
		if err := exclusive(id)(ctx, func(ctx context.Context) error {
			w, h, err := s.supplySums(ctx, bson.D{{Key: "tokenId", Value: id}})
			if err != nil {
				return err
			}
			return s.rewriteSupply(ctx, id, w[id], h, &res)
		}); err != nil {
			return res, err
		}
	}
	slices.Sort(res.Unsafe)
	return res, nil
}

// supplySums sums the rows (want) and the counter shards (have) of the tokens filter selects. Every token with a
// counter and no rows is in want with 0. A shard that does not decode (a rounded $inc) leaves its token's have nil, a
// mismatch, so the token is rewritten.
func (s *Store) supplySums(ctx context.Context, filter bson.D) (want, have map[string]*big.Int, err error) {
	want, have = map[string]*big.Int{}, map[string]*big.Int{}
	cur, err := s.tokens.Find(ctx, filter, options.Find().SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "tokenId", Value: 1}, {Key: "amount", Value: 1}}))
	if err != nil {
		return nil, nil, err
	}
	if err := sumByToken(ctx, cur, "amount", want); err != nil {
		return nil, nil, err
	}
	cur, err = s.supply.Find(ctx, filter, options.Find().SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "tokenId", Value: 1}, {Key: "supply", Value: 1}}))
	if err != nil {
		return nil, nil, err
	}
	if err := sumByToken(ctx, cur, "supply", have); err != nil && !errors.Is(err, errUndecodable) {
		return nil, nil, err
	}
	for id := range have {
		if _, ok := want[id]; !ok {
			want[id] = new(big.Int)
		}
	}
	return want, have, nil
}

// rewriteSupply writes id's counter from its row sum want, unless have already holds it, and records the outcome.
func (s *Store) rewriteSupply(ctx context.Context, id string, want *big.Int, have map[string]*big.Int, res *SupplyRebuild) error {
	if want == nil {
		want = new(big.Int)
	}
	var counter any
	if sum, err := amount.FromBig(want); err != nil {
		res.Unsafe = append(res.Unsafe, id)
		counter = supplyPoison
	} else if h, ok := have[id]; ok && h != nil && h.Cmp(want) == 0 {
		return nil
	} else {
		counter = sum
		res.Changed++
	}
	if err := storeUpsertSet(ctx, s.supply, bson.D{{Key: "tokenId", Value: id}, {Key: "shard", Value: 0}}, bson.D{{Key: "supply", Value: counter}}); err != nil {
		return err
	}
	_, err := s.supply.DeleteMany(ctx, bson.D{{Key: "tokenId", Value: id}, {Key: "shard", Value: bson.D{{Key: "$ne", Value: 0}}}})
	return err
}

var errUndecodable = errors.New("undecodable amount")

// sumByToken adds field of every document to sums[tokenId]. A field that does not decode sets sums[tokenId] to nil
// (unknown) and is reported as errUndecodable once the cursor is drained.
func sumByToken(ctx context.Context, cur *mongo.Cursor, field string, sums map[string]*big.Int) error {
	defer cur.Close(ctx)
	bad := false
	for cur.Next(ctx) {
		id, _ := cur.Current.Lookup("tokenId").StringValueOK()
		raw := cur.Current.Lookup(field)
		var a Amount
		if err := a.UnmarshalBSONValue(byte(raw.Type), raw.Value); err != nil {
			if field == "amount" {
				return err // a row that does not decode fails the run, as it fails CirculatingSupply
			}
			sums[id], bad = nil, true
			continue
		}
		if sum, ok := sums[id]; !ok {
			sums[id] = a.Big()
		} else if sum != nil {
			sum.Add(sum, a.Big())
		}
	}
	if err := cur.Err(); err != nil {
		return err
	}
	if bad {
		return errUndecodable
	}
	return nil
}

// EnsureSupplyCounters builds the counters from the rows once: when mandalaCounters has no built marker (a store
// written before the counter) it runs RebuildSupply and then sets the marker, unless a token came out Unsafe (its
// counter is poisoned, so its mints fail closed): then the marker stays unset and the next boot rebuilds again. built
// reports whether it rebuilt. Boot
// calls it before the listener and without the maintenance gate, so no row writer of this process runs beside the
// rebuild. That holds only with one overlay process per database: a second process submitting against the same
// database while this one boots could move a counter the rebuild then overwrites (the next maintenance run heals it).
func (s *Store) EnsureSupplyCounters(ctx context.Context) (bool, error) {
	n, err := s.counters.CountDocuments(ctx, bson.D{{Key: "_id", Value: supplyBuiltID}})
	if err != nil || n > 0 {
		return false, err
	}
	res, err := s.RebuildSupply(ctx)
	if err != nil {
		return false, err
	}
	if len(res.Unsafe) > 0 {
		return true, nil
	}
	return true, storeUpsertSet(ctx, s.counters, bson.D{{Key: "_id", Value: supplyBuiltID}}, bson.D{{Key: "built", Value: true}})
}
