package httpapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/gofiber/fiber/v2"

	"github.com/sirdeggen/mandala/overlay-go/internal/arcade"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
	"github.com/sirdeggen/mandala/overlay-go/internal/wiring"
)

// Submitter is the slice of *engine.Engine POST /submit needs: Submit, and HasTopicManager for the unknown-topic
// pre-check (G6, A1.3).
type Submitter interface {
	Submit(ctx context.Context, taggedBEEF overlay.TaggedBEEF, mode engine.SumbitMode, onSteakReady engine.OnSteakReady) (overlay.Steak, error)
	HasTopicManager(name string) bool
}

var _ Submitter = (*engine.Engine)(nil)

// AdmissionRecorder is the per-txid admission record (A1.2): provisional and final writes, refusals.
type AdmissionRecorder interface {
	GetAdmission(ctx context.Context, txid string) (*mandala.AdmissionRecord, error)
	RecordAdmission(ctx context.Context, rec mandala.AdmissionRecord) error
	MarkRefused(ctx context.Context, r mandala.Refusal) error
}

var _ AdmissionRecorder = (*mandala.Store)(nil)

// AppliedAdmissionProof maps every topic with an engine applied record for txid to the vouts it holds for it.
type AppliedAdmissionProof func(ctx context.Context, txid string) (map[string][]uint32, error)

// PrepareSubmitCompensation snapshots a submit's inputs before Engine.Submit (the restore snapshot the record keeps)
// and returns the compensation run only on a broadcast failure (wiring.prepareSubmitCompensation).
type PrepareSubmitCompensation func(ctx context.Context, beef []byte, topics []string) (compensate func(ctx context.Context, fence func() bool) error, restore *mandala.RestoreSnapshot, err error)

// submitDeps are POST /submit's collaborators: the engine, broadcast-failure compensation, and the admission
// signer, record, and applied proof. The maintenance gate and the deploy hook are /submit middleware
// (WithSubmitGate, WithDeployHook).
type submitDeps struct {
	submitter Submitter
	prepare   PrepareSubmitCompensation
	signer    mandala.AdmissionSigner
	recorder  AdmissionRecorder
	proof     AppliedAdmissionProof
	discover  TokenDiscovery // nil: an unhosted topic is final
}

// The phases of a submit that holds its gate slot, each on a fixed budget detached from the request deadline (which
// bounds only the wait for the slot). Their sum stays under maintenance.DefaultDrainTimeout, so a refold or eviction
// waiting for the slot never gives up with BusyError because of one slow submit (pinned by a test):
//   - preEngineBudget: the known-verdict reads, the deploy precheck and registration, the snapshot, the provisional
//     record. Reads and single writes only; nothing to unwind if it is cut.
//   - arcade.EngineBudget: Engine.Submit, sized from the client timeouts it covers (header lookups, the broadcast,
//     the commit margin), so no deadline cuts mark-spent, broadcast and commit in the middle.
//   - postEngineBudget: the compensation or the refusal write, the proof re-read and the final record.
const (
	preEngineBudget  = 8 * time.Second
	postEngineBudget = 8 * time.Second
)

// phaseContext is a context detached from the request's deadline (values kept: the off-chain values) with a fresh
// budget of its own.
func phaseContext(ctx context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), budget)
}

// enginePhaseContext is phaseContext on arcade.EngineBudget that also ends with the writer tenure the request was
// admitted under: the request's own deadline never cuts the engine, the end of the tenure does (a writer that lost the
// lease stops writing).
func enginePhaseContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ectx, cancel := phaseContext(ctx, arcade.EngineBudget)
	t, ok := ctx.Value(tenureKey{}).(WriterTenure)
	if !ok || t == nil {
		return ectx, cancel
	}
	stop := make(chan struct{})
	go func() {
		select {
		case <-t.Done():
			cancel()
		case <-stop:
		case <-ectx.Done():
		}
	}()
	var once sync.Once
	return ectx, func() {
		once.Do(func() { close(stop) })
		cancel()
	}
}

// checkScriptRules is step 5's rule check (a variable so a test can reach the non-rule error branch).
var checkScriptRules = wiring.CheckChronicleSighashRule

