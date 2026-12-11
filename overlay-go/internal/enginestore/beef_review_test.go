package enginestore

// Review fixes on P5 (F1, F4, F5, F6) and the pins the review could not confirm: refcount over-count after a fault,
// second-topic reuse of the stored BEEF.

import (
	"bytes"
	"context"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// poisoned is a V2 BEEF carrying tx raw (format 0, no bump index) next to a loose one-leaf BUMP whose leaf is tx's
// txid at height. SPV covers only the BUMP an entry's bump index names, so the loose one proves nothing.
func poisoned(t *testing.T, tx *transaction.Transaction, height uint32) *transaction.Beef {
	t.Helper()
	b := transaction.NewBeefV2()
	bare := tx.ShallowClone()
	bare.MerklePath = nil
	if _, err := b.MergeTransaction(bare); err != nil {
		t.Fatal(err)
	}
	isTxid := true
	b.BUMPs = append(b.BUMPs, transaction.NewMerklePath(height, [][]*transaction.PathElement{
		{{Offset: 0, Hash: tx.TxID(), Txid: &isTxid}},
	}))
	raw, err := b.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := transaction.NewBeefFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Transactions[*tx.TxID()].DataFormat != transaction.RawTx || parsed.FindBumpByHash(tx.TxID()) == nil {
		t.Fatal("test setup: the BEEF must carry tx raw plus a loose BUMP for it")
	}
	return parsed
}

// F1: a loose BUMP is not the transaction's proof: the output stays Unmined with no root or height.
func TestALooseBumpIsNotAProof(t *testing.T) {
	ctx := context.Background()
	st := readerStore(t)
	tx := scriptTx(0x71, []byte{0x51})
	if err := st.InsertOutputs(ctx, tokenTopicA, tx.TxID(), []uint32{0}, nil, poisoned(t, tx, 1), nil); err != nil {
		t.Fatal(err)
	}
	got, err := st.FindOutput(ctx, op(tx.TxID(), 0), nil, nil, false)
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	if got.MerkleState != 0 || got.BlockHeight != 0 || got.MerkleRoot != nil {
		t.Fatalf("a loose BUMP was taken as the proof: state=%d h=%d root=%v", got.MerkleState, got.BlockHeight, got.MerkleRoot)
	}
	// Nor does an UpdateTransactionBEEF carrying only a loose BUMP compact descendants or validate the output.
	_, mid, d := chain(t, st, 0x72)
	if err := st.UpdateTransactionBEEF(ctx, mid.TxID(), poisoned(t, mid, 2)); err != nil {
		t.Fatal(err)
	}
	if b := storedBeef(t, st, d.TxID()); b.Transactions[*mid.TxID()].DataFormat != transaction.RawTx {
		t.Fatal("a loose BUMP compacted a descendant")
	}
	if o, _ := st.FindOutput(ctx, op(mid.TxID(), 0), nil, nil, false); o == nil || o.MerkleState != 0 {
		t.Fatalf("a loose BUMP validated the output: %+v", o)
	}
}

// F6: an insert stores the BEEF it was submitted with, even when a proof for an ancestor it carries raw is known.
// Only the Arcade proof path (UpdateTransactionBEEF) compacts.
func TestAnInsertKeepsTheSubmittedBeef(t *testing.T) {
	st := readerStore(t)
	p, tx, _ := chain(t, st, 0x50)
	proveAlone(t, st, tx, 600)

	rawT := tx.ShallowClone()
	rawT.MerklePath = nil
	rawT.Inputs[0].SourceTransaction = p
	e := scriptTx(0x5f, []byte{0x54})
	e.Inputs[0].SourceTXID = tx.TxID()
	e.Inputs[0].SourceTransaction = rawT
	submitted := beefFor(t, e)
	if err := st.InsertOutputs(context.Background(), tokenTopicA, e.TxID(), []uint32{0}, nil, submitted, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := canonBeef(storedBeef(t, st, e.TxID())), canonBeef(submitted); got != want {
		t.Fatalf("the insert rewrote the submitted BEEF:\n got %s\nwant %s", got, want)
	}
}

// F4: the cut keeps every transaction outside the subject's ancestry (an ancillary transaction rides there), and
// LoadAncillaryBeef keeps working after compaction.
func TestCompactionKeepsTransactionsOutsideTheSubjectsAncestry(t *testing.T) {
	ctx := context.Background()
	st := readerStore(t)
	p := scriptTx(0x61, []byte{0x51})
	tx := scriptTx(0x62, []byte{0x52})
	tx.Inputs[0].SourceTXID = p.TxID()
	tx.Inputs[0].SourceTransaction = p
	x := scriptTx(0x63, []byte{0x53}) // ancillary, never admitted; proven so the BEEF stays valid on its own
	addProof(t, x, 650)
	e := scriptTx(0x64, []byte{0x54})
	e.Inputs[0].SourceTXID = tx.TxID()
	e.Inputs[0].SourceTransaction = tx
	if err := st.InsertOutputs(ctx, tokenTopicA, tx.TxID(), []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, tokenTopicA, e.TxID(), []uint32{0}, nil, beefFor(t, e, x), []*chainhash.Hash{x.TxID()}); err != nil {
		t.Fatal(err)
	}
	proveAlone(t, st, tx, 700)
	b := storedBeef(t, st, e.TxID())
	assertCompacted(t, b, e.TxID(), tx.TxID(), p.TxID(), 700)
	if b.FindTransactionByHash(x.TxID()) == nil {
		t.Fatal("compaction dropped the ancillary transaction")
	}
	out, err := st.FindOutput(ctx, op(e.TxID(), 0), nil, nil, true)
	if err != nil || out == nil {
		t.Fatal(out, err)
	}
	if err := st.LoadAncillaryBeef(ctx, out); err != nil {
		t.Fatalf("LoadAncillaryBeef after compaction: %v", err)
	}
}

// F5: the engine calls UpdateTransactionBEEF once per output of the proven txid; descendants are compacted once per
// distinct proof, not once per call. Observable: a descendant re-written raw after the first compaction is left
// alone by the repeat calls, and picked up again by a different proof.
func TestDescendantsAreCompactedOncePerProof(t *testing.T) {
	ctx := context.Background()
	st := readerStore(t)
	p, tx, d := chain(t, st, 0x80)
	uncompacted, _, err := st.OutputBeefBytes(ctx, tokenTopicA, d.TxID().String(), 0)
	if err != nil {
		t.Fatal(err)
	}
	proveAlone(t, st, tx, 800)
	assertCompacted(t, storedBeef(t, st, d.TxID()), d.TxID(), tx.TxID(), p.TxID(), 800)

	if _, err := st.beefs.UpdateOne(ctx, bson.D{{Key: "_id", Value: d.TxID().String()}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "beef", Value: uncompacted}}}}); err != nil {
		t.Fatal(err)
	}
	proveAlone(t, st, tx, 800) // the same proof again, as for T's next output
	if raw, _, _ := st.OutputBeefBytes(ctx, tokenTopicA, d.TxID().String(), 0); !bytes.Equal(raw, uncompacted) {
		t.Fatal("the same proof compacted the descendants a second time")
	}
	proveAlone(t, st, tx, 801) // a re-proof is a new proof
	assertCompacted(t, storedBeef(t, st, d.TxID()), d.TxID(), tx.TxID(), p.TxID(), 801)
}

