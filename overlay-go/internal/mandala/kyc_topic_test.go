package mandala

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay"

	"github.com/sirdeggen/mandala/overlay-go/internal/brc162"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
)

// kycDeploy is a registry deploy by the trusted issuer; label varies the txid.
func kycDeploy(t *testing.T, label string) *mandalatest.Built {
	t.Helper()
	return mandalatest.Build(t, nil, []mandalatest.Out{{Owner: mandalatest.Issuer, Prover: mandalatest.Issuer,
		Payload: mandalatest.DeployPayload("KYC", 0, label), HasPayload: true}}, &mandalatest.Issuer)
}

// kycAction spends src:vout (a registry authority) into one authority committing to d.
func kycAction(t *testing.T, src *mandalatest.Built, vout uint32, registryID string, d AdminDetails) *mandalatest.Built {
	t.Helper()
	return mandalatest.Build(t, []mandalatest.In{{Src: src, Vout: vout}}, []mandalatest.Out{mgrActionOut(t, registryID, d)}, nil)
}

func kycRun(t *testing.T, b *mandalatest.Built, st *memStore, prev []uint32) (overlay.AdmittanceInstructions, error) {
	t.Helper()
	return kycRunWith(t, b, st, prev, nil)
}

func kycRunWith(t *testing.T, b *mandalatest.Built, st *memStore, prev []uint32, mod func(*KYCTopicDeps)) (overlay.AdmittanceInstructions, error) {
	t.Helper()
	beef, txid, tx := mgrParse(t, b)
	d := KYCTopicDeps{
		Verifier:       overlayVerifier(t),
		TrustedIssuers: []string{mandalatest.Issuer.Identity},
		Store:          st,
		Engine:         engineFor(KYCTopic, tx, prev),
		Claims:         st,
		OnOwnerRepair:  func(string, bool) {},
	}
	if mod != nil {
		mod(&d)
	}
	m, err := NewKYCTopicManager(d)
	if err != nil {
		t.Fatalf("kyc manager: %v", err)
	}
	return m.IdentifyAdmissibleOutputs(WithOffChainValues(context.Background(), b.OffChain), beef, txid, prev)
}

func TestKYCManagerAdmitsTheFirstDeployAndJournalsIt(t *testing.T) {
	st := newMemStore()
	d := kycDeploy(t, "Mandala registry")
	got, err := kycRun(t, d, st, nil)
	mgrAdmit(t, got, err, []uint32{0}, []uint32{})
	if len(st.owners) != 1 || st.owners[0].Topic != KYCTopic || st.owners[0].Txid != d.Txid || st.owners[0].Role != brc162.RoleDeploy {
		t.Fatalf("journal = %+v; want the deploy under %s", st.owners, KYCTopic)
	}
}

func TestKYCManagerRefusesASecondRegistry(t *testing.T) {
	d := kycDeploy(t, "Mandala registry")
	other := newMemStore()
	other.setClaim(mgrUntouched)
	_, err := kycRunWith(t, d, other, nil, func(k *KYCTopicDeps) {
		e := engineFor(KYCTopic, d.Tx, nil)
		e.coins[strings.TrimSuffix(mgrUntouched, "_0")+".0"] = []byte{0x51} // the claimant's deploy is admitted
		k.Engine = e
	})
	mgrRefusal(t, err, CodeShape, "tm_mandala_registry: registration chain already exists; register is genesis-only", KYCTopic)

	replay := newMemStore()
	replay.setClaim(brc162.DeployTokenID(d.Txid, 0))
	got, err := kycRun(t, d, replay, nil)
	mgrAdmit(t, got, err, []uint32{0}, []uint32{})
}

func TestKYCManagerClaimReadFaultIsUnavailable(t *testing.T) {
	st := newMemStore()
	boom := errors.New("boom")
	st.failNext("ClaimKYCRegistry", boom)
	_, err := kycRun(t, kycDeploy(t, "Mandala registry"), st, nil)
	mgrRefusal(t, err, CodeUnavailable, "the registry could not be read; retry", KYCTopic)
	if !errors.Is(err, boom) {
		t.Fatalf("cause lost: %v", err)
	}
}

func TestKYCManagerRefusesValueOutputs(t *testing.T) {
	b := mandalatest.Build(t, nil, []mandalatest.Out{
		{Owner: mandalatest.Issuer, Prover: mandalatest.Issuer, Payload: mandalatest.DeployPayload("KYC", 0, "Mandala registry"), HasPayload: true},
		{Owner: mandalatest.Holder, Prover: mandalatest.Issuer, TokenID: mgrUntouched, Amount: 5},
	}, &mandalatest.Issuer)
	_, err := kycRun(t, b, newMemStore(), nil)
	mgrRefusal(t, err, CodeShape, "output 1: tm_mandala_registry does not admit value outputs", KYCTopic)
}

