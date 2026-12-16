package enginestore

// P5 equivalence pin: every engine.Storage and host read that returns BEEF (or something decoded from it) must give
// the same answer whatever layout the BEEF is stored in. The golden file was written against the inline-per-output
// layout (173e425) and is the contract the per-txid layout is held to. Regenerate only on a deliberate change:
//
//	UPDATE_BEEF_GOLDEN=1 go test ./internal/enginestore/ -run TestBeefReadsMatchTheGolden

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

const (
	eqTopic1 = "tm_eq_one"
	eqTopic2 = "tm_eq_two"
)

// canonBeef renders a parsed BEEF independent of Bytes()' map-order sibling ordering: version, then every entry by
// txid with its format, raw tx and (when proven) its BUMP.
func canonBeef(b *transaction.Beef) string {
	if b == nil {
		return "beef=nil"
	}
	ids := make([]string, 0, len(b.Transactions))
	byID := map[string]*transaction.BeefTx{}
	for id, tx := range b.Transactions {
		ids = append(ids, id.String())
		byID[id.String()] = tx
	}
	sort.Strings(ids)
	var sb strings.Builder
	fmt.Fprintf(&sb, "beef v%d", b.Version)
	for _, id := range ids {
		tx := byID[id]
		fmt.Fprintf(&sb, " [%s f%d", id, tx.DataFormat)
		if tx.Transaction != nil {
			fmt.Fprintf(&sb, " raw=%s", tx.Transaction.Hex())
		}
		if tx.DataFormat == transaction.RawTxAndBumpIndex && tx.BumpIndex >= 0 && tx.BumpIndex < len(b.BUMPs) {
			fmt.Fprintf(&sb, " bump=%s", hex.EncodeToString(b.BUMPs[tx.BumpIndex].Bytes()))
		}
		sb.WriteString("]")
	}
	return sb.String()
}

func canonBeefBytes(t *testing.T, raw []byte) string {
	t.Helper()
	if len(raw) == 0 {
		return "beefbytes=empty"
	}
	b, err := transaction.NewBeefFromBytes(raw)
	if err != nil {
		return "beefbytes=unparseable"
	}
	return canonBeef(b)
}

func canonOps(ops []*transaction.Outpoint) string {
	s := make([]string, 0, len(ops))
	for _, o := range ops {
		s = append(s, o.String())
	}
	return "[" + strings.Join(s, ",") + "]"
}

// canonOutput is every engine.Output field but Score (a wall-clock insertion stamp).
func canonOutput(o *engine.Output) string {
	if o == nil {
		return "nil"
	}
	root := ""
	if o.MerkleRoot != nil {
		root = o.MerkleRoot.String()
	}
	anc := make([]string, 0, len(o.AncillaryTxids))
	for _, a := range o.AncillaryTxids {
		anc = append(anc, a.String())
	}
	return fmt.Sprintf("%s topic=%s spent=%v h=%d idx=%d state=%d root=%s consumed=%s consumedBy=%s anc=%v %s",
		o.Outpoint.String(), o.Topic, o.Spent, o.BlockHeight, o.BlockIdx, o.MerkleState, root,
		canonOps(o.OutputsConsumed), canonOps(o.ConsumedBy), anc, canonBeef(o.Beef))
}

// eqFixture is the scenario: its transactions and the outpoints the reads range over.
type eqFixture struct {
	txs   map[string]*transaction.Transaction // label -> tx
	order []string                            // labels in a stable order
}

func (f *eqFixture) id(label string) *chainhash.Hash { return f.txs[label].TxID() }

