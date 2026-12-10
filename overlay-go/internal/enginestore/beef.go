package enginestore

// engineBeefs (P5): one document per txid, `{_id: txid, beef, txids, proof, refs, ver}`.
//
//   - beef  the BEEF every output document of the txid reads (beefShared), byte for byte what used to sit inline on
//     each of them, except where compaction has applied a known ancestor proof (below).
//   - txids every other transaction carried in beef, raw (multikey-indexed): the documents a newly proven ancestor
//     can compact.
//   - proof the BUMP proving the txid itself, once beef carries one: what a later BEEF that still carries this txid
//     unproven is compacted with.
//   - refs  how many beefShared output documents point here. InsertOutputs claims its vouts before writing them and
//     gives back the ones that already existed; DeleteOutput / DeleteOutputsByTxid give back what they removed; the
//     document goes when refs reaches 0. Claiming first means a release racing an insert of the same txid on another
//     topic never sees 0 while the insert's output documents are being written. A fault part-way can only leave refs
//     too high (the BEEF outlives its outputs), never too low.
//   - ver   bumped on every beef write; compaction writes compare-and-swap on it.
//
// Compaction. The engine already rewrites a consumer's BEEF when a proof lands (propagateMerkleProofToConsumers),
// but only along consumedBy, and its submit path merges stored input BEEFs without upgrading an ancestor the
// submitted BEEF carries raw. So the store also applies proofs it knows: at insert and update, every raw ancestor
// whose own engineBeefs document carries a proof is switched to that proof, and when UpdateTransactionBEEF lands a
// proof every stored BEEF carrying that txid is switched too. A switched BEEF is then cut to the subject's atomic
// ancestry: the same selection lookups already serve (engine hydrateOneFormula -> Beef.AtomicBytes), which stops at a
// proven transaction. What is dropped is the proven ancestor's own raw ancestry and anything unrelated to the
// subject; a client verifying the subject needs neither. Proofs only come from BEEFs the engine accepted
// (SPV-verified at submit, chain-tracker-checked in HandleNewMerkleProof). A BEEF that cannot be compacted is kept
// as it is; it is still a complete BEEF.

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
	proof []byte
}

// beefProjection is the slice of an output document needed to find its BEEF.
func beefProjection() bson.D {
	return bson.D{{Key: "txid", Value: 1}, {Key: "beef", Value: 1}, {Key: "beefShared", Value: 1}}
}

// describeBeef records raw as txid's BEEF, listing the other raw transactions it carries and the proof of txid.
func describeBeef(b *transaction.Beef, txid *chainhash.Hash, raw []byte) *beefEntry {
	e := &beefEntry{beef: raw, txids: []string{}}
	for id, tx := range b.Transactions {
		if id != *txid && tx.DataFormat != transaction.TxIDOnly {
			e.txids = append(e.txids, id.String())
		}
	}
	slices.Sort(e.txids)
	if bump := b.FindBumpByHash(txid); bump != nil {
		if _, err := bump.ComputeRoot(txid); err == nil {
			e.proof = bump.Bytes()
		}
	}
	return e
}

