package enginestore

// P5: BEEF is stored once per txid in engineBeefs, not inline in every output document; the BEEF document lives
// exactly as long as an output document of its txid does; output documents written before the split keep reading
// their inline BEEF.

import (
	"bytes"
	"context"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

func layoutStore(t *testing.T) (*Store, *mongo.Database) {
	t.Helper()
	db := testmongo.DB(t, "mandala3_test_beeflayout")
	return mustNew(t, db), db
}

func countDocs(t *testing.T, c *mongo.Collection, filter bson.D) int64 {
	t.Helper()
	n, err := c.CountDocuments(context.Background(), filter)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBeefIsStoredOncePerTxid(t *testing.T) {
	ctx := context.Background()
	st, db := layoutStore(t)
	tx := scriptTx(0x31, []byte{0x51}, []byte{0x52}, []byte{0x53})
	txid := tx.TxID()
	beef := beefFor(t, tx)
	want, err := beef.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, tokenTopicA, txid, []uint32{0, 1, 2}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, tokenTopicB, txid, []uint32{1}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	outputs := db.Collection("engineOutputs")
	if n := countDocs(t, outputs, bson.D{{Key: "txid", Value: txid.String()}}); n != 4 {
		t.Fatalf("output documents = %d, want 4", n)
	}
	if n := countDocs(t, outputs, bson.D{{Key: "beef", Value: bson.D{{Key: "$exists", Value: true}}}}); n != 0 {
		t.Fatalf("%d output documents still carry an inline BEEF", n)
	}
	var doc struct {
		Beef []byte `bson:"beef"`
	}
	if err := db.Collection("engineBeefs").FindOne(ctx, bson.D{{Key: "_id", Value: txid.String()}}).Decode(&doc); err != nil {
		t.Fatalf("engineBeefs document for the txid: %v", err)
	}
	if !bytes.Equal(doc.Beef, want) {
		t.Fatal("engineBeefs holds different bytes than the submitted BEEF")
	}
	if n := countDocs(t, db.Collection("engineBeefs"), bson.D{}); n != 1 {
		t.Fatalf("engineBeefs documents = %d, want 1", n)
	}
}

func TestBeefDocumentLivesAsLongAsAnOutputOfItsTxid(t *testing.T) {
	ctx := context.Background()
	st, db := layoutStore(t)
	beefs := db.Collection("engineBeefs")
	tx := scriptTx(0x32, []byte{0x51}, []byte{0x52})
	txid := tx.TxID()
	byID := bson.D{{Key: "_id", Value: txid.String()}}
	if err := st.InsertOutputs(ctx, tokenTopicA, txid, []uint32{0, 1}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOutputs(ctx, tokenTopicB, txid, []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	// A same-txid retry that finds every document already there must not inflate the count.
	if err := st.InsertOutputs(ctx, tokenTopicA, txid, []uint32{0, 1}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	for _, del := range []struct {
		topic string
		vout  uint32
	}{{tokenTopicA, 0}, {tokenTopicA, 1}, {tokenTopicA, 1} /* already gone: no-op */} {
		if err := st.DeleteOutput(ctx, op(txid, del.vout), del.topic); err != nil {
			t.Fatal(err)
		}
		if n := countDocs(t, beefs, byID); n != 1 {
			t.Fatalf("after deleting %s.%d with tokenTopicB.0 still stored: engineBeefs=%d, want 1", del.topic, del.vout, n)
		}
	}
	if _, ok, err := st.RawTxHexByTxid(ctx, txid.String()); err != nil || !ok {
		t.Fatalf("the surviving output's txid must still resolve: ok=%v err=%v", ok, err)
	}
	if err := st.DeleteOutput(ctx, op(txid, 0), tokenTopicB); err != nil {
		t.Fatal(err)
	}
	if n := countDocs(t, beefs, byID); n != 0 {
		t.Fatalf("the last output is gone but engineBeefs still holds %d document(s)", n)
	}

	// Eviction removes every output of a txid at once, and its BEEF with them.
	tx2 := scriptTx(0x33, []byte{0x51}, []byte{0x52})
	if err := st.InsertOutputs(ctx, tokenTopicA, tx2.TxID(), []uint32{0, 1}, nil, beefFor(t, tx2), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteOutputsByTxid(ctx, tx2.TxID().String()); err != nil {
		t.Fatal(err)
	}
	if n := countDocs(t, beefs, bson.D{{Key: "_id", Value: tx2.TxID().String()}}); n != 0 {
		t.Fatalf("evicted txid left %d engineBeefs document(s)", n)
	}
}

// The race the reference count exists for: the last output of a txid is deleted on one topic while the same txid is
// admitted on another. Whatever the interleaving, an output document never outlives its BEEF.
func TestBeefSurvivesALastDeleteRacingAnInsertOfTheSameTxid(t *testing.T) {
	ctx := context.Background()
	st, _ := layoutStore(t)
	for i := 0; i < 40; i++ {
		tx := scriptTx(byte(i), []byte{0x51})
		txid := tx.TxID()
		if err := st.InsertOutputs(ctx, tokenTopicA, txid, []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := st.DeleteOutput(ctx, op(txid, 0), tokenTopicA); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := st.InsertOutputs(ctx, tokenTopicB, txid, []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		if _, _, found, err := st.FindAdmittedOutput(ctx, txid.String(), 0, tokenTopicB); err != nil || !found {
			t.Fatalf("round %d: the output admitted on topic B lost its BEEF: found=%v err=%v", i, found, err)
		}
	}
}

// insertLegacyOutput writes an engineOutputs document the way 173e425 did: BEEF inline, no engineBeefs document.
func insertLegacyOutput(t *testing.T, db *mongo.Database, topicName string, tx *transaction.Transaction, vout uint32, beef []byte, spent bool) {
	t.Helper()
	doc := bson.D{
		{Key: "topic", Value: topicName},
		{Key: "txid", Value: tx.TxID().String()},
		{Key: "outputIndex", Value: vout},
		{Key: "spent", Value: spent},
		{Key: "score", Value: float64(1)},
		{Key: "merkleState", Value: 0},
	}
	if beef != nil {
		doc = append(doc, bson.E{Key: "beef", Value: beef})
	}
	if _, err := db.Collection("engineOutputs").InsertOne(context.Background(), doc); err != nil {
		t.Fatal(err)
	}
}

// Old databases keep working without a fresh NODE_NAME: an output document written before the split reads its
// inline BEEF through every path, a merkle update refreshes it in place, and a new topic admitting the same txid
// later gets the shared document without disturbing the old one.
func TestLegacyInlineBeefStillReads(t *testing.T) {
	ctx := context.Background()
	st, db := layoutStore(t)
	tx := scriptTx(0x34, []byte{0x51}, []byte{0x52})
	txid := tx.TxID()
	legacy, err := beefFor(t, tx).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	insertLegacyOutput(t, db, tokenTopicA, tx, 0, legacy, false)
	insertLegacyOutput(t, db, tokenTopicA, tx, 1, legacy, false)

	got, err := st.FindOutput(ctx, op(txid, 0), nil, nil, true)
	if err != nil || got == nil || got.Beef == nil || got.Beef.FindTransactionByHash(txid) == nil {
		t.Fatalf("FindOutput on a legacy document: %+v err=%v", got, err)
	}
	outs, err := st.FindOutputs(ctx, []*transaction.Outpoint{op(txid, 1)}, tokenTopicA, nil, true)
	if err != nil || outs[0] == nil || outs[0].Beef == nil {
		t.Fatalf("FindOutputs on a legacy document: %+v err=%v", outs, err)
	}
	if hexStr, ok, err := st.RawTxHexByTxid(ctx, txid.String()); err != nil || !ok || hexStr != tx.Hex() {
		t.Fatalf("RawTxHexByTxid on a legacy document: ok=%v err=%v", ok, err)
	}
	if raw, ok, err := st.OutputBeefBytes(ctx, tokenTopicA, txid.String(), 1); err != nil || !ok || !bytes.Equal(raw, legacy) {
		t.Fatalf("OutputBeefBytes on a legacy document: ok=%v err=%v", ok, err)
	}
	if raw, tp, ok, err := st.OutputBeefWhere(ctx, txid.String(), 0, nil); err != nil || !ok || tp != tokenTopicA || !bytes.Equal(raw, legacy) {
		t.Fatalf("OutputBeefWhere on a legacy document: ok=%v err=%v", ok, err)
	}
	if script, _, found, err := st.FindAdmittedOutput(ctx, txid.String(), 1, tokenTopicA); err != nil || !found || !bytes.Equal(script, []byte{0x52}) {
		t.Fatalf("FindAdmittedOutput on a legacy document: found=%v err=%v", found, err)
	}
	anc := scriptTx(0x35, []byte{0x51})
	if err := st.InsertOutputs(ctx, tokenTopicA, anc.TxID(), []uint32{0}, nil, beefFor(t, anc), []*chainhash.Hash{txid}); err != nil {
		t.Fatal(err)
	}
	withAnc, err := st.FindOutput(ctx, op(anc.TxID(), 0), nil, nil, true)
	if err != nil || withAnc == nil {
		t.Fatal(withAnc, err)
	}
	if err := st.LoadAncillaryBeef(ctx, withAnc); err != nil || withAnc.Beef.FindTransactionByHash(txid) == nil {
		t.Fatalf("LoadAncillaryBeef from a legacy document: %v", err)
	}

	// The same txid admitted on a new topic after the upgrade: the new document is shared, the old stays inline.
	if err := st.InsertOutputs(ctx, tokenTopicB, txid, []uint32{0}, nil, beefFor(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	// Deleting both legacy documents must not take the shared BEEF the new topic's output relies on.
	for _, vout := range []uint32{0, 1} {
		if err := st.DeleteOutput(ctx, op(txid, vout), tokenTopicA); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, found, err := st.FindAdmittedOutput(ctx, txid.String(), 0, tokenTopicB); err != nil || !found {
		t.Fatalf("shared output after its legacy siblings were deleted: found=%v err=%v", found, err)
	}

	// A merkle update reaches a legacy document's inline BEEF.
	tx2 := scriptTx(0x36, []byte{0x51})
	legacy2, err := beefFor(t, tx2).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	insertLegacyOutput(t, db, tokenTopicA, tx2, 0, legacy2, false)
	addProof(t, tx2, 300)
	if err := st.UpdateTransactionBEEF(ctx, tx2.TxID(), beefFor(t, tx2)); err != nil {
		t.Fatal(err)
	}
	upd, err := st.FindOutput(ctx, op(tx2.TxID(), 0), nil, nil, true)
	if err != nil || upd == nil || upd.Beef == nil || upd.Beef.FindBumpByHash(tx2.TxID()) == nil {
		t.Fatalf("legacy document after UpdateTransactionBEEF: %+v err=%v", upd, err)
	}
}
