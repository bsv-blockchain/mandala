package mandala

import (
	"errors"
	"fmt"
	"math/big"
)

// Code is a Mandala verdict code (design §6.3; TS MandalaRejectCode).
type Code string

const (
	CodeShape        Code = "ERR_SHAPE"
	CodeSatoshis     Code = "ERR_SATOSHIS"
	CodeLinkage      Code = "ERR_LINKAGE"
	CodeConservation Code = "ERR_CONSERVATION"
	CodeAuthority    Code = "ERR_AUTHORITY"
	CodeUntrusted    Code = "ERR_UNTRUSTED"
	CodePaused       Code = "ERR_PAUSED"
	CodeFrozen       Code = "ERR_FROZEN"
	CodeAccess       Code = "ERR_ACCESS"
	CodeSanctioned   Code = "ERR_SANCTIONED"
	CodeMembership   Code = "ERR_MEMBERSHIP"
	CodeUnavailable  Code = "ERR_UNAVAILABLE"
	CodeInputSpent   Code = "ERR_INPUT_SPENT" // Go-only: the token manager's conflicting-spend guard
)

// RejectError is every Mandala manager refusal. Code "" = untyped (a plain manager fault, e.g. txid not in BEEF).
type RejectError struct {
	Code      Code
	Reason    string // byte-exact catalogue text
	Topic     string // the refusing topic, stamped by WithTopic
	SpendTxid string // ERR_INPUT_SPENT only
	Cause     error  // the dependency fault behind an ERR_UNAVAILABLE, else nil
	// Live marks a refusal that reads live state: which inputs are admitted, the asset state, the
	// supply. A later admission can turn it into an admission of the same bytes (a child submitted
	// before its parent), so the host answers it but never records it as the payload's verdict.
	Live bool
}

func (e *RejectError) Error() string { return e.Reason }

func (e *RejectError) Unwrap() error { return e.Cause }

// WithTopic: nil -> nil; a *RejectError (errors.As) -> a copy with Topic = topic; any other error ->
// &RejectError{Code: "", Reason: err.Error(), Topic: topic, Cause: err}.
func WithTopic(err error, topic string) error {
	if err == nil {
		return nil
	}
	var re *RejectError
	if errors.As(err, &re) {
		stamped := *re
		stamped.Topic = topic
		return &stamped
	}
	return &RejectError{Reason: err.Error(), Topic: topic, Cause: err}
}

const kycRegistryLabel = "tm_mandala_registry" // the KYC reasons keep the 2.0.0 label (final at Q2 37468f290)

func newReject(code Code, format string, args ...any) *RejectError {
	return &RejectError{Code: code, Reason: fmt.Sprintf(format, args...)}
}

// asLive marks e Live (see RejectError.Live) and returns it.
func asLive(e *RejectError) *RejectError {
	e.Live = true
	return e
}

// The catalogue: one constructor per TS Reasons key (ts-stack 37468f290
// packages/overlays/topics/src/mandala/reject.ts:83-148; fact base ts-layers §8),
// plus the Go-only rInputSpent, rFreezeReissued, rDuplicateInput, rAuthorityHolder,
// rTwoAuthorities and rRegistryClaimPending. Every Reason is a cross-engine contract: never
// reword. *big.Int amounts print via String(), so a negative delta prints "-40".

func rInvalidTokenOutput(i uint32, detail string) *RejectError {
	return newReject(CodeShape, "output %d: token-shaped output is not a valid BRC-162 token output (%s)", i, detail)
}

// rLegacyTokenID is Mandala policy, not a codec failure: the OneColor codec parses a canonical
// 36-byte id, and Mandala serves 32-byte ids only (design §3, §4.2; contract §4 step 0; 0162:113-115).
func rLegacyTokenID(i uint32, tokenID string) *RejectError {
	return newReject(CodeShape, "output %d: legacy 36-byte token id %s is refused by Mandala policy (32-byte ids only)", i, tokenID)
}

// rProfileKeysOnNonDeploy is Mandala policy (contract §4 step 5, D14): req and ext belong on a
// deploy only, so a non-deploy output whose payload is a strict map naming either is refused.
func rProfileKeysOnNonDeploy(i uint32) *RejectError {
	return newReject(CodeShape, "output %d: req and ext are deploy-only under Mandala policy", i)
}

