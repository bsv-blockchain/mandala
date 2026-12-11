package enginestore

// engineBeefs (P5): one document per txid, `{_id: txid, beef, txids, refs, ver, compactedProof}`.
//
//   - beef  the BEEF every output document of the txid reads (beefShared), byte for byte what used to sit inline on
//     each of them, except where compaction has applied an ancestor's proof (below).
//   - txids every other transaction carried in beef, raw (multikey-indexed): the documents a newly proven ancestor
//     can compact.
//   - refs  how many beefShared output documents point here. InsertOutputs claims its vouts before writing them and
//     gives back the ones that already existed; DeleteOutput / DeleteOutputsByTxid / retention give back what they
//     removed; the document goes when refs reaches 0. Claiming first means a release racing an insert of the same
//     txid on another topic never sees 0 while the insert's output documents are being written. A fault part-way can
//     only leave refs too high (the BEEF outlives its outputs), never too low.
//   - ver   bumped on every beef write; compaction writes compare-and-swap on it.
//   - compactedProof  "<height>:<root>" of the last proof of this txid its descendants were compacted with.
//
// Proofs. A transaction's proof is only ever the BUMP its own BEEF entry names (RawTxAndBumpIndex + bump index):
// that is the one the engine's SPV check verifies. A loose BUMP that merely has the txid as a leaf proves nothing
// (subjectProof).
//
// Compaction runs only on the Arcade proof path: when UpdateTransactionBEEF lands a proof that changed
// (compactedProof), every stored BEEF carrying that txid switches it to the proof. HandleNewMerkleProof checked the
// proof against the chain tracker just before. An insert stores the submitted BEEF as it is: substituting a proof
// stored earlier would need a chain-tracker check the store does not have (a stored proof can be stale after a
// reorg), and the engine's own propagation plus the Arcade path cover the rest. A switched BEEF drops what only the
// proven ancestor needed: it keeps the subject's atomic ancestry (the cut lookups already serve through
// Beef.AtomicBytes, which stops at a proven tx) and every transaction outside that ancestry with its own ancestry
// (ancillary transactions ride there). A BEEF that cannot be compacted is kept as it is; it is still complete.

