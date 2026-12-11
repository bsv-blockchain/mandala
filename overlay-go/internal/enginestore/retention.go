package enginestore

// Retention (P5, opt-in; wiring runs it when ENGINE_RETENTION_DEPTH is set). Token topics and tm_mandala_kyc retain
// their spent inputs (CoinsToRetain), so every transfer leaves spent output documents — and, through them, the
// spent transaction's BEEF — behind for good. PruneSettled drops a spent output document once its own transaction
// AND the transaction that spent it are both proven at or below a horizon the caller derives from the chain tip,
// and the txid's BEEF with its last output document (refs). "Proven" is the stored root and height (taken only from
// the BUMP a transaction's own BEEF entry names, proofInfo) AND the chain tracker confirming that root at that
// height now: a stored proof the chain no longer has (a reorg) prunes nothing.
//
// What each reader of a pruned document loses, and why that is acceptable:
//   - /admin/activity reads the raw tx of a feed transaction and of its inputs (RawTxHexByTxid). The pruned
//     transaction's raw tx is kept in engineRawTxs before its document goes, so the feed is unchanged.
//   - color-admission / color-spendability (AdmittedOutputState) report the outpoint absent instead of admitted and
//     spent. Spendability is the same answer (not spendable). The lib's receipt reconcile drops an intent whose
//     output reads absent; the output was spent and that spend is deep in the chain, so its recipient had it.
//   - The recovery routes (OutputBeefWhere / OutputBeefBytes) serve chain heads; a pruned output is spent.
//   - SpendStateOf / IsUnspent read a pruned outpoint as live / absent. A spend of it is a double spend of a coin
//     whose spender is mined N blocks deep: the chain refuses it. Eviction and its restore only act on transactions
//     that never settled, which a spender N blocks deep is not (N must exceed any reorg you plan to survive).
//   - AdmittedOutputIndexes (the applied-admission proof /submit and /admin/admission fall back to when a txid has
//     no mandalaAdmissions row, and which /submit then signs and records) still lists pruned vouts: each pruned
//     (topic, vout) is recorded with the kept raw tx, so a fallback record is never a subset.
//   - The engine (deleteUTXODeep, GetUTXOHistory, HandleNewMerkleProof) treats a missing output as gone already.
//
// Kept on purpose: engineAppliedTransactions (the per-topic dupe gate; without it a resubmit of an old transaction
// would be re-admitted and mint phantom coins), a spent output whose spender's height is unknown (a spender that
// admitted no outputs leaves no document to read it from), and every Mandala collection (the owner journal, linkage,
// admissions and admin history each have a reader that breaks without them; see overlay-go/README.md).

import (
	"context"
	"encoding/hex"
	"fmt"
	"log"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// retentionIndexName names the partial (spent-only) index retention pages by; EnsureRetentionIndex builds it.
const retentionIndexName = "retention_spent_blockHeight_id"

// retentionBatch is how many candidates one PruneSettledOutputs call examines inside PruneSettled.
const retentionBatch = 500

// EnsureRetentionIndex builds the index retention pages spent outputs by. Wiring calls it only when retention is on,
// so a node without retention never pays for it on each spend.
func (s *Store) EnsureRetentionIndex(ctx context.Context) error {
	_, err := s.outputs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "blockHeight", Value: 1}, {Key: "_id", Value: 1}},
		Options: options.Index().SetName(retentionIndexName).
			SetPartialFilterExpression(bson.D{{Key: "spent", Value: true}}),
	})
	if err != nil {
		return fmt.Errorf("engine store: index creation failed on %s: %w", "engineOutputs", err)
	}
	return nil
}

// RootVerifier is chaintracker.ChainTracker.IsValidRootForHeight.
type RootVerifier func(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error)

// PrunePass is one retention pass at one horizon: a (blockHeight, _id) cursor over the candidates and the answers
// already looked up (spenders, chain-tracker roots), so no batch repeats another's work.
type PrunePass struct {
	horizon  uint32
	verify   RootVerifier
	started  bool
	afterH   uint32
	afterID  bson.RawValue
	done     bool
	spenders map[string]bool
	roots    map[string]bool
}

// NewPrunePass starts a pass at horizon, checking every stored proof it relies on with verify.
func NewPrunePass(horizon uint32, verify RootVerifier) *PrunePass {
	return &PrunePass{horizon: horizon, verify: verify, spenders: map[string]bool{}, roots: map[string]bool{}}
}

// Done reports that the pass has examined every candidate.
func (p *PrunePass) Done() bool { return p.done }

// provenAtOrBelow matches documents whose transaction is proven (Validated) in a block at or below horizon.
func provenAtOrBelow(horizon uint32) bson.D {
	return bson.D{
		{Key: "merkleState", Value: uint8(engine.MerkleStateValidated)},
		{Key: "blockHeight", Value: bson.D{{Key: "$gt", Value: 0}, {Key: "$lte", Value: horizon}}},
		{Key: "merkleRoot", Value: bson.D{{Key: "$exists", Value: true}, {Key: "$ne", Value: ""}}},
	}
}

