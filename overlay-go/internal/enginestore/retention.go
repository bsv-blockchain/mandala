package enginestore

// Retention (P5, opt-in; wiring runs it when ENGINE_RETENTION_DEPTH is set). Token topics and tm_mandala_kyc retain
// their spent inputs (CoinsToRetain), so every transfer leaves spent output documents — and, through them, the
// spent transaction's BEEF — behind for good. PruneSettledOutputs drops a spent output document once its own
// transaction AND the transaction that spent it are both proven at or below a horizon the caller derives from the
// chain tip, and the txid's BEEF with its last output document (refs).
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
//   - AdmittedOutputIndexes (the applied-admission proof /admin/admission falls back to when a txid has no
//     mandalaAdmissions row) lists only the vouts still stored.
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

// provenAtOrBelow matches documents whose transaction is proven (Validated) in a block at or below horizon.
func provenAtOrBelow(horizon uint32) bson.D {
	return bson.D{
		{Key: "merkleState", Value: uint8(engine.MerkleStateValidated)},
		{Key: "blockHeight", Value: bson.D{{Key: "$gt", Value: 0}, {Key: "$lte", Value: horizon}}},
	}
}

// PruneSettledOutputs deletes up to limit spent output documents whose transaction and spender are both proven at or
// below horizon, keeping each pruned transaction's raw tx in engineRawTxs. It returns how many it deleted; 0 means
// nothing is prunable at this horizon. Not part of engine.Storage.
func (s *Store) PruneSettledOutputs(ctx context.Context, horizon uint32, limit int) (int, error) {
	if limit <= 0 {
		return 0, fmt.Errorf("enginestore: PruneSettledOutputs limit must be positive, got %d", limit)
	}
	filter := append(provenAtOrBelow(horizon),
		bson.E{Key: "spent", Value: true},
		bson.E{Key: "spendTxid", Value: bson.D{{Key: "$exists", Value: true}, {Key: "$ne", Value: ""}}})
	cur, err := s.outputs.Find(ctx, filter, options.Find().SetProjection(append(beefProjection(),
		bson.E{Key: "topic", Value: 1}, bson.E{Key: "outputIndex", Value: 1}, bson.E{Key: "spendTxid", Value: 1})))
	if err != nil {
		return 0, err
	}
	defer cur.Close(ctx)
	settled := map[string]bool{}
	pruned := 0
	for pruned < limit && cur.Next(ctx) {
		var doc outputDoc
		if err := cur.Decode(&doc); err != nil {
			return pruned, err
		}
		ok, seen := settled[doc.SpendTxid]
		if !seen {
			n, err := s.outputs.CountDocuments(ctx, append(provenAtOrBelow(horizon), bson.E{Key: "txid", Value: doc.SpendTxid}),
				options.Count().SetLimit(1))
			if err != nil {
				return pruned, err
			}
			ok = n > 0
			settled[doc.SpendTxid] = ok
		}
		if !ok {
			continue
		}
		done, err := s.pruneOne(ctx, &doc)
		if err != nil {
			return pruned, err
		}
		if done {
			pruned++
		}
	}
	return pruned, cur.Err()
}

// pruneOne keeps doc's raw tx, then deletes doc if it is still spent by the same spender. A document whose BEEF
// does not yield its transaction is left alone (logged): its raw tx could not be kept.
func (s *Store) pruneOne(ctx context.Context, doc *outputDoc) (bool, error) {
	raw, err := s.beefOf(ctx, doc)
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
		bson.D{{Key: "$setOnInsert", Value: bson.D{{Key: "rawTx", Value: tx.Bytes()}}}},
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
	return hex.EncodeToString(doc.RawTx), true, nil
}
