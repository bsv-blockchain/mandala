package enginestore

// Task 12 tests: in-repo Mongo implementation of go-overlay-services v1.3.7
// engine.Storage. Every test exercises the storage exactly the way
// engine.go's call sites do (positional FindOutputs, nil-on-missing
// FindOutput, LoadAncillaryBeef merge, ReconcileMerkleRoot state moves).
//
// Requires Mongo at localhost:27017: testDB goes through testmongo.DB, the one
// skip path, with the database mandala3_test_engine (dropped before and after).

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

const topic = "tm_mandala"

// topicVar is an addressable copy of topic for FindOutput's *string param.
var topicVar = topic

func testDB(t *testing.T) *mongo.Database {
	t.Helper()
	return testmongo.DB(t, "mandala3_test_engine")
}

// newTx builds a distinct minimal transaction: one dummy input (fill byte
// makes txids differ) and n outputs.
func newTx(fill byte, outputs int) *transaction.Transaction {
	tx := transaction.NewTransaction()
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = fill
	}
	h, err := chainhash.NewHash(raw)
	if err != nil {
		panic(err)
	}
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID:       h,
		SourceTxOutIndex: 0,
		UnlockingScript:  &script.Script{},
	})
	for i := 0; i < outputs; i++ {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: uint64(i + 1), LockingScript: &script.Script{}})
	}
	return tx
}

// addProof attaches a single-leaf merkle path (a 1-tx block) at the given
// height and returns the merkle root the path computes.
func addProof(t *testing.T, tx *transaction.Transaction, height uint32) *chainhash.Hash {
	t.Helper()
	txid := tx.TxID()
	isTxid := true
	tx.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{
		{{Offset: 0, Hash: txid, Txid: &isTxid}},
	})
	root, err := tx.MerklePath.ComputeRoot(txid)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func beefFor(t *testing.T, txs ...*transaction.Transaction) *transaction.Beef {
	t.Helper()
	beef := transaction.NewBeefV2()
	for _, tx := range txs {
		if _, err := beef.MergeTransaction(tx); err != nil {
			t.Fatal(err)
		}
	}
	return beef
}

func op(txid *chainhash.Hash, vout uint32) *transaction.Outpoint {
	return &transaction.Outpoint{Txid: *txid, Index: vout}
}

// mustNew builds a Store and fails the test if index creation does not succeed
// — New aborts on that (wire contract §9.9), so tests must too rather than
// running against a half-indexed database.
func mustNew(t *testing.T, db *mongo.Database) *Store {
	t.Helper()
	st, err := New(db)
	if err != nil {
		t.Fatalf("enginestore.New: %v", err)
	}
	return st
}

// --- insert / find group ---

func TestInsertAndFind(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	tx := newTx(0x01, 2)
	root := addProof(t, tx, 100)
	txid := tx.TxID()
	consumed := op(tx.Inputs[0].SourceTXID, 0)

	if err := st.InsertOutputs(ctx, topic, txid, []uint32{0, 1}, []*transaction.Outpoint{consumed}, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	// Empty admit list must be a no-op, not an error (engine calls
	// InsertOutputs even for topics with zero OutputsToAdmit).
	if err := st.InsertOutputs(ctx, topic, txid, nil, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal("empty InsertOutputs:", err)
	}

	// FindOutput with topic + BEEF (hydrateOneFormula shape uses topic=nil).
	got, err := st.FindOutput(ctx, op(txid, 0), nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("output not found")
	}
	if got.Topic != topic || got.Spent || got.Outpoint.Index != 0 || !got.Outpoint.Txid.Equal(*txid) {
		t.Fatalf("bad output: %+v", got)
	}
	if got.Beef == nil || got.Beef.FindTransactionByHash(txid) == nil {
		t.Fatal("BEEF did not round-trip through storage")
	}
	if len(got.OutputsConsumed) != 1 || !got.OutputsConsumed[0].Equal(consumed) {
		t.Fatalf("outputsConsumed: %+v", got.OutputsConsumed)
	}
	if got.MerkleState != engine.MerkleStateValidated {
		t.Fatalf("mined output state = %v, want Validated", got.MerkleState)
	}
	if got.MerkleRoot == nil || !got.MerkleRoot.Equal(*root) {
		t.Fatalf("merkleRoot = %v, want %v", got.MerkleRoot, root)
	}
	if got.BlockHeight != 100 {
		t.Fatalf("blockHeight = %d, want 100", got.BlockHeight)
	}
	if got.Score == 0 {
		t.Fatal("score not assigned on insert")
	}

	// includeBEEF=false must leave Beef nil (deleteUTXODeep path).
	got, err = st.FindOutput(ctx, op(txid, 0), &[]string{topic}[0], nil, false)
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	if got.Beef != nil {
		t.Fatal("Beef must be nil when includeBEEF=false")
	}

	// Missing output: engine expects (nil, nil), not an error.
	missing := newTx(0x02, 1).TxID()
	if got, err = st.FindOutput(ctx, op(missing, 0), nil, nil, true); err != nil || got != nil {
		t.Fatalf("missing output: got %+v err %v, want nil,nil", got, err)
	}

	// spent filter mismatch also returns nil.
	spent := true
	if got, err = st.FindOutput(ctx, op(txid, 0), nil, &spent, false); err != nil || got != nil {
		t.Fatalf("spent-filter: got %+v err %v, want nil,nil", got, err)
	}

	// FindOutputs is positional: result[i] pairs with outpoints[i], nil for
	// missing (mergeExistingOutputs indexes the result by vin).
	batch, err := st.FindOutputs(ctx, []*transaction.Outpoint{op(missing, 0), op(txid, 1)}, topic, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 2 {
		t.Fatalf("batch len = %d, want 2 (positional)", len(batch))
	}
	if batch[0] != nil {
		t.Fatal("batch[0] must be nil for missing outpoint")
	}
	if batch[1] == nil || batch[1].Outpoint.Index != 1 || batch[1].Beef == nil {
		t.Fatalf("batch[1]: %+v", batch[1])
	}

	// FindOutputsForTransaction spans all outputs of the txid.
	all, err := st.FindOutputsForTransaction(ctx, txid, false)
	if err != nil || len(all) != 2 {
		t.Fatalf("forTransaction: %d outputs, err %v", len(all), err)
	}
}

func TestFindUTXOsForTopic(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	tx1 := newTx(0x03, 1)
	if err := st.InsertOutputs(ctx, topic, tx1.TxID(), []uint32{0}, nil, beefFor(t, tx1), nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // distinct scores
	tx2 := newTx(0x04, 1)
	if err := st.InsertOutputs(ctx, topic, tx2.TxID(), []uint32{0}, nil, beefFor(t, tx2), nil); err != nil {
		t.Fatal(err)
	}

	utxos, err := st.FindUTXOsForTopic(ctx, topic, 0, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(utxos) != 2 {
		t.Fatalf("utxos = %d, want 2", len(utxos))
	}
	if utxos[0].Score >= utxos[1].Score {
		t.Fatalf("not sorted ascending by score: %f %f", utxos[0].Score, utxos[1].Score)
	}
	if utxos[0].Beef == nil {
		t.Fatal("includeBEEF=true must hydrate Beef")
	}

	// since is an exclusive lower bound on score (GASP paging resumes after
	// the last seen interaction score).
	utxos, err = st.FindUTXOsForTopic(ctx, topic, utxos[0].Score, 0, false)
	if err != nil || len(utxos) != 1 || !utxos[0].Outpoint.Txid.Equal(*tx2.TxID()) {
		t.Fatalf("since-filter: %+v err %v", utxos, err)
	}

	// limit
	utxos, err = st.FindUTXOsForTopic(ctx, topic, 0, 1, false)
	if err != nil || len(utxos) != 1 {
		t.Fatalf("limit: %d err %v", len(utxos), err)
	}

	// spent outputs are not UTXOs.
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(tx1.TxID(), 0)}, topic, tx2.TxID()); err != nil {
		t.Fatal(err)
	}
	utxos, err = st.FindUTXOsForTopic(ctx, topic, 0, 0, false)
	if err != nil || len(utxos) != 1 || !utxos[0].Outpoint.Txid.Equal(*tx2.TxID()) {
		t.Fatalf("after spend: %+v err %v", utxos, err)
	}

	// other topic sees nothing.
	utxos, err = st.FindUTXOsForTopic(ctx, "tm_other", 0, 0, false)
	if err != nil || len(utxos) != 0 {
		t.Fatalf("other topic: %d err %v", len(utxos), err)
	}
}

// --- spend / consume group ---

func TestSpendAndConsumedBy(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	parent := newTx(0x05, 2)
	parentID := parent.TxID()
	if err := st.InsertOutputs(ctx, topic, parentID, []uint32{0, 1}, nil, beefFor(t, parent), nil); err != nil {
		t.Fatal(err)
	}

	child := newTx(0x06, 1)
	childID := child.TxID()

	// Engine flow for a submit consuming parent:0 with coinsToRetain=[0]:
	// MarkUTXOsAsSpent -> InsertOutputs(child, outpointsConsumed=[parent:0])
	// -> UpdateConsumedBy(parent:0, [child:0]).
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(parentID, 0)}, topic, childID); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, topic, childID, []uint32{0}, []*transaction.Outpoint{op(parentID, 0)}, beefFor(t, parent, child), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateConsumedBy(ctx, op(parentID, 0), topic, []*transaction.Outpoint{op(childID, 0)}); err != nil {
		t.Fatal(err)
	}

	got, err := st.FindOutput(ctx, op(parentID, 0), nil, nil, false)
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	if !got.Spent {
		t.Fatal("parent:0 must be spent")
	}
	if len(got.ConsumedBy) != 1 || !got.ConsumedBy[0].Equal(op(childID, 0)) {
		t.Fatalf("consumedBy: %+v", got.ConsumedBy)
	}

	// The retained coin was NOT deleted: history hydration must still walk
	// child.OutputsConsumed -> parent:0.
	kid, err := st.FindOutput(ctx, op(childID, 0), nil, nil, false)
	if err != nil || kid == nil {
		t.Fatal(kid, err)
	}
	if len(kid.OutputsConsumed) != 1 || !kid.OutputsConsumed[0].Equal(op(parentID, 0)) {
		t.Fatalf("outputsConsumed: %+v", kid.OutputsConsumed)
	}

	// parent:1 untouched by the batch spend.
	other, err := st.FindOutput(ctx, op(parentID, 1), nil, nil, false)
	if err != nil || other == nil || other.Spent {
		t.Fatalf("parent:1: %+v err %v", other, err)
	}

	// UpdateConsumedBy replaces the whole list (engine passes the full
	// updated slice, including on deleteUTXODeep shrink).
	if err := st.UpdateConsumedBy(ctx, op(parentID, 0), topic, nil); err != nil {
		t.Fatal(err)
	}
	got, _ = st.FindOutput(ctx, op(parentID, 0), nil, nil, false)
	if len(got.ConsumedBy) != 0 {
		t.Fatalf("consumedBy after clear: %+v", got.ConsumedBy)
	}
}

