package mandala

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/sirdeggen/mandala/overlay-go/internal/amount"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
)

// The Q2 vector file (ts-stack packages/overlays/topics/test/vectors/mandala-rejects.json, format
// version 2), replayed through the Go managers exactly as generate.test.ts replays it through TS.

type rejectVectors struct {
	ID                 string       `json:"id"`
	Version            int          `json:"version"`
	VerifierPrivateKey string       `json:"verifierPrivateKey"`
	TrustedIssuers     []string     `json:"trustedIssuers"`
	Cases              []rejectCase `json:"cases"`
}

type rejectCase struct {
	ID             string         `json:"id"`
	Topic          string         `json:"topic"`
	Beef           string         `json:"beef"`
	OffChainValues string         `json:"offChainValues"`
	PreviousCoins  []uint32       `json:"previousCoins"`
	State          vectorState    `json:"state"`
	Expected       rejectExpected `json:"expected"`
}

type rejectExpected struct {
	Code           string    `json:"code"`
	Reason         string    `json:"reason"`
	OutputsToAdmit *[]uint32 `json:"outputsToAdmit"`
	CoinsToRetain  *[]uint32 `json:"coinsToRetain"`
}

type vectorState struct {
	Tokens          []vectorToken     `json:"tokens"`
	Authorities     []vectorAuthority `json:"authorities"`
	Owners          []OwnerRecord     `json:"owners"`
	AssetStates     []AssetAdminState `json:"assetStates"`
	Sanctioned      []string          `json:"sanctioned,omitempty"`
	Members         *[]string         `json:"members,omitempty"`
	RegistryTokenID *string           `json:"registryTokenId,omitempty"`
}

type vectorToken struct {
	Txid        string `json:"txid"`
	OutputIndex uint32 `json:"outputIndex"`
	TokenID     string `json:"tokenId"`
	Amount      uint64 `json:"amount"`
	IdentityKey string `json:"identityKey"`
}

type vectorAuthority struct {
	Txid        string `json:"txid"`
	OutputIndex uint32 `json:"outputIndex"`
	Topic       string `json:"topic"`
	TokenID     string `json:"tokenId"`
	IdentityKey string `json:"identityKey"`
}

// vectorRefusals is the TS REFUSALS list: every code the file must exercise.
var vectorRefusals = []string{"ERR_SHAPE", "ERR_SATOSHIS", "ERR_LINKAGE", "ERR_CONSERVATION", "ERR_AUTHORITY", "ERR_UNTRUSTED",
	"ERR_PAUSED", "ERR_FROZEN", "ERR_ACCESS", "ERR_SANCTIONED", "ERR_MEMBERSHIP", "ERR_UNAVAILABLE"}

func loadRejectVectors(t *testing.T) rejectVectors {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/mandala-rejects.json")
	if err != nil {
		t.Fatalf("read vectors: %v", err)
	}
	var v rejectVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode vectors: %v", err)
	}
	return v
}

// memStore is TS storeOver(state): rows dated at the epoch, journal first-write-wins.
func (s vectorState) memStore() *memStore {
	st := newMemStore()
	epoch := time.Unix(0, 0).UTC()
	for _, r := range s.Tokens {
		st.putToken(TokenRecord{Txid: r.Txid, OutputIndex: r.OutputIndex, TokenID: r.TokenID, Amount: amount.FromUint64(r.Amount), IdentityKey: r.IdentityKey, CreatedAt: epoch})
	}
	for _, r := range s.Authorities {
		st.putAuthority(AuthorityRecord{Txid: r.Txid, OutputIndex: r.OutputIndex, Topic: r.Topic, TokenID: r.TokenID, IdentityKey: r.IdentityKey, CreatedAt: epoch})
	}
	for _, r := range s.Owners {
		r.CreatedAt = epoch
		st.putOwner(r)
	}
	for _, a := range s.AssetStates {
		st.putState(a)
	}
	if s.RegistryTokenID != nil {
		st.setClaim(*s.RegistryTokenID)
	}
	return st
}