// confirmed asks the chain tracker (once per pass per root and height) whether root is the block root at height.
func (p *PrunePass) confirmed(ctx context.Context, rootHex string, height uint32) (bool, error) {
	key := fmt.Sprintf("%d:%s", height, rootHex)
	if ok, seen := p.roots[key]; seen {
		return ok, nil
	}
	root, err := chainhash.NewHashFromHex(rootHex)
	if err != nil {
		p.roots[key] = false
		return false, nil
	}
	ok, err := p.verify(ctx, root, height)
	if err != nil {
		return false, fmt.Errorf("enginestore: chain tracker, root %s at %d: %w", rootHex, height, err)
	}
	p.roots[key] = ok
	return ok, nil
}

// spenderSettled reports whether spendTxid is proven at or below the horizon by a root the chain tracker confirms.
// A spender that admitted no outputs has no document to read its height from: not settled.
func (s *Store) spenderSettled(ctx context.Context, p *PrunePass, spendTxid string) (bool, error) {
	if ok, seen := p.spenders[spendTxid]; seen {
		return ok, nil
	}
	var doc struct {
		MerkleRoot  string `bson:"merkleRoot"`
		BlockHeight uint32 `bson:"blockHeight"`
	}
	err := s.outputs.FindOne(ctx, append(provenAtOrBelow(p.horizon), bson.E{Key: "txid", Value: spendTxid}),
		options.FindOne().SetProjection(bson.D{{Key: "merkleRoot", Value: 1}, {Key: "blockHeight", Value: 1}})).Decode(&doc)
	ok := false
	switch {
	case err == mongo.ErrNoDocuments:
	case err != nil:
		return false, err
	default:
		if ok, err = p.confirmed(ctx, doc.MerkleRoot, doc.BlockHeight); err != nil {
			return false, err
		}
	}
	p.spenders[spendTxid] = ok
	return ok, nil
}