// registerSubmitRoutes mounts POST /submit. before runs in order ahead of the core handler: the maintenance gate
// (step 0), then the host rules (steps 2a and 2b), when newServer configured them. They are route handlers, so they
// run only for the path Fiber matches to POST /submit.
func registerSubmitRoutes(f *fiber.App, d submitDeps, before ...fiber.Handler) {
	handlers := make([]fiber.Handler, 0, len(before)+1)
	handlers = append(handlers, before...)
	handlers = append(handlers, submitHandler(d))
	f.Post("/submit", handlers...)
}

// submitHandler is POST /submit on v3 (steps numbered as in the plan's Task 20 order).
func submitHandler(d submitDeps) fiber.Handler {
	return func(c *fiber.Ctx) error {
		// 1. X-Topics, deduplicated (G17).
		topics, problem := parseTopicsHeader(c.Get("X-Topics"))
		if problem != "" {
			return verdictResponse(c, verdictShape, problem, "")
		}
		// 2. Framing, payload identity, the raw envelope on ctx for the managers (never decoded here), the txid.
		beef, offChain, problem := splitSubmitBody(c.Body(), c.Get("x-includes-off-chain-values") == "true")
		if problem != "" {
			return verdictResponse(c, verdictShape, problem, "")
		}
		payloadHash := mandala.PayloadHashHex(offChain)
		ctx := mandala.WithOffChainValues(c.UserContext(), offChain)
		txid, txidErr := txidFromBeef(beef)

		// 3. Every named topic must be hosted before anything is read or written (G6, A1.3). A token topic not hosted
		// yet is looked up in Mongo once (a deploy the previous writer admitted since this replica's last topic poll).
		// A fault in that look-up is a retryable 503.
		for _, topic := range topics {
			if d.submitter.HasTopicManager(topic) {
				continue
			}
			found, err := d.discovered(ctx, topic)
			if err != nil {
				log.Printf("submit: token topic re-check of %s failed: %v", topic, err)
				return verdictResponse(c, verdictUnavailable, "topic "+topic+" could not be looked up; retry", "")
			}
			if !found {
				return verdictResponse(c, verdictShape, unknownTopicDescription+": "+topic, "")
			}
		}

		// 4. What this node already knows (D-8): eviction, a refusal for this payload, a full replay.
		sigmaSubmit := txidErr == nil && namesSigmaTopic(topics)
		var known knownState
		if sigmaSubmit {
			handled, k, err := serveKnownVerdict(c, ctx, d, txid, payloadHash, topics)
			if handled {
				return err
			}
			known = k
		}

		// 5. Script-rules parity with TS; never persisted.
		if cerr := checkScriptRules(beef); cerr != nil {
			// The rule's own refusal text is fixed and says what to fix; anything else (a recovered interpreter
			// panic) is logged, not echoed.
			var chronicle *wiring.ChronicleSighashError
			if !errors.As(cerr, &chronicle) {
				return verdictResponse(c, verdictUnavailable, logCause(c, "script rules check failed", cerr), "")
			}
			return verdictResponse(c, verdictUnavailable, cerr.Error(), "")
		}

		// 6. Snapshot before the engine can mark anything spent.
		var compensate func(context.Context, func() bool) error
		var restore *mandala.RestoreSnapshot
		if d.prepare != nil {
			var err error
			if compensate, restore, err = d.prepare(ctx, beef, topics); err != nil {
				return verdictResponse(c, verdictUnavailable, logCause(c, "broadcast-failure compensation unavailable", err), "")
			}
		}

		// 7. The provisional record: durable before anything below can mutate state.
		if d.recorder != nil && sigmaSubmit {
			if err := d.recorder.RecordAdmission(ctx, mandala.AdmissionRecord{Txid: txid, Topics: topics, Restore: restore, Pending: true}); err != nil {
				log.Printf("submit: provisional admission record write for %s failed: %v", txid, err)
				return verdictResponse(c, verdictUnavailable, "provisional admission record write failed", "")
			}
		}

		// 8. The engine, only while the writer tenure that admitted the request still holds (the fence re-check). It
		// runs on arcade.EngineBudget, detached from the request's deadline, so no deadline cuts mark-spent, broadcast
		// and commit in the middle; the end of the tenure still cancels it (enginePhaseContext). Steps 9 and 10 get
		// postEngineBudget after it, so a slow engine call never leaves the compensation or the final record write an
		// expired context. The tenure travels as a ctx value, so the fence still reads it on the detached contexts.
		if !writerFenceHolds(ctx) {
			return notWriter(c)
		}
		ectx, cancelEngine := enginePhaseContext(ctx)
		steak, err := d.submitter.Submit(ectx, overlay.TaggedBEEF{Beef: beef, Topics: topics, OffChainValues: offChain}, engine.SubmitModeCurrent, nil)
		cancelEngine()
		ctx, cancelAfter := phaseContext(ctx, postEngineBudget)
		defer cancelAfter()

		// 9. A refusal or a fault. Only a definite broadcast failure (Arcade refused it, or the request never left)
		// is compensated. An outcome-unknown one (timeout, dropped connection, Arcade 5xx) may be on its way to the
		// chain: its inputs stay marked spent by it and the provisional record stays pending, and a resubmit of the
		// same bytes (the spend mark accepts its own spender) or Arcade's callback settles it. The compensation gets
		// the fence and, once the tenure has ended, hands itself to the next writer instead of writing. A refusal is
		// persisted only while the fence holds (a retry on the next writer reproduces it).
		if err != nil {
			fence := func() bool { return writerFenceHolds(ctx) }
			if compensate != nil && arcade.IsDefiniteBroadcastFailure(err) {
				if cerr := compensate(ctx, fence); cerr != nil {
					log.Printf("submit: broadcast-failure compensation not run here: submit=%v compensation=%v", err, cerr)
				}
			}
			sv := VerdictForSubmitError(err)
			if sv.Cause != nil {
				log.Printf("submit: %s failed: %v", txid, sv.Cause)
				if txidErr != nil && !arcade.IsBroadcastFailureErr(err) {
					// The engine parses the same bytes first: the client's own BEEF, not a server fault.
					sv.Description = "invalid BEEF: " + txidErr.Error()
				}
			}
			if sv.Persistable() && d.recorder != nil && txidErr == nil && fence() {
				if perr := d.recorder.MarkRefused(ctx, mandala.Refusal{
					Txid: txid, Code: sv.Verdict.Code, Description: sv.Description, SpendTxid: sv.SpendTxid, PayloadHash: payloadHash, Topic: sv.Topic,
				}); perr != nil {
					log.Printf("submit: persisting final verdict %s for %s failed: %v", sv.Verdict.Code, txid, perr)
				}
			}
			return verdictResponse(c, sv.Verdict, sv.Description, sv.SpendTxid)
		}

		// 10. Admitted: σI per σ-topic entry, finalized before the 200. A σ-topic entry that came back empty although
		// step 4's proof did not cover the topic may be a dupe-gate hit: a concurrent submit of this txid committed
		// between step 4 and the engine's check (F/gos-engine §5 row 5a, check-then-act; row 11f, the applied record is
		// its last write, so its outputs are stored). Re-read the proof once and answer such a topic like the known
		// path (D-20).
		if txidErr == nil && d.proof != nil && emptyUncoveredSigmaEntry(steak, known) {
			proof, err := d.proof(ctx, txid)
			if err != nil {
				return verdictResponse(c, verdictUnavailable, logCause(c, "applied-transaction lookup failed", err), "")
			}
			known.proof = proof
		}
		entries, admissions, ident := admittedEntries(steak, known, d.signer, txid, txidErr == nil)
		if d.recorder != nil && txidErr == nil && len(admissions) > 0 {
			finalRestore := restore
			if sigmaSubmit {
				finalRestore = nil // step 7's provisional write made it durable; re-merging costs the store a read
			}
			if err := d.recorder.RecordAdmission(ctx, mandala.AdmissionRecord{
				Txid: txid, Topics: topics, Admissions: admissions, AdmissionIdentityKey: ident, Restore: finalRestore,
			}); err != nil {
				log.Printf("submit: admission record write for %s failed: %v", txid, err)
				return verdictResponse(c, verdictUnavailable, "admission record write failed", "")
			}
		}
		return c.Status(fiber.StatusOK).JSON(entries)
	}
}