// --- merkle-state group ---

func TestMerkleStateLifecycle(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	// tx1 mined at 100 (root R1), tx2 claims height 100 with a different
	// root, tx3 unmined.
	tx1 := newTx(0x07, 1)
	root1 := addProof(t, tx1, 100)
	tx2 := newTx(0x08, 1)
	root2 := addProof(t, tx2, 100)
	tx3 := newTx(0x09, 1)

	for _, tx := range []*transaction.Transaction{tx1, tx2, tx3} {
		if err := st.InsertOutputs(ctx, topic, tx.TxID(), []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
			t.Fatal(err)
		}
	}
	if root1.Equal(*root2) {
		t.Fatal("test setup: roots must differ")
	}

	// Unmined output starts Unmined.
	got, err := st.FindOutput(ctx, op(tx3.TxID(), 0), nil, nil, false)
	if err != nil || got == nil || got.MerkleState != engine.MerkleStateUnmined {
		t.Fatalf("tx3 state: %+v err %v", got, err)
	}

	// ReconcileMerkleRoot(topic, 100, root1): matching -> Validated,
	// non-matching -> Invalidated, null roots stay Unmined.
	if err := st.ReconcileMerkleRoot(ctx, topic, 100, root1); err != nil {
		t.Fatal(err)
	}
	assertState := func(txid *chainhash.Hash, want engine.MerkleState) {
		t.Helper()
		o, err := st.FindOutput(ctx, op(txid, 0), nil, nil, false)
		if err != nil || o == nil {
			t.Fatal(o, err)
		}
		if o.MerkleState != want {
			t.Fatalf("state = %v, want %v", o.MerkleState, want)
		}
	}
	assertState(tx1.TxID(), engine.MerkleStateValidated)
	assertState(tx2.TxID(), engine.MerkleStateInvalidated)
	assertState(tx3.TxID(), engine.MerkleStateUnmined)

	// SyncInvalidatedOutputs pages invalidated outpoints (outpoints only).
	ops, err := st.FindOutpointsByMerkleState(ctx, topic, engine.MerkleStateInvalidated, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 1 || !ops[0].Equal(op(tx2.TxID(), 0)) {
		t.Fatalf("invalidated outpoints: %+v", ops)
	}
	// limit is respected.
	ops, err = st.FindOutpointsByMerkleState(ctx, topic, engine.MerkleStateUnmined, 1)
	if err != nil || len(ops) != 1 {
		t.Fatalf("unmined limit: %+v err %v", ops, err)
	}

	// HandleNewMerkleProof flow: UpdateTransactionBEEF with a re-proved tx2
	// (now at the honest root height 101), then UpdateOutputBlockHeight.
	newRoot := addProof(t, tx2, 101)
	if err := st.UpdateTransactionBEEF(ctx, tx2.TxID(), beefFor(t, tx2)); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateOutputBlockHeight(ctx, op(tx2.TxID(), 0), topic, 101, 7); err != nil {
		t.Fatal(err)
	}
	got, err = st.FindOutput(ctx, op(tx2.TxID(), 0), nil, nil, true)
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	if got.BlockHeight != 101 || got.BlockIdx != 7 {
		t.Fatalf("block info: h=%d idx=%d", got.BlockHeight, got.BlockIdx)
	}
	if got.Beef == nil || got.Beef.FindBumpByHash(tx2.TxID()) == nil {
		t.Fatal("updated BEEF must carry the new proof")
	}
	// Reconcile at 101 with the new root validates it again.
	if err := st.ReconcileMerkleRoot(ctx, topic, 101, newRoot); err != nil {
		t.Fatal(err)
	}
	assertState(tx2.TxID(), engine.MerkleStateValidated)
}

// --- applied-tx group ---

func TestAppliedTransactions(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	txid := newTx(0x0a, 1).TxID()
	rec := &overlay.AppliedTransaction{Txid: txid, Topic: topic}

	exists, err := st.DoesAppliedTransactionExist(ctx, rec)
	if err != nil || exists {
		t.Fatalf("pre-insert exists=%v err=%v", exists, err)
	}
	if err := st.InsertAppliedTransaction(ctx, rec); err != nil {
		t.Fatal(err)
	}
	exists, err = st.DoesAppliedTransactionExist(ctx, rec)
	if err != nil || !exists {
		t.Fatalf("post-insert exists=%v err=%v", exists, err)
	}
	// Re-insert of the same (topic, txid) is idempotent, not an error.
	if err := st.InsertAppliedTransaction(ctx, rec); err != nil {
		t.Fatal("duplicate insert must be idempotent:", err)
	}
	// Same txid under a different topic is a distinct record.
	exists, err = st.DoesAppliedTransactionExist(ctx, &overlay.AppliedTransaction{Txid: txid, Topic: "tm_other"})
	if err != nil || exists {
		t.Fatalf("other-topic exists=%v err=%v", exists, err)
	}
}

// --- delete group ---

func TestDeleteOutput(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	tx := newTx(0x0b, 2)
	txid := tx.TxID()
	if err := st.InsertOutputs(ctx, topic, txid, []uint32{0, 1}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteOutput(ctx, op(txid, 0), topic); err != nil {
		t.Fatal(err)
	}
	if got, err := st.FindOutput(ctx, op(txid, 0), nil, nil, false); err != nil || got != nil {
		t.Fatalf("deleted output still found: %+v err %v", got, err)
	}
	// Sibling untouched.
	if got, err := st.FindOutput(ctx, op(txid, 1), nil, nil, false); err != nil || got == nil {
		t.Fatalf("sibling: %+v err %v", got, err)
	}
	// Deleting a missing output is not an error (deleteUTXODeep tolerance).
	if err := st.DeleteOutput(ctx, op(txid, 0), topic); err != nil {
		t.Fatal("double delete:", err)
	}
}

// --- BEEF round-trip / ancillary group ---

func TestLoadAncillaryBeef(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	anc := newTx(0x0c, 1) // ancillary tx admitted on its own earlier
	ancID := anc.TxID()
	if err := st.InsertOutputs(ctx, topic, ancID, []uint32{0}, nil, beefFor(t, anc), nil); err != nil {
		t.Fatal(err)
	}

	// Case 1: ancillary tx NOT inside the output's own BEEF -> merged from
	// storage by txid.
	tx := newTx(0x0d, 1)
	txid := tx.TxID()
	if err := st.InsertOutputs(ctx, topic, txid, []uint32{0}, nil, beefFor(t, tx), []*chainhash.Hash{ancID}); err != nil {
		t.Fatal(err)
	}
	got, err := st.FindOutput(ctx, op(txid, 0), nil, nil, true)
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	if len(got.AncillaryTxids) != 1 || !got.AncillaryTxids[0].Equal(*ancID) {
		t.Fatalf("ancillaryTxids did not round-trip: %+v", got.AncillaryTxids)
	}
	if got.Beef.FindTransactionByHash(ancID) != nil {
		t.Fatal("test setup: ancillary must not already be in the beef")
	}
	if err := st.LoadAncillaryBeef(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got.Beef.FindTransactionByHash(ancID) == nil {
		t.Fatal("LoadAncillaryBeef must merge the ancillary tx into Beef")
	}

	// Case 2: ancillary already inside the BEEF -> no-op success.
	tx2 := newTx(0x0e, 1)
	if err := st.InsertOutputs(ctx, topic, tx2.TxID(), []uint32{0}, nil, beefFor(t, tx2, anc), []*chainhash.Hash{ancID}); err != nil {
		t.Fatal(err)
	}
	got2, err := st.FindOutput(ctx, op(tx2.TxID(), 0), nil, nil, true)
	if err != nil || got2 == nil {
		t.Fatal(got2, err)
	}
	if err := st.LoadAncillaryBeef(ctx, got2); err != nil {
		t.Fatal(err)
	}
	if got2.Beef.FindTransactionByHash(ancID) == nil {
		t.Fatal("ancillary tx missing after LoadAncillaryBeef")
	}

	// Case 3: ancillary txid known nowhere -> error (the full BEEF cannot be
	// assembled, and the engine treats that as fatal for the lookup).
	ghost := newTx(0x0f, 1).TxID()
	tx3 := newTx(0x10, 1)
	if err := st.InsertOutputs(ctx, topic, tx3.TxID(), []uint32{0}, nil, beefFor(t, tx3), []*chainhash.Hash{ghost}); err != nil {
		t.Fatal(err)
	}
	got3, err := st.FindOutput(ctx, op(tx3.TxID(), 0), nil, nil, true)
	if err != nil || got3 == nil {
		t.Fatal(got3, err)
	}
	if err := st.LoadAncillaryBeef(ctx, got3); err == nil {
		t.Fatal("missing ancillary beef must error")
	}

	// No ancillary txids -> nil fast path (every hydrateOneFormula call).
	gotAnc, err := st.FindOutput(ctx, op(ancID, 0), nil, nil, true)
	if err != nil || gotAnc == nil {
		t.Fatal(gotAnc, err)
	}
	if err := st.LoadAncillaryBeef(ctx, gotAnc); err != nil {
		t.Fatal(err)
	}
}

// --- last-interaction group (GASP bookkeeping; GASP is off but the
// interface must still behave) ---

func TestLastInteraction(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	score, err := st.GetLastInteraction(ctx, "https://peer.example", topic)
	if err != nil || score != 0 {
		t.Fatalf("empty score = %f err %v, want 0", score, err)
	}
	if err := st.UpdateLastInteraction(ctx, "https://peer.example", topic, 42.5); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateLastInteraction(ctx, "https://peer.example", topic, 99); err != nil {
		t.Fatal(err)
	}
	score, err = st.GetLastInteraction(ctx, "https://peer.example", topic)
	if err != nil || score != 99 {
		t.Fatalf("score = %f err %v, want 99", score, err)
	}
	// Distinct (host, topic) key.
	score, err = st.GetLastInteraction(ctx, "https://peer.example", "tm_other")
	if err != nil || score != 0 {
		t.Fatalf("other-topic score = %f err %v, want 0", score, err)
	}
}

// --- unique index guard ---

func TestUniqueIndexes(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	st := mustNew(t, db)

	tx := newTx(0x11, 1)
	txid := tx.TxID()
	if err := st.InsertOutputs(ctx, topic, txid, []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	// Re-insert of the same (topic, txid, vout) must not create a second doc
	// (unique index topic+txid+outputIndex; upsert semantics).
	if err := st.InsertOutputs(ctx, topic, txid, []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	n, err := db.Collection("engineOutputs").CountDocuments(ctx, map[string]any{"txid": txid.String()})
	if err != nil || n != 1 {
		t.Fatalf("docs = %d err %v, want 1", n, err)
	}
	// Same outpoint under another topic is a separate document.
	if err := st.InsertOutputs(ctx, "tm_other", txid, []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	n, _ = db.Collection("engineOutputs").CountDocuments(ctx, map[string]any{"txid": txid.String()})
	if n != 2 {
		t.Fatalf("docs across topics = %d, want 2", n)
	}
}

// V-15 (final review C6): a late InsertOutputs of the same transaction — a double-click whose second submit passed
// the engine's dupe gate before the first committed, or a retry after a fault between InsertOutputs and the applied
// record — must leave an existing output document exactly as it is. The engine's commitTopicOutputs calls
// InsertOutputs before the second submit's notify, so a replace there made a coin a later transaction U had spent read
// unspent again (U's spendTxid and consumedBy gone): the conflicting-spend guard then admitted a second spend of it.
// Every field is insert-only, proof data included: /arc-ingest's UpdateTransactionBEEF anchors a stored output and a
// late resubmit carrying the original unproven BEEF must not take that back.
func TestInsertOutputsNeverOverwritesAnExistingOutput(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	st := mustNew(t, db)

	parent := newTx(0x51, 1)
	parentID := parent.TxID()
	if err := st.InsertOutputs(ctx, topic, parentID, []uint32{0}, nil, beefFor(t, parent), nil); err != nil {
		t.Fatal(err)
	}
	tx := newTx(0x52, 2) // T: T.0 and T.1, retaining parent:0
	txid := tx.TxID()
	unproven := beefFor(t, tx)
	consumed := []*transaction.Outpoint{op(parentID, 0)}
	if err := st.InsertOutputs(ctx, topic, txid, []uint32{0, 1}, consumed, unproven, nil); err != nil {
		t.Fatal(err)
	}
	first, err := st.FindOutput(ctx, op(txid, 1), &topicVar, nil, false)
	if err != nil || first == nil {
		t.Fatal(first, err)
	}

	// U spends and retains T.1 (engine steps 7 and 11e).
	u := newTx(0x53, 2)
	uid := u.TxID()
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(txid, 1)}, topic, uid); err != nil {
		t.Fatal(err)
	}
	consumedBy := []*transaction.Outpoint{op(uid, 0), op(uid, 1)}
	if err := st.UpdateConsumedBy(ctx, op(txid, 1), topic, consumedBy); err != nil {
		t.Fatal(err)
	}
	// T is mined: /arc-ingest anchors its outputs (HandleNewMerkleProof).
	proved := newTx(0x52, 2)
	root := addProof(t, proved, 120)
	if err := st.UpdateTransactionBEEF(ctx, txid, beefFor(t, proved)); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateOutputBlockHeight(ctx, op(txid, 1), topic, 120, 0); err != nil {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Millisecond) // a replace would stamp a later score
	// The late resubmit of T with its original, unproven BEEF.
	if err := st.InsertOutputs(ctx, topic, txid, []uint32{0, 1}, consumed, unproven, nil); err != nil {
		t.Fatal(err)
	}

	if by, err := st.SpendStateOf(ctx, topic, txid.String(), 1); err != nil || by != uid.String() {
		t.Fatalf("T.1 spendTxid = %q (%v), want U %s: the resubmit resurrected a spent output", by, err, uid)
	}
	if live, err := st.IsUnspent(ctx, topic, txid.String(), 1); err != nil || live {
		t.Fatalf("T.1 live = %v (%v), want false", live, err)
	}
	got, err := st.FindOutput(ctx, op(txid, 1), &topicVar, nil, true)
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	if !got.Spent || len(got.ConsumedBy) != 2 || !got.ConsumedBy[0].Equal(consumedBy[0]) || !got.ConsumedBy[1].Equal(consumedBy[1]) {
		t.Fatalf("T.1 spent=%v consumedBy=%v, want spent and consumed by U.0, U.1", got.Spent, got.ConsumedBy)
	}
	if got.Score != first.Score {
		t.Fatalf("T.1 score = %f, want the first insert's %f (GASP pages by insertion score)", got.Score, first.Score)
	}
	if len(got.OutputsConsumed) != 1 || !got.OutputsConsumed[0].Equal(consumed[0]) {
		t.Fatalf("T.1 outputsConsumed = %v, want [parent:0]", got.OutputsConsumed)
	}
	if got.MerkleState != engine.MerkleStateValidated || got.MerkleRoot == nil || !got.MerkleRoot.Equal(*root) || got.BlockHeight != 120 {
		t.Fatalf("T.1 proof = {%v %v %d}, want {Validated %s 120}: the resubmit took back an anchored proof", got.MerkleState, got.MerkleRoot, got.BlockHeight, root)
	}
	if got.Beef == nil || got.Beef.FindBumpByHash(txid) == nil {
		t.Fatal("T.1 BEEF lost its proof to the resubmit's unproven BEEF")
	}
	if live, err := st.IsUnspent(ctx, topic, txid.String(), 0); err != nil || !live {
		t.Fatalf("T.0 live = %v (%v), want true", live, err)
	}
	n, err := db.Collection("engineOutputs").CountDocuments(ctx, map[string]any{"txid": txid.String()})
	if err != nil || n != 2 {
		t.Fatalf("T docs = %d (%v), want 2", n, err)
	}

	// A first insert still writes the full document: a fresh output is unspent and carries the BEEF.
	fresh := newTx(0x54, 1)
	if err := st.InsertOutputs(ctx, topic, fresh.TxID(), []uint32{0}, consumed, beefFor(t, fresh), nil); err != nil {
		t.Fatal(err)
	}
	f, err := st.FindOutput(ctx, op(fresh.TxID(), 0), &topicVar, nil, true)
	if err != nil || f == nil || f.Spent || f.Beef == nil || f.MerkleState != engine.MerkleStateUnmined || len(f.OutputsConsumed) != 1 || f.Score == 0 {
		t.Fatalf("fresh insert = %+v (%v)", f, err)
	}
	var raw bson.M
	if err := db.Collection("engineOutputs").FindOne(ctx, bson.D{{Key: "txid", Value: fresh.TxID().String()}}).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"spendTxid", "consumedBy", "blockHeight", "blockIdx", "merkleRoot", "ancillaryTxids"} {
		if _, ok := raw[k]; ok {
			t.Fatalf("fresh insert carries %q = %v; an unset field must stay absent as before", k, raw[k])
		}
	}
}

// --- broadcast-failure compensation (UnmarkSpentBySpendTxid) ---

// TestUnmarkSpentBySpendTxid round-trips the compensation path: mark via
// MarkUTXOsAsSpent (recording spendTxid), unmark by that spendTxid, and
// assert the outputs are spendable again via FindUTXOsForTopic.
func TestUnmarkSpentBySpendTxid(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	parent := newTx(0x21, 2)
	parentID := parent.TxID()
	other := newTx(0x22, 1)
	otherID := other.TxID()
	if err := st.InsertOutputs(ctx, topic, parentID, []uint32{0, 1}, nil, beefFor(t, parent), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, topic, otherID, []uint32{0}, nil, beefFor(t, other), nil); err != nil {
		t.Fatal(err)
	}

	spendA := newTx(0x23, 1).TxID()
	spendB := newTx(0x24, 1).TxID()
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(parentID, 0), op(parentID, 1)}, topic, spendA); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(otherID, 0)}, topic, spendB); err != nil {
		t.Fatal(err)
	}

	utxos, err := st.FindUTXOsForTopic(ctx, topic, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(utxos) != 0 {
		t.Fatalf("utxos after marking = %d, want 0", len(utxos))
	}

	n, err := st.UnmarkSpentBySpendTxid(ctx, spendA.String())
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("unmarked = %d, want 2", n)
	}

	utxos, err = st.FindUTXOsForTopic(ctx, topic, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(utxos) != 2 {
		t.Fatalf("utxos after unmark = %d, want 2 (parent:0, parent:1)", len(utxos))
	}
	for _, u := range utxos {
		if !u.Outpoint.Txid.Equal(*parentID) {
			t.Fatalf("unexpected unmarked outpoint %s (spendB's input must stay spent)", u.Outpoint.String())
		}
		if u.Spent {
			t.Fatalf("output %s still flagged spent", u.Outpoint.String())
		}
	}

	// spendB's input is untouched.
	got, err := st.FindOutput(ctx, op(otherID, 0), nil, nil, false)
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	if !got.Spent {
		t.Fatal("other:0 must remain spent")
	}

	// Unmarking again is a harmless no-op (0 modified).
	n, err = st.UnmarkSpentBySpendTxid(ctx, spendA.String())
	if err != nil || n != 0 {
		t.Fatalf("second unmark = %d, %v; want 0, nil", n, err)
	}
}

