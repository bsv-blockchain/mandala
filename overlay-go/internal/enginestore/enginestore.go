// Package enginestore is the in-repo Mongo implementation of
// go-overlay-services v1.3.7's engine.Storage (Task 12, amended: the
// b-open-io/overlay storage does not implement the v1.3.7 interface at any
// published tag, so the spec fallback governs and we own the storage layer).
//
// Design: outputs live in `engineOutputs` (unique index topic+txid+outputIndex);
// applied transactions live in `engineAppliedTransactions` (unique topic+txid).
// GASP last-interaction bookkeeping needs one more tiny keyed record,
// `engineInteractions` (unique host+topic).
//
// BEEF (P5): every output of a transaction, on every topic, was submitted with
// the same BEEF, so it is stored once per txid in `engineBeefs` (beef.go), not
// inline on each output document. An output document written that way says so
// (beefShared); one written before the split still carries its BEEF inline and
// is read, updated and deleted exactly as before, so an existing database needs
// no migration and no fresh NODE_NAME.
package enginestore

import (
	"context"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Store is the concrete Mongo-backed engine.Storage. It is exported (rather
// than hidden behind the interface) because the wiring layer needs the
// compensation/eviction methods below — UnmarkSpentBySpendTxid,
// FindOutputsByTxid, DeleteOutputsByTxid, DeleteAppliedTransactionsByTxid —
// which are deliberately NOT part of go-overlay-services' engine.Storage:
// they exist to undo/evict what the pinned v1.3.7 engine cannot.
type Store struct {
	outputs      *mongo.Collection
	applied      *mongo.Collection
	interactions *mongo.Collection
	beefs        *mongo.Collection // engineBeefs: one BEEF per txid (beef.go)
	rawTxs       *mongo.Collection // engineRawTxs: raw txs of pruned transactions (retention.go)
}

var _ engine.Storage = (*Store)(nil)

// New wires the three collections on the given db (the same db handle the
// mandala Store uses) and idempotently ensures the indexes. The result
// satisfies the engine.Storage the wiring package hands to engine.NewEngine.
//
// Wire contract §9.9: an index that cannot be created ABORTS STARTUP, exactly
// as in mandala.NewStore. The unique (topic, txid, outputIndex) index is what
// makes the engine's output store single-valued and the unique (topic, txid)
// applied-transaction index is the dupe gate FIX C's proof rests on; a node
// running without them would serve confident, wrong answers.
func New(db *mongo.Database) (*Store, error) {
	s := &Store{
		outputs:      db.Collection("engineOutputs"),
		applied:      db.Collection("engineAppliedTransactions"),
		interactions: db.Collection("engineInteractions"),
		beefs:        db.Collection("engineBeefs"),
		rawTxs:       db.Collection("engineRawTxs"),
	}
	ctx := context.Background()
	uniq := options.Index().SetUnique(true)
	if _, err := s.outputs.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "topic", Value: 1}, {Key: "txid", Value: 1}, {Key: "outputIndex", Value: 1}}, Options: uniq},
		{Keys: bson.D{{Key: "txid", Value: 1}}},
		{Keys: bson.D{{Key: "topic", Value: 1}, {Key: "spent", Value: 1}, {Key: "score", Value: 1}}},
		{Keys: bson.D{{Key: "topic", Value: 1}, {Key: "merkleState", Value: 1}}},
		// HasEngineFootprint and UnmarkSpentBySpendTxid filter on spendTxid alone; only spent outputs carry one.
		{Keys: bson.D{{Key: "spendTxid", Value: 1}}, Options: options.Index().SetSparse(true)},
	}); err != nil {
		return nil, fmt.Errorf("engine store: index creation failed on %s: %w", "engineOutputs", err)
	}
	if _, err := s.applied.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "topic", Value: 1}, {Key: "txid", Value: 1}}, Options: uniq},
		// AppliedTopics and DeleteAppliedTransactionsByTxid filter on txid alone; the compound
		// index above cannot serve a predicate that skips its leading field (V-12).
		{Keys: bson.D{{Key: "txid", Value: 1}}},
	}); err != nil {
		return nil, fmt.Errorf("engine store: index creation failed on %s: %w", "engineAppliedTransactions", err)
	}
	if _, err := s.interactions.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "host", Value: 1}, {Key: "topic", Value: 1}}, Options: uniq},
	}); err != nil {
		return nil, fmt.Errorf("engine store: index creation failed on %s: %w", "engineInteractions", err)
	}
	if _, err := s.beefs.Indexes().CreateMany(ctx, []mongo.IndexModel{
		// compaction finds the stored BEEFs that carry a newly proven ancestor (compactDescendants)
		{Keys: bson.D{{Key: "txids", Value: 1}}},
	}); err != nil {
		return nil, fmt.Errorf("engine store: index creation failed on %s: %w", "engineBeefs", err)
	}
	return s, nil
}

// outpointDoc is the embedded outpoint shape (txid in display hex).
type outpointDoc struct {
	Txid  string `bson:"txid"`
	Index uint32 `bson:"index"`
}

// outputDoc is the engineOutputs document. Its BEEF lives in engineBeefs under
// its txid when BeefShared is set; a document written before the split has
// BeefShared unset and its BEEF (if any) inline in Beef.
type outputDoc struct {
	Topic       string `bson:"topic"`
	Txid        string `bson:"txid"`
	OutputIndex uint32 `bson:"outputIndex"`
	Spent       bool   `bson:"spent"`
	// SpendTxid records which submitted transaction marked this output
	// spent. Task 12 wrote it as write-only bookkeeping; it is now
	// load-bearing: UnmarkSpentBySpendTxid keys on it to reverse
	// MarkUTXOsAsSpent when the pinned engine's broadcast fails after the
	// inputs were already marked (broadcast-failure compensation).
	SpendTxid       string        `bson:"spendTxid,omitempty"`
	OutputsConsumed []outpointDoc `bson:"outputsConsumed,omitempty"`
	ConsumedBy      []outpointDoc `bson:"consumedBy,omitempty"`
	BlockHeight     uint32        `bson:"blockHeight,omitempty"`
	BlockIdx        uint64        `bson:"blockIdx,omitempty"`
	Score           float64       `bson:"score"`
	Beef            []byte        `bson:"beef,omitempty"` // pre-split documents only
	BeefShared      bool          `bson:"beefShared,omitempty"`
	AncillaryTxids  []string      `bson:"ancillaryTxids,omitempty"`
	MerkleRoot      string        `bson:"merkleRoot,omitempty"`
	MerkleState     uint8         `bson:"merkleState"`
}

func toOutpointDocs(ops []*transaction.Outpoint) []outpointDoc {
	if len(ops) == 0 {
		return nil
	}
	docs := make([]outpointDoc, 0, len(ops))
	for _, o := range ops {
		docs = append(docs, outpointDoc{Txid: o.Txid.String(), Index: o.Index})
	}
	return docs
}

func fromOutpointDocs(docs []outpointDoc) ([]*transaction.Outpoint, error) {
	if len(docs) == 0 {
		return nil, nil
	}
	ops := make([]*transaction.Outpoint, 0, len(docs))
	for _, d := range docs {
		h, err := chainhash.NewHashFromHex(d.Txid)
		if err != nil {
			return nil, fmt.Errorf("enginestore: bad stored txid %q: %w", d.Txid, err)
		}
		ops = append(ops, &transaction.Outpoint{Txid: *h, Index: d.Index})
	}
	return ops, nil
}