// discovered reports whether topic is a token topic Discover found in Mongo and registered (an error: the look-up
// failed).
func (d submitDeps) discovered(ctx context.Context, topic string) (bool, error) {
	id, ok := mandala.TokenIDOfTopic(topic)
	if !ok || d.discover == nil {
		return false, nil
	}
	found, err := d.discover(ctx, id)
	if err != nil || !found {
		return false, err
	}
	return d.submitter.HasTopicManager(topic), nil
}

// parseTopicsHeader reads X-Topics as a JSON array of strings and deduplicates it, keeping first positions.
func parseTopicsHeader(header string) ([]string, string) {
	if header == "" {
		return nil, "X-Topics header is required"
	}
	var topics []string
	if err := json.Unmarshal([]byte(header), &topics); err != nil {
		return nil, "X-Topics header must be a JSON array of strings"
	}
	return dedupeTopics(topics), ""
}

// dedupeTopics keeps each topic's first position (G17: the legacy engine runs a repeated topic twice).
func dedupeTopics(topics []string) []string {
	out := make([]string, 0, len(topics))
	seen := make(map[string]bool, len(topics))
	for _, t := range topics {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// splitSubmitBody splits a body framed as CompactSize(len(beef)) || beef || offChain; unframed, the whole body is beef.
func splitSubmitBody(body []byte, framed bool) ([]byte, []byte, string) {
	if !framed {
		return body, nil, ""
	}
	r := bytes.NewReader(body)
	beefLen, err := readVarInt(r)
	if err != nil {
		return nil, nil, "invalid off-chain values framing: " + err.Error()
	}
	consumed := len(body) - r.Len()
	if beefLen > uint64(len(body)-consumed) {
		return nil, nil, "invalid off-chain values framing: beef length exceeds body"
	}
	return body[consumed : consumed+int(beefLen)], body[consumed+int(beefLen):], ""
}

func namesSigmaTopic(topics []string) bool {
	for _, t := range topics {
		if mandala.AdmissionSchemeOf(t) != mandala.SchemeNone {
			return true
		}
	}
	return false
}

// knownState is what this node knew about a σ-submit's txid before Submit: its admission record and the engine's
// applied proof (topic -> admitted vouts).
type knownState struct {
	record *mandala.AdmissionRecord
	proof  map[string][]uint32
}

// applied reports whether the engine holds an applied record for topic (its dupe gate will skip that topic).
func (k knownState) applied(topic string) bool {
	_, ok := k.proof[topic]
	return ok
}

// appliedOutputs is an applied topic's admitted set: the record's own entry first, else the engine's stored outputs.
func (k knownState) appliedOutputs(topic string) []uint32 {
	if k.record != nil {
		if a, ok := k.record.Admissions[topic]; ok && len(a.OutputsToAdmit) > 0 {
			return mandala.CanonicalOutputs(a.OutputsToAdmit)
		}
	}
	return mandala.CanonicalOutputs(k.proof[topic])
}

// recorded reports whether the record already holds a signed admission for topic.
func (k knownState) recorded(topic string) bool {
	if k.record == nil {
		return false
	}
	a, ok := k.record.Admissions[topic]
	return ok && a.AdmissionSignature != "" && len(a.OutputsToAdmit) > 0
}

// serveKnownVerdict answers from state alone and reports whether it did. An eviction is 410 forever; a refusal answers
// only the payload that earned it; and a 200 replay needs an engine applied record for EVERY named topic (D-8) — a
// record alone, or a proof covering only some topics, falls through to Submit, whose per-topic dupe gate skips the
// applied topics and runs the rest. The replay writes nothing but the record entries it lacks.
func serveKnownVerdict(c *fiber.Ctx, ctx context.Context, d submitDeps, txid, payloadHash string, topics []string) (bool, knownState, error) {
	var k knownState
	if d.recorder != nil {
		record, err := d.recorder.GetAdmission(ctx, txid)
		if err != nil {
			return true, k, verdictResponse(c, verdictUnavailable, logCause(c, "admission record lookup failed", err), "")
		}
		if record != nil {
			if record.EvictedAt != "" {
				return true, k, verdictResponse(c, verdictEvicted, evictedDescription(txid), "")
			}
			if record.ReplayableRefusal(payloadHash) {
				return true, k, verdictResponse(c,
					Verdict{Code: record.RefusedCode, HTTP: fiber.StatusBadRequest, Retryable: false, Final: true},
					record.RefusedDescription, record.RefusedSpendTxid)
			}
		}
		k.record = record
	}
	if d.proof != nil {
		proof, err := d.proof(ctx, txid)
		if err != nil {
			return true, k, verdictResponse(c, verdictUnavailable, logCause(c, "applied-transaction lookup failed", err), "")
		}
		k.proof = proof
	}
	for _, topic := range topics {
		if !k.applied(topic) {
			return false, k, nil
		}
	}

	body := make(map[string]wireAdmittance, len(topics))
	finalize := map[string]mandala.TopicAdmission{}
	ident := ""
	for _, topic := range topics {
		outs := k.appliedOutputs(topic)
		w := wireAdmittance{OutputsToAdmit: nonNilUint32(outs), CoinsToRetain: []uint32{}}
		if mandala.AdmissionSchemeOf(topic) != mandala.SchemeNone && len(outs) > 0 {
			if sig, key := signAdmission(d.signer, topic, txid, outs); sig != "" {
				w.AdmissionSignature, w.AdmissionIdentityKey = sig, key
				ident = key
				if !k.recorded(topic) {
					finalize[topic] = mandala.TopicAdmission{OutputsToAdmit: outs, AdmissionSignature: sig}
				}
			}
		}
		body[topic] = w
	}
	if d.recorder != nil && len(finalize) > 0 {
		if err := d.recorder.RecordAdmission(ctx, mandala.AdmissionRecord{Txid: txid, Topics: topics, Admissions: finalize, AdmissionIdentityKey: ident}); err != nil {
			log.Printf("submit: finalizing the admission record of %s from the applied proof failed: %v", txid, err)
			return true, k, verdictResponse(c, verdictUnavailable, "admission record write failed", "")
		}
	}
	return true, k, c.Status(fiber.StatusOK).JSON(body)
}

// emptyUncoveredSigmaEntry reports a σ-topic STEAK entry with no outputs for a topic step 4's proof did not cover: the
// shape a dupe-gate hit leaves when a concurrent submit of the txid committed after step 4 (D-20).
func emptyUncoveredSigmaEntry(steak overlay.Steak, known knownState) bool {
	for topic, ai := range steak {
		if mandala.AdmissionSchemeOf(topic) != mandala.SchemeNone && (ai == nil || len(ai.OutputsToAdmit) == 0) && !known.applied(topic) {
			return true
		}
	}
	return false
}

// admittedEntries turns the STEAK into wire entries. A σ-topic the engine skipped as applied (in known.proof, entry
// empty) answers its recorded or stored outputs; every σ-topic entry with outputs is signed by its topic scheme (attested v1 / v3) and
// returned in the finalize map. KYC entries are never signed.
func admittedEntries(steak overlay.Steak, known knownState, signer mandala.AdmissionSigner, txid string, txidOK bool) (map[string]wireAdmittance, map[string]mandala.TopicAdmission, string) {
	entries := make(map[string]wireAdmittance, len(steak))
	admissions := map[string]mandala.TopicAdmission{}
	ident := ""
	for topic, ai := range steak {
		if ai == nil {
			ai = &overlay.AdmittanceInstructions{}
		}
		w := wireAdmittance{
			OutputsToAdmit: nonNilUint32(ai.OutputsToAdmit),
			CoinsToRetain:  nonNilUint32(ai.CoinsToRetain),
			CoinsRemoved:   ai.CoinsRemoved,
		}
		outs := mandala.CanonicalOutputs(ai.OutputsToAdmit)
		if len(outs) == 0 && known.applied(topic) {
			outs = known.appliedOutputs(topic)
			w.OutputsToAdmit = nonNilUint32(outs)
		}
		if txidOK && mandala.AdmissionSchemeOf(topic) != mandala.SchemeNone && len(outs) > 0 {
			if sig, key := signAdmission(signer, topic, txid, outs); sig != "" {
				w.AdmissionSignature, w.AdmissionIdentityKey = sig, key
				admissions[topic] = mandala.TopicAdmission{OutputsToAdmit: outs, AdmissionSignature: sig}
				ident = key
			}
		}
		entries[topic] = w
	}
	return entries, admissions, ident
}

// evictedDescription is the one sentence both engines return for an evicted txid (byte-identical with TS).
func evictedDescription(txid string) string {
	return fmt.Sprintf("transaction %s was admitted and later evicted; its inputs are spendable again", txid)
}

// signAdmission signs (topic, txid, outputs) by the topic's scheme (mandala.ECAdmissionSigner). Best-effort: a
// failure logs and drops the fields.
func signAdmission(signer mandala.AdmissionSigner, topic, txid string, outputs []uint32) (sig, ident string) {
	if signer == nil || len(outputs) == 0 {
		return "", ""
	}
	s, k, err := signer.SignAdmission(topic, txid, outputs)
	if err != nil {
		log.Printf("submit: admission signature for %s on %s failed: %v", txid, topic, err)
		return "", ""
	}
	return s, k
}

func errorResponse(c *fiber.Ctx, status int, message string) error {
	return c.Status(status).JSON(fiber.Map{"status": "error", "message": message})
}

// wireAdmittance is the TS AdmittanceInstructions wire shape: camelCase keys, arrays never null.
type wireAdmittance struct {
	OutputsToAdmit       []uint32 `json:"outputsToAdmit"`
	CoinsToRetain        []uint32 `json:"coinsToRetain"`
	CoinsRemoved         []uint32 `json:"coinsRemoved,omitempty"`
	AdmissionSignature   string   `json:"admissionSignature,omitempty"`
	AdmissionIdentityKey string   `json:"admissionIdentityKey,omitempty"`
}

func txidFromBeef(beef []byte) (string, error) {
	_, tx, txid, err := transaction.ParseBeef(beef)
	if err != nil {
		return "", err
	}
	if txid != nil {
		return txid.String(), nil
	}
	if tx != nil {
		return tx.TxID().String(), nil
	}
	return "", fmt.Errorf("txid not in beef")
}

func nonNilUint32(s []uint32) []uint32 {
	if s == nil {
		return []uint32{}
	}
	return s
}

// errNonCanonicalVarInt is a CompactSize written wider than its value needs; TS refuses it, so Go does too.
var errNonCanonicalVarInt = errors.New("non-canonical varInt")

// readVarInt reads a canonical Bitcoin CompactSize (little-endian) from r.
func readVarInt(r *bytes.Reader) (uint64, error) {
	first, err := r.ReadByte()
	if err != nil {
		return 0, err
	}
	switch first {
	case 0xfd:
		var v uint16
		if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
			return 0, err
		}
		if v < 0xfd {
			return 0, errNonCanonicalVarInt
		}
		return uint64(v), nil
	case 0xfe:
		var v uint32
		if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
			return 0, err
		}
		if v <= 0xffff {
			return 0, errNonCanonicalVarInt
		}
		return uint64(v), nil
	case 0xff:
		var v uint64
		if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
			return 0, err
		}
		if v <= 0xffffffff {
			return 0, errNonCanonicalVarInt
		}
		return v, nil
	default:
		return uint64(first), nil
	}
}