// SpendersOf names every transaction that spent one of txid's outputs, on any topic, once each, sorted: by its spend
// mark, or by consumedBy once the mark is gone (an eviction of the spender that failed part-way). A live output names
// nobody, and a spend no transaction is recorded for is an error (its spender is unknowable).
// OutputTopics lists, sorted and once each, every topic holding an output of the txid (the eviction's lock keys).
func TestOutputTopics(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))
	tx := newTx(0x41, 2)
	if got, err := st.OutputTopics(ctx, tx.TxID().String()); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no outputs: %#v %v, want []string{}", got, err)
	}
	for _, tp := range []string{"tm_other", topic} {
		if err := st.InsertOutputs(ctx, tp, tx.TxID(), []uint32{0, 1}, nil, beefFor(t, tx), nil); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"tm_other", topic}
	slices.Sort(want)
	if got, err := st.OutputTopics(ctx, tx.TxID().String()); err != nil || !slices.Equal(got, want) {
		t.Fatalf("OutputTopics = %v %v, want %v", got, err, want)
	}
}

func TestSpendersOf(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))
	const other = "tm_other"

	parent := newTx(0x31, 3)
	parentID := parent.TxID()
	for _, tp := range []string{topic, other} {
		if err := st.InsertOutputs(ctx, tp, parentID, []uint32{0, 1, 2}, nil, beefFor(t, parent), nil); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := st.SpendersOf(ctx, parentID.String()); err != nil || len(got) != 0 {
		t.Fatalf("SpendersOf all-live = %v, %v; want none", got, err)
	}

	spendA, spendB := newTx(0x32, 1).TxID(), newTx(0x33, 1).TxID()
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(parentID, 0)}, topic, spendA); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(parentID, 0)}, other, spendA); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(parentID, 1)}, other, spendB); err != nil {
		t.Fatal(err)
	}
	want := []string{spendA.String(), spendB.String()}
	slices.Sort(want)
	if got, err := st.SpendersOf(ctx, parentID.String()); err != nil || !slices.Equal(got, want) {
		t.Fatalf("SpendersOf = %v, %v; want %v", got, err, want)
	}

	// spendB's mark is released, but the output it admitted still records the coin it consumed.
	if err := st.UpdateConsumedBy(ctx, op(parentID, 1), other, []*transaction.Outpoint{op(spendB, 0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UnmarkSpentBySpendTxid(ctx, spendB.String()); err != nil {
		t.Fatal(err)
	}
	if got, err := st.SpendersOf(ctx, parentID.String()); err != nil || !slices.Equal(got, want) {
		t.Fatalf("SpendersOf after spendB's mark is released = %v, %v; want %v", got, err, want)
	}

	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(parentID, 2)}, topic, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := st.SpendersOf(ctx, parentID.String()); err == nil {
		t.Fatalf("SpendersOf with an unattributed spend = %v, want an error", got)
	}
}

// MerkleProofs lists the distinct (root, height) of txid's stored validated or immutable proofs, on any topic; an
// unmined output, an unknown txid and a proof the chain later disowned (invalidated) list nothing.
func TestMerkleProofs(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	unmined := newTx(0x41, 1)
	mined := newTx(0x42, 2)
	root := addProof(t, mined, 100)
	if err := st.InsertOutputs(ctx, topic, unmined.TxID(), []uint32{0}, nil, beefFor(t, unmined), nil); err != nil {
		t.Fatal(err)
	}
	for _, tp := range []string{topic, "tm_other"} {
		if err := st.InsertOutputs(ctx, tp, mined.TxID(), []uint32{0, 1}, nil, beefFor(t, mined), nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		txid string
		want []StoredProof
	}{
		{unmined.TxID().String(), nil},
		{mined.TxID().String(), []StoredProof{{MerkleRoot: root.String(), BlockHeight: 100}}},
		{newTx(0x43, 1).TxID().String(), nil},
	} {
		if got, err := st.MerkleProofs(ctx, c.txid); err != nil || !slices.Equal(got, c.want) {
			t.Fatalf("MerkleProofs(%s) = %v, %v; want %v", c.txid, got, err, c.want)
		}
	}
	// A proof the chain later disowned is not evidence.
	for _, tp := range []string{topic, "tm_other"} {
		if err := st.ReconcileMerkleRoot(ctx, tp, 100, newTx(0x44, 1).TxID()); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := st.MerkleProofs(ctx, mined.TxID().String()); err != nil || len(got) != 0 {
		t.Fatalf("MerkleProofs after invalidation = %v, %v; want none", got, err)
	}
}

// HasEngineFootprint: the engine applied txid on some topic, or txid marks some output spent. A transaction known only
// from a provisional admission record has none.
func TestHasEngineFootprint(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	parent, applied, marker, none := newTx(0x51, 1), newTx(0x52, 1), newTx(0x53, 1), newTx(0x54, 1)
	if err := st.InsertOutputs(ctx, topic, parent.TxID(), []uint32{0}, nil, beefFor(t, parent), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertAppliedTransaction(ctx, &overlay.AppliedTransaction{Txid: applied.TxID(), Topic: topic}); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(parent.TxID(), 0)}, topic, marker.TxID()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		tx   *transaction.Transaction
		want bool
	}{{applied, true}, {marker, true}, {none, false}, {parent, false}} {
		if got, err := st.HasEngineFootprint(ctx, c.tx.TxID().String()); err != nil || got != c.want {
			t.Fatalf("HasEngineFootprint(%s) = %v, %v; want %v", c.tx.TxID(), got, err, c.want)
		}
	}
}

// --- terminal-status eviction (FindOutputsByTxid / Delete*ByTxid) ---

func TestFindAndDeleteOutputsByTxid(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	tx := newTx(0x31, 2)
	txid := tx.TxID()
	keep := newTx(0x32, 1)
	keepID := keep.TxID()
	if err := st.InsertOutputs(ctx, topic, txid, []uint32{0, 1}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	// Same txid under a second topic: FindOutputsByTxid must dedupe the
	// outpoint, DeleteOutputsByTxid must remove both docs.
	if err := st.InsertOutputs(ctx, "tm_other", txid, []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, topic, keepID, []uint32{0}, nil, beefFor(t, keep), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertAppliedTransaction(ctx, &overlay.AppliedTransaction{Txid: txid, Topic: topic}); err != nil {
		t.Fatal(err)
	}

	ops, err := st.FindOutputsByTxid(ctx, txid.String())
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 2 {
		t.Fatalf("outpoints = %d, want 2 (deduped across topics)", len(ops))
	}
	seen := map[uint32]bool{}
	for _, o := range ops {
		if !o.Txid.Equal(*txid) {
			t.Fatalf("foreign outpoint %s", o.String())
		}
		seen[o.Index] = true
	}
	if !seen[0] || !seen[1] {
		t.Fatalf("outpoints missing a vout: %v", seen)
	}

	if err := st.DeleteOutputsByTxid(ctx, txid.String()); err != nil {
		t.Fatal(err)
	}
	all, err := st.FindOutputsForTransaction(ctx, txid, false)
	if err != nil || len(all) != 0 {
		t.Fatalf("outputs after delete = %d err %v, want 0", len(all), err)
	}
	// Unrelated outputs survive.
	if got, err := st.FindOutput(ctx, op(keepID, 0), nil, nil, false); err != nil || got == nil {
		t.Fatal("unrelated output was deleted:", got, err)
	}

	if err := st.DeleteAppliedTransactionsByTxid(ctx, txid.String()); err != nil {
		t.Fatal(err)
	}
	exists, err := st.DoesAppliedTransactionExist(ctx, &overlay.AppliedTransaction{Txid: txid, Topic: topic})
	if err != nil || exists {
		t.Fatalf("applied record survived eviction: exists=%v err=%v", exists, err)
	}

	// Evicting an unknown txid is a no-op, not an error.
	if ops, err := st.FindOutputsByTxid(ctx, keep.TxID().String()); err != nil || len(ops) != 1 {
		t.Fatalf("keep outpoints = %d err %v", len(ops), err)
	}
	missing := newTx(0x33, 1).TxID().String()
	if ops, err := st.FindOutputsByTxid(ctx, missing); err != nil || len(ops) != 0 {
		t.Fatalf("missing txid: %d outpoints, err %v", len(ops), err)
	}
	if err := st.DeleteOutputsByTxid(ctx, missing); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteAppliedTransactionsByTxid(ctx, missing); err != nil {
		t.Fatal(err)
	}
}

// TestRawTxHexByTxid is Task 17's TDD case for the small concrete method the
// /admin/activity route's FindRawTxs adapter is built over: enginestore has
// no dedicated raw-tx collection (BEEF bytes live inline on each output
// document, per the package doc comment), so reconstructing a raw tx by
// txid means finding any output document carrying that txid's BEEF and
// pulling the transaction back out of it.
func TestRawTxHexByTxid(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	tx := newTx(0x41, 2)
	txid := tx.TxID()
	if err := st.InsertOutputs(ctx, topic, txid, []uint32{0, 1}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}

	hexStr, ok, err := st.RawTxHexByTxid(ctx, txid.String())
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ok = false, want true for a stored txid")
	}
	if hexStr != tx.Hex() {
		t.Fatalf("hex = %q, want %q", hexStr, tx.Hex())
	}

	// A second topic's output for the SAME txid (e.g. change output filed
	// under a different topic manager) must resolve identically — any output
	// document carrying the txid's BEEF is sufficient.
	if err := st.InsertOutputs(ctx, "tm_other", txid, []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	if hexStr, ok, err = st.RawTxHexByTxid(ctx, txid.String()); err != nil || !ok || hexStr != tx.Hex() {
		t.Fatalf("cross-topic lookup: hex=%q ok=%v err=%v", hexStr, ok, err)
	}

	// Unknown txid: (_, false, nil) — not an error (mirrors FindOutput's
	// nil-on-missing contract elsewhere in this package).
	missingHex, ok, err := st.RawTxHexByTxid(ctx, newTx(0x42, 1).TxID().String())
	if err != nil {
		t.Fatal(err)
	}
	if ok || missingHex != "" {
		t.Fatalf("missing txid: hex=%q ok=%v, want \"\",false", missingHex, ok)
	}

	// An output document inserted with a nil BEEF (InsertOutputs' zero-BEEF
	// no-BEEF path — see e.g. TestFindAndDeleteOutputsByTxid's `nil` beef
	// arguments) has no beef field at all; it must not satisfy the lookup.
	noBeefTx := newTx(0x43, 1)
	noBeefTxid := noBeefTx.TxID()
	if err := st.InsertOutputs(ctx, topic, noBeefTxid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.RawTxHexByTxid(ctx, noBeefTxid.String()); err != nil || ok {
		t.Fatalf("no-beef output: ok=%v err=%v, want false,nil", ok, err)
	}

	if _, _, err := st.RawTxHexByTxid(ctx, "not-a-txid"); err == nil {
		t.Fatal("bad txid: want an error, got nil")
	}
}

// P8 / review P2-5: the activity route's raw-tx read answers exactly what RawTxHexByTxid answers per txid, and
// reads one document per txid (one BEEF shipped per txid), however many outputs the transaction has: the txid's
// engineBeefs document (P5), by _id. The pre-split fallback (rawTxFilter) stays served by the txid index.
func TestRawTxHexesByTxidReadsOneDocumentPerTxid(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	st := mustNew(t, db)
	a, b, noBeef := newTx(0x51, 20), newTx(0x52, 1), newTx(0x53, 1)
	if err := st.InsertOutputs(ctx, topic, a.TxID(), []uint32{0, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19}, nil, beefFor(t, a), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, topic, b.TxID(), []uint32{0}, nil, beefFor(t, b), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, "tm_other", a.TxID(), []uint32{1, 2}, nil, beefFor(t, a), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, topic, noBeef.TxID(), []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	missing := newTx(0x54, 1).TxID().String()
	got, err := st.RawTxHexesByTxid(ctx, []string{a.TxID().String(), b.TxID().String(), noBeef.TxID().String(), missing})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{a.TxID().String(): a.Hex(), b.TxID().String(): b.Hex()}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("hexes = %v, want %v", got, want)
	}
	if got, err := st.RawTxHexesByTxid(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("no txids = %v, %v", got, err)
	}
	if _, err := st.RawTxHexesByTxid(ctx, []string{"not-a-txid"}); err == nil {
		t.Fatal("bad txid: want an error, got nil")
	}
	legacy := testmongo.FindCmd("engineOutputs", rawTxFilter(a.TxID().String()), nil, 0, 1)
	testmongo.RequireIndexServed(t, "RawTxHexesByTxid (pre-split fallback)", testmongo.WinningPlan(t, db, legacy), "txid_1")
	cmd := testmongo.FindCmd("engineBeefs", bson.D{{Key: "_id", Value: a.TxID().String()}}, nil, 0, 1)
	var stats struct {
		ExecutionStats struct {
			NReturned         int64 `bson:"nReturned"`
			TotalDocsExamined int64 `bson:"totalDocsExamined"`
		} `bson:"executionStats"`
	}
	if err := db.RunCommand(ctx, bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: "executionStats"}}).Decode(&stats); err != nil {
		t.Fatal(err)
	}
	if e := stats.ExecutionStats; e.NReturned != 1 || e.TotalDocsExamined != 1 {
		t.Fatalf("read of a 20-output tx: returned %d, examined %d; want one document", e.NReturned, e.TotalDocsExamined)
	}
}

// OutputBeefBytes serves the stored BEEF of one (topic, txid, vout) for the
// /admin/registry/beef and /admin/asset-auth/beef recovery routes (A10/A17):
// the exact bytes InsertOutputs stored, spent or not, and (nil, false) when
// the topic never admitted that outpoint.
func TestOutputBeefBytes(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))
	tx := newTx(0x51, 2)
	txid := tx.TxID()
	beef := beefFor(t, tx)
	if err := st.InsertOutputs(ctx, "tm_mandala", txid, []uint32{1}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	want, err := beef.Bytes()
	if err != nil {
		t.Fatal(err)
	}

	got, ok, err := st.OutputBeefBytes(ctx, "tm_mandala", txid.String(), 1)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("stored BEEF bytes differ")
	}
	// Still served once spent — recovery needs the head's BEEF even after the
	// engine marks it spent by a later admin action.
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(txid, 1)}, "tm_mandala", newTx(0x52, 1).TxID()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.OutputBeefBytes(ctx, "tm_mandala", txid.String(), 1); err != nil || !ok {
		t.Fatalf("spent output: ok=%v err=%v", ok, err)
	}
	// Wrong vout, wrong topic, unknown txid: absent, not an error.
	for _, c := range []struct {
		topic string
		txid  string
		vout  uint32
	}{
		{"tm_mandala", txid.String(), 0},
		{"tm_mandala_registry", txid.String(), 1},
		{"tm_mandala", newTx(0x53, 1).TxID().String(), 1},
	} {
		if _, ok, err := st.OutputBeefBytes(ctx, c.topic, c.txid, c.vout); err != nil || ok {
			t.Fatalf("%+v: ok=%v err=%v, want absent", c, ok, err)
		}
	}
}