// vectorScreening is TS InMemoryScreeningProvider: it lowercases its list and the query.
type vectorScreening map[string]bool

func (s vectorScreening) IsSanctioned(_ context.Context, key string) (bool, error) {
	return s[strings.ToLower(key)], nil
}

// vectorMembership is the TS harness provider: always active, admitted iff listed (exact match).
type vectorMembership []string

func (m vectorMembership) IsActive(context.Context) (bool, error) { return true, nil }

func (m vectorMembership) IsAdmitted(_ context.Context, key string) (bool, error) {
	return slices.Contains(m, key), nil
}

func screeningOver(keys []string) ScreeningProvider {
	s := vectorScreening{}
	for _, k := range keys {
		s[strings.ToLower(k)] = true
	}
	return s
}

// membershipOver returns a nil interface (no membership gate) when the case has no members.
func membershipOver(members *[]string) MembershipProvider {
	if members == nil {
		return nil
	}
	return vectorMembership(*members)
}

func vectorBeef(t *testing.T, c rejectCase) (*transaction.Beef, *chainhash.Hash, *transaction.Transaction) {
	t.Helper()
	raw, err := hex.DecodeString(c.Beef)
	if err != nil {
		t.Fatalf("%s: beef hex: %v", c.ID, err)
	}
	beef, _, txid, err := transaction.ParseBeef(raw)
	if err != nil || beef == nil || txid == nil {
		t.Fatalf("%s: parse beef: %v", c.ID, err)
	}
	tx := beef.FindTransactionForSigningByHash(txid)
	if tx == nil {
		t.Fatalf("%s: subject tx not in its beef", c.ID)
	}
	return beef, txid, tx
}

// managerFor is TS managerFor (generate.test.ts:289-319): the topic picks the manager; the engine
// reader answers for the previousCoins sources on that topic only.
func managerFor(t *testing.T, f rejectVectors, c rejectCase, st *memStore, repairs *[]string) engine.TopicManager {
	t.Helper()
	_, _, tx := vectorBeef(t, c)
	v, err := NewVerifier(f.VerifierPrivateKey)
	if err != nil {
		t.Fatalf("verifier: %v", err)
	}
	onRepair := func(outpoint string, _ bool) { *repairs = append(*repairs, outpoint) }
	eng := engineFor(c.Topic, tx, c.PreviousCoins)
	if r := c.State.RegistryTokenID; r != nil && c.Topic == KYCTopic {
		// a claimed registry in a vector is an established one: its deploy is in the engine (S18)
		eng.coins[strings.TrimSuffix(*r, "_0")+".0"] = []byte{0x51}
	}
	deps := TokenTopicDeps{
		Verifier:       v,
		TrustedIssuers: f.TrustedIssuers,
		Store:          st,
		Engine:         eng,
		Screening:      screeningOver(c.State.Sanctioned),
		Membership:     membershipOver(c.State.Members),
		OnOwnerRepair:  onRepair,
		// contract §4: the K every deploy's req names is the file's verifier
		OverlayIdentityKey: v.IdentityKey(),
	}
	var m engine.TopicManager
	switch {
	case IsTokenTopic(c.Topic):
		tokenID, _ := TokenIDOfTopic(c.Topic)
		m, err = NewTokenTopicManager(tokenID, deps)
	case c.Topic == MandalaTopic:
		m, err = NewTokenRegistryTopicManager(deps)
	case c.Topic == KYCTopic:
		m, err = NewKYCTopicManager(KYCTopicDeps{Verifier: v, TrustedIssuers: f.TrustedIssuers, Store: st, Engine: eng, Claims: st, OnOwnerRepair: onRepair})
	default:
		t.Fatalf("%s: unknown topic %s", c.ID, c.Topic)
	}
	if err != nil {
		t.Fatalf("%s: manager: %v", c.ID, err)
	}
	return m
}

