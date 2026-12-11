package mandala

// Layer C (D §4.3; TS authority.ts, F/ts-layers §3): deploys are signed genesis, every deploy and
// authority output belongs to and is revealed by a trusted issuer, a spent authority is
// re-created, at most one authority output per token commits to an action, and each token's
// supply delta follows its action's rule. Steps 1-11 run in TS order, each over every output or
// token (ledger order) before the next.

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/sirdeggen/mandala/overlay-go/internal/amount"
	"github.com/sirdeggen/mandala/overlay-go/internal/brc162"
)

// AuthorityDeps are layer C's dependencies.
type AuthorityDeps struct {
	Trusted            map[string]bool // lowercase compressed keys
	Store              StateStore
	Registry           bool   // KYC: RegistryKinds and value outputs forbidden; deploys need no req
	OverlayIdentityKey string // compressed lowercase: the K every token deploy's req must name (contract §4)
}

// CommittedAction is one verified admin action: the details its authority output commits to.
type CommittedAction struct {
	TokenID     string
	OutputIndex uint32
	Details     AdminDetails
	DetailsHex  string
	Commitment  [32]byte
}

// AuthorityResult is what layer D and the lookups read from layer C.
type AuthorityResult struct {
	Actions     []CommittedAction   // <= 1 per token, ledger order
	Deltas      map[string]*big.Int // every ledger's valueOut - valueIn
	AdminTokens map[string]bool     // tokens with >= 1 authority input
}

const authPlain = "plain authority"

// ReadAssetState reads the token's admin state with its lists cut down to the given outpoints and identities
// (StateStore.GetAssetStateFor); a fault is the retryable ERR_UNAVAILABLE.
func ReadAssetState(ctx context.Context, s StateStore, tokenID string, outpoints, identities []string) (AssetAdminState, error) {
	st, err := s.GetAssetStateFor(ctx, tokenID, outpoints, identities)
	if err != nil {
		return AssetAdminState{}, rStoreUnavailable("the asset state", err)
	}
	return st, nil
}

func authReadSupply(ctx context.Context, s StateStore, tokenID string) (*big.Int, error) {
	v, err := s.CirculatingSupply(ctx, tokenID)
	if err != nil {
		return nil, rStoreUnavailable("the circulating supply", err)
	}
	return v, nil
}

func authOwnerAt(owners []VerifiedOwner, index uint32) (VerifiedOwner, error) {
	for _, o := range owners {
		if o.Index == index {
			return o, nil
		}
	}
	return VerifiedOwner{}, fmt.Errorf("no verified owner for output %d", index)
}

func authDelta(l *brc162.TokenLedger) *big.Int { return new(big.Int).Sub(l.ValueOut, l.ValueIn) }

// 1. deploys (layer B already put any deploy at output 0). Returns each deploy's parsed metadata
// for the req, ext and icon checks, which run after the trusted-issuer rules (step 2b).
func authRequireDeploys(ctx context.Context, txid string, outputs []brc162.Output, owners []VerifiedOwner, env *Envelope) ([]DeployMetadata, error) {
	var deploys []DeployMetadata
	for _, o := range outputs {
		if o.Role != brc162.RoleDeploy {
			continue
		}
		if o.Amount > 0 {
			return nil, rFixedSupply()
		}
		md, err := ParseDeployMetadata(o.Payload, o.HasPayload, o.PayloadCanonical)
		if err != nil {
			return nil, err
		}
		owner, err := authOwnerAt(owners, o.Index)
		if err != nil {
			return nil, err
		}
		if !VerifyDeploySig(ctx, txid, env.DeploySig, env.HasDeploySig, owner.IdentityKey) {
			return nil, rDeploySig()
		}
		deploys = append(deploys, md)
	}
	return deploys, nil
}

// 2b. the Mandala deploy shape (contract §4 steps 2-3): after the existing sym/dec/label/feeRatePerKb,
// deploySig and trusted-issuer rules, every token deploy's req names exactly this overlay's profiles,
// then ext is absent and icon is [text, bytes]. A KYC registry deploy is not a color asset and needs
// no req, but keeps the req-is-a-map, ext and icon rules.
func authRequireDeployShape(deploys []DeployMetadata, d AuthorityDeps) error {
	for _, md := range deploys {
		if err := RequireDeployShape(md, !d.Registry, d.OverlayIdentityKey); err != nil {
			return err
		}
	}
	return nil
}