// PruneSettledOutputs examines up to limit candidates of the pass (spent, proven at or below the horizon, in
// (blockHeight, _id) order) and deletes those whose own proof and spender's proof the chain tracker confirms,
// keeping each pruned transaction's raw tx and pruned (topic, vout) in engineRawTxs. It returns how many it deleted
// and marks the pass done when the candidates run out. Not part of engine.Storage.
func (s *Store) PruneSettledOutputs(ctx context.Context, p *PrunePass, limit int) (int, error) {
	if limit <= 0 {
		return 0, fmt.Errorf("enginestore: PruneSettledOutputs limit must be positive, got %d", limit)
	}
	if p.done {
		return 0, nil
	}
	filter := append(provenAtOrBelow(p.horizon),
		bson.E{Key: "spent", Value: true},
		bson.E{Key: "spendTxid", Value: bson.D{{Key: "$exists", Value: true}, {Key: "$ne", Value: ""}}})
	if p.started {
		filter = append(filter, bson.E{Key: "$or", Value: bson.A{
			bson.D{{Key: "blockHeight", Value: bson.D{{Key: "$gt", Value: p.afterH}}}},
			bson.D{{Key: "blockHeight", Value: p.afterH}, {Key: "_id", Value: bson.D{{Key: "$gt", Value: p.afterID}}}},
		}})
	}
	cur, err := s.outputs.Find(ctx, filter, options.Find().
		SetSort(bson.D{{Key: "blockHeight", Value: 1}, {Key: "_id", Value: 1}}).
		SetLimit(int64(limit)).
		SetProjection(bson.D{
			{Key: "_id", Value: 1}, {Key: "topic", Value: 1}, {Key: "txid", Value: 1}, {Key: "outputIndex", Value: 1},
			{Key: "spendTxid", Value: 1}, {Key: "merkleRoot", Value: 1}, {Key: "blockHeight", Value: 1}, {Key: "beefShared", Value: 1},
		}))
	if err != nil {
		return 0, err
	}
	var docs []struct {
		ID          bson.RawValue `bson:"_id"`
		Topic       string        `bson:"topic"`
		Txid        string        `bson:"txid"`
		OutputIndex uint32        `bson:"outputIndex"`
		SpendTxid   string        `bson:"spendTxid"`
		MerkleRoot  string        `bson:"merkleRoot"`
		BlockHeight uint32        `bson:"blockHeight"`
		BeefShared  bool          `bson:"beefShared"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return 0, err
	}
	if len(docs) < limit {
		p.done = true
	}
	pruned := 0
	for i := range docs {
		d := &docs[i]
		p.started, p.afterH, p.afterID = true, d.BlockHeight, d.ID
		ok, err := p.confirmed(ctx, d.MerkleRoot, d.BlockHeight)
		if err != nil {
			return pruned, err
		}
		if ok {
			ok, err = s.spenderSettled(ctx, p, d.SpendTxid)
			if err != nil {
				return pruned, err
			}
		}
		if !ok {
			continue
		}
		done, err := s.pruneOne(ctx, &outputDoc{Topic: d.Topic, Txid: d.Txid, OutputIndex: d.OutputIndex, SpendTxid: d.SpendTxid, BeefShared: d.BeefShared})
		if err != nil {
			return pruned, err
		}
		if done {
			pruned++
		}
	}
	return pruned, nil
}

// PruneSettled runs a whole pass at horizon, batch by batch, until the candidates run out or ctx ends.
func (s *Store) PruneSettled(ctx context.Context, horizon uint32, verify RootVerifier) (int, error) {
	p := NewPrunePass(horizon, verify)
	total := 0
	for !p.Done() {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := s.PruneSettledOutputs(ctx, p, retentionBatch)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// pruneOne keeps doc's raw tx and records the pruned (topic, vout), then deletes doc if it is still spent by the
// same spender. A document whose BEEF does not yield its transaction is left alone (logged): its raw tx could not
// be kept.
func (s *Store) pruneOne(ctx context.Context, doc *outputDoc) (bool, error) {
	var raw []byte
	var err error
	if doc.BeefShared {
		raw, err = s.beefOf(ctx, doc)
	} else {
		raw, err = s.legacyBeef(ctx, doc)
	}
	if err != nil {
		return false, err
	}
	txid, err := chainhash.NewHashFromHex(doc.Txid)
	if err != nil {
		return false, fmt.Errorf("enginestore: bad stored txid %q: %w", doc.Txid, err)
	}
	var tx *transaction.Transaction
	if len(raw) > 0 {
		if beef, err := transaction.NewBeefFromBytes(raw); err == nil {
			tx = beef.FindTransactionByHash(txid)
		}
	}
	if tx == nil {
		log.Printf("engine store: retention skips %s.%d on %s: its stored BEEF does not yield the transaction", doc.Txid, doc.OutputIndex, doc.Topic)
		return false, nil
	}
	if _, err := s.rawTxs.UpdateOne(ctx, bson.D{{Key: "_id", Value: doc.Txid}},
		bson.D{
			{Key: "$setOnInsert", Value: bson.D{{Key: "rawTx", Value: tx.Bytes()}}},
			{Key: "$addToSet", Value: bson.D{{Key: "pruned", Value: bson.D{{Key: "topic", Value: doc.Topic}, {Key: "outputIndex", Value: doc.OutputIndex}}}}},
		},
		options.UpdateOne().SetUpsert(true)); err != nil && !mongo.IsDuplicateKeyError(err) {
		return false, err
	}
	var gone struct {
		BeefShared bool `bson:"beefShared"`
	}
	err = s.outputs.FindOneAndDelete(ctx,
		bson.D{
			{Key: "topic", Value: doc.Topic},
			{Key: "txid", Value: doc.Txid},
			{Key: "outputIndex", Value: doc.OutputIndex},
			{Key: "spent", Value: true},
			{Key: "spendTxid", Value: doc.SpendTxid},
		},
		options.FindOneAndDelete().SetProjection(bson.D{{Key: "beefShared", Value: 1}})).Decode(&gone)
	if err == mongo.ErrNoDocuments {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if gone.BeefShared {
		if err := s.releaseBeef(ctx, doc.Txid, 1); err != nil {
			return true, err
		}
	}
	return true, nil
}

// legacyBeef reads a pre-split output document's inline BEEF.
func (s *Store) legacyBeef(ctx context.Context, doc *outputDoc) ([]byte, error) {
	var d struct {
		Beef []byte `bson:"beef"`
	}
	err := s.outputs.FindOne(ctx,
		bson.D{{Key: "topic", Value: doc.Topic}, {Key: "txid", Value: doc.Txid}, {Key: "outputIndex", Value: doc.OutputIndex}},
		options.FindOne().SetProjection(bson.D{{Key: "beef", Value: 1}})).Decode(&d)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	return d.Beef, err
}

// prunedVouts lists the vouts of txid retention pruned on topic.
func (s *Store) prunedVouts(ctx context.Context, topic, txid string) ([]uint32, error) {
	var doc struct {
		Pruned []struct {
			Topic       string `bson:"topic"`
			OutputIndex uint32 `bson:"outputIndex"`
		} `bson:"pruned"`
	}
	err := s.rawTxs.FindOne(ctx, bson.D{{Key: "_id", Value: txid}}, options.FindOne().SetProjection(bson.D{{Key: "pruned", Value: 1}})).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []uint32
	for _, p := range doc.Pruned {
		if p.Topic == topic {
			out = append(out, p.OutputIndex)
		}
	}
	return out, nil
}

// prunedRawTxHex is the raw tx retention kept for txid, if any.
func (s *Store) prunedRawTxHex(ctx context.Context, txid string) (string, bool, error) {
	var doc struct {
		RawTx []byte `bson:"rawTx"`
	}
	err := s.rawTxs.FindOne(ctx, bson.D{{Key: "_id", Value: txid}}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if len(doc.RawTx) == 0 {
		return "", false, nil
	}
	return hex.EncodeToString(doc.RawTx), true, nil
}