// ---- /submit host rules (Task 23: TT §6.2.2 with V-1 and V-2) and the maintenance gate (step 0) ----------------

// TokenRegistrar is the deploy hook's registrar.
type TokenRegistrar interface {
	Ensure(tokenID string) (bool, error) // *wiring.TokenTopics
}

var _ TokenRegistrar = (*wiring.TokenTopics)(nil)

// DeployPrecheck is App.Registry.IdentifyAdmissibleOutputs(ctx, beef, txid, nil): tm_mandala's own rules for
// <txid>_0 as a dry run (no journal, no spend guard, no previous coins). ctx must carry the off-chain values.
type DeployPrecheck func(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash) (overlay.AdmittanceInstructions, error)

// SubmitGate is the shared side of the per-topic maintenance locks: Enter holds every named topic shared.
type SubmitGate interface {
	Enter(ctx context.Context, topics []string) (release func(), err error) // *wiring.SubmitGate
}

var _ SubmitGate = (*wiring.SubmitGate)(nil)

// registryPrecheck adapts the tm_mandala manager to DeployPrecheck. A deploy spends no token coin, so the dry run
// gets no previous coins.
func registryPrecheck(r *mandala.TokenRegistryTopicManager) DeployPrecheck {
	return func(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash) (overlay.AdmittanceInstructions, error) {
		return r.IdentifyAdmissibleOutputs(ctx, beef, txid, nil)
	}
}