func rNonP2pkhRemainder(i uint32) *RejectError {
	return newReject(CodeShape, "output %d: token output remainder must be a P2PKH lock", i)
}

func rOneSat(i uint32) *RejectError {
	return newReject(CodeSatoshis, "output %d: token output must carry exactly 1 satoshi", i)
}

// rAggregateRange replaces the 2^53 caps (uint64 end to end; design §2 goal 2, 0162:140-143). An
// output amount is any uint64; only an aggregate past the Decimal128 storage range (10^34-1) is
// refused, because Mongo could no longer hold it exactly (contract §6, D13). Live: it reads the
// supply (Δ > 0) or the admitted inputs (Δ < 0).
func rAggregateRange(tokenID string) *RejectError {
	return asLive(newReject(CodeShape, "token %s: amount aggregate exceeds storage range", tokenID))
}

func rNoLinkage(i uint32) *RejectError {
	return newReject(CodeLinkage, "output %d: token output with no verified linkage", i)
}

func rInputLinkageControl(i uint32) *RejectError {
	return newReject(CodeLinkage, "input %d: linkage does not control the coin being spent", i)
}

func rInputLinkageOwner(i uint32, named, owner string) *RejectError {
	return newReject(CodeLinkage, "input %d: linkage names %s but the coin is owned by %s", i, named, owner)
}

func rOwnerIndexUnavailable(outpoint string) *RejectError {
	return newReject(CodeUnavailable, "owner index unavailable for %s", outpoint)
}

func rStoreUnavailable(what string, cause error) *RejectError {
	e := newReject(CodeUnavailable, "%s could not be read; retry", what)
	e.Cause = cause
	return e
}

func rStoreWriteUnavailable(what string, cause error) *RejectError {
	e := newReject(CodeUnavailable, "%s could not be written; retry", what)
	e.Cause = cause
	return e
}

func rUntrustedOwner(i uint32, key string) *RejectError {
	return newReject(CodeUntrusted, "output %d: owner %s is not a trusted issuer", i, key)
}

func rUntrustedProver(i uint32, key string) *RejectError {
	return newReject(CodeUntrusted, "output %d: linkage prover %s is not a trusted issuer", i, key)
}

func rUntrustedAuthorityInput(i uint32, key string) *RejectError {
	return newReject(CodeUntrusted, "input %d: authority owner %s is not a trusted issuer", i, key)
}

func rFixedSupply() *RejectError {
	return newReject(CodeAuthority, "output 0: fixed-supply deploys are not allowed")
}

func rDeploySig() *RejectError {
	return newReject(CodeAuthority, "output 0: deploy requires a valid deploySig over this txid")
}

func rDeployNotAtZero(i uint32) *RejectError {
	return newReject(CodeShape, "output %d: a deploy must be output 0", i)
}

// rAuthorityWithoutInput is Live: the authority input may be admitted later.
func rAuthorityWithoutInput(i uint32, tokenID string) *RejectError {
	return asLive(newReject(CodeAuthority, "output %d: authority output without an admitted authority input of token %s", i, tokenID))
}

func rContinuity(tokenID string) *RejectError {
	return newReject(CodeAuthority, "token %s: spends an authority but creates none", tokenID)
}

// rAuthorityHolder (S18) prints the authority output or input ("output"/"input") whose owner is
// not the token's authority holder.
func rAuthorityHolder(side string, i uint32, tokenID, holder, owner string) *RejectError {
	return newReject(CodeAuthority, "%s %d: authority of token %s must stay with its holder %s, not %s", side, i, tokenID, holder, owner)
}

func rTwoAuthorities(tokenID string) *RejectError {
	return newReject(CodeAuthority, "token %s: more than one authority output", tokenID)
}

func rTwoCommitments(tokenID string) *RejectError {
	return newReject(CodeAuthority, "token %s: more than one authority output carries an action commitment", tokenID)
}

func rCommitmentMismatch(i uint32) *RejectError {
	return newReject(CodeAuthority, "output %d: admin details do not match the payload commitment", i)
}

func rMissingDetails(i uint32) *RejectError {
	return newReject(CodeShape, "output %d: committed authority output has no admin details", i)
}