// 2. per output, owner then prover, before the next output; value outputs are skipped.
func authRequireTrustedOutputs(owners []VerifiedOwner, trusted map[string]bool) error {
	for _, o := range owners {
		if o.Role == brc162.RoleValue {
			continue
		}
		if !trusted[strings.ToLower(o.IdentityKey)] {
			return rUntrustedOwner(o.Index, o.IdentityKey)
		}
		if !trusted[strings.ToLower(o.Prover)] {
			return rUntrustedProver(o.Index, o.Prover)
		}
	}
	return nil
}

// 3. every authority input owner, in ascending input order.
func authRequireTrustedInputs(ledgers []*brc162.TokenLedger, inputOwners map[uint32]string, trusted map[string]bool) error {
	var indices []uint32
	for _, l := range ledgers {
		indices = append(indices, l.AuthorityIn...)
	}
	slices.Sort(indices)
	for _, i := range indices {
		owner, ok := inputOwners[i]
		if !ok {
			return fmt.Errorf("no resolved owner for input %d", i)
		}
		if !trusted[strings.ToLower(owner)] {
			return rUntrustedAuthorityInput(i, owner)
		}
	}
	return nil
}

type authCommitment struct {
	index uint32
	value [32]byte
}

// authCommitmentsOf: authority outputs (never a deploy) of the token whose payload commits.
func authCommitmentsOf(outputs []brc162.Output, tokenID string) []authCommitment {
	var out []authCommitment
	for _, o := range outputs {
		if o.Role != brc162.RoleAuthority || o.TokenID != tokenID {
			continue
		}
		if c, ok := CommitmentOf(o.Payload, o.HasPayload, o.PayloadCanonical); ok {
			out = append(out, authCommitment{index: o.Index, value: c})
		}
	}
	return out
}

func authVerifyCommitted(tokenID string, c authCommitment, env *Envelope, allowed []string) (CommittedAction, error) {
	var entry *AdminEntry
	for i := range env.Admin {
		if env.Admin[i].Index == uint64(c.index) {
			entry = &env.Admin[i]
			break
		}
	}
	if entry == nil {
		return CommittedAction{}, rMissingDetails(c.index)
	}
	details, sum, err := DecodeAdminDetails(entry.Details, allowed, c.index)
	if err != nil {
		return CommittedAction{}, err
	}
	if sum != c.value {
		return CommittedAction{}, rCommitmentMismatch(c.index)
	}
	return CommittedAction{TokenID: tokenID, OutputIndex: c.index, Details: details, DetailsHex: entry.Details, Commitment: c.value}, nil
}

// 6. commitments per ledger, then the first orphan admin entry in envelope order.
func authCommittedActions(ledgers []*brc162.TokenLedger, outputs []brc162.Output, env *Envelope, registry bool) ([]CommittedAction, error) {
	allowed := AdminKinds
	if registry {
		allowed = RegistryKinds
	}
	var actions []CommittedAction
	for _, l := range ledgers {
		cs := authCommitmentsOf(outputs, l.TokenID)
		if len(cs) > 1 {
			return nil, rTwoCommitments(l.TokenID)
		}
		if len(cs) == 1 {
			a, err := authVerifyCommitted(l.TokenID, cs[0], env, allowed)
			if err != nil {
				return nil, err
			}
			actions = append(actions, a)
		}
	}
	committed := map[uint64]bool{}
	for _, a := range actions {
		committed[uint64(a.OutputIndex)] = true
	}
	for _, e := range env.Admin {
		if !committed[e.Index] {
			return nil, rOrphanDetails(e.Index)
		}
	}
	return actions, nil
}

func authActionOf(actions []CommittedAction, tokenID string) *CommittedAction {
	for i := range actions {
		if actions[i].TokenID == tokenID {
			return &actions[i]
		}
	}
	return nil
}