// hostRuleVerdict reads a row Task 20's verdict table must hold. A missing row (a programming error, pinned by
// TestHostRuleVerdictRowsExist) degrades to a retryable 503 rather than a panic in the request path.
func hostRuleVerdict(code mandala.Code) Verdict {
	if v, ok := VerdictForCode(code); ok {
		return v
	}
	return Verdict{Code: string(code), HTTP: fiber.StatusServiceUnavailable, Retryable: true}
}

// submitGateMiddleware is /submit step 0: a shared slot on every topic X-Topics names, for the whole request (host
// rules, known-verdict path, Submit and finalize). An eviction or an owner-index step takes its token's topic
// exclusively, so it never runs beside a submit naming that topic, and a waiting one holds back new submits on that
// topic only (finding P1). An X-Topics the core would refuse takes nothing: the core answers it without touching state.
// Lock order (maintenance.Locks): these slots are taken BEFORE the registrar mutex (Ensure, in
// submitHostRulesMiddleware) and released after it; Ensure never waits on a lock; the locks are not re-entrant.
// It is a handler of POST /submit, so a path that route does not match (a prefix such as /submitX) takes no slot.
func submitGateMiddleware(g SubmitGate) fiber.Handler {
	return func(c *fiber.Ctx) error {
		topics, ok := hostRuleTopics(c.Get("X-Topics"))
		if !ok {
			return c.Next()
		}
		release, err := g.Enter(c.UserContext(), dedupeTopics(topics))
		if err != nil {
			return verdictResponse(c, hostRuleVerdict(mandala.CodeUnavailable), logCause(c, "maintenance gate unavailable", err), "")
		}
		defer release()
		// The slot is held: from here the request deadline no longer applies, the phase budgets do.
		ctx, cancel := phaseContext(c.UserContext(), preEngineBudget)
		defer cancel()
		c.SetUserContext(ctx)
		return c.Next()
	}
}