func TestKYCManagerRefusesATokenKind(t *testing.T) {
	st := newMemStore()
	d := kycDeploy(t, "Mandala registry")
	mgrSeed(t, st, d, KYCTopic)
	act := kycAction(t, d, 0, brc162.DeployTokenID(d.Txid, 0), AdminDetails{Kind: "issue"})
	_, err := kycRun(t, act, st, []uint32{0})
	mgrRefusal(t, err, CodeShape, "output 0: admin details violate the schema (kind issue is not allowed)", KYCTopic)
}

func TestKYCManagerRefusesADeployNotAtZero(t *testing.T) {
	b := mandalatest.Build(t, nil, []mandalatest.Out{
		{Owner: mandalatest.Holder, Prover: mandalatest.Issuer, TokenID: mgrUntouched, Amount: 5},
		{Owner: mandalatest.Issuer, Prover: mandalatest.Issuer, Payload: mandalatest.DeployPayload("KYC", 0, "Mandala registry"), HasPayload: true},
	}, nil)
	_, err := kycRun(t, b, newMemStore(), nil)
	mgrRefusal(t, err, CodeShape, "output 1: a deploy must be output 0", KYCTopic)
}

func TestKYCManagerRetainsPreviousCoinsAsGiven(t *testing.T) {
	st := newMemStore()
	d := kycDeploy(t, "Mandala registry")
	mgrSeed(t, st, d, KYCTopic)
	id := brc162.DeployTokenID(d.Txid, 0)
	st.setClaim(id)
	act := kycAction(t, d, 0, id, AdminDetails{Kind: "admitIdentity", IdentityKey: mandalatest.Holder.Identity})
	// input 1 is the P2PKH funding coin: unclassified, yet retained (KYC keeps previousCoins exactly)
	got, err := kycRun(t, act, st, []uint32{0, 1})
	mgrAdmit(t, got, err, []uint32{0}, []uint32{0, 1})
	found := false
	for _, o := range st.owners {
		found = found || (o.Txid == act.Txid && o.OutputIndex == 0 && o.Topic == KYCTopic)
	}
	if !found {
		t.Fatalf("the action's authority was not journaled under %s: %+v", KYCTopic, st.owners)
	}
}

// V-17 (final review §C5): tm_mandala_kyc runs the token topics' conflicting-spend guard, first and before the
// envelope. A registry authority coin another transaction marked spent is a final ERR_INPUT_SPENT naming it, not a
// retryable 503; the transaction's own mark (its resubmit) passes; a store fault is the D-16 ERR_UNAVAILABLE.
func TestKYCManagerConflictingSpendGuard(t *testing.T) {
	other := strings.Repeat("99", 32)
	setup := func(t *testing.T) (*memStore, *mandalatest.Built, *mandalatest.Built) {
		st := newMemStore()
		reg := kycDeploy(t, "Mandala registry")
		mgrSeed(t, st, reg, KYCTopic)
		id := brc162.DeployTokenID(reg.Txid, 0)
		st.setClaim(id)
		return st, reg, kycAction(t, reg, 0, id, AdminDetails{Kind: "admitIdentity", IdentityKey: mandalatest.Holder.Identity})
	}
	t.Run("spent by another transaction", func(t *testing.T) {
		st, reg, act := setup(t)
		spends := &mgrSpends{spentBy: map[string]string{reg.Txid + ".0": other}}
		_, err := kycRunWith(t, act, st, []uint32{0}, func(d *KYCTopicDeps) { d.Spends = spends })
		if rej := mgrRefusal(t, err, CodeInputSpent, "input "+reg.Txid+".0: already spent by "+other, KYCTopic); rej.SpendTxid != other {
			t.Fatalf("SpendTxid = %q, want %q", rej.SpendTxid, other)
		}
		if !slices.Equal(spends.topics, []string{KYCTopic}) {
			t.Fatalf("SpentBy asked topics %v", spends.topics)
		}
	})
	t.Run("spent by itself", func(t *testing.T) {
		st, reg, act := setup(t)
		spends := &mgrSpends{spentBy: map[string]string{reg.Txid + ".0": strings.ToUpper(act.Txid)}}
		got, err := kycRunWith(t, act, st, []uint32{0}, func(d *KYCTopicDeps) { d.Spends = spends })
		mgrAdmit(t, got, err, []uint32{0}, []uint32{0})
	})
	t.Run("store fault", func(t *testing.T) {
		st, _, act := setup(t)
		boom := errors.New("boom")
		_, err := kycRunWith(t, act, st, []uint32{0}, func(d *KYCTopicDeps) { d.Spends = &mgrSpends{err: boom} })
		mgrRefusal(t, err, CodeUnavailable, "the engine output store could not be read; retry", KYCTopic)
		if !errors.Is(err, boom) {
			t.Fatalf("cause lost: %v", err)
		}
	})
	t.Run("before the envelope", func(t *testing.T) {
		st, reg, act := setup(t)
		malformed := *act
		malformed.OffChain = []byte("[]")
		spends := &mgrSpends{spentBy: map[string]string{reg.Txid + ".0": other}}
		_, err := kycRunWith(t, &malformed, st, []uint32{0}, func(d *KYCTopicDeps) { d.Spends = spends })
		mgrRefusal(t, err, CodeInputSpent, "input "+reg.Txid+".0: already spent by "+other, KYCTopic)
		// without the guard the envelope refuses first
		_, err = kycRun(t, &malformed, st, []uint32{0})
		mgrRefusal(t, err, CodeShape, "Mandala payload must be an object", KYCTopic)
	})
}

