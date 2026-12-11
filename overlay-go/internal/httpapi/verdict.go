package httpapi

import (
	"errors"
	"log"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/gofiber/fiber/v2"

	"github.com/sirdeggen/mandala/overlay-go/internal/arcade"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
)

// The wire codes of D §6.3. Every manager code is a mandala.Code; ERR_EVICTED is the host's own (an eviction stamp,
// never a manager refusal).
const (
	CodeConservation = string(mandala.CodeConservation)
	CodeLinkage      = string(mandala.CodeLinkage)
	CodeShape        = string(mandala.CodeShape)
	CodeSatoshis     = string(mandala.CodeSatoshis)
	CodeAuthority    = string(mandala.CodeAuthority)
	CodeInputSpent   = string(mandala.CodeInputSpent)
	CodeUntrusted    = string(mandala.CodeUntrusted)
	CodePaused       = string(mandala.CodePaused)
	CodeFrozen       = string(mandala.CodeFrozen)
	CodeSanctioned   = string(mandala.CodeSanctioned)
	CodeAccess       = string(mandala.CodeAccess)
	CodeMembership   = string(mandala.CodeMembership)
	CodeEvicted      = "ERR_EVICTED"
	CodeUnavailable  = string(mandala.CodeUnavailable)
)

// unknownTopicDescription is the engine's ErrUnknownTopic text; the pre-check appends ": <name>" (V-7).
const unknownTopicDescription = "unknown-topic"

// Verdict is one row of the D §6.3 table. Final marks the codes a persisted refusal may carry; whether a refusal is
// persisted is SubmitVerdict.Persistable's call.
type Verdict struct {
	Code      string
	HTTP      int
	Retryable bool
	Final     bool
}

var (
	verdictShape       = Verdict{CodeShape, fiber.StatusBadRequest, false, true}
	verdictEvicted     = Verdict{CodeEvicted, fiber.StatusGone, false, true}
	verdictUnavailable = Verdict{CodeUnavailable, fiber.StatusServiceUnavailable, true, false}
)

// verdictRows is the typed table: a manager refusal carries its code structurally, and no reason text is ever read.
var verdictRows = map[mandala.Code]Verdict{
	mandala.CodeConservation: {CodeConservation, fiber.StatusBadRequest, false, true},
	mandala.CodeLinkage:      {CodeLinkage, fiber.StatusBadRequest, false, true},
	mandala.CodeShape:        verdictShape,
	mandala.CodeSatoshis:     {CodeSatoshis, fiber.StatusBadRequest, false, true},
	mandala.CodeAuthority:    {CodeAuthority, fiber.StatusBadRequest, false, true},
	mandala.CodeInputSpent:   {CodeInputSpent, fiber.StatusBadRequest, false, true},
	mandala.CodeUntrusted:    {CodeUntrusted, fiber.StatusConflict, true, false},
	mandala.CodePaused:       {CodePaused, fiber.StatusConflict, true, false},
	mandala.CodeFrozen:       {CodeFrozen, fiber.StatusConflict, true, false},
	mandala.CodeSanctioned:   {CodeSanctioned, fiber.StatusConflict, true, false},
	mandala.CodeAccess:       {CodeAccess, fiber.StatusConflict, true, false},
	mandala.CodeMembership:   {CodeMembership, fiber.StatusConflict, true, false},
	mandala.CodeUnavailable:  verdictUnavailable,
}

// VerdictForCode is the D §6.3 row of a manager code.
func VerdictForCode(code mandala.Code) (Verdict, bool) {
	v, ok := verdictRows[code]
	return v, ok
}

// SubmitVerdict is a classified /submit failure: the wire row, the description, the competing spend (ERR_INPUT_SPENT
// only), the refusing topic, whether a manager typed it, and whether the refusal read live state (mandala.RejectError.Live).
type SubmitVerdict struct {
	Verdict     Verdict
	Description string
	SpendTxid   string
	Topic       string
	Typed       bool
	Live        bool
	// Cause is an untyped fault's error, for the server log only: the wire gets Description (S19).
	Cause error
}

