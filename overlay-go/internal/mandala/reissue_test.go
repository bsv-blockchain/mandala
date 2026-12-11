package mandala

import (
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	"github.com/sirdeggen/mandala/overlay-go/internal/brc162"
	mt "github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
)

// Security regression (audit finding 2, HIGH): reissue is contractually supply-conserving — the
// frozen coin is evicted and replacement units are minted to the rightful owner. But an evicted
// (already-reissued) outpoint could be frozen again and re-reissued, minting replacement units on
// every cycle and inflating supply without bound. Two guards close the loop:
//   - FoldAction must not re-admit an evicted outpoint into FrozenOutpoints (so it can never be
//     re-reissued), and
//   - authRequireReissue must refuse a target that has already been evicted (defence in depth).

// TestFoldActionRefusesFreezeOfEvictedOutpoint: freezing an evicted coin is a no-op.
func TestFoldActionRefusesFreezeOfEvictedOutpoint(t *testing.T) {
	op := strings.Repeat("ab", 32) + ".0"
	prev := DefaultAssetState(acTokA, nil)
	prev.EvictedOutpoints = []string{op}

	got := FoldAction(prev, AdminDetails{Kind: "freezeOutput", Outpoint: strings.ToUpper(op)}, FoldContext{FrozenAmount: foldAmount(100)})
	if len(got.FrozenOutpoints) != 0 {
		t.Fatalf("BREAK: freeze re-admitted an evicted (reissued) outpoint into FrozenOutpoints: %+v", got.FrozenOutpoints)
	}
	// The evicted set is untouched and the input state is not mutated.
	if len(prev.FrozenOutpoints) != 0 || len(got.EvictedOutpoints) != 1 {
		t.Fatalf("fold mutated state unexpectedly: prev frozen=%d got evicted=%d", len(prev.FrozenOutpoints), len(got.EvictedOutpoints))
	}
}

// TestCheckAuthorityReissueOfEvictedTargetRefused: layer C refuses a reissue whose target has
// already been evicted, even if the (impossible post-fix) state lists it as frozen too.
func TestCheckAuthorityReissueOfEvictedTargetRefused(t *testing.T) {
	target := strings.Repeat("ab", 32) + ".0"
	reissue := acDetails(t, brc162.CborMap{"kind": "reissue", "outpoint": dtOutpoint36(0xab, 0), "recipient": dtKey(t, mt.Holder)})
	env := acEnv(AdminEntry{Index: 0, Details: hex.EncodeToString(reissue)})

	s := newMemStore()
	st := DefaultAssetState(acTokA, nil)
	st.FrozenOutpoints = []FrozenRef{{Outpoint: target, Amount: amt(30), Owner: mt.Holder.Identity}}
	st.EvictedOutpoints = []string{target} // the attack state: this coin was already reissued once
	s.putState(st)

	outs := []brc162.Output{acAuthority(0, acTokA, reissue), acValue(1, acTokA, 30)}
	owners := acOwnedBy(outs, mt.Issuer.Identity, mt.Issuer.Identity)
	for i := range owners {
		if owners[i].Role == brc162.RoleValue {
			owners[i].IdentityKey = mt.Holder.Identity
		}
	}
	_, err := acCase{outs: outs, owners: owners, ins: []brc162.Input{acIn(0, acTokA, 0)}, env: env, store: s}.run(t)
	if err == nil {
		t.Fatal("BREAK: a reissue of an already-evicted (reissued) coin was admitted — supply inflation")
	}
	requireReject(t, err, CodeShape, "token "+acTokA+": reissue target was already reissued")
}

// TestEngineReissueLoopDoesNotInflateSupply is the audit attack end to end on the real engine:
// freeze → reissue → freeze → reissue. The second reissue must be refused and the supply must stay
// at the single issued amount. Before the fix the loop minted 100 more units every cycle.
func TestEngineReissueLoopDoesNotInflateSupply(t *testing.T) {
	f := newEngineFlow(t, "mandala3_test_reissue_loop")
	issuer, holder, receiver := mt.Issuer, mt.Holder, mt.Receiver
	d := mt.Deploy(t, issuer, "USD")
	id := brc162.DeployTokenID(d.Txid, 0)
	topic := f.hostWithLookup(id)
	f.mustSubmit(d, MandalaTopic, topic)
	iss := mt.Issue(t, d, 0, issuer, holder, 100)
	f.mustSubmit(iss, topic)
	assertSupply(t, f, id, 100)

	frozenOp := iss.Txid + ".1"
	// 1. Freeze the holder's 100 coin.
	freeze1 := mt.Build(t, []mt.In{{Src: iss, Vout: 0}},
		[]mt.Out{mgrActionOut(t, id, AdminDetails{Kind: "freezeOutput", Outpoint: frozenOp})}, nil)
	f.mustSubmit(freeze1, topic)

	// 2. Reissue the frozen 100 to the receiver. Supply-conserving: still 100.
	reissue1 := mt.Build(t, []mt.In{{Src: freeze1, Vout: 0}}, []mt.Out{
		mgrActionOut(t, id, AdminDetails{Kind: "reissue", Outpoint: frozenOp, Recipient: receiver.Identity}),
		{Owner: receiver, Prover: issuer, TokenID: id, Amount: 100},
	}, nil)
	f.mustSubmit(reissue1, topic)
	assertSupply(t, f, id, 100)

	// 3. Freeze the SAME (now evicted) outpoint again. The fold must NOT re-admit it.
	freeze2 := mt.Build(t, []mt.In{{Src: reissue1, Vout: 0}},
		[]mt.Out{mgrActionOut(t, id, AdminDetails{Kind: "freezeOutput", Outpoint: frozenOp})}, nil)
	f.mustSubmit(freeze2, topic)
	state, err := f.store.GetAssetState(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.FrozenOutpoints) != 0 {
		t.Fatalf("BREAK: re-freeze re-admitted an evicted outpoint: %+v", state.FrozenOutpoints)
	}

	// 4. Reissue the SAME coin a second time. Must be refused; supply must stay 100.
	reissue2 := mt.Build(t, []mt.In{{Src: freeze2, Vout: 0}}, []mt.Out{
		mgrActionOut(t, id, AdminDetails{Kind: "reissue", Outpoint: frozenOp, Recipient: receiver.Identity}),
		{Owner: receiver, Prover: issuer, TokenID: id, Amount: 100},
	}, nil)
	if _, err := f.submit(reissue2, topic); err == nil {
		t.Fatalf("BREAK: reissued the same coin twice; supply inflated to %s", supplyString(t, f, id))
	}
	assertSupply(t, f, id, 100)
}

func assertSupply(t *testing.T, f *engineFlow, tokenID string, want int64) {
	t.Helper()
	sup, err := f.store.CirculatingSupply(f.ctx, tokenID)
	if err != nil {
		t.Fatal(err)
	}
	if sup.Cmp(big.NewInt(want)) != 0 {
		t.Fatalf("supply = %s, want %d", sup, want)
	}
}

func supplyString(t *testing.T, f *engineFlow, tokenID string) string {
	t.Helper()
	sup, err := f.store.CirculatingSupply(f.ctx, tokenID)
	if err != nil {
		t.Fatal(err)
	}
	return sup.String()
}