// buildEquivalenceScenario drives st through the engine's own write sequence (insert, spend, consumedBy, merkle
// update, delete) over a small graph and returns the fixture. Nothing here depends on the storage layout.
func buildEquivalenceScenario(t *testing.T, st *Store) *eqFixture {
	t.Helper()
	ctx := context.Background()
	f := &eqFixture{txs: map[string]*transaction.Transaction{}}
	add := func(label string, tx *transaction.Transaction) *transaction.Transaction {
		f.txs[label] = tx
		f.order = append(f.order, label)
		return tx
	}

	// A: proven at 100, admitted on both topics.
	a := add("A", scriptTx(0xa1, []byte{0x51}, []byte{0x52}))
	addProof(t, a, 100)
	// B spends A:0, unproven; its BEEF carries the proven A.
	b := add("B", scriptTx(0xb1, []byte{0x53}, []byte{0x54}))
	b.Inputs[0].SourceTXID = a.TxID()
	b.Inputs[0].SourceTransaction = a
	// P: unproven parent never admitted anywhere; C spends it. C's BEEF is C + P.
	p := add("P", scriptTx(0xc0, []byte{0x55}))
	c := add("C", scriptTx(0xc1, []byte{0x56}, []byte{0x57}, []byte{0x58}))
	c.Inputs[0].SourceTXID = p.TxID()
	c.Inputs[0].SourceTransaction = p
	// E: admitted with A as an ancillary txid that is not inside its own BEEF.
	e := add("E", scriptTx(0xe1, []byte{0x59}))
	// G: two topics, later re-proved via UpdateTransactionBEEF.
	g := add("G", scriptTx(0x91, []byte{0x5a}, []byte{0x5b}))
	// K: admitted then fully evicted.
	k := add("K", scriptTx(0x81, []byte{0x5c}))
	// N: admitted with a nil BEEF (no BEEF stored at all).
	n := add("N", scriptTx(0x71, []byte{0x5d}))
	// M: a V2 BEEF carrying an unrelated transaction U next to M.
	m := add("M", scriptTx(0x61, []byte{0x5e}))
	u := add("U", scriptTx(0x62, []byte{0x5f}))

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.InsertOutputs(ctx, eqTopic1, a.TxID(), []uint32{0, 1}, nil, beefFor(t, a), nil))
	must(st.InsertOutputs(ctx, eqTopic2, a.TxID(), []uint32{1}, nil, beefFor(t, a), nil))
	must(st.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op(a.TxID(), 0)}, eqTopic1, b.TxID()))
	must(st.InsertOutputs(ctx, eqTopic1, b.TxID(), []uint32{0, 1}, []*transaction.Outpoint{op(a.TxID(), 0)}, beefFor(t, b), nil))
	must(st.UpdateConsumedBy(ctx, op(a.TxID(), 0), eqTopic1, []*transaction.Outpoint{op(b.TxID(), 0), op(b.TxID(), 1)}))
	must(st.InsertOutputs(ctx, eqTopic1, c.TxID(), []uint32{0, 2}, nil, beefFor(t, c), nil))
	must(st.InsertOutputs(ctx, eqTopic2, c.TxID(), []uint32{1}, nil, beefFor(t, c), nil))
	must(st.InsertOutputs(ctx, eqTopic1, e.TxID(), []uint32{0}, nil, beefFor(t, e), []*chainhash.Hash{a.TxID()}))
	must(st.InsertOutputs(ctx, eqTopic1, g.TxID(), []uint32{0, 1}, nil, beefFor(t, g), nil))
	must(st.InsertOutputs(ctx, eqTopic2, g.TxID(), []uint32{0}, nil, beefFor(t, g), nil))
	addProof(t, g, 120)
	must(st.UpdateTransactionBEEF(ctx, g.TxID(), beefFor(t, g)))
	must(st.UpdateOutputBlockHeight(ctx, op(g.TxID(), 0), eqTopic1, 120, 0))
	must(st.InsertOutputs(ctx, eqTopic1, k.TxID(), []uint32{0}, nil, beefFor(t, k), nil))
	must(st.DeleteOutputsByTxid(ctx, k.TxID().String()))
	must(st.InsertOutputs(ctx, eqTopic1, n.TxID(), []uint32{0}, nil, nil, nil))
	must(st.InsertOutputs(ctx, eqTopic1, m.TxID(), []uint32{0}, nil, beefFor(t, m, u), nil))
	// B:1 is deleted on topic 1 the way deleteUTXODeep does it; B:0 stays.
	must(st.DeleteOutput(ctx, op(b.TxID(), 1), eqTopic1))
	return f
}