// --- FIX L: compare-and-swap spend marking ---

// TestMarkUTXOsAsSpentRefusesAConflictingSpend is the double-spend the
// overlay used to wave through: two submitted transactions both spend the
// same admitted coin, and the unconditional UpdateMany simply let the second
// overwrite spendTxid. The mark is now a compare-and-swap on spent=false
// with a rows-affected check, so the loser is refused and — crucially — the
// coins it DID manage to mark in the same call are handed back, leaving no
// half-spent wreckage behind.
func TestMarkUTXOsAsSpentRefusesAConflictingSpend(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	parent := newTx(0x41, 2)
	parentID := parent.TxID()
	if err := st.InsertOutputs(ctx, topic, parentID, []uint32{0, 1}, nil, beefFor(t, parent), nil); err != nil {
		t.Fatal(err)
	}

	winner := newTx(0x42, 1).TxID()
	loser := newTx(0x43, 1).TxID()

	// Winner takes output 0 only.
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(parentID, 0)}, topic, winner); err != nil {
		t.Fatal(err)
	}
	// Loser wants both 0 (contested) and 1 (free).
	err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(parentID, 0), op(parentID, 1)}, topic, loser)
	if err == nil {
		t.Fatal("the conflicting spend was accepted")
	}
	if !strings.Contains(err.Error(), "already spent") {
		t.Fatalf("error = %v, want it to name the conflict", err)
	}
	if !strings.Contains(err.Error(), winner.String()) {
		t.Fatalf("error = %v, want it to name the competing txid %s", err, winner)
	}

	// Output 0 still belongs to the winner.
	got, err := st.FindOutput(ctx, op(parentID, 0), &topicVar, nil, false)
	if err != nil || got == nil || !got.Spent {
		t.Fatalf("winner's mark was lost: %+v %v", got, err)
	}
	if by, err := st.SpendStateOf(ctx, topic, parentID.String(), 0); err != nil || by != winner.String() {
		t.Fatalf("spendTxid = %q (%v), want the winner %s", by, err, winner)
	}
	// Output 1 was rolled back: the loser holds nothing.
	if by, err := st.SpendStateOf(ctx, topic, parentID.String(), 1); err != nil || by != "" {
		t.Fatalf("output 1 spendTxid = %q (%v), want empty — the failed mark must roll back", by, err)
	}
	utxos, err := st.FindUTXOsForTopic(ctx, topic, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(utxos) != 1 || utxos[0].Outpoint.Index != 1 {
		t.Fatalf("spendable outputs = %+v, want only parent:1", utxos)
	}
}

