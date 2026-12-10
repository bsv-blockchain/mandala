package enginestore

// P5 compaction: once an ancestor's proof is known, a stored BEEF that carries it raw switches to the proof and drops
// the ancestor's own unproven ancestry — the cut lookups already make (Beef.AtomicBytes stops at a proven tx).

import (
	"context"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// chain builds P -> T -> D: P never admitted, T and D admitted on tokenTopicA, nothing proven.
func chain(t *testing.T, st *Store, fill byte) (p, tx, d *transaction.Transaction) {
	t.Helper()
	ctx := context.Background()
	p = scriptTx(fill, []byte{0x51})
	tx = scriptTx(fill+1, []byte{0x52})
	tx.Inputs[0].SourceTXID = p.TxID()
	tx.Inputs[0].SourceTransaction = p
	d = scriptTx(fill+2, []byte{0x53})
	d.Inputs[0].SourceTXID = tx.TxID()
	d.Inputs[0].SourceTransaction = tx
	if err := st.InsertOutputs(ctx, tokenTopicA, tx.TxID(), []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, tokenTopicA, d.TxID(), []uint32{0}, []*transaction.Outpoint{op(tx.TxID(), 0)}, beefFor(t, d), nil); err != nil {
		t.Fatal(err)
	}
	return p, tx, d
}

// storedBeef parses what the recovery route would serve for txid.0 on tokenTopicA.
func storedBeef(t *testing.T, st *Store, txid *chainhash.Hash) *transaction.Beef {
	t.Helper()
	raw, ok, err := st.OutputBeefBytes(context.Background(), tokenTopicA, txid.String(), 0)
	if err != nil || !ok {
		t.Fatalf("OutputBeefBytes(%s): ok=%v err=%v", txid, ok, err)
	}
	b, err := transaction.NewBeefFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// proveAlone lands a proof for tx the way engine.updateMerkleProof does: a BEEF of tx alone with its BUMP.
func proveAlone(t *testing.T, st *Store, tx *transaction.Transaction, height uint32) {
	t.Helper()
	bare := tx.ShallowClone()
	for _, in := range bare.Inputs {
		in.SourceTransaction = nil
	}
	addProof(t, bare, height)
	if err := st.UpdateTransactionBEEF(context.Background(), tx.TxID(), beefFor(t, bare)); err != nil {
		t.Fatal(err)
	}
	tx.MerklePath = bare.MerklePath
}

func assertCompacted(t *testing.T, b *transaction.Beef, subject, proven, dropped *chainhash.Hash, height uint32) {
	t.Helper()
	if b.FindTransactionByHash(subject) == nil {
		t.Fatal("the subject is gone from its own BEEF")
	}
	bt := b.Transactions[*proven]
	if bt == nil || bt.DataFormat != transaction.RawTxAndBumpIndex || b.BUMPs[bt.BumpIndex].BlockHeight != height {
		t.Fatalf("the ancestor is not carried under its proof at %d: %+v", height, bt)
	}
	if b.FindTransactionByHash(dropped) != nil {
		t.Fatal("the proven ancestor's own unproven ancestry is still carried")
	}
	if !b.IsValid(false) {
		t.Fatal("the compacted BEEF is not structurally valid")
	}
}

func TestAProofCompactsEveryStoredBeefCarryingTheTxid(t *testing.T) {
	ctx := context.Background()
	st := readerStore(t)
	p, tx, d := chain(t, st, 0x40)
	if b := storedBeef(t, st, d.TxID()); b.FindTransactionByHash(p.TxID()) == nil {
		t.Fatal("test setup: D's BEEF must carry P before T is proven")
	}
	proveAlone(t, st, tx, 500)
	assertCompacted(t, storedBeef(t, st, d.TxID()), d.TxID(), tx.TxID(), p.TxID(), 500)

	// Every reader of D still gets D.
	if hexStr, ok, err := st.RawTxHexByTxid(ctx, d.TxID().String()); err != nil || !ok || hexStr != d.Hex() {
		t.Fatalf("RawTxHexByTxid(D) after compaction: ok=%v err=%v", ok, err)
	}
	if script, _, found, err := st.FindAdmittedOutput(ctx, d.TxID().String(), 0, tokenTopicA); err != nil || !found || script[0] != 0x53 {
		t.Fatalf("FindAdmittedOutput(D) after compaction: found=%v err=%v", found, err)
	}
	out, err := st.FindOutput(ctx, op(d.TxID(), 0), nil, nil, true)
	if err != nil || out == nil || out.Beef == nil {
		t.Fatal(out, err)
	}
	if _, err := out.Beef.AtomicBytes(d.TxID()); err != nil {
		t.Fatalf("lookup serialization of the compacted BEEF: %v", err)
	}

	// A re-proof (the block was reorged out, T mined again) moves the descendants to the new proof.
	proveAlone(t, st, tx, 501)
	assertCompacted(t, storedBeef(t, st, d.TxID()), d.TxID(), tx.TxID(), p.TxID(), 501)
}

func TestAnInsertTakesTheKnownProofOfAnAncestorItCarriesRaw(t *testing.T) {
	st := readerStore(t)
	p, tx, _ := chain(t, st, 0x50)
	proveAlone(t, st, tx, 600)

	// E spends T with a BEEF built before T was mined: T raw, P raw.
	rawT := tx.ShallowClone()
	rawT.MerklePath = nil
	rawT.Inputs[0].SourceTransaction = p
	e := scriptTx(0x5f, []byte{0x54})
	e.Inputs[0].SourceTXID = tx.TxID()
	e.Inputs[0].SourceTransaction = rawT
	if err := st.InsertOutputs(context.Background(), tokenTopicA, e.TxID(), []uint32{0}, nil, beefFor(t, e), nil); err != nil {
		t.Fatal(err)
	}
	assertCompacted(t, storedBeef(t, st, e.TxID()), e.TxID(), tx.TxID(), p.TxID(), 600)
}
