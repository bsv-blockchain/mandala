package enginestore

// P5 retention: PruneSettled drops a spent output document only when its own transaction and its spender are
// both proven at or below the horizon, and keeps the pruned transaction's raw tx so the activity feed still reads it.

import (
	"context"
	"slices"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// trustAll is a chain tracker that accepts every stored root.
func trustAll(context.Context, *chainhash.Hash, uint32) (bool, error) { return true, nil }

// settled inserts tx on tokenTopicA (vouts 0..n-1), proven at height when height > 0.
func settled(t *testing.T, st *Store, tx *transaction.Transaction, height uint32) {
	t.Helper()
	if height > 0 {
		addProof(t, tx, height)
	}
	outs := make([]uint32, len(tx.Outputs))
	for i := range outs {
		outs[i] = uint32(i)
	}
	if err := st.InsertOutputs(context.Background(), tokenTopicA, tx.TxID(), outs, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
}

func spendBy(t *testing.T, st *Store, coin, spender *transaction.Transaction) {
	t.Helper()
	if err := st.MarkUTXOsAsSpent(context.Background(), []*transaction.Outpoint{op(coin.TxID(), 0)}, tokenTopicA, spender.TxID()); err != nil {
		t.Fatal(err)
	}
}

func TestPruneSettledOutputsDropsOnlySpentOutputsSettledBelowTheHorizon(t *testing.T) {
	ctx := context.Background()
	st, db := layoutStore(t)
	const horizon = 110

	pruned := scriptTx(0x01, []byte{0x51})        // proven 100, spent by a tx proven 105: goes
	prunedSpender := scriptTx(0x02, []byte{0x52}) // proven 105, unspent: stays
	settled(t, st, pruned, 100)
	settled(t, st, prunedSpender, 105)
	spendBy(t, st, pruned, prunedSpender)

	cases := map[string]*transaction.Transaction{}
	keep := func(name string, coin *transaction.Transaction, coinHeight uint32, spender *transaction.Transaction, spenderHeight uint32, spenderStored bool) {
		settled(t, st, coin, coinHeight)
		if spender != nil {
			if spenderStored {
				settled(t, st, spender, spenderHeight)
			}
			spendBy(t, st, coin, spender)
		}
		cases[name] = coin
	}
	keep("spender unproven", scriptTx(0x03, []byte{0x51}), 100, scriptTx(0x04, []byte{0x52}), 0, true)
	keep("spender above the horizon", scriptTx(0x05, []byte{0x51}), 100, scriptTx(0x06, []byte{0x52}), 200, true)
	keep("coin unproven", scriptTx(0x07, []byte{0x51}), 0, scriptTx(0x08, []byte{0x52}), 100, true)
	keep("coin above the horizon", scriptTx(0x09, []byte{0x51}), 111, scriptTx(0x0a, []byte{0x52}), 105, true)
	keep("unspent", scriptTx(0x0b, []byte{0x51}), 100, nil, 0, false)
	keep("spender height unknown (admitted nothing)", scriptTx(0x0c, []byte{0x51}), 100, scriptTx(0x0d, []byte{0x52}), 0, false)

	n, err := st.PruneSettled(ctx, horizon, trustAll)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("pruned %d documents, want 1", n)
	}
	if got, err := st.FindOutput(ctx, op(pruned.TxID(), 0), nil, nil, false); err != nil || got != nil {
		t.Fatalf("the settled spent output is still stored: %+v %v", got, err)
	}
	if n := countDocs(t, db.Collection("engineBeefs"), bson.D{{Key: "_id", Value: pruned.TxID().String()}}); n != 0 {
		t.Fatalf("the pruned txid's BEEF outlived its last output: %d", n)
	}
	// The activity feed resolves both the pruned transaction and its spender.
	for _, tx := range []*transaction.Transaction{pruned, prunedSpender} {
		if hexStr, ok, err := st.RawTxHexByTxid(ctx, tx.TxID().String()); err != nil || !ok || hexStr != tx.Hex() {
			t.Fatalf("RawTxHexByTxid(%s) after pruning: ok=%v err=%v", tx.TxID(), ok, err)
		}
	}
	for name, coin := range cases {
		if got, err := st.FindOutput(ctx, op(coin.TxID(), 0), nil, nil, true); err != nil || got == nil || got.Beef == nil {
			t.Fatalf("%s: pruned or damaged: %+v %v", name, got, err)
		}
	}
	if n, err := st.PruneSettled(ctx, horizon, trustAll); err != nil || n != 0 {
		t.Fatalf("a second pass pruned %d (err %v), want 0", n, err)
	}
	if _, err := st.PruneSettledOutputs(ctx, NewPrunePass(horizon, trustAll), 0); err == nil {
		t.Fatal("a non-positive limit must be refused")
	}
}

// A batch examines at most limit candidates and pages on; a pass ends when the candidates run out, however many of
// them could not be pruned (spenders that admitted nothing sort first here).
func TestPruneSettledOutputsPagesThroughUnprunableCandidates(t *testing.T) {
	ctx := context.Background()
	st, _ := layoutStore(t)
	for i := byte(0); i < 5; i++ { // spender admitted nothing: never prunable
		coin := scriptTx(0x40+i, []byte{0x51})
		settled(t, st, coin, 30)
		spendBy(t, st, coin, scriptTx(0x50+i, []byte{0x51}))
	}
	spender := scriptTx(0x20, []byte{0x51})
	settled(t, st, spender, 50)
	for i := byte(0); i < 5; i++ {
		coin := scriptTx(0x21+i, []byte{0x51})
		settled(t, st, coin, 40)
		spendBy(t, st, coin, spender)
	}
	pass := NewPrunePass(60, trustAll)
	total, batches := 0, 0
	for !pass.Done() {
		n, err := st.PruneSettledOutputs(ctx, pass, 2)
		if err != nil {
			t.Fatal(err)
		}
		total += n
		if batches++; batches > 20 {
			t.Fatal("the pass never ended")
		}
	}
	if total != 5 {
		t.Fatalf("pruned %d in total, want 5", total)
	}
}

// F2: a stored proof the chain tracker rejects (reorged out, or never real) prunes nothing, for the coin or the
// spender; and a spender "proven" only by a loose BUMP is not proven at all.
func TestPruneRequiresTheChainTrackerToConfirmBothProofs(t *testing.T) {
	ctx := context.Background()
	st, _ := layoutStore(t)
	coin := scriptTx(0x60, []byte{0x51})
	spender := scriptTx(0x61, []byte{0x51})
	settled(t, st, coin, 100)
	settled(t, st, spender, 105)
	spendBy(t, st, coin, spender)
	for name, reject := range map[string]*chainhash.Hash{"coin": coin.TxID(), "spender": spender.TxID()} {
		// a one-transaction block's root is the txid
		verify := func(_ context.Context, root *chainhash.Hash, _ uint32) (bool, error) {
			return !root.Equal(*reject), nil
		}
		if n, err := st.PruneSettled(ctx, 110, verify); err != nil || n != 0 {
			t.Fatalf("%s root rejected: pruned %d err %v", name, n, err)
		}
	}

	// The poisoned-BUMP repro: the spender carries itself raw plus a loose BUMP at height 1.
	coin2 := scriptTx(0x62, []byte{0x51})
	settled(t, st, coin2, 1)
	fake := scriptTx(0x63, []byte{0x51})
	if err := st.InsertOutputs(ctx, tokenTopicA, fake.TxID(), []uint32{0}, nil, poisoned(t, fake, 1), nil); err != nil {
		t.Fatal(err)
	}
	spendBy(t, st, coin2, fake)
	if n, err := st.PruneSettled(ctx, 110, trustAll); err != nil || n != 1 {
		t.Fatalf("pruned %d err %v, want only the honest pair (1)", n, err)
	}
	if got, _ := st.FindOutput(ctx, op(coin2.TxID(), 0), nil, nil, false); got == nil {
		t.Fatal("a coin spent by an unmined transaction was pruned")
	}
}

// F10: admission is history. The applied-admission proof lists every vout the topic admitted, pruned ones included,
// so a fallback admission record built from it is never a subset.
func TestAdmittedOutputIndexesKeepsPrunedVouts(t *testing.T) {
	ctx := context.Background()
	st, _ := layoutStore(t)
	coin := scriptTx(0x70, []byte{0x51}, []byte{0x52}, []byte{0x53})
	spender := scriptTx(0x71, []byte{0x51})
	settled(t, st, coin, 100)
	settled(t, st, spender, 105)
	spendBy(t, st, coin, spender)
	if n, err := st.PruneSettled(ctx, 110, trustAll); err != nil || n != 1 {
		t.Fatalf("pruned %d err %v", n, err)
	}
	got, err := st.AdmittedOutputIndexes(ctx, tokenTopicA, coin.TxID().String())
	if err != nil || !slices.Equal(got, []uint32{0, 1, 2}) {
		t.Fatalf("AdmittedOutputIndexes = %v err %v, want [0 1 2]", got, err)
	}
	if got, err := st.AdmittedOutputIndexes(ctx, tokenTopicB, coin.TxID().String()); err != nil || len(got) != 0 {
		t.Fatalf("another topic: %v err %v, want []", got, err)
	}
}

// F11: the retention index exists only once retention asks for it.
func TestTheRetentionIndexIsBuiltOnlyOnDemand(t *testing.T) {
	ctx := context.Background()
	st, db := layoutStore(t)
	has := func() bool {
		specs, err := db.Collection("engineOutputs").Indexes().ListSpecifications(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range specs {
			if s.Name == retentionIndexName {
				return true
			}
		}
		return false
	}
	if has() {
		t.Fatal("New built the retention index with retention off")
	}
	if err := st.EnsureRetentionIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if !has() {
		t.Fatal("EnsureRetentionIndex did not build it")
	}
}