func TestKYCManagerConstructorAndMetaData(t *testing.T) {
	if _, err := NewKYCTopicManager(KYCTopicDeps{}); err == nil || err.Error() != "KYCTopicManager: trustedIssuers must be a non-empty array" {
		t.Fatalf("empty trusted = %v", err)
	}
	m, err := NewKYCTopicManager(KYCTopicDeps{TrustedIssuers: []string{mandalatest.Issuer.Identity}})
	if err != nil {
		t.Fatal(err)
	}
	md := m.GetMetaData()
	if md.Name != "tm_mandala_kyc" || md.Description != "Mandala identity registry on BRC-162: a single authority chain that admits and revokes identities. No value outputs." {
		t.Fatalf("metadata = %+v", md)
	}
	if ins, err := m.IdentifyNeededInputs(context.Background(), nil, nil); ins != nil || err != nil {
		t.Fatalf("IdentifyNeededInputs = %v, %v", ins, err)
	}
	if m.GetDocumentation() == "" {
		t.Fatal("empty documentation")
	}
}

func TestEngineKYCMembershipGatesATokenTransfer(t *testing.T) {
	f := newEngineFlow(t, "mandala3_test_kyc")
	f.withRegistryLookup()
	kyc, err := NewKYCTopicManager(KYCTopicDeps{Verifier: f.deps.Verifier, TrustedIssuers: f.deps.TrustedIssuers,
		Store: f.store, Engine: f.es, Claims: f.store})
	if err != nil {
		t.Fatal(err)
	}
	f.eng.RegisterLookupService(KYCLookup, NewKYCLookupService(f.store))
	f.eng.RegisterTopicManager(KYCTopic, kyc)
	f.deps.Membership = KYCMembership{Store: f.store}
	issuer, holder, receiver := mandalatest.Issuer, mandalatest.Holder, mandalatest.Receiver

	reg := kycDeploy(t, "Mandala registry")
	regID := brc162.DeployTokenID(reg.Txid, 0)
	flowEntry(t, f.mustSubmit(reg, KYCTopic), KYCTopic, []uint32{0}, []uint32{})
	admitHolder := kycAction(t, reg, 0, regID, AdminDetails{Kind: "admitIdentity", IdentityKey: holder.Identity})
	flowEntry(t, f.mustSubmit(admitHolder, KYCTopic), KYCTopic, []uint32{0}, []uint32{0})
	if ok, err := f.store.KYCAdmitted(f.ctx, holder.Identity); err != nil || !ok {
		t.Fatalf("holder admitted = %v, %v", ok, err)
	}

	d := mandalatest.Deploy(t, issuer, "USD")
	id := brc162.DeployTokenID(d.Txid, 0)
	topic := f.hostWithLookup(id)
	f.mustSubmit(d, MandalaTopic, topic)
	iss := mandalatest.Issue(t, d, 0, issuer, holder, 100)
	f.mustSubmit(iss, topic)

	tr := mandalatest.Transfer(t, iss, 1, receiver, 40)
	_, err = f.submit(tr, topic)
	mgrRefusal(t, err, CodeMembership, "identity "+receiver.Identity+" is not an admitted registry member", topic)

	admitReceiver := kycAction(t, admitHolder, 0, regID, AdminDetails{Kind: "admitIdentity", IdentityKey: receiver.Identity})
	f.mustSubmit(admitReceiver, KYCTopic)
	flowEntry(t, f.mustSubmit(tr, topic), topic, []uint32{0, 1}, []uint32{0})
}