// Re-marking a coin this very transaction already spent is not a conflict:
// it is the idempotent resubmit path, and refusing it would strand a
// transaction whose first attempt died between marking and committing.
func TestMarkUTXOsAsSpentIsIdempotentForTheSameSpender(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	parent := newTx(0x44, 1)
	parentID := parent.TxID()
	if err := st.InsertOutputs(ctx, topic, parentID, []uint32{0}, nil, beefFor(t, parent), nil); err != nil {
		t.Fatal(err)
	}
	spender := newTx(0x45, 1).TxID()
	for i := 0; i < 2; i++ {
		if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(parentID, 0)}, topic, spender); err != nil {
			t.Fatalf("mark %d: %v", i, err)
		}
	}
	if by, _ := st.SpendStateOf(ctx, topic, parentID.String(), 0); by != spender.String() {
		t.Fatalf("spendTxid = %q, want %s", by, spender)
	}
}

// V-15 (final review C13/C15/C19): the CAS-conflict rollback hands back only what this call tried to mark — its
// topic, its outpoints, this spender. x was admitted on [tm_A] (a1 spent by x, applied there); its retry names
// [tm_A, tm_B], the engine skips tm_A as a dupe, and a competitor X marks b1 on tm_B between x's guard and x's mark.
// The rollback used to unmark x's spends on every topic, so a1 read live on tm_A although x is applied there and a1
// is spent on chain; the reconciler then re-minted its row and a second spend of a1 was admitted.
func TestMarkUTXOsAsSpentRollbackIsScopedToThisCall(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))
	const tmA, tmB = "tm_aa", "tm_bb"

	pa := newTx(0x61, 1)
	pb := newTx(0x62, 3) // b1 = pb:0 (contested), c1 = pb:1 (free), d1 = pb:2 (marked by x in an earlier call)
	if err := st.InsertOutputs(ctx, tmA, pa.TxID(), []uint32{0}, nil, beefFor(t, pa), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, tmB, pb.TxID(), []uint32{0, 1, 2}, nil, beefFor(t, pb), nil); err != nil {
		t.Fatal(err)
	}
	// The same outpoint under tm_A as well, left live: the rollback must not reach other topics' copies.
	if err := st.InsertOutputs(ctx, tmA, pb.TxID(), []uint32{1}, nil, beefFor(t, pb), nil); err != nil {
		t.Fatal(err)
	}
	x := newTx(0x63, 1).TxID()
	competitor := newTx(0x64, 1).TxID()

	// x's first submit, naming [tm_A]: a1 marked spent by x, then applied on tm_A.
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(pa.TxID(), 0)}, tmA, x); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertAppliedTransaction(ctx, &overlay.AppliedTransaction{Txid: x, Topic: tmA}); err != nil {
		t.Fatal(err)
	}
	// An earlier mark by x on tm_B, outside the failing call's outpoints.
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(pb.TxID(), 2)}, tmB, x); err != nil {
		t.Fatal(err)
	}
	// The competitor takes b1 on tm_B.
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(pb.TxID(), 0)}, tmB, competitor); err != nil {
		t.Fatal(err)
	}

	// x's retry marks [b1, c1] on tm_B: c1 is taken, b1 loses the CAS.
	err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(pb.TxID(), 0), op(pb.TxID(), 1)}, tmB, x)
	if err == nil || !strings.Contains(err.Error(), "already spent by "+competitor.String()) {
		t.Fatalf("retry mark error = %v, want the CAS refusal naming %s", err, competitor)
	}

	for _, c := range []struct {
		name, topic string
		vout        uint32
		txid        *chainhash.Hash
		want        string
	}{
		{"a1 on tm_A (x is applied there)", tmA, 0, pa.TxID(), x.String()},
		{"b1 on tm_B (the competitor's)", tmB, 0, pb.TxID(), competitor.String()},
		{"c1 on tm_B (this call's own mark, handed back)", tmB, 1, pb.TxID(), ""},
		{"d1 on tm_B (an earlier call's mark)", tmB, 2, pb.TxID(), x.String()},
		{"c1's copy on tm_A (never marked)", tmA, 1, pb.TxID(), ""},
	} {
		by, err := st.SpendStateOf(ctx, c.topic, c.txid.String(), c.vout)
		if err != nil || by != c.want {
			t.Errorf("%s: spendTxid = %q (%v), want %q", c.name, by, err, c.want)
		}
	}
	if live, err := st.IsUnspent(ctx, tmB, pb.TxID().String(), 1); err != nil || !live {
		t.Fatalf("c1 on tm_B live = %v (%v), want true: the failed call's own mark must roll back", live, err)
	}
}