// hostRules are the deploy hook's dependencies.
type hostRules struct {
	submitter Submitter
	registrar TokenRegistrar
	precheck  DeployPrecheck
	rec       AdmissionRecorder // nil: a precheck refusal is answered but not persisted
}

// submitHostRulesMiddleware runs /submit steps 2a and 2b for submits that name tm_mandala. It re-reads X-Topics,
// the CompactSize framing and the BEEF itself and hands every malformed request to the core handler (c.Next), so
// Task 20's steps 1-2 keep their answers and the wire order is 1-2 → 2a → 2b → 3-10. It is a handler of POST
// /submit, so a path that route does not match (a prefix such as /submitX) is never seen here.
func submitHostRulesMiddleware(h hostRules) fiber.Handler {
	return func(c *fiber.Ctx) error {
		topics, ok := hostRuleTopics(c.Get("X-Topics"))
		if !ok || !slices.Contains(topics, mandala.MandalaTopic) {
			return c.Next()
		}
		beef, offChain, ok := hostRuleSplitBody(c)
		if !ok {
			return c.Next()
		}
		parsed, txHash, err := hostRuleParseBeef(beef)
		if err != nil {
			return c.Next() // txidErr != nil: neither rule applies
		}
		txid := txHash.String()

		// 2a. Pairing (V-1). A deploy names tm_mandala AND tm_color_<own txid>_0 (TT T5, contract §0). Anything else
		// naming tm_mandala is either a deploy whose coin would never enter its own topic (unissuable token, permanent
		// registry record) or a token tx whose tm_mandala entry retains no coin and deletes the registry's engine doc
		// (G8, G16). txid is a chainhash string, so own is never "".
		own := mandala.TokenTopicOfTxid(txid)
		if own == "" || !slices.Contains(topics, own) {
			return verdictResponse(c, hostRuleVerdict(mandala.CodeShape),
				"X-Topics naming tm_mandala must also name tm_color_"+txid+"_0", "")
		}

		// 2b. Deploy hook (V-2): register tm_color_<txid>_0 only after tm_mandala's own rules (trusted issuer,
		// deploySig, shape) admit vout 0, so junk deploys cannot grow the topic set or the lookup fan-out (G18).
		tokenID, ok := mandala.DeployTokenOf(topics, txid)
		if !ok || h.submitter.HasTopicManager(own) {
			return c.Next()
		}
		ctx := mandala.WithOffChainValues(c.UserContext(), offChain)
		admit, err := h.precheck(ctx, parsed, txHash)
		if err != nil {
			sv := VerdictForSubmitError(err)
			if sv.Cause != nil {
				log.Printf("submit: registry precheck of %s failed: %v", txid, sv.Cause)
			}
			if sv.Persistable() && h.rec != nil {
				if perr := h.rec.MarkRefused(ctx, mandala.Refusal{
					Txid:        txid,
					Code:        sv.Verdict.Code,
					Description: sv.Description,
					SpendTxid:   sv.SpendTxid,
					PayloadHash: mandala.PayloadHashHex(offChain),
					Topic:       sv.Topic,
				}); perr != nil {
					log.Printf("submit: persisting the registry verdict %s for %s failed: %v", sv.Verdict.Code, txid, perr)
				}
			}
			return verdictResponse(c, sv.Verdict, sv.Description, sv.SpendTxid)
		}
		if !slices.Equal(admit.OutputsToAdmit, []uint32{0}) {
			return c.Next() // no deploy at vout 0: the step-3 pre-check answers unknown-topic: tm_color_<txid>_0
		}
		// Shared gate slot held (step 0) → registrar mutex (inside Ensure). A false result (allowlisted out) falls
		// through to the pre-check, which answers 400 unknown-topic: tm_color_<txid>_0 and writes nothing.
		if _, err := h.registrar.Ensure(tokenID); err != nil {
			return verdictResponse(c, hostRuleVerdict(mandala.CodeUnavailable), logCause(c, "token topic registration failed", err), "")
		}
		return c.Next()
	}
}