// 6b. one holder, one authority (S18): the authority stays with the identity that holds it, so by
// induction from the deploy with its deployer, and another trusted issuer can never act on the
// token; every authority input and output of the token is owned by the first authority input's
// owner, and a transaction creates at most one authority output per token, so each token has
// exactly one live authority. A deploy is its token's only authority output. No admin-rights
// transfer exists to keep: lib's runAuthorityTx and runDeployTx lock every authority to the
// submitting identity.
func authRequireOneHolder(l *brc162.TokenLedger, owners []VerifiedOwner, inputOwners map[uint32]string) error {
	if len(l.AuthorityOut) > 1 {
		return rTwoAuthorities(l.TokenID)
	}
	if len(l.AuthorityIn) == 0 {
		return nil
	}
	holder := strings.ToLower(inputOwners[l.AuthorityIn[0]]) // resolved in step 3
	for _, i := range l.AuthorityIn[1:] {
		if owner := inputOwners[i]; strings.ToLower(owner) != holder {
			return rAuthorityHolder("input", i, l.TokenID, holder, owner)
		}
	}
	for _, i := range l.AuthorityOut {
		owner, err := authOwnerAt(owners, i)
		if err != nil {
			return err
		}
		if strings.ToLower(owner.IdentityKey) != holder {
			return rAuthorityHolder("output", i, l.TokenID, holder, owner.IdentityKey)
		}
	}
	return nil
}

// 8. a token with no authority input conserves exactly; otherwise its action's rule holds
// (issue > 0, redeem < 0, reissue checked in 10, anything else = 0).
func authRequireDeltaRule(l *brc162.TokenLedger, action *CommittedAction) error {
	delta := authDelta(l)
	if len(l.AuthorityIn) == 0 {
		if delta.Sign() != 0 {
			return rHolderConservation(l.TokenID, l.ValueIn, l.ValueOut)
		}
		return nil
	}
	kind := authPlain
	if action != nil {
		kind = action.Details.Kind
	}
	if kind == "reissue" {
		return nil
	}
	rule, holds := "= 0", delta.Sign() == 0
	switch kind {
	case "issue":
		rule, holds = "> 0", delta.Sign() > 0
	case "redeem":
		rule, holds = "< 0", delta.Sign() < 0
	}
	if !holds {
		return rDeltaRule(l.TokenID, kind, rule, delta)
	}
	return nil
}

// 9. the storage-range bound (contract §6, D13) in place of the 2^53 caps: amounts, sums and the
// supply are exact and unbounded except where Mongo's Decimal128 could no longer hold them. For
// Δ > 0 the circulating supply (read only then) plus Δ, and for Δ < 0 the burned |Δ|, must stay
// within amount.MaxStorable() (10^34-1). Value sums themselves are not stored, so they are not bounded.
func authRequireStorageRange(ctx context.Context, ledgers []*brc162.TokenLedger, s StateStore) error {
	limit := amount.MaxStorable()
	for _, l := range ledgers {
		delta := authDelta(l)
		switch delta.Sign() {
		case 1:
			supply, err := authReadSupply(ctx, s, l.TokenID)
			if err != nil {
				return err
			}
			if new(big.Int).Add(supply, delta).Cmp(limit) > 0 {
				return rAggregateRange(l.TokenID)
			}
		case -1:
			if delta.CmpAbs(limit) > 0 {
				return rAggregateRange(l.TokenID)
			}
		}
	}
	return nil
}

// 10. a reissue: the target was not reissued before and is frozen, Δ equals the frozen amount, no value inputs, and every value
// output of the token goes to the recipient.
func authRequireReissue(ctx context.Context, l *brc162.TokenLedger, a *CommittedAction, owners []VerifiedOwner, s StateStore) error {
	target := strings.ToLower(a.Details.Outpoint)
	st, err := ReadAssetState(ctx, s, l.TokenID, []string{target}, nil)
	if err != nil {
		return err
	}
	for _, op := range st.EvictedOutpoints { // S17: a target reissued once is never minted again (Live: a refold can un-evict it)
		if strings.ToLower(op) == target {
			return asLive(rReissue(l.TokenID, "target was already reissued"))
		}
	}
	var frozen *FrozenRef
	for i := range st.FrozenOutpoints {
		if strings.ToLower(st.FrozenOutpoints[i].Outpoint) == target {
			frozen = &st.FrozenOutpoints[i]
			break
		}
	}
	// both Live: the freeze may be admitted later, and Δ counts only the admitted inputs
	if frozen == nil {
		return asLive(rReissue(l.TokenID, "target is not frozen"))
	}
	delta := authDelta(l)
	if frozen.Amount.Big().Cmp(delta) != 0 { // exact: the frozen row's amount is any uint64
		return asLive(rReissue(l.TokenID, "amount does not match the frozen row"))
	}
	if len(l.ValueInIndices) > 0 {
		return rReissue(l.TokenID, "must not spend value inputs")
	}
	recipient := strings.ToLower(a.Details.Recipient)
	for _, o := range owners {
		if o.TokenID == l.TokenID && o.Role == brc162.RoleValue && strings.ToLower(o.IdentityKey) != recipient {
			return rReissue(l.TokenID, "outputs must go to the recipient")
		}
	}
	return nil
}