// Pin: a second topic admitting a txid later reuses the BEEF already stored (possibly re-proved since), never the one
// it was submitted with, and both topics read the same bytes.
func TestASecondTopicReusesTheStoredBeef(t *testing.T) {
	ctx := context.Background()
	st := readerStore(t)
	tx := scriptTx(0x90, []byte{0x51}, []byte{0x52})
	if err := st.InsertOutputs(ctx, tokenTopicA, tx.TxID(), []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	proveAlone(t, st, tx, 900)
	stored, _, _ := st.OutputBeefBytes(ctx, tokenTopicA, tx.TxID().String(), 0)
	unproven := tx.ShallowClone()
	unproven.MerklePath = nil
	if err := st.InsertOutputs(ctx, tokenTopicB, tx.TxID(), []uint32{1}, nil, beefFor(t, unproven), nil); err != nil {
		t.Fatal(err)
	}
	got, ok, err := st.OutputBeefBytes(ctx, tokenTopicB, tx.TxID().String(), 1)
	if err != nil || !ok || !bytes.Equal(got, stored) {
		t.Fatalf("the second topic did not reuse the stored (proven) BEEF: ok=%v err=%v", ok, err)
	}
}

// Pin: a fault after the claim and before the output documents are written can only over-count: the BEEF outlives
// its outputs (a leak), and the txid keeps reading and re-inserting correctly.
func TestARefcountFaultOnlyOverCounts(t *testing.T) {
	ctx := context.Background()
	st, db := layoutStore(t)
	tx := scriptTx(0x91, []byte{0x51})
	entry := describeBeef(beefFor(t, tx), tx.TxID(), mustBytes(t, beefFor(t, tx)))
	if err := st.acquireBeef(ctx, tx.TxID().String(), entry, 3); err != nil { // claimed, then "crashed"
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, tokenTopicA, tx.TxID(), []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	if _, _, found, err := st.FindAdmittedOutput(ctx, tx.TxID().String(), 0, tokenTopicA); err != nil || !found {
		t.Fatalf("read after a faulted claim: found=%v err=%v", found, err)
	}
	if err := st.DeleteOutput(ctx, op(tx.TxID(), 0), tokenTopicA); err != nil {
		t.Fatal(err)
	}
	if n := countDocs(t, db.Collection("engineBeefs"), bson.D{{Key: "_id", Value: tx.TxID().String()}}); n != 1 {
		t.Fatalf("engineBeefs=%d: an over-count must keep the BEEF, never drop it early", n)
	}
}

func mustBytes(t *testing.T, b *transaction.Beef) []byte {
	t.Helper()
	raw, err := b.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
