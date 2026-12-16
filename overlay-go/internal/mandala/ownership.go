package mandala

// Layer B (D §4.2, §4.2a; TS ownership.ts, F/ts-layers §2): who owns each token output and each
// spent token input. An output's owner is the counterparty its envelope linkage declares. An input's owner is its
// stored owner row; a missing or disagreeing row is repaired inline from the append-only owner
// journal when the engine still holds the exact source output (unspent, or spent by the transaction
// under validation itself, V-16), and anything unrepairable is the retryable ERR_UNAVAILABLE, never
// a final refusal. A source coin another transaction holds is that conflicting spend's final
// ERR_INPUT_SPENT, not an index fault.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/sirdeggen/mandala/overlay-go/internal/amount"
	"github.com/sirdeggen/mandala/overlay-go/internal/brc162"
)

// VerifiedOwner is the owner of one token output: the counterparty its linkage declares (the check proves the
// submitter knows the linkage for the output key, not that the counterparty controls it).
type VerifiedOwner struct {
	Index       uint32
	TokenID     string
	Role        brc162.Role
	Amount      uint64
	IdentityKey string // canonical compressed lowercase
	Prover      string // canonical compressed lowercase
}

// InputOwnerDeps are layer B's dependencies for the inputs of one topic.
type InputOwnerDeps struct {
	Store    StateStore
	Engine   EngineOutputReader
	Verifier LinkageVerifier
	Topic    string                               // the journal/engine topic of the coins (tm_color_<id> or tm_mandala_kyc)
	Txid     string                               // the transaction under validation: its own spend mark on Topic reads admitted (V-16)
	OnRepair func(outpoint string, inserted bool) // never nil here; managers default it to LogOwnerRepair(<topic>); nil falls back to that too
}

// sameAmount: a stored amount equals a script amount only when it is a uint64 equal to it
// (exact; a negative or larger stored value never matches).
func sameAmount(stored Amount, want uint64) bool {
	u, ok := stored.Uint64()
	return ok && u == want
}

// ownFirstFailing returns the index of the first output (index order) that fails.
func ownFirstFailing(outputs []brc162.Output, fails func(brc162.Output) bool) (uint32, bool) {
	for _, o := range outputs {
		if fails(o) {
			return o.Index, true
		}
	}
	return 0, false
}

// RequireNoLegacyTokenIDs refuses the first output (index order) that carried a 36-byte legacy
// wire id. It runs on every Mandala token topic right after layer A and before ScopeToToken, so a
// legacy output is refused, never scoped out as a foreign asset (contract §4 step 0). A deploy
// carries no wire id: its own <txid>_<index> name is not a legacy id (a deploy off vout 0 stays
// rDeployNotAtZero / out of scope). Inputs need no check: previousCoins are the topic's admitted
// coins, and no output with a legacy id is ever admitted.
func RequireNoLegacyTokenIDs(outputs []brc162.Output) error {
	for _, o := range outputs {
		if o.Role != brc162.RoleDeploy && brc162.IsLegacyTokenID(o.TokenID) {
			return rLegacyTokenID(o.Index, o.TokenID)
		}
	}
	return nil
}

// RequireValidTokenOutputs is the shape policy, rule-major (each rule scans every output before
// the next rule runs): codec refusals, deploy at vout 0, P2PKH remainder, 1 satoshi, no req/ext off
// a deploy. Any uint64 amount is valid (no 2^53 cap: design §2 goal 2, 0162:140-143).
func RequireValidTokenOutputs(invalid []brc162.InvalidOutput, outputs []brc162.Output) error {
	if len(invalid) > 0 {
		return rInvalidTokenOutput(invalid[0].Index, invalid[0].Detail)
	}
	if i, bad := ownFirstFailing(outputs, func(o brc162.Output) bool { return o.Role == brc162.RoleDeploy && o.Index != 0 }); bad {
		return rDeployNotAtZero(i)
	}
	if i, bad := ownFirstFailing(outputs, func(o brc162.Output) bool { return len(o.RestPubKeyHash) != brc162.PubKeyHashBytes }); bad {
		return rNonP2pkhRemainder(i)
	}
	if i, bad := ownFirstFailing(outputs, func(o brc162.Output) bool { return o.Satoshis != 1 }); bad {
		return rOneSat(i)
	}
	if i, bad := ownFirstFailing(outputs, carriesProfileKeys); bad {
		return rProfileKeysOnNonDeploy(i)
	}
	return nil
}