// 10b. a freeze of an outpoint a reissue already evicted is refused: its token row survives the
// reissue, so a second freeze and reissue would mint its amount again.
func authRequireFreezable(ctx context.Context, a *CommittedAction, s StateStore) error {
	st, err := ReadAssetState(ctx, s, a.TokenID, []string{a.Details.Outpoint}, nil)
	if err != nil {
		return err
	}
	target := strings.ToLower(a.Details.Outpoint)
	for _, op := range st.EvictedOutpoints {
		if strings.ToLower(op) == target {
			return rFreezeReissued(a.TokenID, a.Details.Outpoint)
		}
	}
	return nil
}

func authLowered(keys map[string]bool) map[string]bool {
	out := make(map[string]bool, len(keys))
	for k, v := range keys {
		if v {
			out[strings.ToLower(k)] = true
		}
	}
	return out
}

// CheckAuthority is layer C for one transaction, steps 1-11 of F/ts-layers §3 in order: deploys,
// trusted outputs, the Mandala deploy shape (1Color, contract §4 steps 2-3), trusted authority inputs, authority inputs, continuity, commitments, one holder and
// one authority, registry value outputs, delta rule, storage range, reissues, freezes of reissued outpoints, result.
func CheckAuthority(ctx context.Context, txid string, l *brc162.Ledger, outputs []brc162.Output, owners []VerifiedOwner,
	inputOwners map[uint32]string, env *Envelope, d AuthorityDeps) (*AuthorityResult, error) {
	ledgers := l.Tokens()
	trusted := authLowered(d.Trusted)
	deploys, err := authRequireDeploys(ctx, txid, outputs, owners, env)
	if err != nil {
		return nil, err
	}
	if err := authRequireTrustedOutputs(owners, trusted); err != nil {
		return nil, err
	}
	if err := authRequireDeployShape(deploys, d); err != nil {
		return nil, err
	}
	if err := authRequireTrustedInputs(ledgers, inputOwners, trusted); err != nil {
		return nil, err
	}
	for _, t := range ledgers { // 4. authority outputs need an authority input (or are the genesis)
		if !brc162.SpecVerdicts(t).AuthorityOutputsValid {
			return nil, rAuthorityWithoutInput(t.AuthorityOut[0], t.TokenID)
		}
	}
	for _, t := range ledgers { // 5. a spent authority is re-created
		if len(t.AuthorityIn) > 0 && len(t.AuthorityOut) == 0 {
			return nil, rContinuity(t.TokenID)
		}
	}
	actions, err := authCommittedActions(ledgers, outputs, env, d.Registry)
	if err != nil {
		return nil, err
	}
	for _, t := range ledgers {
		if err := authRequireOneHolder(t, owners, inputOwners); err != nil {
			return nil, err
		}
	}
	if d.Registry { // 7. the KYC registry admits no value outputs
		for _, o := range outputs {
			if o.Role == brc162.RoleValue {
				return nil, rRegistryValue(o.Index)
			}
		}
	}
	for _, t := range ledgers {
		if err := authRequireDeltaRule(t, authActionOf(actions, t.TokenID)); err != nil {
			return nil, err
		}
	}
	if err := authRequireStorageRange(ctx, ledgers, d.Store); err != nil {
		return nil, err
	}
	for _, t := range ledgers {
		if a := authActionOf(actions, t.TokenID); a != nil && a.Details.Kind == "reissue" {
			if err := authRequireReissue(ctx, t, a, owners, d.Store); err != nil {
				return nil, err
			}
		}
	}
	for _, t := range ledgers {
		if a := authActionOf(actions, t.TokenID); a != nil && a.Details.Kind == "freezeOutput" {
			if err := authRequireFreezable(ctx, a, d.Store); err != nil {
				return nil, err
			}
		}
	}
	res := &AuthorityResult{Actions: actions, Deltas: map[string]*big.Int{}, AdminTokens: map[string]bool{}}
	for _, t := range ledgers {
		res.Deltas[t.TokenID] = authDelta(t)
		if len(t.AuthorityIn) > 0 {
			res.AdminTokens[t.TokenID] = true
		}
	}
	return res, nil
}