// rOrphanDetails takes the envelope index, which may exceed uint32 (up to 2^53-1).
func rOrphanDetails(i uint64) *RejectError {
	return newReject(CodeShape, "admin entry %d does not name a committed authority output", i)
}

func rDetailsSchema(i uint32, detail string) *RejectError {
	return newReject(CodeShape, "output %d: admin details violate the schema (%s)", i, detail)
}

func rDeployPayload(detail string) *RejectError {
	return newReject(CodeShape, "output 0: deploy payload is not a valid Mandala deploy map (%s)", detail)
}

func rEnvelope(detail string) *RejectError {
	return newReject(CodeShape, "Mandala payload %s", detail)
}

// rSubjectMerklePath refuses a subject transaction that carries a merkle path (audit finding 1).
// The engine's SPV check skips a tx's input script verification when its merkle path verifies, and
// in scripts-only mode every root verifies — so a submitted merkle path would let anyone spend any
// coin with an invalid signature. This endpoint admits unmined transactions; a mined one reaches the
// node through merkle-proof ingestion.
func rSubjectMerklePath() *RejectError {
	return newReject(CodeShape, "transaction carries a merkle path; only unmined transactions are admitted")
}

// rHolderConservation and rDeltaRule are Live: value in counts only the admitted inputs.
func rHolderConservation(tokenID string, vin, vout *big.Int) *RejectError {
	return asLive(newReject(CodeConservation, "token %s: value in %s != value out %s without an authority", tokenID, vin.String(), vout.String()))
}

func rDeltaRule(tokenID, kind, rule string, delta *big.Int) *RejectError {
	return asLive(newReject(CodeConservation, "token %s: %s requires delta %s but delta is %s", tokenID, kind, rule, delta.String()))
}

func rReissue(tokenID, detail string) *RejectError {
	return newReject(CodeShape, "token %s: reissue %s", tokenID, detail)
}

// rFreezeReissued is Live: a refold after the reissue's eviction frees the outpoint again.
func rFreezeReissued(tokenID, outpoint string) *RejectError {
	return asLive(newReject(CodeShape, "token %s: freezeOutput target %s was already reissued", tokenID, outpoint))
}

func rFrozenInput(i uint32, outpoint string) *RejectError {
	return newReject(CodeFrozen, "input %d: coin %s is frozen", i, outpoint)
}

func rEvictedInput(i uint32, outpoint string) *RejectError {
	return newReject(CodeFrozen, "input %d: coin %s was evicted by a reissue", i, outpoint)
}

func rPaused(tokenID string) *RejectError {
	return newReject(CodePaused, "token %s is paused", tokenID)
}

func rBlocked(tokenID, key string) *RejectError {
	return newReject(CodeAccess, "token %s: %s is blocked (denylist)", tokenID, key)
}

func rNotAllowed(tokenID, key string) *RejectError {
	return newReject(CodeAccess, "token %s: %s is not allowlisted (allowlist)", tokenID, key)
}

func rSanctioned(key string) *RejectError {
	return newReject(CodeSanctioned, "identity %s is sanctioned", key)
}

func rNotMember(key string) *RejectError {
	return newReject(CodeMembership, "identity %s is not an admitted registry member", key)
}

func rRegistryExists() *RejectError {
	return newReject(CodeShape, "%s: registration chain already exists; register is genesis-only", kycRegistryLabel)
}

func rRegistryClaimPending(claimant string) *RejectError {
	return asLive(newReject(CodeUnavailable, "the registry claim of %s is pending; retry", claimant))
}

func rRegistryValue(i uint32) *RejectError {
	return newReject(CodeShape, "output %d: %s does not admit value outputs", i, kycRegistryLabel)
}

func rDuplicateInput(i uint32, outpoint string) *RejectError {
	return newReject(CodeShape, "input %d: outpoint %s is spent twice", i, outpoint)
}

// rInputSpent is Go-only (V-4): the TS P2 spentGuard text.
func rInputSpent(outpoint, spendTxid string) *RejectError {
	e := newReject(CodeInputSpent, "input %s: already spent by %s", outpoint, spendTxid)
	e.SpendTxid = spendTxid
	return e
}