// carriesProfileKeys: a non-deploy output whose payload reads as a strict map under the deploy
// limits (65536 bytes, depth 64) and has a req or ext key (contract §4 step 5). The push's
// canonicality is not consulted: the rule is about the bytes. A payload that is not such a map, or
// an authority {adm} payload, is not this rule's business.
func carriesProfileKeys(o brc162.Output) bool {
	if o.Role == brc162.RoleDeploy || !o.HasPayload {
		return false
	}
	m, err := decodeMandalaCbor(o.Payload, MaxDeployPayloadBytes)
	if err != nil {
		return false
	}
	_, req := m["req"]
	_, ext := m["ext"]
	return req || ext
}

// ownLinkedIdentity is TS linkedIdentity: ok=false for no entry, no remainder pkh, a linkage of any
// malformed shape (D-13), one this overlay cannot decrypt, or one whose derived key is not the
// output's key.
func ownLinkedIdentity(ctx context.Context, raw json.RawMessage, present bool, v LinkageVerifier, pkh []byte) (identityKey, prover string, ok bool) {
	if !present || len(pkh) != brc162.PubKeyHashBytes {
		return "", "", false
	}
	l, err := ParseLinkage(raw)
	if err != nil {
		return "", "", false
	}
	id, derived, err := v.VerifyKeyLinkage(ctx, l)
	if err != nil || !bytes.Equal(derived, pkh) {
		return "", "", false
	}
	if identityKey, err = CanonicalKey(id); err != nil {
		return "", "", false
	}
	if prover, err = CanonicalKey(l.Prover); err != nil {
		return "", "", false
	}
	return identityKey, prover, true
}

// VerifyOutputOwners proves the owner of every token output (all roles) in index order; the first
// output without a verified linkage is rNoLinkage. Envelope entries for other indices are ignored.
func VerifyOutputOwners(ctx context.Context, outputs []brc162.Output, env *Envelope, v LinkageVerifier) ([]VerifiedOwner, error) {
	owners := make([]VerifiedOwner, 0, len(outputs))
	for _, o := range outputs {
		raw, present := env.OutputLinkage(o.Index)
		id, prover, ok := ownLinkedIdentity(ctx, raw, present, v, o.RestPubKeyHash)
		if !ok {
			return nil, rNoLinkage(o.Index)
		}
		owners = append(owners, VerifiedOwner{Index: o.Index, TokenID: o.TokenID, Role: o.Role, Amount: o.Amount, IdentityKey: id, Prover: prover})
	}
	return owners, nil
}

// journalAgrees: the journal row names this token, the source script's own role (a spent genesis
// deploy journals as "deploy"), exactly this amount, and a compressed identity key.
func journalAgrees(j *OwnerRecord, tokenID string, role brc162.Role, amount uint64) bool {
	return j != nil && j.TokenID == tokenID && j.Role == role && sameAmount(j.Amount, amount) && IsIdentity(j.IdentityKey)
}

// ownStoredOwner reads the input's owner row (value -> mandalaTokens, else mandalaAuthorities) and
// accepts it only when it agrees with the source. The authority row's topic is not compared
// (F/ts-layers §14.7).
func ownStoredOwner(ctx context.Context, in brc162.Input, s StateStore) (string, bool, error) {
	if in.Role == brc162.RoleValue {
		row, err := s.GetTokenRow(ctx, in.SourceTxid, in.SourceVout)
		if err != nil {
			return "", false, rStoreUnavailable("the owner index", err)
		}
		if row != nil && row.TokenID == in.TokenID && IsIdentity(row.IdentityKey) && sameAmount(row.Amount, in.Amount) {
			return row.IdentityKey, true, nil
		}
		return "", false, nil
	}
	row, err := s.GetAuthorityRow(ctx, in.SourceTxid, in.SourceVout)
	if err != nil {
		return "", false, rStoreUnavailable("the owner index", err)
	}
	if row != nil && row.TokenID == in.TokenID && IsIdentity(row.IdentityKey) {
		return row.IdentityKey, true, nil
	}
	return "", false, nil
}