// storedBeef is the document's BEEF bytes: inline on a pre-split document, else
// its txid's entry in shared (nil when the txid has none).
func (d *outputDoc) storedBeef(shared map[string][]byte) []byte {
	if d.BeefShared {
		return shared[d.Txid]
	}
	return d.Beef
}

// toOutput maps a document back to the engine.Output shape. Beef is only
// parsed when includeBEEF is set (FindOutput's includeBEEF=false callers,
// e.g. deleteUTXODeep, must get Beef == nil); shared holds the engineBeefs
// bytes of the document's txid (loadSharedBeefs).
func (d *outputDoc) toOutput(includeBEEF bool, shared map[string][]byte) (*engine.Output, error) {
	txid, err := chainhash.NewHashFromHex(d.Txid)
	if err != nil {
		return nil, fmt.Errorf("enginestore: bad stored txid %q: %w", d.Txid, err)
	}
	out := &engine.Output{
		Outpoint:    transaction.Outpoint{Txid: *txid, Index: d.OutputIndex},
		Topic:       d.Topic,
		Spent:       d.Spent,
		BlockHeight: d.BlockHeight,
		BlockIdx:    d.BlockIdx,
		Score:       d.Score,
		MerkleState: engine.MerkleState(d.MerkleState),
	}
	if out.OutputsConsumed, err = fromOutpointDocs(d.OutputsConsumed); err != nil {
		return nil, err
	}
	if out.ConsumedBy, err = fromOutpointDocs(d.ConsumedBy); err != nil {
		return nil, err
	}
	for _, a := range d.AncillaryTxids {
		h, err := chainhash.NewHashFromHex(a)
		if err != nil {
			return nil, fmt.Errorf("enginestore: bad stored ancillary txid %q: %w", a, err)
		}
		out.AncillaryTxids = append(out.AncillaryTxids, h)
	}
	if d.MerkleRoot != "" {
		root, err := chainhash.NewHashFromHex(d.MerkleRoot)
		if err != nil {
			return nil, fmt.Errorf("enginestore: bad stored merkle root %q: %w", d.MerkleRoot, err)
		}
		out.MerkleRoot = root
	}
	if raw := d.storedBeef(shared); includeBEEF && len(raw) > 0 {
		beef, err := transaction.NewBeefFromBytes(raw)
		if err != nil {
			return nil, fmt.Errorf("enginestore: stored BEEF for %s.%d unparseable: %w", d.Txid, d.OutputIndex, err)
		}
		out.Beef = beef
	}
	return out, nil
}

func outpointFilter(topic string, o *transaction.Outpoint) bson.D {
	return bson.D{
		{Key: "topic", Value: topic},
		{Key: "txid", Value: o.Txid.String()},
		{Key: "outputIndex", Value: o.Index},
	}
}

// proofInfo extracts merkle facts for txid from the BUMP its own BEEF entry
// names, if any (subjectProof). A loose BUMP that merely lists txid as a leaf
// is ignored: SPV never checked it, and retention deletes on these facts.
func proofInfo(beef *transaction.Beef, txid *chainhash.Hash) (root string, state engine.MerkleState, height uint32, idx uint64) {
	state = engine.MerkleStateUnmined
	bump := subjectProof(beef, txid)
	if bump == nil {
		return
	}
	r, err := bump.ComputeRoot(txid)
	if err != nil {
		return
	}
	// The engine SPV-verifies proofs (chain tracker) before anything reaches
	// storage, so a proof-bearing insert lands Validated; ReconcileMerkleRoot
	// moves it later if the chain disagrees.
	root, state, height = r.String(), engine.MerkleStateValidated, bump.BlockHeight
	for _, leaf := range bump.Path[0] {
		if leaf != nil && leaf.Hash != nil && leaf.Hash.Equal(*txid) {
			idx = leaf.Offset
			break
		}
	}
	return
}

// InsertOutputs stores one document per admitted vout, all sharing the
// submitted BEEF (stored once, in engineBeefs), the consumed outpoints and the
// ancillary txids (engine.commitTopicOutputs). An empty admit list is a no-op —
// the engine calls this even for topics that admitted nothing.
//
// V-15: the write is insert-only. Each vout is an upsert whose whole document
// rides in $setOnInsert, so a document that already exists is left exactly as
// it is. The engine calls this once per (topic, txid), behind its dupe gate;
// it reaches an existing document only on a same-txid submit that passed the
// gate before the first one committed (a double-click, D-20) or on a retry
// after a fault between InsertOutputs and the applied record. Neither carries
// anything newer: spent, spendTxid and consumedBy belong to the transactions
// that spent or retained the output since (MarkUTXOsAsSpent, UpdateConsumedBy);
// beef and the merkle fields to /arc-ingest's anchoring (UpdateTransactionBEEF,
// UpdateOutputBlockHeight, ReconcileMerkleRoot); score, outputsConsumed and
// ancillaryTxids are insertion facts. A replace here once made a coin a later
// transaction had spent read unspent again (final review C6). The txid's BEEF
// is insert-only too: a second topic admitting the txid later keeps the BEEF
// already stored (possibly re-proved since), never the one it was submitted with.
func (s *Store) InsertOutputs(ctx context.Context, topic string, txid *chainhash.Hash, outputs []uint32, outpointsConsumed []*transaction.Outpoint, beef *transaction.Beef, ancillaryTxids []*chainhash.Hash) error {
	if len(outputs) == 0 {
		return nil
	}
	var entry *beefEntry
	if beef != nil {
		var err error
		if entry, err = entryFor(txid, beef); err != nil {
			return err
		}
	}
	root, state, height, idx := proofInfo(beef, txid)
	var ancillary []string
	for _, a := range ancillaryTxids {
		ancillary = append(ancillary, a.String())
	}
	consumed := toOutpointDocs(outpointsConsumed)
	score := float64(time.Now().UnixMicro())

	// The BEEF document is claimed for every vout BEFORE any output document
	// exists, so a concurrent release of the txid's last older output can never
	// see a zero count while these documents are being written (beef.go).
	n := int64(len(outputs))
	if err := s.acquireBeef(ctx, txid.String(), entry, n); err != nil {
		return err
	}
	models := make([]mongo.WriteModel, 0, len(outputs))
	for _, vout := range outputs {
		doc := outputDoc{
			Topic:           topic,
			Txid:            txid.String(),
			OutputIndex:     vout,
			OutputsConsumed: consumed,
			BlockHeight:     height,
			BlockIdx:        idx,
			Score:           score,
			BeefShared:      true,
			AncillaryTxids:  ancillary,
			MerkleRoot:      root,
			MerkleState:     uint8(state),
		}
		models = append(models, mongo.NewUpdateOneModel().
			SetFilter(outpointFilter(topic, &transaction.Outpoint{Txid: *txid, Index: vout})).
			SetUpdate(bson.D{{Key: "$setOnInsert", Value: doc}}).
			SetUpsert(true))
	}
	res, err := s.outputs.BulkWrite(ctx, models)
	if err != nil {
		// The claim stays: an over-count only keeps the BEEF longer than its outputs, never shorter.
		return err
	}
	if extra := n - res.UpsertedCount; extra > 0 {
		return s.releaseBeef(ctx, txid.String(), extra) // vouts that already existed were counted when they were written
	}
	return nil
}