import (
	"context"
	"fmt"
	"log"
	"slices"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// beefEntry is what is stored for one txid's BEEF.
type beefEntry struct {
	beef  []byte
	txids []string
}

// beefProjection is the slice of an output document needed to find its BEEF.
func beefProjection() bson.D {
	return bson.D{{Key: "txid", Value: 1}, {Key: "beef", Value: 1}, {Key: "beefShared", Value: 1}}
}

// subjectProof is the BUMP b's own entry for txid names (RawTxAndBumpIndex), when it proves txid; nil otherwise.
// A loose BUMP elsewhere in b that happens to have txid as a leaf is not a proof: SPV never checked it.
func subjectProof(b *transaction.Beef, txid *chainhash.Hash) *transaction.MerklePath {
	if b == nil || txid == nil {
		return nil
	}
	bt := b.Transactions[*txid]
	if bt == nil || bt.DataFormat != transaction.RawTxAndBumpIndex || bt.BumpIndex < 0 || bt.BumpIndex >= len(b.BUMPs) {
		return nil
	}
	bump := b.BUMPs[bt.BumpIndex]
	if bump == nil {
		return nil
	}
	if _, err := bump.ComputeRoot(txid); err != nil {
		return nil
	}
	return bump
}

// describeBeef records raw as txid's BEEF, listing the other transactions it carries.
func describeBeef(b *transaction.Beef, txid *chainhash.Hash, raw []byte) *beefEntry {
	e := &beefEntry{beef: raw, txids: []string{}}
	for id, tx := range b.Transactions {
		if id != *txid && tx.DataFormat != transaction.TxIDOnly {
			e.txids = append(e.txids, id.String())
		}
	}
	slices.Sort(e.txids)
	return e
}

// entryFor serializes beef for txid exactly as submitted (beef.Bytes()).
func entryFor(txid *chainhash.Hash, beef *transaction.Beef) (*beefEntry, error) {
	raw, err := beef.Bytes()
	if err != nil {
		return nil, fmt.Errorf("enginestore: serialize BEEF: %w", err)
	}
	return describeBeef(beef, txid, raw), nil
}

// atomicIDs is the set of transactions b's atomic selection for txid carries (nil when it cannot be made).
func atomicIDs(b *transaction.Beef, txid *chainhash.Hash) map[chainhash.Hash]bool {
	sel, err := atomicCopy(b, txid)
	if err != nil {
		return nil
	}
	ids := make(map[chainhash.Hash]bool, len(sel.Transactions))
	for id := range sel.Transactions {
		ids[id] = true
	}
	return ids
}

func atomicCopy(b *transaction.Beef, txid *chainhash.Hash) (*transaction.Beef, error) {
	atomic, err := b.AtomicBytes(txid)
	if err != nil {
		return nil, err
	}
	out, _, err := transaction.NewBeefFromAtomicBytes(atomic)
	return out, err
}

// applyProofs switches every transaction b carries raw (or under a different proof) that proofs proves, then keeps
// subject's atomic ancestry plus every transaction outside that ancestry (with its own ancestry). ok=false (b
// unusable, keep the original) when nothing changed or anything fails.
func applyProofs(b *transaction.Beef, subject *chainhash.Hash, proofs map[chainhash.Hash][]byte) (*transaction.Beef, bool) {
	ancestry := atomicIDs(b, subject)
	if ancestry == nil {
		return nil, false
	}
	changed := false
	for id, proofBytes := range proofs {
		if id == *subject {
			continue
		}
		bt := b.Transactions[id]
		if bt == nil || bt.DataFormat == transaction.TxIDOnly || bt.Transaction == nil {
			continue
		}
		mp, err := transaction.NewMerklePathFromBinary(proofBytes)
		if err != nil {
			continue
		}
		root, err := mp.ComputeRoot(&id)
		if err != nil {
			continue
		}
		if old := subjectProof(b, &id); old != nil {
			if oldRoot, err := old.ComputeRoot(&id); err == nil && oldRoot.Equal(*root) && old.BlockHeight == mp.BlockHeight {
				continue
			}
		}
		tx := bt.Transaction
		b.RemoveExistingTxid(&id)
		tx.MerklePath = mp
		merged, err := b.MergeTransactionWithTxid(&id, tx)
		if err != nil || merged.DataFormat != transaction.RawTxAndBumpIndex {
			return nil, false
		}
		changed = true
	}
	if !changed {
		return nil, false
	}
	out, err := atomicCopy(b, subject)
	if err != nil {
		return nil, false
	}
	for id, bt := range b.Transactions {
		if ancestry[id] || bt.DataFormat == transaction.TxIDOnly {
			continue
		}
		if _, kept := out.Transactions[id]; kept {
			continue
		}
		other, err := atomicCopy(b, &id)
		if err != nil {
			return nil, false
		}
		if err := out.MergeBeef(other); err != nil {
			return nil, false
		}
	}
	return out, true
}

// acquireBeef claims n references on txid's document, creating it with entry (nil: no BEEF) when absent. An existing
// document keeps its BEEF: see InsertOutputs.
func (s *Store) acquireBeef(ctx context.Context, txid string, entry *beefEntry, n int64) error {
	onInsert := bson.D{{Key: "ver", Value: int64(1)}}
	if entry != nil {
		onInsert = append(onInsert, bson.E{Key: "beef", Value: entry.beef}, bson.E{Key: "txids", Value: entry.txids})
	}
	update := bson.D{{Key: "$setOnInsert", Value: onInsert}, {Key: "$inc", Value: bson.D{{Key: "refs", Value: n}}}}
	_, err := s.beefs.UpdateOne(ctx, bson.D{{Key: "_id", Value: txid}}, update, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) { // two first inserts of one txid raced on the upsert; the loser now updates
		_, err = s.beefs.UpdateOne(ctx, bson.D{{Key: "_id", Value: txid}}, update, options.UpdateOne().SetUpsert(true))
	}
	return err
}

// releaseBeef gives back n references and deletes the document once none remain.
func (s *Store) releaseBeef(ctx context.Context, txid string, n int64) error {
	if _, err := s.beefs.UpdateOne(ctx, bson.D{{Key: "_id", Value: txid}}, bson.D{{Key: "$inc", Value: bson.D{{Key: "refs", Value: -n}}}}); err != nil {
		return err
	}
	_, err := s.beefs.DeleteOne(ctx, bson.D{{Key: "_id", Value: txid}, {Key: "refs", Value: bson.D{{Key: "$lte", Value: 0}}}})
	return err
}

// beefWrite is the update that stores entry over an existing document.
func beefWrite(entry *beefEntry) bson.D {
	return bson.D{
		{Key: "$set", Value: bson.D{{Key: "beef", Value: entry.beef}, {Key: "txids", Value: entry.txids}}},
		{Key: "$inc", Value: bson.D{{Key: "ver", Value: int64(1)}}},
	}
}

// claimCompaction records key as the last proof txid's descendants were compacted with; true when it differs from
// the one recorded (so this call compacts), or, for a txid with no engineBeefs document (only pre-split outputs),
// when legacyChanged says the stored proof changed.
func (s *Store) claimCompaction(ctx context.Context, txid, key string, legacyChanged bool) (bool, error) {
	res, err := s.beefs.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: txid}, {Key: "compactedProof", Value: bson.D{{Key: "$ne", Value: key}}}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "compactedProof", Value: key}}}})
	if err != nil {
		return false, err
	}
	if res.MatchedCount == 1 {
		return true, nil
	}
	n, err := s.beefs.CountDocuments(ctx, bson.D{{Key: "_id", Value: txid}}, options.Count().SetLimit(1))
	if err != nil {
		return false, err
	}
	return n == 0 && legacyChanged, nil
}

// replaceBeef overwrites txid's BEEF (UpdateTransactionBEEF). A txid with no document has no shared outputs: nothing
// to update, exactly as the inline UpdateMany matched nothing.
func (s *Store) replaceBeef(ctx context.Context, txid string, entry *beefEntry) error {
	_, err := s.beefs.UpdateOne(ctx, bson.D{{Key: "_id", Value: txid}}, beefWrite(entry))
	return err
}