// SpendStateOf reports "" for a live coin and for a coin no document exists
// for at all — a missing row is not evidence of a spend.
func TestSpendStateOfLiveAndUnknownOutpoints(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	parent := newTx(0x46, 1)
	parentID := parent.TxID()
	if err := st.InsertOutputs(ctx, topic, parentID, []uint32{0}, nil, beefFor(t, parent), nil); err != nil {
		t.Fatal(err)
	}
	if by, err := st.SpendStateOf(ctx, topic, parentID.String(), 0); err != nil || by != "" {
		t.Fatalf("live coin: %q %v", by, err)
	}
	if by, err := st.SpendStateOf(ctx, topic, newTx(0x47, 1).TxID().String(), 0); err != nil || by != "" {
		t.Fatalf("unknown outpoint: %q %v, want empty and no error", by, err)
	}
}

// IsUnspent is the eviction restore's "is this coin live" test: true only for
// a document that exists and is unspent. Unlike SpendStateOf it does NOT read
// a missing document as live — restoring a token row for a coin the engine
// has no output for would mint a phantom row (TS isUnspent: no row → false).
func TestIsUnspentOnlyForAnExistingLiveCoin(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	parent := newTx(0x4a, 2)
	parentID := parent.TxID()
	if err := st.InsertOutputs(ctx, topic, parentID, []uint32{0, 1}, nil, beefFor(t, parent), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(parentID, 1)}, topic, newTx(0x4b, 1).TxID()); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		topic string
		txid  string
		vout  uint32
		want  bool
	}{
		{"live coin", topic, parentID.String(), 0, true},
		{"spent coin", topic, parentID.String(), 1, false},
		{"no document at all", topic, newTx(0x4c, 1).TxID().String(), 0, false},
		{"live on another topic only", "tm_other", parentID.String(), 0, false},
	}
	for _, tc := range cases {
		got, err := st.IsUnspent(ctx, tc.topic, tc.txid, tc.vout)
		if err != nil || got != tc.want {
			t.Fatalf("%s: IsUnspent = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}

// --- FIX C: deriving outputsToAdmit from the engine's own stored outputs ---

func TestAdmittedOutputIndexes(t *testing.T) {
	ctx := context.Background()
	st := mustNew(t, testDB(t))

	tx := newTx(0x48, 4)
	txid := tx.TxID()
	if err := st.InsertOutputs(ctx, topic, txid, []uint32{2, 0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	// A different topic's admission of the same txid must not leak in.
	if err := st.InsertOutputs(ctx, "tm_other", txid, []uint32{3}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	got, err := st.AdmittedOutputIndexes(ctx, topic, txid.String())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != 0 || got[1] != 2 {
		t.Fatalf("admitted indexes = %v, want [0 2] ascending", got)
	}
	// Spent outputs still count: admission is history, not current liquidity.
	if err := st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(txid, 0)}, topic, newTx(0x49, 1).TxID()); err != nil {
		t.Fatal(err)
	}
	got, err = st.AdmittedOutputIndexes(ctx, topic, txid.String())
	if err != nil || len(got) != 2 {
		t.Fatalf("admitted indexes after spend = %v (%v), want both still listed", got, err)
	}
	empty, err := st.AdmittedOutputIndexes(ctx, topic, newTx(0x4a, 1).TxID().String())
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 {
		t.Fatalf("unknown txid = %v, want empty", empty)
	}
}

// Wire contract §9.9 — index creation failures abort startup. The unique
// (topic, txid, outputIndex) index is what makes this store single-valued per
// admitted output; two rows already violating it make the index impossible to
// build, and New must refuse rather than hand back a store that silently lost
// the guarantee.
func TestNewAbortsWhenAnIndexCannotBeCreated(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	dupe := bson.D{
		{Key: "topic", Value: topic},
		{Key: "txid", Value: strings.Repeat("ab", 32)},
		{Key: "outputIndex", Value: int32(0)},
	}
	if _, err := db.Collection("engineOutputs").InsertMany(ctx, []any{dupe, dupe}); err != nil {
		t.Fatal("seeding the duplicate rows:", err)
	}
	st, err := New(db)
	if err == nil {
		t.Fatal("New returned a Store without its unique output index")
	}
	if st != nil {
		t.Fatalf("New returned a non-nil Store alongside its error: %+v", st)
	}
	if !strings.Contains(err.Error(), "engineOutputs") {
		t.Fatalf("error must name the collection that failed, got: %v", err)
	}
}

// go-overlay-services v1.3.7 switches Submit to the broadcast-first admission
// path when the storage exposes AdmissionStorage(). Our compensation seam and
// EvictTx assume the default path, so the store must not advertise it.
func TestStoreDoesNotAdvertiseAdmissionStorage(t *testing.T) {
	db := testDB(t)
	es, err := New(db)
	if err != nil {
		t.Fatal(err)
	}
	if engine.GetAdmissionStorage(es) != nil {
		t.Fatal("enginestore.Store must not implement admission storage (wiring/engine.go compensation assumes the default Submit path)")
	}
}