// FindOutput returns the stored output or (nil, nil) when absent — the
// engine's callers (hydrateOneFormula, deleteUTXODeep, hydrateGASPNode)
// branch on a nil output, never on ErrNotFound.
func (s *Store) FindOutput(ctx context.Context, outpoint *transaction.Outpoint, topic *string, spent *bool, includeBEEF bool) (*engine.Output, error) {
	filter := bson.D{
		{Key: "txid", Value: outpoint.Txid.String()},
		{Key: "outputIndex", Value: outpoint.Index},
	}
	if topic != nil {
		filter = append(filter, bson.E{Key: "topic", Value: *topic})
	}
	if spent != nil {
		filter = append(filter, bson.E{Key: "spent", Value: *spent})
	}
	var doc outputDoc
	if err := s.outputs.FindOne(ctx, filter).Decode(&doc); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, nil
		}
		return nil, err
	}
	outs, err := s.toOutputs(ctx, []outputDoc{doc}, includeBEEF)
	if err != nil {
		return nil, err
	}
	return outs[0], nil
}

// decodeOutputDocs drains a cursor of whole output documents.
func decodeOutputDocs(ctx context.Context, cur *mongo.Cursor) ([]outputDoc, error) {
	defer cur.Close(ctx)
	var docs []outputDoc
	for cur.Next(ctx) {
		var doc outputDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		docs = append(docs, doc)
	}
	return docs, cur.Err()
}

// toOutputs maps documents to engine.Outputs in order, fetching the shared
// BEEF of their txids in one read when includeBEEF is set. Every output gets
// its own parsed *transaction.Beef: the engine merges into it in place.
func (s *Store) toOutputs(ctx context.Context, docs []outputDoc, includeBEEF bool) ([]*engine.Output, error) {
	var shared map[string][]byte
	if includeBEEF {
		var err error
		if shared, err = s.loadSharedBeefs(ctx, docs); err != nil {
			return nil, err
		}
	}
	outs := make([]*engine.Output, 0, len(docs))
	for i := range docs {
		out, err := docs[i].toOutput(includeBEEF, shared)
		if err != nil {
			return nil, err
		}
		outs = append(outs, out)
	}
	return outs, nil
}

// FindOutputs is positional: result[i] pairs with outpoints[i] and is nil
// when missing — engine.mergeExistingOutputs uses the slice index as the
// input vin.
func (s *Store) FindOutputs(ctx context.Context, outpoints []*transaction.Outpoint, topic string, spent *bool, includeBEEF bool) ([]*engine.Output, error) {
	results := make([]*engine.Output, len(outpoints))
	if len(outpoints) == 0 {
		return results, nil
	}
	ors := make(bson.A, 0, len(outpoints))
	for _, o := range outpoints {
		ors = append(ors, bson.D{
			{Key: "txid", Value: o.Txid.String()},
			{Key: "outputIndex", Value: o.Index},
		})
	}
	filter := bson.D{{Key: "topic", Value: topic}, {Key: "$or", Value: ors}}
	if spent != nil {
		filter = append(filter, bson.E{Key: "spent", Value: *spent})
	}
	cur, err := s.outputs.Find(ctx, filter)
	if err != nil {
		return nil, err
	}
	docs, err := decodeOutputDocs(ctx, cur)
	if err != nil {
		return nil, err
	}
	found, err := s.toOutputs(ctx, docs, includeBEEF)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]*engine.Output, len(outpoints))
	for _, out := range found {
		byKey[out.Outpoint.String()] = out
	}
	for i, o := range outpoints {
		results[i] = byKey[o.String()]
	}
	return results, nil
}

// FindOutputsForTransaction returns every topic's outputs for the txid
// (HandleNewMerkleProof updates all of them).
func (s *Store) FindOutputsForTransaction(ctx context.Context, txid *chainhash.Hash, includeBEEF bool) ([]*engine.Output, error) {
	cur, err := s.outputs.Find(ctx, bson.D{{Key: "txid", Value: txid.String()}})
	if err != nil {
		return nil, err
	}
	docs, err := decodeOutputDocs(ctx, cur)
	if err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return nil, nil
	}
	return s.toOutputs(ctx, docs, includeBEEF)
}

// FindUTXOsForTopic pages unspent outputs by insertion score: score > since,
// ascending, limited (0 = unlimited) — the shape GASP's initial-response
// pagination expects.
func (s *Store) FindUTXOsForTopic(ctx context.Context, topic string, since float64, limit uint32, includeBEEF bool) ([]*engine.Output, error) {
	filter := bson.D{
		{Key: "topic", Value: topic},
		{Key: "spent", Value: false},
		{Key: "score", Value: bson.D{{Key: "$gt", Value: since}}},
	}
	opts := options.Find().SetSort(bson.D{{Key: "score", Value: 1}})
	if limit > 0 {
		opts = opts.SetLimit(int64(limit))
	}
	cur, err := s.outputs.Find(ctx, filter, opts)
	if err != nil {
		return nil, err
	}
	docs, err := decodeOutputDocs(ctx, cur)
	if err != nil {
		return nil, err
	}
	return s.toOutputs(ctx, docs, includeBEEF)
}

// DeleteOutput removes one (topic, outpoint) document; deleting an
// already-gone output is not an error (deleteUTXODeep re-walks graphs). The
// txid's shared BEEF goes with its last output document.
func (s *Store) DeleteOutput(ctx context.Context, outpoint *transaction.Outpoint, topic string) error {
	var doc struct {
		BeefShared bool `bson:"beefShared"`
	}
	err := s.outputs.FindOneAndDelete(ctx, outpointFilter(topic, outpoint),
		options.FindOneAndDelete().SetProjection(bson.D{{Key: "beefShared", Value: 1}})).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil
	}
	if err != nil {
		return err
	}
	if doc.BeefShared {
		return s.releaseBeef(ctx, outpoint.Txid.String(), 1)
	}
	return nil
}