// runVector offers one case to its manager over st (which the call may journal into).
func runVector(t *testing.T, f rejectVectors, c rejectCase, st *memStore, repairs *[]string) (overlay.AdmittanceInstructions, error) {
	t.Helper()
	beef, txid, _ := vectorBeef(t, c)
	off, err := hex.DecodeString(c.OffChainValues)
	if err != nil {
		t.Fatalf("%s: offChainValues hex: %v", c.ID, err)
	}
	m := managerFor(t, f, c, st, repairs)
	return m.IdentifyAdmissibleOutputs(WithOffChainValues(context.Background(), off), beef, txid, c.PreviousCoins)
}

func caseNamed(t *testing.T, v rejectVectors, id string) rejectCase {
	t.Helper()
	for _, c := range v.Cases {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no case %s", id)
	return rejectCase{}
}

// The 1Color replay seam (design C9). mandala-rejects.json stays byte-for-byte pinned to the TS
// parity reference, which 1Color deliberately makes stale in places. Every divergence is spelled
// out here instead of in the file: vectorTopic maps the file's topic names to this overlay's, and
// vectorOverrides replaces a case's expectation, each entry with a one-line reason.

// vectorTopic maps a topic named in the vector file to the topic this overlay uses. It applies to
// case.Topic and to every Topic in state.authorities and state.owners. The file names a token topic
// tm_<deploy txid>; this overlay names it tm_color_<deploy txid>_0 (contract §0, design C1). Every
// other name (tm_mandala, tm_mandala_kyc, malformed names) passes through unchanged. No file reason
// embeds a token topic name, so the rename needs no override.
func vectorTopic(topic string) string {
	if m := legacyVectorTopic.FindStringSubmatch(topic); m != nil {
		return TokenTopicOfTxid(m[1])
	}
	return topic
}

var legacyVectorTopic = regexp.MustCompile(`^tm_([0-9a-f]{64})$`)

// vectorOverride is a reviewed replacement for one case's file expectation.
type vectorOverride struct {
	Expected rejectExpected
	Why      string
}

// vectorOverrides is keyed by case id. TestVectorOverridesAreLive keeps every entry pointed at a
// real case, reasoned, and different from the file.
var vectorOverrides = map[string]vectorOverride{
	// Task 2: the codec reads full strict DAG-CBOR (templates cbdccfe5b), so a float16 or a tag
	// reaches its own check instead of the old blanket "not allowed" refusal.
	"deploy-payload-float": {Why: fullDagCborWhy, Expected: rejectExpected{Code: "ERR_SHAPE",
		Reason: "output 0: deploy payload is not a valid Mandala deploy map (float must be 64-bit)"}}, // sym: f93c00
	"deploy-payload-tag": {Why: fullDagCborWhy, Expected: rejectExpected{Code: "ERR_SHAPE",
		Reason: "output 0: deploy payload is not a valid Mandala deploy map (invalid CID)"}}, // sym: d82a + text "USD"
	"details-tag": {Why: fullDagCborWhy, Expected: rejectExpected{Code: "ERR_SHAPE",
		Reason: "output 0: admin details violate the schema (invalid CID)"}}, // kind: d82a + text "issue"
	"details-float": {Why: fullDagCborWhy, Expected: rejectExpected{Code: "ERR_SHAPE",
		Reason: "output 0: admin details violate the schema (float must be 64-bit)"}}, // feeRatePerKb: f93c00

	// Task 3: the codec is OneColor (templates cbdccfe5b), so its token-id message names 32- or
	// 36-byte pushes, and a canonical 36-byte id parses and is then refused as Mandala policy.
	"token-id-pushdata1": {Why: oneColorIDWhy, Expected: rejectExpected{Code: "ERR_SHAPE",
		Reason: "output 1: token-shaped output is not a valid BRC-162 token output (token id must be a direct 32- or 36-byte push)"}},
	"token-id-31-bytes": {Why: oneColorIDWhy, Expected: rejectExpected{Code: "ERR_SHAPE",
		Reason: "output 1: token-shaped output is not a valid BRC-162 token output (token id must be a direct 32- or 36-byte push)"}},
	"token-shaped-garbage": {Why: oneColorIDWhy, Expected: rejectExpected{Code: "ERR_SHAPE",
		Reason: "output 1: token-shaped output is not a valid BRC-162 token output (token id must be a direct 32- or 36-byte push)"}}, // 02dead: a 2-byte id push
	"token-id-36-bytes": {Why: oneColorIDWhy, Expected: rejectExpected{Code: "ERR_SHAPE", // id ab..ab ‖ 01020304 = vout 0x04030201
		Reason: "output 1: legacy 36-byte token id " + strings.Repeat("ab", 32) + "_67305985 is refused by Mandala policy (32-byte ids only)"}},

	// Task 6: no 2^53 cap on an amount, a sum or the supply; only the storage-range bound remains.
	// The lone 2^53 output carries no linkage, so the next layer-B rule refuses it. The issue of
	// 2^53-1 + 1 (value sum 2^53) and the issue of 1 onto a supply of 2^53-1 are admitted exactly.
	"amount-above-2^53-1": {Why: uint64Why, Expected: rejectExpected{Code: "ERR_LINKAGE",
		Reason: "output 0: token output with no verified linkage"}},
	"value-sum-above-2^53-1":          {Why: uint64Why, Expected: rejectExpected{OutputsToAdmit: &[]uint32{0, 1, 2}, CoinsToRetain: &[]uint32{0}}},
	"circulating-supply-above-2^53-1": {Why: uint64Why, Expected: rejectExpected{OutputsToAdmit: &[]uint32{0, 1}, CoinsToRetain: &[]uint32{0}}},

	// Task 9: TS deploys carry no req. The req check runs after sym/dec/label/feeRatePerKb, deploySig
	// and the trusted-issuer rules (contract §4 step 2), so only the two deploys that pass all of
	// those flip; every other deploy case keeps its file reason.
	"admit-signed-deploy": {Why: mandalaReqWhy, Expected: rejectExpected{Code: "ERR_SHAPE",
		Reason: "output 0: deploy payload is not a valid Mandala deploy map (missing key req)"}},
	"registry-admits-a-signed-deploy": {Why: mandalaReqWhy, Expected: rejectExpected{Code: "ERR_SHAPE",
		Reason: "output 0: deploy payload is not a valid Mandala deploy map (missing key req)"}},
}

const mandalaReqWhy = "Mandala deploys must declare req = attested(identity K) + issuer-v1(K) (contract §4, design C3)"

const uint64Why = "uint64 end to end (design §2 goal 2, 0162:140-143); caps removed"

const fullDagCborWhy = "full strict DAG-CBOR (0162:148); Mandala payload policy 65536 B / depth 64 (contract §4.1)"

const oneColorIDWhy = "OneColor 36-byte ids parse in the codec; Mandala refuses them as policy (0162:113-115, design §4.2)"

// replayCase is c as this overlay replays it: topics through vectorTopic and the expectation
// through vectorOverrides. The state slices are cloned, so the loaded file is never mutated.
func replayCase(c rejectCase) rejectCase {
	c.Topic = vectorTopic(c.Topic)
	c.State.Authorities = slices.Clone(c.State.Authorities)
	for i := range c.State.Authorities {
		c.State.Authorities[i].Topic = vectorTopic(c.State.Authorities[i].Topic)
	}
	c.State.Owners = slices.Clone(c.State.Owners)
	for i := range c.State.Owners {
		c.State.Owners[i].Topic = vectorTopic(c.State.Owners[i].Topic)
	}
	if o, ok := vectorOverrides[c.ID]; ok {
		c.Expected = o.Expected
	}
	return c
}

func TestRejectVectorsHaveTheShapeGoReads(t *testing.T) {
	v := loadRejectVectors(t)
	if v.ID != "mandala.rejects" || v.Version != 2 {
		t.Fatalf("id/version = %s/%d, want mandala.rejects/2", v.ID, v.Version)
	}
	verifier, err := NewVerifier(v.VerifierPrivateKey)
	if err != nil {
		t.Fatalf("verifier: %v", err)
	}
	if verifier.IdentityKey() != mandalatest.Overlay.Identity || !slices.Equal(v.TrustedIssuers, []string{mandalatest.Issuer.Identity}) {
		t.Fatalf("cast differs from internal/mandalatest: verifier identity %s, trusted %v", verifier.IdentityKey(), v.TrustedIssuers)
	}
	if len(v.Cases) < 40 {
		t.Fatalf("%d cases, want at least 40", len(v.Cases))
	}
	ids := map[string]bool{}
	codes := map[string]bool{}
	tokenTopics := map[string]bool{}
	registry, kyc, admissions, empty := 0, 0, 0, 0
	for _, c := range v.Cases {
		if ids[c.ID] {
			t.Fatalf("duplicate case id %s", c.ID)
		}
		ids[c.ID] = true
		switch topic := vectorTopic(c.Topic); {
		case IsTokenTopic(topic):
			tokenTopics[topic] = true
		case topic == MandalaTopic:
			registry++
		case topic == KYCTopic:
			kyc++
		default:
			t.Fatalf("%s: topic %q (file %q) is neither a token topic, tm_mandala nor tm_mandala_kyc", c.ID, topic, c.Topic)
		}
		e := c.Expected
		admits := e.OutputsToAdmit != nil || e.CoinsToRetain != nil
		if admits == (e.Code != "") || (admits && (e.OutputsToAdmit == nil || e.CoinsToRetain == nil)) {
			t.Fatalf("%s: expected must be {code, reason} or {outputsToAdmit, coinsToRetain}: %+v", c.ID, e)
		}
		if admits {
			admissions++
			if len(*e.OutputsToAdmit) == 0 {
				empty++
			}
		} else {
			codes[e.Code] = true
		}
	}
	for _, code := range vectorRefusals {
		if !codes[code] {
			t.Fatalf("no case refuses with %s", code)
		}
	}
	if len(codes) != len(vectorRefusals) {
		t.Fatalf("codes %v outside the catalogue", codes)
	}
	if registry == 0 || kyc == 0 || len(tokenTopics) <= 2 {
		t.Fatalf("topic coverage: %d tm_mandala, %d tm_mandala_kyc, %d token topics", registry, kyc, len(tokenTopics))
	}
	t.Logf("%d cases: %d token-topic cases over %d topics, %d tm_mandala, %d tm_mandala_kyc; %d admissions (%d empty)",
		len(v.Cases), len(v.Cases)-registry-kyc, len(tokenTopics), registry, kyc, admissions, empty)
}

func TestRejectVectorsReplay(t *testing.T) {
	v := loadRejectVectors(t)
	for _, fc := range v.Cases {
		c := replayCase(fc)
		t.Run(c.ID, func(t *testing.T) {
			var repairs []string
			got, err := runVector(t, v, c, c.State.memStore(), &repairs)
			e := c.Expected
			if e.Code != "" {
				var rej *RejectError
				if !errors.As(err, &rej) || rej.Code == "" {
					t.Fatalf("want typed %s %q, got %v (admitted %+v)", e.Code, e.Reason, err, got)
				}
				if string(rej.Code) != e.Code || rej.Reason != e.Reason || rej.Topic != c.Topic {
					t.Fatalf("refusal = {%s %q %s}\nwant      {%s %q %s}", rej.Code, rej.Reason, rej.Topic, e.Code, e.Reason, c.Topic)
				}
				return
			}
			if err != nil {
				t.Fatalf("want {%v %v}, refused: %v", *e.OutputsToAdmit, *e.CoinsToRetain, err)
			}
			if !slices.Equal(got.OutputsToAdmit, *e.OutputsToAdmit) || !slices.Equal(got.CoinsToRetain, *e.CoinsToRetain) {
				t.Fatalf("admitted {%v %v}, want {%v %v}", got.OutputsToAdmit, got.CoinsToRetain, *e.OutputsToAdmit, *e.CoinsToRetain)
			}
		})
	}
}

func TestRejectVectorsJournalEveryAdmittedOutput(t *testing.T) {
	v := loadRejectVectors(t)
	for _, fc := range v.Cases {
		c := replayCase(fc)
		if c.Expected.OutputsToAdmit == nil {
			continue
		}
		t.Run(c.ID, func(t *testing.T) {
			st := c.State.memStore()
			var repairs []string
			if _, err := runVector(t, v, c, st, &repairs); err != nil {
				t.Fatalf("refused: %v", err)
			}
			_, txid, _ := vectorBeef(t, c)
			want := []uint32{}
			if c.Topic != MandalaTopic { // tm_mandala journals nothing: the deploy's own topic does
				want = *c.Expected.OutputsToAdmit
			}
			journaled := []uint32{}
			for _, o := range st.owners {
				if o.Txid == txid.String() {
					journaled = append(journaled, o.OutputIndex)
				}
			}
			if !slices.Equal(journaled, want) {
				t.Fatalf("journaled outputs %v, want %v", journaled, want)
			}
		})
	}
}

func TestRejectVectorsRepairTheMissingOwnerRowInline(t *testing.T) {
	v := loadRejectVectors(t)
	c := replayCase(caseNamed(t, v, "admit-transfer-repairing-the-owner-row"))
	var lost *OwnerRecord
	for i := range c.State.Owners {
		if c.State.Owners[i].Role == "value" {
			lost = &c.State.Owners[i]
			break
		}
	}
	if lost == nil || len(c.State.Tokens) != 0 {
		t.Fatalf("case shape changed: lost=%+v tokens=%+v", lost, c.State.Tokens)
	}
	st := c.State.memStore()
	var repairs []string
	if _, err := runVector(t, v, c, st, &repairs); err != nil {
		t.Fatalf("refused: %v", err)
	}
	if want := []string{fmt.Sprintf("%s.%d", lost.Txid, lost.OutputIndex)}; !slices.Equal(repairs, want) {
		t.Fatalf("repairs = %v, want %v", repairs, want)
	}
	if len(st.tokens) != 1 {
		t.Fatalf("token rows = %+v, want exactly the repaired row", st.tokens)
	}
	r := st.tokens[0]
	if r.Txid != lost.Txid || r.OutputIndex != lost.OutputIndex || r.TokenID != lost.TokenID || r.Amount.Cmp(lost.Amount) != 0 || r.IdentityKey != lost.IdentityKey {
		t.Fatalf("repaired row = %+v, want the journal row %+v", r, *lost)
	}
}

func TestVectorOverridesAreLive(t *testing.T) {
	v := loadRejectVectors(t)
	byID := map[string]rejectCase{}
	for _, c := range v.Cases {
		byID[c.ID] = c
	}
	for id, o := range vectorOverrides {
		c, ok := byID[id]
		if !ok {
			t.Fatalf("override %q names no case", id)
		}
		if strings.TrimSpace(o.Why) == "" {
			t.Fatalf("override %q has no reason", id)
		}
		if reflect.DeepEqual(c.Expected, o.Expected) {
			t.Fatalf("override %q equals the file's expectation", id)
		}
	}
	if vectorTopic("tm_mandala") != "tm_mandala" {
		t.Fatal("registry topic must not be remapped")
	}
}