// snapshotBeefReads runs every BEEF-touching read over the fixture and renders one line per answer.
func snapshotBeefReads(t *testing.T, st *Store, f *eqFixture) string {
	t.Helper()
	ctx := context.Background()
	var lines []string
	emit := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	errs := func(err error) string {
		if err != nil {
			return "err"
		}
		return "ok"
	}
	topics := []string{eqTopic1, eqTopic2}
	falseV := false
	for _, label := range f.order {
		txid := f.id(label)
		nOut := uint32(len(f.txs[label].Outputs))
		for vout := uint32(0); vout <= nOut; vout++ { // one past the end: never admitted
			o := op(txid, vout)
			got, err := st.FindOutput(ctx, o, nil, nil, true)
			emit("FindOutput(%s.%d,*,*,beef) %s %s", label, vout, errs(err), canonOutput(got))
			got, err = st.FindOutput(ctx, o, nil, nil, false)
			emit("FindOutput(%s.%d,*,*,nobeef) %s %s", label, vout, errs(err), canonOutput(got))
			if got != nil {
				full, _ := st.FindOutput(ctx, o, nil, nil, true)
				err := st.LoadAncillaryBeef(ctx, full)
				emit("LoadAncillaryBeef(%s.%d) %s %s", label, vout, errs(err), canonOutput(full))
			}
			for _, tp := range topics {
				tpv := tp
				got, err := st.FindOutput(ctx, o, &tpv, &falseV, true)
				emit("FindOutput(%s.%d,%s,unspent,beef) %s %s", label, vout, tp, errs(err), canonOutput(got))
				raw, ok, err := st.OutputBeefBytes(ctx, tp, txid.String(), vout)
				emit("OutputBeefBytes(%s,%s.%d) %v %s %s", tp, label, vout, ok, errs(err), canonBeefBytes(t, raw))
				script, sats, found, err := st.FindAdmittedOutput(ctx, txid.String(), vout, tp)
				emit("FindAdmittedOutput(%s,%s.%d) %v %s %x %d", tp, label, vout, found, errs(err), script, sats)
				script, spent, spender, found, err := st.AdmittedOutputState(ctx, txid.String(), vout, tp)
				emit("AdmittedOutputState(%s,%s.%d) %v %s %x %v %s", tp, label, vout, found, errs(err), script, spent, spender)
			}
			raw, tp, ok, err := st.OutputBeefWhere(ctx, txid.String(), vout, nil)
			emit("OutputBeefWhere(%s.%d,any) %v %s %s %s", label, vout, ok, errs(err), tp, canonBeefBytes(t, raw))
			raw, tp, ok, err = st.OutputBeefWhere(ctx, txid.String(), vout, func(s string) bool { return s == eqTopic2 })
			emit("OutputBeefWhere(%s.%d,two) %v %s %s %s", label, vout, ok, errs(err), tp, canonBeefBytes(t, raw))
		}
		hexStr, ok, err := st.RawTxHexByTxid(ctx, txid.String())
		emit("RawTxHexByTxid(%s) %v %s %s", label, ok, errs(err), hexStr)

		outs, err := st.FindOutputsForTransaction(ctx, txid, true)
		rendered := make([]string, 0, len(outs))
		for _, o := range outs {
			rendered = append(rendered, canonOutput(o))
		}
		slices.Sort(rendered) // cursor order across topics is not part of the contract
		emit("FindOutputsForTransaction(%s) %s %v", label, errs(err), rendered)
	}
	for _, tp := range topics {
		var all []*transaction.Outpoint
		for _, label := range f.order {
			for vout := uint32(0); vout < uint32(len(f.txs[label].Outputs)); vout++ {
				all = append(all, op(f.id(label), vout))
			}
		}
		outs, err := st.FindOutputs(ctx, all, tp, nil, true)
		emit("FindOutputs(%s,beef) %s n=%d", tp, errs(err), len(outs))
		for i, o := range outs {
			emit("  [%d] %s", i, canonOutput(o))
		}
		utxos, err := st.FindUTXOsForTopic(ctx, tp, 0, 0, true)
		emit("FindUTXOsForTopic(%s) %s n=%d", tp, errs(err), len(utxos))
		rendered := make([]string, 0, len(utxos))
		for _, o := range utxos {
			rendered = append(rendered, canonOutput(o))
		}
		slices.Sort(rendered) // A and B share an insertion-score race; order by content
		for _, r := range rendered {
			emit("  %s", r)
		}
		page, err := st.ListUnspentAdmittedOutputs(ctx, tp, nil, 100)
		emit("ListUnspentAdmittedOutputs(%s) %s %v", tp, errs(err), page)
	}
	return strings.Join(lines, "\n") + "\n"
}

func TestBeefReadsMatchTheGolden(t *testing.T) {
	st := mustNew(t, testmongo.DB(t, "mandala3_test_beefstore"))
	f := buildEquivalenceScenario(t, st)
	got := snapshotBeefReads(t, st, f)

	golden := filepath.Join("testdata", "beef_equivalence.golden")
	if os.Getenv("UPDATE_BEEF_GOLDEN") == "1" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if !bytes.Equal([]byte(got), want) {
		gl, wl := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := 0; i < len(gl) || i < len(wl); i++ {
			var g, w string
			if i < len(gl) {
				g = gl[i]
			}
			if i < len(wl) {
				w = wl[i]
			}
			if g != w {
				t.Fatalf("BEEF reads diverge from the golden at line %d:\n got: %s\nwant: %s", i+1, g, w)
			}
		}
	}
}