// ownEngineOutput is the engine side of the §4.2a repair, read from one output document. The source coin is
// admitted when the engine holds it on d.Topic unspent, or marked spent there by d.Txid itself (V-16): the engine
// marks a transaction's inputs spent and runs every lookup's OutputSpent (which takes their owner rows) before it
// broadcasts and writes the applied record, so a fault or crash in between leaves exactly that state, and only a
// resubmit of the same transaction can pass the conflicting-spend guard over it. The script then comes from the
// spent document. other names a different transaction holding the coin: a conflicting spend, never an index
// fault. A spent document with no recorded spender is neither.
func ownEngineOutput(ctx context.Context, in brc162.Input, d InputOwnerDeps) (script []byte, admitted bool, other string, err error) {
	script, spent, spender, found, err := d.Engine.AdmittedOutputState(ctx, in.SourceTxid, in.SourceVout, d.Topic)
	if err != nil || !found {
		return nil, false, "", err
	}
	switch {
	case !spent:
		return script, true, "", nil
	case spender == "":
		return nil, false, "", nil
	case d.Txid != "" && strings.EqualFold(spender, d.Txid):
		return script, true, "", nil
	default:
		return nil, false, spender, nil
	}
}

// ownRepairedOwner is D §4.2a rule 3: rebuild the row from the journal when the engine admitted this
// exact output (raw script bytes, R9) on this topic — unspent, or spent by the transaction under
// validation (V-16); take an inserted row back if the engine lost the coin meanwhile. A coin another
// transaction holds is that transaction's conflicting spend (ERR_INPUT_SPENT), never a retryable
// index fault.
func ownRepairedOwner(ctx context.Context, in brc162.Input, d InputOwnerDeps) (string, error) {
	journal, err := d.Store.GetOwnerJournal(ctx, in.SourceTxid, in.SourceVout, d.Topic)
	if err != nil {
		return "", rStoreUnavailable("the owner index", err)
	}
	script, admitted, other, err := ownEngineOutput(ctx, in, d)
	if err != nil {
		return "", rStoreUnavailable("the owner index", err)
	}
	if other != "" {
		return "", rInputSpent(in.Outpoint, other)
	}
	if journal == nil || !admitted || !journalAgrees(journal, in.TokenID, in.SourceRole, in.Amount) || !bytes.Equal(script, in.Source) {
		return "", rOwnerIndexUnavailable(in.Outpoint)
	}
	inserted, err := d.Store.RepairOwnerRow(ctx, *journal)
	if err != nil {
		return "", rStoreWriteUnavailable("the owner index", err)
	}
	// A row repaired for a self-spent coin stays: this transaction's own OutputSpent (engine step 7, which
	// every non-dupe submit runs) takes it again, so the insert's credit and that take's debit cancel.
	if inserted {
		_, still, other, err := ownEngineOutput(ctx, in, d)
		if err != nil {
			return "", rStoreUnavailable("the owner index", err)
		}
		if !still {
			if err := TakeBackRepair(ctx, d.Store, in.SourceTxid, in.SourceVout, journal.Role); err != nil {
				return "", rStoreWriteUnavailable("the owner index", err)
			}
			if other != "" {
				return "", rInputSpent(in.Outpoint, other)
			}
			return "", rOwnerIndexUnavailable(in.Outpoint)
		}
	}
	onRepair := d.OnRepair
	if onRepair == nil {
		onRepair = LogOwnerRepair(d.Topic)
	}
	onRepair(in.Outpoint, inserted)
	return journal.IdentityKey, nil
}

// ownLinkedProver is TS linkedProver: ok=false for a malformed linkage, one this overlay cannot
// decrypt, or one whose key (prover + L·G) does not lock the coin.
func ownLinkedProver(ctx context.Context, raw json.RawMessage, v LinkageVerifier, pkh []byte) (string, bool) {
	l, err := ParseLinkage(raw)
	if err != nil {
		return "", false
	}
	p, derived, err := v.VerifyInputLinkage(ctx, l)
	if err != nil || len(pkh) != brc162.PubKeyHashBytes || !bytes.Equal(derived, pkh) {
		return "", false
	}
	prover, err := CanonicalKey(p)
	if err != nil {
		return "", false
	}
	return prover, true
}