// Persistable is A1.3: a refusal becomes the transaction's recorded verdict (for this payload) only when a manager
// typed it with a final code, the refusing topic is tm_mandala or a tm_color_<assetId>, and it is neither ERR_INPUT_SPENT, which is a
// statement about live state that an eviction of the competitor undoes, nor a Live refusal (S11: a child submitted
// before its parent is admitted, a reissue before its freeze, a supply bound), which a later admission can undo.
func (s SubmitVerdict) Persistable() bool {
	return s.Typed && s.Verdict.Final && mandala.AdmissionSchemeOf(s.Topic) != mandala.SchemeNone && s.Verdict.Code != CodeInputSpent && !s.Live
}

// VerdictForSubmitError classifies an engine.Submit error. A typed manager refusal answers its row; an untyped one, or
// a code outside the table, answers 400 ERR_SHAPE untyped (never persisted); the engine's unknown-topic answers 400
// ERR_SHAPE untyped (TT §9); every other error is 503 ERR_UNAVAILABLE (retryable, as it always was), with the error kept
// in Cause for the log. The description names the class: an Arcade rejection with Arcade's code and text, an
// outcome-unknown broadcast, an invalid BEEF, an SPV or script failure (the go-sdk text, which describes the client's
// own transaction), an engine input error; only a store or driver fault gets the generic text (S19).
func VerdictForSubmitError(err error) SubmitVerdict {
	var rej *mandala.RejectError
	if errors.As(err, &rej) {
		if v, ok := VerdictForCode(rej.Code); ok {
			return SubmitVerdict{Verdict: v, Description: rej.Reason, SpendTxid: rej.SpendTxid, Topic: rej.Topic, Typed: true, Live: rej.Live}
		}
		return SubmitVerdict{Verdict: verdictShape, Description: rej.Reason, Topic: rej.Topic}
	}
	if errors.Is(err, engine.ErrUnknownTopic) {
		return SubmitVerdict{Verdict: verdictShape, Description: unknownTopicDescription}
	}
	return SubmitVerdict{Verdict: verdictUnavailable, Description: faultDescription(err), Cause: err}
}

// genericFaultDescription is the only text a store or driver fault gets (S19).
const genericFaultDescription = "service unavailable; retry"

// faultDescription is the wire description of an untyped /submit error.
func faultDescription(err error) string {
	var bf *transaction.BroadcastFailure
	if errors.As(err, &bf) {
		if bf.Code == arcade.CodeOutcomeUnknown {
			return "transaction broadcast outcome unknown; retry the same transaction"
		}
		return "transaction broadcast rejected: " + bf.Code + ": " + bf.Description
	}
	switch {
	case errors.Is(err, engine.ErrInvalidBeef):
		return "invalid BEEF"
	case errors.Is(err, engine.ErrInvalidTransaction):
		return "transaction failed SPV verification"
	case errors.Is(err, spv.ErrScriptVerificationFailed), errors.Is(err, spv.ErrInvalidMerklePath),
		errors.Is(err, spv.ErrMissingSourceTransaction), errors.Is(err, spv.ErrFeeTooLow):
		return err.Error() // go-sdk's text about the submitted transaction, no server state
	}
	for _, sentinel := range []error{engine.ErrMissingInput, engine.ErrMissingOutput, engine.ErrInputSpent,
		engine.ErrMissingDependencyTx, engine.ErrMissingBeef} {
		if errors.Is(err, sentinel) {
			return sentinel.Error()
		}
	}
	return genericFaultDescription
}

// logCause logs a 5xx's cause server-side and returns the stable description the client gets instead (S19: a 5xx
// never carries driver or engine text).
func logCause(c *fiber.Ctx, description string, err error) string {
	log.Printf("httpapi: %s %s: %s: %v", c.Method(), c.Path(), description, err)
	return description
}

// verdictResponse writes the D §6.3 error body {status, code, retryable, description, message, spendTxid?}.
func verdictResponse(c *fiber.Ctx, v Verdict, description, spendTxid string) error {
	body := fiber.Map{
		"status":      "error",
		"code":        v.Code,
		"retryable":   v.Retryable,
		"description": description,
		"message":     description,
	}
	if spendTxid != "" {
		body["spendTxid"] = spendTxid
	}
	return c.Status(v.HTTP).JSON(body)
}