// prepareBeef serializes beef for txid, first applying every proof engineBeefs knows for a transaction beef carries
// raw. Without such a proof the bytes are exactly beef.Bytes(). beef itself is never modified (the engine reuses
// it for every topic of the submit).
func (s *Store) prepareBeef(ctx context.Context, txid *chainhash.Hash, beef *transaction.Beef) (*beefEntry, error) {
	raw, err := beef.Bytes()
	if err != nil {
		return nil, fmt.Errorf("enginestore: serialize BEEF: %w", err)
	}
	var unproven []string
	for id, tx := range beef.Transactions {
		if id != *txid && tx.DataFormat == transaction.RawTx {
			unproven = append(unproven, id.String())
		}
	}
	if len(unproven) == 0 {
		return describeBeef(beef, txid, raw), nil
	}
	cur, err := s.beefs.Find(ctx,
		bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: unproven}}}, {Key: "proof", Value: bson.D{{Key: "$exists", Value: true}}}},
		options.Find().SetProjection(bson.D{{Key: "proof", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var known []struct {
		ID    string `bson:"_id"`
		Proof []byte `bson:"proof"`
	}
	if err := cur.All(ctx, &known); err != nil {
		return nil, err
	}
	if len(known) == 0 {
		return describeBeef(beef, txid, raw), nil
	}
	proofs := make(map[chainhash.Hash][]byte, len(known))
	for _, k := range known {
		if h, err := chainhash.NewHashFromHex(k.ID); err == nil {
			proofs[*h] = k.Proof
		}
	}
	work, err := transaction.NewBeefFromBytes(raw)
	if err != nil {
		return describeBeef(beef, txid, raw), nil
	}
	compacted, ok := applyProofs(work, txid, proofs)
	if !ok {
		return describeBeef(beef, txid, raw), nil
	}
	compactRaw, err := compacted.Bytes()
	if err != nil {
		return describeBeef(beef, txid, raw), nil
	}
	return describeBeef(compacted, txid, compactRaw), nil
}

// applyProofs switches every transaction b carries raw (or under a different proof) that proofs proves, then cuts b
// to subject's atomic ancestry. ok=false (b unusable, keep the original) when nothing changed or anything fails.
func applyProofs(b *transaction.Beef, subject *chainhash.Hash, proofs map[chainhash.Hash][]byte) (*transaction.Beef, bool) {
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
		if bt.DataFormat == transaction.RawTxAndBumpIndex && bt.BumpIndex >= 0 && bt.BumpIndex < len(b.BUMPs) {
			old := b.BUMPs[bt.BumpIndex]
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
	atomic, err := b.AtomicBytes(subject)
	if err != nil {
		return nil, false
	}
	out, _, err := transaction.NewBeefFromAtomicBytes(atomic)
	if err != nil {
		return nil, false
	}
	return out, true
}

// acquireBeef claims n references on txid's document, creating it with entry (nil: no BEEF) when absent. An existing
// document keeps its BEEF: see InsertOutputs.
func (s *Store) acquireBeef(ctx context.Context, txid string, entry *beefEntry, n int64) error {
	onInsert := bson.D{{Key: "ver", Value: int64(1)}}
	if entry != nil {
		onInsert = append(onInsert, bson.E{Key: "beef", Value: entry.beef}, bson.E{Key: "txids", Value: entry.txids})
		if entry.proof != nil {
			onInsert = append(onInsert, bson.E{Key: "proof", Value: entry.proof})
		}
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
	set := bson.D{{Key: "beef", Value: entry.beef}, {Key: "txids", Value: entry.txids}}
	update := bson.D{}
	if entry.proof != nil {
		set = append(set, bson.E{Key: "proof", Value: entry.proof})
	} else {
		update = append(update, bson.E{Key: "$unset", Value: bson.D{{Key: "proof", Value: ""}}})
	}
	return append(update, bson.E{Key: "$set", Value: set}, bson.E{Key: "$inc", Value: bson.D{{Key: "ver", Value: int64(1)}}})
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

// txBeefBytes is the BEEF stored for txid by any of its output documents, on any topic: a pre-split document's
// inline BEEF first, else the shared one; found=false when no output document of txid has one. Like the inline
// layout, a txid with no output document left has no BEEF.
func (s *Store) txBeefBytes(ctx context.Context, txid string) ([]byte, bool, error) {
	var legacy struct {
		Beef []byte `bson:"beef"`
	}
	err := s.outputs.FindOne(ctx,
		bson.D{{Key: "txid", Value: txid}, {Key: "beef", Value: bson.D{{Key: "$exists", Value: true}}}},
		options.FindOne().SetProjection(bson.D{{Key: "beef", Value: 1}}),
	).Decode(&legacy)
	if err == nil {
		return legacy.Beef, true, nil
	}
	if err != mongo.ErrNoDocuments {
		return nil, false, err
	}
	n, err := s.outputs.CountDocuments(ctx, bson.D{{Key: "txid", Value: txid}, {Key: "beefShared", Value: true}}, options.Count().SetLimit(1))
	if err != nil || n == 0 {
		return nil, false, err
	}
	raw, err := s.beefOf(ctx, &outputDoc{Txid: txid, BeefShared: true})
	if err != nil || len(raw) == 0 {
		return nil, false, err
	}
	return raw, true, nil
}
