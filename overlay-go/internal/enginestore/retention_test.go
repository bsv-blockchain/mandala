package enginestore

// P5 retention: PruneSettledOutputs drops a spent output document only when its own transaction and its spender are
// both proven at or below the horizon, and keeps the pruned transaction's raw tx so the activity feed still reads it.

import (
	"context"
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"go.mongodb.org/mongo-driver/v2/bson"
)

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

	n, err := st.PruneSettledOutputs(ctx, horizon, 100)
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
	if n, err := st.PruneSettledOutputs(ctx, horizon, 100); err != nil || n != 0 {
		t.Fatalf("a second pass pruned %d (err %v), want 0", n, err)
	}
	if _, err := st.PruneSettledOutputs(ctx, horizon, 0); err == nil {
		t.Fatal("a non-positive limit must be refused")
	}
}

// A page limit bounds one call; repeated calls finish the work.
func TestPruneSettledOutputsHonoursTheLimit(t *testing.T) {
	ctx := context.Background()
	st, _ := layoutStore(t)
	spender := scriptTx(0x20, []byte{0x51})
	settled(t, st, spender, 50)
	for i := byte(0); i < 5; i++ {
		coin := scriptTx(0x21+i, []byte{0x51})
		settled(t, st, coin, 40)
		spendBy(t, st, coin, spender)
	}
	total := 0
	for pass := 0; pass < 5; pass++ {
		n, err := st.PruneSettledOutputs(ctx, 60, 2)
		if err != nil {
			t.Fatal(err)
		}
		if n > 2 {
			t.Fatalf("pass %d pruned %d, limit 2", pass, n)
		}
		total += n
	}
	if total != 5 {
		t.Fatalf("pruned %d in total, want 5", total)
	}
}