// ownRequireInputLinkage: an input linkage is optional; when present it must control the coin and
// name its owner (both final ERR_LINKAGE).
func ownRequireInputLinkage(ctx context.Context, in brc162.Input, owner string, env *Envelope, v LinkageVerifier) error {
	raw, present := env.InputLinkage(in.Index)
	if !present {
		return nil
	}
	prover, ok := ownLinkedProver(ctx, raw, v, in.SourcePubKeyHash)
	if !ok {
		return rInputLinkageControl(in.Index)
	}
	if prover != owner {
		return rInputLinkageOwner(in.Index, prover, owner)
	}
	return nil
}

// ResolveInputOwners maps input index -> owner for every classified input, in input order; each
// input is judged fully (stored owner or repair, then its linkage) before the next, so an index
// fault is always ERR_UNAVAILABLE and never ERR_LINKAGE.
func ResolveInputOwners(ctx context.Context, inputs []brc162.Input, env *Envelope, d InputOwnerDeps) (map[uint32]string, error) {
	owners := make(map[uint32]string, len(inputs))
	for _, in := range inputs {
		owner, ok, err := ownStoredOwner(ctx, in, d.Store)
		if err != nil {
			return nil, err
		}
		if !ok {
			if owner, err = ownRepairedOwner(ctx, in, d); err != nil {
				return nil, err
			}
		}
		if err := ownRequireInputLinkage(ctx, in, owner, env, d.Verifier); err != nil {
			return nil, err
		}
		owners[in.Index] = owner
	}
	return owners, nil
}

// TakeBackRepair undoes a repaired row exactly as the lookup's spend does: a value row debits its
// owner only when this call removed it; any other role takes the authority row.
func TakeBackRepair(ctx context.Context, s RepairUndoStore, txid string, vout uint32, role brc162.Role) error {
	_, err := takeBack(ctx, s, txid, vout, role)
	return err
}

// takeBack is TakeBackRepair, also reporting whether this call removed a row.
func takeBack(ctx context.Context, s RepairUndoStore, txid string, vout uint32, role brc162.Role) (bool, error) {
	if role != brc162.RoleValue {
		a, err := s.TakeAuthority(ctx, txid, vout)
		return a != nil, err
	}
	row, err := s.TakeToken(ctx, txid, vout)
	if row == nil {
		return false, err
	}
	// Debit whenever the row came back, even with a supply-counter fault (err): the row is gone either way.
	return true, errors.Join(err, s.AdjustBalance(ctx, row.IdentityKey, row.Amount.Neg()))
}

// JournalOwners writes one journal row per verified owner (D §4.2a rule 1) with one shared
// createdAt; a store fault is rStoreWriteUnavailable("the owner journal", err).
func JournalOwners(ctx context.Context, s StateStore, topic, txid string, owners []VerifiedOwner) error {
	at := time.Now().UTC()
	rows := make([]OwnerRecord, 0, len(owners))
	for _, o := range owners {
		rows = append(rows, OwnerRecord{
			Txid: txid, OutputIndex: o.Index, Topic: topic, TokenID: o.TokenID, Role: o.Role,
			Amount:      amount.FromUint64(o.Amount),
			IdentityKey: o.IdentityKey, CreatedAt: at,
		})
	}
	if err := s.RecordOwners(ctx, rows); err != nil {
		return rStoreWriteUnavailable("the owner journal", err)
	}
	return nil
}

// LogOwnerRepair is the default repair log, labelled with the repairing manager or topic.
func LogOwnerRepair(label string) func(outpoint string, inserted bool) {
	return func(outpoint string, inserted bool) {
		what := "row corrected"
		if inserted {
			what = "row inserted"
		}
		log.Printf("[%s] owner index repaired for %s from the owner journal (%s)", label, outpoint, what)
	}
}
