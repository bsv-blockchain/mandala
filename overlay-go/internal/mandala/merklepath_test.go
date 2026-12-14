package mandala

import (
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	hash "github.com/bsv-blockchain/go-sdk/primitives/hash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"

	"github.com/sirdeggen/mandala/overlay-go/internal/brc162"
	mt "github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
)

// Security regression (audit finding 1, CRITICAL): in scripts-only mode the permissive chain
// tracker accepts every merkle root, and go-sdk's spv.Verify skips a subject transaction's input
// script checks whenever its merkle path "verifies". An attacker could therefore spend any coin
// with an invalid signature simply by attaching a fabricated merkle path. The token topics must
// refuse a subject transaction that carries a merkle path: a wallet submits an unmined tx, and a
// mined one reaches the node through merkle-proof ingestion, not this admission path.

// wrongKeyUnlock is a well-formed P2PKH unlocking script signed by p, which is NOT the key a
// Mandala token coin is locked to — the signature fails OP_EQUALVERIFY against any real coin.
func wrongKeyUnlock(t *testing.T, p mt.Party) *script.Script {
	t.Helper()
	unlock, err := p2pkh.Unlock(p.Priv, nil)
	if err != nil {
		t.Fatal(err)
	}
	throwaway := transaction.NewTransaction()
	src := transaction.NewTransaction()
	lock := script.Script(append(append([]byte{0x76, 0xa9, 0x14},
		hash.Hash160(mt.Receiver.Priv.PubKey().Compressed())...), 0x88, 0xac))
	src.AddOutput(&transaction.TransactionOutput{Satoshis: 1000, LockingScript: &lock})
	throwaway.AddInput(&transaction.TransactionInput{
		SourceTXID:        src.TxID(),
		SourceTxOutIndex:  0,
		SourceTransaction: src,
		UnlockingScriptTemplate: unlock,
	})
	if err := throwaway.Sign(); err != nil {
		t.Fatal(err)
	}
	return throwaway.Inputs[0].UnlockingScript
}

// fabricatedMerklePath is a single-leaf path whose root is the txid itself. scripts-only mode
// accepts it as mined; a real chain would not.
func fabricatedMerklePath(t *testing.T, txid string) *transaction.MerklePath {
	t.Helper()
	h, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		t.Fatal(err)
	}
	isTxid := true
	return transaction.NewMerklePath(1, [][]*transaction.PathElement{{{Offset: 0, Hash: h, Txid: &isTxid}}})
}

// assertShapeRefusal checks err is a final ERR_SHAPE manager refusal (the code a merkle-path
// subject earns). It is deliberately code-only so the test compiles before the fix lands.
func assertShapeRefusal(t *testing.T, err error, topic string) {
	t.Helper()
	var rej *RejectError
	if !errors.As(err, &rej) {
		t.Fatalf("want a *RejectError, got %v (%T)", err, err)
	}
	if rej.Code != CodeShape {
		t.Fatalf("refusal code = %s, want %s (reason %q)", rej.Code, CodeShape, rej.Reason)
	}
	if rej.Topic != topic {
		t.Fatalf("refusal topic = %s, want %s", rej.Topic, topic)
	}
}

// TestTokenTopicRefusesMerklePathSubjectTheft is the audit attack end to end: a thief spends the
// victim's coin with a wrong-key signature and a fabricated merkle path. The token topic must
// refuse it. Before the fix the permissive tracker let spv.Verify skip the input check and the
// coin was stolen; after the fix the subject's merkle path is a final refusal.
func TestTokenTopicRefusesMerklePathSubjectTheft(t *testing.T) {
	f := newEngineFlow(t, "mandala3_test_merklepath_theft")
	d := mt.Deploy(t, mt.Issuer, "USD")
	id := brc162.DeployTokenID(d.Txid, 0)
	topic := f.host(id)
	f.mustSubmit(d, MandalaTopic, topic)

	iss := mt.Issue(t, d, 0, mt.Issuer, mt.Holder, 100)
	f.mustSubmit(iss, topic)
	// Holder pays 50 to Receiver; tr.0 is Receiver's coin (the theft target).
	tr := mt.Transfer(t, iss, 1, mt.Receiver, 50)
	f.mustSubmit(tr, topic)

	// Thief builds a spend of Receiver's coin paying itself, then corrupts the signature.
	steal := mt.Build(t, []mt.In{{Src: tr, Vout: 0}}, []mt.Out{
		{Owner: mt.Rogue, Prover: mt.Rogue, TokenID: id, Amount: 50},
	}, nil)
	steal.Tx.Inputs[0].UnlockingScript = wrongKeyUnlock(t, mt.Rogue)
	steal.Txid = steal.Tx.TxID().String() // the tampered tx has its own id
	beef, err := steal.Tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	steal.Beef = beef

	// Sanity: without the merkle path the same bad-signature spend is refused by script checks.
	if _, errPlain := f.submit(steal, topic); errPlain == nil {
		t.Fatal("a wrong-key spend with no merkle path was admitted — script verification is not running")
	}

	// Now attach the fabricated merkle path: this is the attack.
	steal.Tx.MerklePath = fabricatedMerklePath(t, steal.Txid)
	beef, err = steal.Tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	steal.Beef = beef

	_, err = f.submit(steal, topic)
	if err == nil {
		t.Fatal("BREAK: a merkle-path'd subject with an invalid signature was ADMITTED — ownership bypassed")
	}
	assertShapeRefusal(t, err, topic)
}

// TestRegistryRefusesMerklePathSubject checks the registry topic (tm_mandala) refuses a deploy
// that carries a merkle path, via the same guard in its dry run.
func TestRegistryRefusesMerklePathSubject(t *testing.T) {
	f := newEngineFlow(t, "mandala3_test_merklepath_registry")
	d := mt.Deploy(t, mt.Issuer, "USD")
	d.Tx.MerklePath = fabricatedMerklePath(t, d.Tx.TxID().String())
	beef, err := d.Tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	d.Beef = beef

	_, err = f.submit(d, MandalaTopic)
	if err == nil {
		t.Fatal("BREAK: a merkle-path'd deploy was admitted on tm_mandala")
	}
	assertShapeRefusal(t, err, MandalaTopic)
}