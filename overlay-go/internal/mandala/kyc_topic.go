package mandala

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/sirdeggen/mandala/overlay-go/internal/brc162"
)

// KYCTopicDeps is what tm_mandala_kyc reads. Store is the shared state store (the same journal
// collections as the token topics); Claims is the registry claim, taken at admission.
type KYCTopicDeps struct {
	Verifier       LinkageVerifier
	TrustedIssuers []string
	Store          StateStore
	Engine         EngineOutputReader
	Claims         KYCClaims
	Spends         SpendChecker                         // nil = no conflicting-spend guard (V-17; production wires the token topics' checker)
	OnOwnerRepair  func(outpoint string, inserted bool) // nil = LogOwnerRepair(KYCTopic)
}

// KYCTopicManager is tm_mandala_kyc (Q2/mandala-registry/RegistryTopicManager.ts): the identity
// registry chain as its own authority deployment. The token topics' conflicting-spend guard first
// (V-17), then layers A-C (unscoped, registry kinds, no value outputs), the first trusted deploy
// wins, then the journal. No layer D.
type KYCTopicManager struct {
	deps    KYCTopicDeps
	trusted map[string]bool
}

var _ engine.TopicManager = (*KYCTopicManager)(nil)

func NewKYCTopicManager(d KYCTopicDeps) (*KYCTopicManager, error) {
	trusted, err := TrustedSet(d.TrustedIssuers, "KYCTopicManager")
	if err != nil {
		return nil, err
	}
	if d.OnOwnerRepair == nil {
		d.OnOwnerRepair = LogOwnerRepair(KYCTopic)
	}
	return &KYCTopicManager{deps: d, trusted: trusted}, nil
}

func (m *KYCTopicManager) IdentifyAdmissibleOutputs(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash, previousCoins []uint32) (overlay.AdmittanceInstructions, error) {
	ins, err := m.identify(ctx, beef, txid, previousCoins)
	if err != nil {
		return overlay.AdmittanceInstructions{}, WithTopic(err, KYCTopic)
	}
	return ins, nil
}

func (m *KYCTopicManager) identify(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash, previousCoins []uint32) (overlay.AdmittanceInstructions, error) {
	none := overlay.AdmittanceInstructions{}
	if beef == nil || txid == nil {
		return none, fmt.Errorf("%s: missing beef or txid", KYCTopic)
	}
	tx := beef.FindTransactionForSigningByHash(txid)
	if tx == nil {
		return none, fmt.Errorf("%s: transaction %s not found in beef", KYCTopic, txid)
	}
	if err := requireUnminedSubject(tx); err != nil {
		return none, err
	}
	txidHex := txid.String()
	// V-17: a double spend of the registry authority is a final ERR_INPUT_SPENT naming the competitor,
	// checked before the envelope as on the token topics; the transaction's own mark passes.
	if m.deps.Spends != nil {
		if err := requireUnspent(ctx, m.deps.Spends, KYCTopic, tx, txidHex, previousCoins); err != nil {
			return none, err
		}
	}
	if err := RequireDistinctInputs(tx); err != nil {
		return none, err
	}
	env, err := DecodeEnvelope(OffChainValuesFrom(ctx))
	if err != nil {
		return none, err
	}

	// layer A (unscoped: the registry is one chain)
	cls := brc162.ClassifyOutputs(tx)
	// Mandala policy: a legacy 36-byte id refuses the whole tx (contract §4 step 0)
	if err := RequireNoLegacyTokenIDs(cls.Outputs); err != nil {
		return none, err
	}
	inputs := brc162.ClassifyAdmittedInputs(tx, previousCoins)
	ledger := brc162.BuildLedger(txidHex, cls.Outputs, inputs)

	// layer B
	if err := RequireValidTokenOutputs(cls.Invalid, cls.Outputs); err != nil {
		return none, err
	}
	owners, err := VerifyOutputOwners(ctx, cls.Outputs, env, m.deps.Verifier)
	if err != nil {
		return none, err
	}
	inputOwners, err := ResolveInputOwners(ctx, inputs, env, InputOwnerDeps{
		Store: m.deps.Store, Engine: m.deps.Engine, Verifier: m.deps.Verifier, Topic: KYCTopic, Txid: txidHex, OnRepair: m.deps.OnOwnerRepair,
	})
	if err != nil {
		return none, err
	}

	// layer C, then the registry's own rule: the first trusted deploy wins
	if _, err := CheckAuthority(ctx, txidHex, ledger, cls.Outputs, owners, inputOwners, env,
		AuthorityDeps{Trusted: m.trusted, Store: m.deps.Store, Registry: true}); err != nil {
		return none, err
	}
	if err := m.requireFirstRegistry(ctx, cls.Outputs); err != nil {
		return none, err
	}

	if len(cls.Outputs) > 0 {
		if err := JournalOwners(ctx, m.deps.Store, KYCTopic, txidHex, owners); err != nil {
			return none, err
		}
	}
	return overlay.AdmittanceInstructions{
		OutputsToAdmit: admittedOutputIndices(cls.Outputs),
		CoinsToRetain:  append([]uint32{}, previousCoins...),
	}, nil
}

// kycClaimGrace is how long a registry claim whose deploy the engine does not hold counts as a
// submit still in flight. Past it, the claim is stale (the claimant's submit failed after the
// manager claimed and nothing released it) and a new deploy may take it over.
const kycClaimGrace = 10 * time.Minute

// requireFirstRegistry claims the registry for the deploy, atomically and at admission (S18: a
// claim left to ls_mandala_kyc let two concurrent deploys both pass). The claimant's own deploy (a
// resubmit) passes and refreshes the claim. Another token's claim whose deploy the engine holds is
// the registry: final ERR_SHAPE. One the engine does not hold yet is a submit in flight (or one
// whose broadcast failed before the compensation released it): a Live, retryable ERR_UNAVAILABLE
// inside kycClaimGrace, and past it one caller takes the claim over.
func (m *KYCTopicManager) requireFirstRegistry(ctx context.Context, outputs []brc162.Output) error {
	for _, o := range outputs {
		if o.Role != brc162.RoleDeploy {
			continue
		}
		claimant, at, err := m.deps.Claims.ClaimKYCRegistry(ctx, o.TokenID)
		if err != nil {
			return rStoreUnavailable("the registry", err)
		}
		if claimant == o.TokenID {
			return nil
		}
		_, _, _, admitted, err := m.deps.Engine.AdmittedOutputState(ctx, strings.TrimSuffix(claimant, "_0"), 0, KYCTopic)
		if err != nil {
			return rStoreUnavailable("the engine output store", err)
		}
		if admitted {
			return rRegistryExists()
		}
		cutoff := time.Now().Add(-kycClaimGrace)
		if !at.Before(cutoff) {
			return rRegistryClaimPending(claimant)
		}
		took, err := m.deps.Claims.TakeOverKYCRegistryClaim(ctx, claimant, o.TokenID, cutoff)
		if err != nil {
			return rStoreUnavailable("the registry", err)
		}
		if !took {
			return rRegistryClaimPending(claimant) // refreshed or taken meanwhile: the retry reads it
		}
		return nil
	}
	return nil
}

func (m *KYCTopicManager) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return nil, nil
}

func (m *KYCTopicManager) GetDocumentation() string { return docKYCTopic }

func (m *KYCTopicManager) GetMetaData() *overlay.MetaData {
	return &overlay.MetaData{Name: KYCTopic, Description: "Mandala identity registry on BRC-162: a single authority chain that admits and revokes identities. No value outputs."}
}