// MarkUTXOsAsSpent flags the topic's inputs of a newly submitted tx
// (engine.markTopicUTXOsSpent), recording the spending txid.
//
// FIX L: this is a COMPARE-AND-SWAP, not an unconditional write. The update
// matches only rows that are still unspent, or that this same transaction
// already marked (the idempotent resubmit — refusing that would strand a
// transaction whose first attempt died between marking and committing), and
// then checks the matched count. A shortfall means some coin is already
// spent by a different transaction: the rows this call DID take are handed
// back — only this call's topic and outpoints marked by this spender (V-15),
// never the spender's marks on another topic, which an earlier submit may have
// committed — and the error names the competitor. Without the check, two concurrent
// submits of conflicting spends both "succeeded" here and the double spend
// was left for Arcade's broadcast race to notice — or not.
//
// The error is deliberately NOT a topic-manager verdict: the HTTP layer
// classifies it as ERR_UNAVAILABLE (503, retryable), and the retry then meets
// the manager's own conflicting-spend gate, which answers the final
// ERR_INPUT_SPENT.
func (s *Store) MarkUTXOsAsSpent(ctx context.Context, outpoints []*transaction.Outpoint, topic string, spendTxid *chainhash.Hash) error {
	if len(outpoints) == 0 {
		return nil
	}
	ors := make(bson.A, 0, len(outpoints))
	for _, o := range outpoints {
		ors = append(ors, bson.D{
			{Key: "txid", Value: o.Txid.String()},
			{Key: "outputIndex", Value: o.Index},
		})
	}
	spender := ""
	set := bson.D{{Key: "spent", Value: true}}
	if spendTxid != nil {
		spender = spendTxid.String()
		set = append(set, bson.E{Key: "spendTxid", Value: spender})
	}
	claimable := bson.A{bson.D{{Key: "spent", Value: false}}}
	if spender != "" {
		claimable = append(claimable, bson.D{{Key: "spendTxid", Value: spender}})
	}
	res, err := s.outputs.UpdateMany(ctx,
		bson.D{
			{Key: "topic", Value: topic},
			{Key: "$and", Value: bson.A{
				bson.D{{Key: "$or", Value: ors}},
				bson.D{{Key: "$or", Value: claimable}},
			}},
		},
		bson.D{{Key: "$set", Value: set}})
	if err != nil {
		return err
	}
	if res.MatchedCount == int64(len(outpoints)) {
		return nil
	}
	conflict := s.describeSpendConflict(ctx, topic, ors, spender)
	if spender != "" {
		// V-15: only this call's topic and outpoints. The spender's marks on any other topic belong to another
		// call — on a retry naming an extra topic, to a topic an earlier submit committed and broadcast.
		if _, uerr := s.outputs.UpdateMany(ctx,
			bson.D{
				{Key: "topic", Value: topic},
				{Key: "spendTxid", Value: spender},
				{Key: "$or", Value: ors},
			},
			bson.D{
				{Key: "$set", Value: bson.D{{Key: "spent", Value: false}}},
				{Key: "$unset", Value: bson.D{{Key: "spendTxid", Value: ""}}},
			}); uerr != nil {
			log.Printf("engine store: rolling back partial spend marks of %s on %s failed (state may need manual repair): %v", spender, topic, uerr)
		}
	}
	return fmt.Errorf("enginestore: refusing to mark inputs spent for %s: %s", spenderLabel(spender), conflict)
}

func spenderLabel(spender string) string {
	if spender == "" {
		return "an unnamed transaction"
	}
	return spender
}

// describeSpendConflict names the first already-spent outpoint and the
// transaction holding it, for the CAS failure message.
func (s *Store) describeSpendConflict(ctx context.Context, topic string, ors bson.A, spender string) string {
	filter := bson.D{
		{Key: "topic", Value: topic},
		{Key: "spent", Value: true},
		{Key: "$or", Value: ors},
	}
	if spender != "" {
		filter = append(filter, bson.E{Key: "spendTxid", Value: bson.D{{Key: "$ne", Value: spender}}})
	}
	var doc outputDoc
	if err := s.outputs.FindOne(ctx, filter).Decode(&doc); err != nil {
		if err == mongo.ErrNoDocuments {
			return "an input is no longer available on this topic"
		}
		return "conflict lookup failed: " + err.Error()
	}
	return fmt.Sprintf("input %s.%d is already spent by %s", doc.Txid, doc.OutputIndex, doc.SpendTxid)
}

// SpendStateOf reports the transaction that marked (topic, txid.vout) spent,
// or "" when the coin is live or no document exists for it at all. It backs
// the topic manager's FIX L conflicting-spend gate. Not part of
// engine.Storage.
func (s *Store) SpendStateOf(ctx context.Context, topic, txid string, vout uint32) (string, error) {
	var doc outputDoc
	err := s.outputs.FindOne(ctx,
		bson.D{
			{Key: "topic", Value: topic},
			{Key: "txid", Value: txid},
			{Key: "outputIndex", Value: vout},
		},
		options.FindOne().SetProjection(bson.D{
			{Key: "spent", Value: 1},
			{Key: "spendTxid", Value: 1},
		}),
	).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !doc.Spent {
		return "", nil
	}
	return doc.SpendTxid, nil
}

// IsUnspent reports whether an output document for (topic, txid.vout) exists
// and is unspent. It is the eviction restore's liveness test (wire contract
// §9.12 / the TS overlay's knexEvictionCoins.isUnspent): a token row is handed
// back only for a coin that is live again. Unlike SpendStateOf, a missing
// document is NOT live — restoring a row for it would mint a phantom. Not part
// of engine.Storage.
func (s *Store) IsUnspent(ctx context.Context, topic, txid string, vout uint32) (bool, error) {
	var doc outputDoc
	err := s.outputs.FindOne(ctx,
		bson.D{
			{Key: "topic", Value: topic},
			{Key: "txid", Value: txid},
			{Key: "outputIndex", Value: vout},
		},
		options.FindOne().SetProjection(bson.D{{Key: "spent", Value: 1}}),
	).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !doc.Spent, nil
}