func TestKYCManagerRefusesALegacyTokenID(t *testing.T) {
	d := mandalatest.Build(t, nil, []mandalatest.Out{
		{Owner: mandalatest.Issuer, Prover: mandalatest.Issuer, Payload: mandalatest.DeployPayload("KYC", 0, "Mandala registry"), HasPayload: true},
		{Owner: mandalatest.Issuer, Prover: mandalatest.Issuer, TokenID: strings.Repeat("ab", 32) + "_3", Amount: 1},
	}, &mandalatest.Issuer)
	st := newMemStore()
	_, err := kycRun(t, d, st, nil)
	mgrRefusal(t, err, CodeShape, "output 1: legacy 36-byte token id "+strings.Repeat("ab", 32)+"_3 is refused by Mandala policy (32-byte ids only)", KYCTopic)
	if len(st.owners) != 0 {
		t.Fatalf("journal = %+v", st.owners)
	}
}

// S18: the first trusted deploy claims the registry inside the manager, atomically, so a second
// deploy admitted before ls_mandala_kyc folds the first is refused; a replay of the claimant passes.
func TestKYCManagerClaimsTheRegistryAtAdmission(t *testing.T) {
	st := newMemStore()
	first, second := kycDeploy(t, "Mandala registry"), kycDeploy(t, "Rival registry")
	got, err := kycRun(t, first, st, nil)
	mgrAdmit(t, got, err, []uint32{0}, []uint32{})
	if id, ok, _ := st.KYCRegistryTokenID(context.Background()); !ok || id != brc162.DeployTokenID(first.Txid, 0) {
		t.Fatalf("claim after the first deploy = %q %v", id, ok)
	}
	_, err = kycRun(t, second, st, nil) // the first is claimed but not yet in the engine: retry
	if rej := mgrRefusal(t, err, CodeUnavailable, "the registry claim of "+brc162.DeployTokenID(first.Txid, 0)+" is pending; retry", KYCTopic); !rej.Live {
		t.Fatal("a pending claim is live state")
	}
	got, err = kycRun(t, first, st, nil)
	mgrAdmit(t, got, err, []uint32{0}, []uint32{})
}

// A claim whose deploy never reached the engine (a broadcast failure after the manager claimed) is
// taken over by a new deploy once it is older than the grace window; a recent claim, or one whose
// deploy the engine holds, is not.
func TestKYCManagerTakesOverOnlyAStaleUnadmittedClaim(t *testing.T) {
	ctx := context.Background()
	stale := strings.Repeat("9e", 32)
	d := kycDeploy(t, "Mandala registry")
	own := brc162.DeployTokenID(d.Txid, 0)
	run := func(at time.Time, admitted bool) (*memStore, error) {
		st := newMemStore()
		st.setClaimAt(stale+"_0", at)
		_, err := kycRunWith(t, d, st, nil, func(k *KYCTopicDeps) {
			e := engineFor(KYCTopic, d.Tx, nil)
			if admitted {
				e.coins[stale+".0"] = []byte{0x51}
			}
			k.Engine = e
		})
		return st, err
	}
	old := time.Now().Add(-2 * kycClaimGrace)
	st, err := run(old, false)
	if err != nil {
		t.Fatalf("stale unadmitted claim: %v", err)
	}
	if id, _, _ := st.KYCRegistryTokenID(ctx); id != own {
		t.Fatalf("claim = %s, want taken over by %s", id, own)
	}
	_, err = run(time.Now(), false)
	mgrRefusal(t, err, CodeUnavailable, "the registry claim of "+stale+"_0 is pending; retry", KYCTopic)
	_, err = run(old, true)
	mgrRefusal(t, err, CodeShape, "tm_mandala_registry: registration chain already exists; register is genesis-only", KYCTopic)
}

// S18 review P1-1: the claimant's resubmit refreshes its claim, so a rival arriving while that
// resubmit is in flight finds a pending claim (retryable), never a stale one it may take over.
func TestKYCManagerClaimantResubmitRefreshesTheClaim(t *testing.T) {
	ctx := context.Background()
	a, b := kycDeploy(t, "Mandala registry"), kycDeploy(t, "Rival registry")
	aID := brc162.DeployTokenID(a.Txid, 0)
	st := newMemStore()
	st.setClaimAt(aID, time.Now().Add(-2*kycClaimGrace)) // A claimed, its broadcast failed, 20 minutes ago
	got, err := kycRun(t, a, st, nil)                    // A resubmitted; not yet in the engine
	mgrAdmit(t, got, err, []uint32{0}, []uint32{})
	_, err = kycRun(t, b, st, nil)
	mgrRefusal(t, err, CodeUnavailable, "the registry claim of "+aID+" is pending; retry", KYCTopic)
	if id, ok, _ := st.KYCRegistryTokenID(ctx); !ok || id != aID {
		t.Fatalf("claim = %q, want A kept", id)
	}
}