// hostRuleTopics parses X-Topics through parseTopicsHeader (step 1). ok is false when that helper would refuse
// the header, so steps 2a and 2b never see a topic list step 1 would reject.
func hostRuleTopics(header string) ([]string, bool) {
	topics, problem := parseTopicsHeader(header)
	return topics, problem == ""
}

// hostRuleSplitBody splits the body through splitSubmitBody (step 2). ok is false when that helper would refuse
// the framing, so steps 2a and 2b never see a body step 2 would reject.
func hostRuleSplitBody(c *fiber.Ctx) (beef, offChain []byte, ok bool) {
	var problem string
	beef, offChain, problem = splitSubmitBody(c.Body(), c.Get("x-includes-off-chain-values") == "true")
	return beef, offChain, problem == ""
}

// hostRuleParseBeef is the core's txid derivation (transaction.ParseBeef: the atomic subject, else the parsed tx).
func hostRuleParseBeef(beef []byte) (*transaction.Beef, *chainhash.Hash, error) {
	b, tx, txid, err := transaction.ParseBeef(beef)
	if err != nil {
		return nil, nil, err
	}
	if txid == nil && tx != nil {
		txid = tx.TxID()
	}
	if b == nil || txid == nil {
		return nil, nil, errors.New("txid not in beef")
	}
	return b, txid, nil
}