// AdmittedOutputIndexes lists, ascending, the output indexes this topic
// admitted for txid — spent ones included, and ones retention pruned, because
// admission is history, not current liquidity. It is FIX C's fallback source of outputsToAdmit when the
// mandalaAdmissions row is missing but the engine's applied-transaction store
// still proves the transaction went through the topic. Not part of
// engine.Storage.
func (s *Store) AdmittedOutputIndexes(ctx context.Context, topic, txid string) ([]uint32, error) {
	cur, err := s.outputs.Find(ctx,
		bson.D{{Key: "topic", Value: topic}, {Key: "txid", Value: txid}},
		options.Find().SetProjection(bson.D{{Key: "outputIndex", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	out := []uint32{}
	for cur.Next(ctx) {
		var doc outputDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		out = append(out, doc.OutputIndex)
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	// Retention-pruned vouts were admitted too: without them a fallback record would be a subset (retention.go).
	pruned, err := s.prunedVouts(ctx, topic, txid)
	if err != nil {
		return nil, err
	}
	for _, v := range pruned {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out, nil
}

// UnmarkSpentBySpendTxid reverses MarkUTXOsAsSpent for every output document
// whose spendTxid matches: spent flips back to false and spendTxid is
// cleared, across all topics. It is NOT part of engine.Storage — it exists
// because go-overlay-services v1.3.7's Submit marks inputs spent BEFORE
// broadcasting and never unwinds on broadcast failure (ErrorOnBroadcastFailure
// is still unread). Its reach is every topic, so it may only run where the
// transaction's spends are void on every topic (V-15 audit); its callers are
// wiring's broadcast-failure compensation, which skips a txid applied on any
// topic (V-14), and wiring's terminal-status eviction, which holds every topic
// the transaction touched exclusively.
// MarkUTXOsAsSpent's CAS rollback does not use it. Returns the number of
// documents modified (0 when nothing matched — re-running is a harmless no-op).
func (s *Store) UnmarkSpentBySpendTxid(ctx context.Context, spendTxid string) (int64, error) {
	res, err := s.outputs.UpdateMany(ctx,
		bson.D{{Key: "spendTxid", Value: spendTxid}},
		bson.D{
			{Key: "$set", Value: bson.D{{Key: "spent", Value: false}}},
			{Key: "$unset", Value: bson.D{{Key: "spendTxid", Value: ""}}},
		})
	if err != nil {
		return 0, err
	}
	return res.ModifiedCount, nil
}

// FindOutputsByTxid lists the distinct outpoints of every stored output of
// txid, deduped across topics. Not part of engine.Storage — it feeds the
// terminal-status eviction path (wiring's EvictTx notifies OutputEvicted per
// outpoint before deleting).
func (s *Store) FindOutputsByTxid(ctx context.Context, txid string) ([]*transaction.Outpoint, error) {
	cur, err := s.outputs.Find(ctx, bson.D{{Key: "txid", Value: txid}},
		options.Find().SetProjection(bson.D{
			{Key: "txid", Value: 1},
			{Key: "outputIndex", Value: 1},
		}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	seen := make(map[uint32]bool)
	var ops []*transaction.Outpoint
	for cur.Next(ctx) {
		var doc outputDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		if seen[doc.OutputIndex] {
			continue // same outpoint under another topic
		}
		seen[doc.OutputIndex] = true
		h, err := chainhash.NewHashFromHex(doc.Txid)
		if err != nil {
			return nil, fmt.Errorf("enginestore: bad stored txid %q: %w", doc.Txid, err)
		}
		ops = append(ops, &transaction.Outpoint{Txid: *h, Index: doc.OutputIndex})
	}
	return ops, cur.Err()
}

// SpendersOf lists, sorted and once each, the transactions that spent any of
// txid's outputs on any topic: the spendTxid MarkUTXOsAsSpent recorded, and
// the txid of every outpoint in consumedBy (set when the spender admitted
// outputs that retain the coin). Not part of engine.Storage — terminal-status
// eviction walks it to find the admitted descendants of the transaction it
// evicts. consumedBy matters there: evicting a spender clears its spendTxid
// marks first, so a spender whose eviction failed part-way is still named by
// consumedBy until the parent's own outputs are deleted. An output marked
// spent with neither is an error: its spender cannot be named, so the caller
// cannot know whether something still stands on that output.
func (s *Store) SpendersOf(ctx context.Context, txid string) ([]string, error) {
	cur, err := s.outputs.Find(ctx,
		bson.D{{Key: "txid", Value: txid}},
		options.Find().SetProjection(bson.D{
			{Key: "topic", Value: 1},
			{Key: "outputIndex", Value: 1},
			{Key: "spent", Value: 1},
			{Key: "spendTxid", Value: 1},
			{Key: "consumedBy", Value: 1},
		}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []string
	add := func(t string) {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	for cur.Next(ctx) {
		var doc outputDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		if doc.Spent && doc.SpendTxid == "" && len(doc.ConsumedBy) == 0 {
			return nil, fmt.Errorf("enginestore: %s.%d on %s is spent by an unrecorded transaction", txid, doc.OutputIndex, doc.Topic)
		}
		if doc.Spent && doc.SpendTxid != "" {
			add(doc.SpendTxid)
		}
		for _, c := range doc.ConsumedBy {
			add(c.Txid)
		}
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}

// StoredProof is the block a stored merkle proof places a transaction in.
type StoredProof struct {
	MerkleRoot  string
	BlockHeight uint32
}

// MerkleProofs lists, once each, the (root, height) of every stored validated or immutable proof of txid on any topic:
// the engine's own evidence that it is in a block. An invalidated proof (ReconcileMerkleRoot) is not listed. Eviction
// re-checks each root against the chain tracker before treating it as evidence, since a reorg leaves it stored.
func (s *Store) MerkleProofs(ctx context.Context, txid string) ([]StoredProof, error) {
	cur, err := s.outputs.Find(ctx, bson.D{
		{Key: "txid", Value: txid},
		{Key: "merkleState", Value: bson.D{{Key: "$in", Value: bson.A{uint8(engine.MerkleStateValidated), uint8(engine.MerkleStateImmutable)}}}},
	}, options.Find().SetProjection(bson.D{{Key: "merkleRoot", Value: 1}, {Key: "blockHeight", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []StoredProof
	for cur.Next(ctx) {
		var doc outputDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		p := StoredProof{MerkleRoot: doc.MerkleRoot, BlockHeight: doc.BlockHeight}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, cur.Err()
}

// HasEngineFootprint reports whether the engine took txid in: an applied record on some topic, or a spend mark by
// txid on some output. A transaction known only from a provisional admission record (a submit that failed before the
// engine touched anything) has none.
func (s *Store) HasEngineFootprint(ctx context.Context, txid string) (bool, error) {
	n, err := s.applied.CountDocuments(ctx, bson.D{{Key: "txid", Value: txid}}, options.Count().SetLimit(1))
	if err != nil || n > 0 {
		return n > 0, err
	}
	n, err = s.outputs.CountDocuments(ctx, bson.D{{Key: "spendTxid", Value: txid}}, options.Count().SetLimit(1))
	return n > 0, err
}

// OutputTopics lists, sorted and once each, every topic holding an output document of txid; []string{} when none.
// Not part of engine.Storage — terminal-status eviction locks these topics before it deletes the outputs.
func (s *Store) OutputTopics(ctx context.Context, txid string) ([]string, error) {
	var topics []string
	if err := s.outputs.Distinct(ctx, "topic", bson.D{{Key: "txid", Value: txid}}).Decode(&topics); err != nil {
		return nil, err
	}
	if topics == nil {
		topics = []string{}
	}
	slices.Sort(topics)
	return topics, nil
}

// DeleteOutputsByTxid removes every output document of txid across all
// topics (terminal-status eviction), and with them the txid's shared BEEF.
// Deleting an unknown txid is a no-op.
func (s *Store) DeleteOutputsByTxid(ctx context.Context, txid string) error {
	shared, err := s.outputs.DeleteMany(ctx, bson.D{{Key: "txid", Value: txid}, {Key: "beefShared", Value: true}})
	if err != nil {
		return err
	}
	if _, err := s.outputs.DeleteMany(ctx, bson.D{{Key: "txid", Value: txid}}); err != nil {
		return err
	}
	if shared.DeletedCount > 0 {
		return s.releaseBeef(ctx, txid, shared.DeletedCount)
	}
	return nil
}

// RawTxHexByTxid reconstructs the raw transaction hex for txid from the BEEF
// stored for it (txBeefBytes), or, once retention pruned every output of txid,
// from the raw tx it kept — the concrete method the /admin/activity route
// (Task 17) is built over.
// Returns (_, false, nil) when no stored output carries this txid at all —
// not an error, mirroring FindOutput's nil-on-missing contract.
func (s *Store) RawTxHexByTxid(ctx context.Context, txid string) (string, bool, error) {
	h, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		return "", false, fmt.Errorf("enginestore: bad txid %q: %w", txid, err)
	}
	raw, found, err := s.txBeefBytes(ctx, txid)
	if err != nil {
		return "", false, err
	}
	if !found {
		return s.prunedRawTxHex(ctx, txid)
	}
	beef, err := transaction.NewBeefFromBytes(raw)
	if err != nil {
		return "", false, fmt.Errorf("enginestore: stored BEEF for %s unparseable: %w", txid, err)
	}
	tx := beef.FindTransactionByHash(h)
	if tx == nil {
		return "", false, nil
	}
	return tx.Hex(), true, nil
}

// rawTxFilter selects the pre-split output documents of txid, which carry their BEEF inline (the txid index serves
// it). txBeefBytes reads one of them only when the txid has no engineBeefs document.
func rawTxFilter(txid string) bson.D {
	return bson.D{{Key: "txid", Value: txid}, {Key: "beef", Value: bson.D{{Key: "$exists", Value: true}}}}
}

// rawTxReaders bounds the concurrent reads of one RawTxHexesByTxid call.
const rawTxReaders = 8

// RawTxHexesByTxid is RawTxHexByTxid for many txids: one single-document read per txid (at most rawTxReaders at a
// time), so a txid with many outputs ships one BEEF, not one per output. Txids with no such document, or whose BEEF
// lacks them, are absent. A malformed txid or an unparseable BEEF is an error.
func (s *Store) RawTxHexesByTxid(ctx context.Context, txids []string) (map[string]string, error) {
	out := make(map[string]string, len(txids))
	for _, txid := range txids {
		if _, err := chainhash.NewHashFromHex(txid); err != nil {
			return nil, fmt.Errorf("enginestore: bad txid %q: %w", txid, err)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	slots := make(chan struct{}, rawTxReaders)
	for _, txid := range txids {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			hex, ok, err := s.RawTxHexByTxid(ctx, txid)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil && firstErr == nil:
				firstErr = err
				cancel()
			case err == nil && ok:
				out[txid] = hex
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// OutputBeefBytes returns the BEEF bytes stored for one (topic, txid, vout) —
// exactly what InsertOutputs recorded, spent or not — or (nil, false, nil)
// when the topic never admitted that outpoint. It backs the
// /admin/registry/beef and /admin/asset-auth/beef recovery routes (A10/A17),
// which hand a wallet the graph it needs to re-spend a chain head.
func (s *Store) OutputBeefBytes(ctx context.Context, topic, txid string, vout uint32) ([]byte, bool, error) {
	var doc outputDoc
	err := s.outputs.FindOne(ctx,
		bson.D{
			{Key: "topic", Value: topic},
			{Key: "txid", Value: txid},
			{Key: "outputIndex", Value: vout},
		},
		options.FindOne().SetProjection(beefProjection()),
	).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	raw, err := s.beefOf(ctx, &doc)
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 {
		return nil, false, nil
	}
	return raw, true, nil
}

// DeleteAppliedTransactionsByTxid removes the applied-transaction records of
// txid across all topics, so a later re-submit of the same tx is not treated
// as a duplicate (terminal-status eviction). Unknown txid is a no-op.
func (s *Store) DeleteAppliedTransactionsByTxid(ctx context.Context, txid string) error {
	_, err := s.applied.DeleteMany(ctx, bson.D{{Key: "txid", Value: txid}})
	return err
}

// UpdateConsumedBy replaces the consumedBy list wholesale — the engine
// always passes the complete new slice (append on retain, shrink on
// deleteUTXODeep).
func (s *Store) UpdateConsumedBy(ctx context.Context, outpoint *transaction.Outpoint, topic string, consumedBy []*transaction.Outpoint) error {
	docs := toOutpointDocs(consumedBy)
	if docs == nil {
		docs = []outpointDoc{}
	}
	_, err := s.outputs.UpdateOne(ctx, outpointFilter(topic, outpoint),
		bson.D{{Key: "$set", Value: bson.D{{Key: "consumedBy", Value: docs}}}})
	return err
}

// UpdateTransactionBEEF swaps in the re-proved BEEF for every output of the
// txid across topics (engine.updateMerkleProof), refreshing the stored
// merkle facts; block height/idx stay put because the engine follows up
// with UpdateOutputBlockHeight for the outputs it re-anchored. The BEEF goes
// to the txid's engineBeefs document and to the inline field of any pre-split
// output document. When it proves the txid with a proof its descendants were
// not compacted with yet, every other stored BEEF carrying the txid is
// compacted to it (compactDescendants) — once per proof, although the engine
// calls this once per output of the txid.
func (s *Store) UpdateTransactionBEEF(ctx context.Context, txid *chainhash.Hash, beef *transaction.Beef) error {
	entry, err := entryFor(txid, beef)
	if err != nil {
		return err
	}
	root, state, height, _ := proofInfo(beef, txid)
	var prior struct {
		MerkleRoot string `bson:"merkleRoot"`
	}
	if root != "" { // a txid with only pre-split outputs has no compactedProof: compare the stored root instead
		if err := s.outputs.FindOne(ctx, bson.D{{Key: "txid", Value: txid.String()}},
			options.FindOne().SetProjection(bson.D{{Key: "merkleRoot", Value: 1}})).Decode(&prior); err != nil && err != mongo.ErrNoDocuments {
			return err
		}
	}
	set := bson.D{{Key: "merkleState", Value: uint8(state)}}
	if root != "" {
		set = append(set, bson.E{Key: "merkleRoot", Value: root})
	}
	update := bson.D{{Key: "$set", Value: set}}
	if root == "" {
		update = append(update, bson.E{Key: "$unset", Value: bson.D{{Key: "merkleRoot", Value: ""}}})
	}
	if _, err := s.outputs.UpdateMany(ctx, bson.D{{Key: "txid", Value: txid.String()}}, update); err != nil {
		return err
	}
	if _, err := s.outputs.UpdateMany(ctx,
		bson.D{{Key: "txid", Value: txid.String()}, {Key: "beefShared", Value: bson.D{{Key: "$ne", Value: true}}}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "beef", Value: entry.beef}}}}); err != nil {
		return err
	}
	if err := s.replaceBeef(ctx, txid.String(), entry); err != nil {
		return err
	}
	if root == "" {
		return nil
	}
	key := fmt.Sprintf("%d:%s", height, root)
	compact, err := s.claimCompaction(ctx, txid.String(), key, prior.MerkleRoot != root)
	if err != nil {
		return err
	}
	if compact {
		s.compactDescendants(ctx, txid, subjectProof(beef, txid).Bytes())
	}
	return nil
}

// UpdateOutputBlockHeight anchors one output after HandleNewMerkleProof.
func (s *Store) UpdateOutputBlockHeight(ctx context.Context, outpoint *transaction.Outpoint, topic string, blockHeight uint32, blockIndex uint64) error {
	_, err := s.outputs.UpdateOne(ctx, outpointFilter(topic, outpoint),
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "blockHeight", Value: blockHeight},
			{Key: "blockIdx", Value: blockIndex},
		}}})
	return err
}

// InsertAppliedTransaction records (topic, txid) once; a duplicate-key hit
// is success — the engine's submit pipeline may race its own
// DoesAppliedTransactionExist pre-check.
func (s *Store) InsertAppliedTransaction(ctx context.Context, tx *overlay.AppliedTransaction) error {
	_, err := s.applied.InsertOne(ctx, bson.D{
		{Key: "topic", Value: tx.Topic},
		{Key: "txid", Value: tx.Txid.String()},
	})
	if mongo.IsDuplicateKeyError(err) {
		return nil
	}
	return err
}

// DoesAppliedTransactionExist is Submit's per-topic dupe gate.
func (s *Store) DoesAppliedTransactionExist(ctx context.Context, tx *overlay.AppliedTransaction) (bool, error) {
	n, err := s.applied.CountDocuments(ctx, bson.D{
		{Key: "topic", Value: tx.Topic},
		{Key: "txid", Value: tx.Txid.String()},
	}, options.Count().SetLimit(1))
	return n > 0, err
}

// UpdateLastInteraction upserts the GASP sync high-water mark per
// (host, topic).
func (s *Store) UpdateLastInteraction(ctx context.Context, host, topic string, since float64) error {
	_, err := s.interactions.UpdateOne(ctx,
		bson.D{{Key: "host", Value: host}, {Key: "topic", Value: topic}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "score", Value: since}}}},
		options.UpdateOne().SetUpsert(true))
	return err
}

// GetLastInteraction returns 0 when no record exists (interface contract).
func (s *Store) GetLastInteraction(ctx context.Context, host, topic string) (float64, error) {
	var doc struct {
		Score float64 `bson:"score"`
	}
	err := s.interactions.FindOne(ctx,
		bson.D{{Key: "host", Value: host}, {Key: "topic", Value: topic}}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return doc.Score, nil
}

// FindOutpointsByMerkleState projects just the outpoints in a given state
// (SyncInvalidatedOutputs pages Invalidated ones, limit 1000).
func (s *Store) FindOutpointsByMerkleState(ctx context.Context, topic string, state engine.MerkleState, limit uint32) ([]*transaction.Outpoint, error) {
	opts := options.Find().SetProjection(bson.D{
		{Key: "txid", Value: 1},
		{Key: "outputIndex", Value: 1},
	})
	if limit > 0 {
		opts = opts.SetLimit(int64(limit))
	}
	cur, err := s.outputs.Find(ctx, bson.D{
		{Key: "topic", Value: topic},
		{Key: "merkleState", Value: uint8(state)},
	}, opts)
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var ops []*transaction.Outpoint
	for cur.Next(ctx) {
		var doc outputDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		h, err := chainhash.NewHashFromHex(doc.Txid)
		if err != nil {
			return nil, fmt.Errorf("enginestore: bad stored txid %q: %w", doc.Txid, err)
		}
		ops = append(ops, &transaction.Outpoint{Txid: *h, Index: doc.OutputIndex})
	}
	return ops, cur.Err()
}

// ReconcileMerkleRoot applies the storage.go doc-comment contract to every
// output claiming the given block height: matching stored roots become
// Validated, non-matching (non-null) roots become Invalidated, null roots
// stay Unmined. Immutable promotion ("if old enough") is intentionally not
// implemented: storage has no current-chain-height source to age against —
// see the Task 12 report's judgment calls.
func (s *Store) ReconcileMerkleRoot(ctx context.Context, topic string, blockHeight uint32, merkleRoot *chainhash.Hash) error {
	rootHex := merkleRoot.String()
	base := bson.D{
		{Key: "topic", Value: topic},
		{Key: "blockHeight", Value: blockHeight},
	}
	if _, err := s.outputs.UpdateMany(ctx,
		append(base, bson.E{Key: "merkleRoot", Value: rootHex}),
		bson.D{{Key: "$set", Value: bson.D{{Key: "merkleState", Value: uint8(engine.MerkleStateValidated)}}}},
	); err != nil {
		return err
	}
	_, err := s.outputs.UpdateMany(ctx,
		append(base, bson.E{Key: "merkleRoot", Value: bson.D{
			{Key: "$exists", Value: true},
			{Key: "$nin", Value: bson.A{rootHex, ""}},
		}}),
		bson.D{{Key: "$set", Value: bson.D{{Key: "merkleState", Value: uint8(engine.MerkleStateInvalidated)}}}},
	)
	return err
}

// LoadAncillaryBeef merges the output's AncillaryTxids into output.Beef.
// Ancillary transactions that already ride inside the stored BEEF are
// no-ops; otherwise the tx's own stored BEEF is merged (txBeefBytes). A txid known nowhere is an error — the caller asked for the
// full BEEF and it cannot be assembled.
func (s *Store) LoadAncillaryBeef(ctx context.Context, output *engine.Output) error {
	if len(output.AncillaryTxids) == 0 {
		return nil
	}
	if output.Beef == nil {
		return fmt.Errorf("enginestore: LoadAncillaryBeef on output %s with nil Beef", output.Outpoint.String())
	}
	for _, txid := range output.AncillaryTxids {
		if output.Beef.FindTransactionByHash(txid) != nil {
			continue
		}
		raw, found, err := s.txBeefBytes(ctx, txid.String())
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("enginestore: ancillary beef for %s: %w", txid.String(), engine.ErrNotFound)
		}
		if err := output.Beef.MergeBeefBytes(raw); err != nil {
			return fmt.Errorf("enginestore: merge ancillary beef %s: %w", txid.String(), err)
		}
	}
	return nil
}

// --- mandala.EngineOutputReader and the token-topic host reads ---
//
// Plan D-2: these use only builtin and go-sdk types, so *Store satisfies mandala.EngineOutputReader
// directly and enginestore never imports mandala.

// FindAdmittedOutput returns the locking script and satoshis of (topic, txid.vout), read from the
// BEEF stored with that output document. A spent or absent output reads found=false (TS
// EngineOutputReader: "a spent output MUST read as null"). A document whose BEEF is empty,
// unparseable, lacks the transaction or the output is an error: the owner-index repair fails
// closed on it rather than treating a corrupt store as "not admitted".
func (s *Store) FindAdmittedOutput(ctx context.Context, txid string, vout uint32, topic string) ([]byte, uint64, bool, error) {
	var doc outputDoc
	err := s.outputs.FindOne(ctx,
		bson.D{
			{Key: "topic", Value: topic},
			{Key: "txid", Value: txid},
			{Key: "outputIndex", Value: vout},
		},
		options.FindOne().SetProjection(append(beefProjection(), bson.E{Key: "spent", Value: 1})),
	).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	if doc.Spent {
		return nil, 0, false, nil
	}
	raw, err := s.beefOf(ctx, &doc)
	if err != nil {
		return nil, 0, false, err
	}
	script, satoshis, err := storedOutputScript(raw, txid, vout, topic)
	if err != nil {
		return nil, 0, false, err
	}
	return script, satoshis, true, nil
}

// AdmittedOutputState is FindAdmittedOutput without the spent filter, in one read of the output document: the
// locking script of (topic, txid.vout) from its stored BEEF, spent or not, whether it is marked spent, and the
// transaction that marked it (spendTxid, "" while unspent); found=false only when no document exists. The same
// BEEF faults are errors. It backs the §4.2a repair's self-spend rule (V-16): a coin marked spent by the very
// transaction being validated is still that transaction's to spend. Not part of engine.Storage.
func (s *Store) AdmittedOutputState(ctx context.Context, txid string, vout uint32, topic string) ([]byte, bool, string, bool, error) {
	var doc outputDoc
	err := s.outputs.FindOne(ctx,
		bson.D{
			{Key: "topic", Value: topic},
			{Key: "txid", Value: txid},
			{Key: "outputIndex", Value: vout},
		},
		options.FindOne().SetProjection(append(beefProjection(), bson.E{Key: "spent", Value: 1}, bson.E{Key: "spendTxid", Value: 1})),
	).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, false, "", false, nil
	}
	if err != nil {
		return nil, false, "", false, err
	}
	raw, err := s.beefOf(ctx, &doc)
	if err != nil {
		return nil, false, "", false, err
	}
	script, _, err := storedOutputScript(raw, txid, vout, topic)
	if err != nil {
		return nil, false, "", false, err
	}
	if !doc.Spent {
		return script, false, "", true, nil
	}
	return script, true, doc.SpendTxid, true, nil
}

// OutputSpendStates reads, in one query and without the BEEF, whether each of ops has an output document on topic
// (a key of the result) and whether it is marked spent (its value); outpoints with no document are absent. The
// query reads the unique {topic, txid, outputIndex} index at the asked outpoints only (outputSpendStatesFilter). It
// backs the color-* lookups, which need no script. Not part of engine.Storage.
func (s *Store) OutputSpendStates(ctx context.Context, topic string, ops []transaction.Outpoint) (map[transaction.Outpoint]bool, error) {
	out := make(map[transaction.Outpoint]bool, len(ops))
	if len(ops) == 0 {
		return out, nil
	}
	asked := make(map[transaction.Outpoint]bool, len(ops))
	for _, op := range ops {
		asked[op] = true
	}
	cur, err := s.outputs.Find(ctx, outputSpendStatesFilter(topic, ops),
		options.Find().SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "txid", Value: 1}, {Key: "outputIndex", Value: 1}, {Key: "spent", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var doc struct {
			Txid        string `bson:"txid"`
			OutputIndex uint32 `bson:"outputIndex"`
			Spent       bool   `bson:"spent"`
		}
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		h, err := chainhash.NewHashFromHex(doc.Txid)
		if err != nil {
			return nil, fmt.Errorf("enginestore: bad stored txid %q: %w", doc.Txid, err)
		}
		if op := (transaction.Outpoint{Txid: *h, Index: doc.OutputIndex}); asked[op] {
			out[op] = doc.Spent
		}
	}
	return out, cur.Err()
}

// outputSpendStatesFilter is an $or with one arm per asked txid, each {topic, txid, outputIndex $in that txid's asked
// vouts}, so it matches exactly the asked outpoints (never the cross pairs of their txids and vouts) and every arm is
// one range of the unique {topic, txid, outputIndex} index (topic sits in each arm, so no topic-only index wins).
func outputSpendStatesFilter(topic string, ops []transaction.Outpoint) bson.D {
	var txids []string
	vouts := map[string]bson.A{}
	seen := map[transaction.Outpoint]bool{}
	for _, op := range ops {
		if seen[op] {
			continue
		}
		seen[op] = true
		t := op.Txid.String()
		if _, ok := vouts[t]; !ok {
			txids = append(txids, t)
		}
		vouts[t] = append(vouts[t], op.Index)
	}
	or := make(bson.A, 0, len(txids))
	for _, t := range txids {
		or = append(or, bson.D{{Key: "topic", Value: topic}, {Key: "txid", Value: t}, {Key: "outputIndex", Value: bson.D{{Key: "$in", Value: vouts[t]}}}})
	}
	return bson.D{{Key: "$or", Value: or}}
}

// storedOutputScript decodes output vout of txid from an output document's stored BEEF (fail closed on any fault).
func storedOutputScript(beefBytes []byte, txid string, vout uint32, topic string) ([]byte, uint64, error) {
	if len(beefBytes) == 0 {
		return nil, 0, fmt.Errorf("enginestore: %s.%d on %s has no stored BEEF", txid, vout, topic)
	}
	h, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		return nil, 0, fmt.Errorf("enginestore: bad txid %q: %w", txid, err)
	}
	beef, err := transaction.NewBeefFromBytes(beefBytes)
	if err != nil {
		return nil, 0, fmt.Errorf("enginestore: stored BEEF for %s.%d on %s unparseable: %w", txid, vout, topic, err)
	}
	tx := beef.FindTransactionByHash(h)
	if tx == nil {
		return nil, 0, fmt.Errorf("enginestore: stored BEEF for %s.%d on %s does not carry the transaction", txid, vout, topic)
	}
	if uint64(vout) >= uint64(len(tx.Outputs)) || tx.Outputs[vout].LockingScript == nil {
		return nil, 0, fmt.Errorf("enginestore: stored transaction %s has no output %d", txid, vout)
	}
	out := tx.Outputs[vout]
	return append([]byte(nil), out.LockingScript.Bytes()...), out.Satoshis, nil
}

// ListUnspentAdmittedOutputs pages the unspent outputs of topic by the keyset (txid, outputIndex)
// ascending, strictly after `after` (nil = from the start), at most limit per page. Unlike
// FindUTXOsForTopic's shared-score paging (F/gaps G15) it never skips a sibling cut at a page edge.
// The unique {topic, txid, outputIndex} index serves the sort; spent is a residual filter (F/gaps C9).
func (s *Store) ListUnspentAdmittedOutputs(ctx context.Context, topic string, after *transaction.Outpoint, limit int) ([]transaction.Outpoint, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("enginestore: ListUnspentAdmittedOutputs limit must be positive, got %d", limit)
	}
	filter := bson.D{{Key: "topic", Value: topic}, {Key: "spent", Value: false}}
	if after != nil {
		a := after.Txid.String()
		filter = append(filter, bson.E{Key: "$or", Value: bson.A{
			bson.D{{Key: "txid", Value: bson.D{{Key: "$gt", Value: a}}}},
			bson.D{{Key: "txid", Value: a}, {Key: "outputIndex", Value: bson.D{{Key: "$gt", Value: after.Index}}}},
		}})
	}
	cur, err := s.outputs.Find(ctx, filter, options.Find().
		SetSort(bson.D{{Key: "txid", Value: 1}, {Key: "outputIndex", Value: 1}}).
		SetLimit(int64(limit)).
		SetProjection(bson.D{{Key: "txid", Value: 1}, {Key: "outputIndex", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	out := []transaction.Outpoint{}
	for cur.Next(ctx) {
		var doc struct {
			Txid        string `bson:"txid"`
			OutputIndex uint32 `bson:"outputIndex"`
		}
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		h, err := chainhash.NewHashFromHex(doc.Txid)
		if err != nil {
			return nil, fmt.Errorf("enginestore: bad stored txid %q: %w", doc.Txid, err)
		}
		out = append(out, transaction.Outpoint{Txid: *h, Index: doc.OutputIndex})
	}
	return out, cur.Err()
}

// AppliedTopics lists, sorted, every topic with an engineAppliedTransactions record for txid;
// []string{} when none. It is the per-topic dupe proof the /submit known-verdict path and the
// applied-admission proof read (plan D-8).
func (s *Store) AppliedTopics(ctx context.Context, txid string) ([]string, error) {
	cur, err := s.applied.Find(ctx, bson.D{{Key: "txid", Value: txid}},
		options.Find().SetProjection(bson.D{{Key: "topic", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	topics := []string{}
	for cur.Next(ctx) {
		var doc struct {
			Topic string `bson:"topic"`
		}
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		topics = append(topics, doc.Topic)
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	slices.Sort(topics)
	return topics, nil
}

// OutputBeefWhere scans every document of (txid, vout) across topics in topic order and returns
// the stored BEEF and topic of the first one whose topic accept approves and whose BEEF is
// non-empty, spent or not; found=false when none qualifies. A nil accept approves every topic. It
// backs the recovery routes that have no topic in their URL (TT A1.5).
func (s *Store) OutputBeefWhere(ctx context.Context, txid string, vout uint32, accept func(topic string) bool) ([]byte, string, bool, error) {
	cur, err := s.outputs.Find(ctx,
		bson.D{{Key: "txid", Value: txid}, {Key: "outputIndex", Value: vout}},
		options.Find().
			SetSort(bson.D{{Key: "topic", Value: 1}}).
			SetProjection(append(beefProjection(), bson.E{Key: "topic", Value: 1})))
	if err != nil {
		return nil, "", false, err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var doc outputDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, "", false, err
		}
		if accept != nil && !accept(doc.Topic) {
			continue
		}
		raw, err := s.beefOf(ctx, &doc)
		if err != nil {
			return nil, "", false, err
		}
		if len(raw) > 0 {
			return raw, doc.Topic, true, nil
		}
	}
	return nil, "", false, cur.Err()
}