// compactDescendants applies txid's new proof to every other stored BEEF that carries txid. It is best effort: the
// proof itself is already stored, and a BEEF left uncompacted is still complete, so a fault is logged, not returned
// (failing /arc-ingest over it would only delay the proof). A concurrent write to the same document is retried.
func (s *Store) compactDescendants(ctx context.Context, txid *chainhash.Hash, proof []byte) {
	id := txid.String()
	cur, err := s.beefs.Find(ctx,
		bson.D{{Key: "txids", Value: id}, {Key: "_id", Value: bson.D{{Key: "$ne", Value: id}}}},
		options.Find().SetProjection(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		log.Printf("engine store: compaction after the proof of %s: %v", id, err)
		return
	}
	var subjects []struct {
		ID string `bson:"_id"`
	}
	if err := cur.All(ctx, &subjects); err != nil {
		log.Printf("engine store: compaction after the proof of %s: %v", id, err)
		return
	}
	proofs := map[chainhash.Hash][]byte{*txid: proof}
	for _, sub := range subjects {
		if err := s.compactOne(ctx, sub.ID, proofs); err != nil {
			log.Printf("engine store: compacting the BEEF of %s with the proof of %s: %v", sub.ID, id, err)
		}
	}
}

// compactOne applies proofs to one document, compare-and-swap on ver, up to three attempts.
func (s *Store) compactOne(ctx context.Context, subjectID string, proofs map[chainhash.Hash][]byte) error {
	subject, err := chainhash.NewHashFromHex(subjectID)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 3; attempt++ {
		var doc struct {
			Beef []byte `bson:"beef"`
			Ver  int64  `bson:"ver"`
		}
		err := s.beefs.FindOne(ctx, bson.D{{Key: "_id", Value: subjectID}},
			options.FindOne().SetProjection(bson.D{{Key: "beef", Value: 1}, {Key: "ver", Value: 1}})).Decode(&doc)
		if err == mongo.ErrNoDocuments {
			return nil
		}
		if err != nil {
			return err
		}
		if len(doc.Beef) == 0 {
			return nil
		}
		b, err := transaction.NewBeefFromBytes(doc.Beef)
		if err != nil {
			return nil // unparseable stays as it is: the readers fail closed on it
		}
		compacted, ok := applyProofs(b, subject, proofs)
		if !ok {
			return nil
		}
		raw, err := compacted.Bytes()
		if err != nil {
			return nil
		}
		res, err := s.beefs.UpdateOne(ctx, bson.D{{Key: "_id", Value: subjectID}, {Key: "ver", Value: doc.Ver}},
			beefWrite(describeBeef(compacted, subject, raw)))
		if err != nil {
			return err
		}
		if res.MatchedCount == 1 {
			return nil
		}
	}
	return fmt.Errorf("lost the compare-and-swap three times")
}

// beefOf is one output document's BEEF bytes (nil when it has none).
func (s *Store) beefOf(ctx context.Context, doc *outputDoc) ([]byte, error) {
	if !doc.BeefShared {
		return doc.Beef, nil
	}
	var b struct {
		Beef []byte `bson:"beef"`
	}
	err := s.beefs.FindOne(ctx, bson.D{{Key: "_id", Value: doc.Txid}},
		options.FindOne().SetProjection(bson.D{{Key: "beef", Value: 1}})).Decode(&b)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	return b.Beef, err
}

// loadSharedBeefs fetches, in one read, the BEEF of every txid among docs that has a shared document.
func (s *Store) loadSharedBeefs(ctx context.Context, docs []outputDoc) (map[string][]byte, error) {
	var ids []string
	for i := range docs {
		if docs[i].BeefShared && !slices.Contains(ids, docs[i].Txid) {
			ids = append(ids, docs[i].Txid)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	cur, err := s.beefs.Find(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: ids}}}},
		options.Find().SetProjection(bson.D{{Key: "beef", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID   string `bson:"_id"`
		Beef []byte `bson:"beef"`
	}
	if err := cur.All(ctx, &rows); err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(rows))
	for _, r := range rows {
		out[r.ID] = r.Beef
	}
	return out, nil
}

// txBeefBytes is the BEEF stored for txid: its engineBeefs document first (one read on the common path), else a
// pre-split output document's inline BEEF; found=false when neither has one.
func (s *Store) txBeefBytes(ctx context.Context, txid string) ([]byte, bool, error) {
	raw, err := s.beefOf(ctx, &outputDoc{Txid: txid, BeefShared: true})
	if err != nil {
		return nil, false, err
	}
	if len(raw) > 0 {
		return raw, true, nil
	}
	var legacy struct {
		Beef []byte `bson:"beef"`
	}
	err = s.outputs.FindOne(ctx,
		bson.D{{Key: "txid", Value: txid}, {Key: "beef", Value: bson.D{{Key: "$exists", Value: true}}}},
		options.FindOne().SetProjection(bson.D{{Key: "beef", Value: 1}}),
	).Decode(&legacy)
	if err == mongo.ErrNoDocuments {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return legacy.Beef, true, nil
}
