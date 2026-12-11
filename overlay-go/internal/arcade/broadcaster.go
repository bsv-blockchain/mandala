// Package arcade is the Go mirror of @bsv/overlay-express's ArcadeProvider
// and ChaintracksProvider (Task 16): a transaction.Broadcaster that posts to
// an Arcade-compatible /tx endpoint and a chaintracker.ChainTracker that
// reads headers from a go-chaintracks-compatible service, both reachable at
// the same Arcade deployment by default.
package arcade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// DefaultBroadcastTimeout bounds one POST /tx when NewBroadcaster builds its own client. The engine calls Broadcast
// without a context (go-overlay-services v1.3.7 broadcastIfNeeded), so this is the only bound on a hung Arcade: without
// it the submit pins its maintenance-gate slot and the next exclusive section fails with BusyError (S10). Arcade
// answers POST /tx once it has validated and queued the transaction, normally well under a second.
const DefaultBroadcastTimeout = 20 * time.Second

// CommitMargin is the part of a submit's engine budget left for its Mongo writes: the mark-spent before the broadcast
// and the commit after it.
const CommitMargin = 10 * time.Second

// SubmitReserve is what must remain of a submit's engine budget when verification ends: the broadcast and the writes
// around it. Chaintracks never lets a header lookup run into it (ErrSubmitBudget).
const SubmitReserve = DefaultBroadcastTimeout + CommitMargin

// EngineBudget is the deadline /submit gives Engine.Submit: verification (header lookups, at most
// DefaultChaintracksTimeout in total under the reserve rule) plus SubmitReserve. A deadline shorter than the engine's
// worst case would cut mark-spent, broadcast and commit in the middle.
const EngineBudget = DefaultChaintracksTimeout + SubmitReserve

// CodeOutcomeUnknown is the BroadcastFailure code of a broadcast whose outcome is unknown: the request was sent (or
// may have been) and no answer from Arcade itself says what happened, so the transaction may be on its way to the
// chain. Arcade's callback or a resubmit of the same bytes settles it; /submit does not unmark its inputs.
const CodeOutcomeUnknown = "OUTCOME_UNKNOWN"

// IsDefiniteBroadcastFailure reports a broadcast failure whose outcome is known: Arcade refused the transaction
// (a 4xx, or a terminal txStatus) or the request never left. Only these may be compensated (inputs unmarked).
func IsDefiniteBroadcastFailure(err error) bool {
	var failure *transaction.BroadcastFailure
	return errors.As(err, &failure) && failure.Code != CodeOutcomeUnknown
}

// outcomeUnknown is the failure for a sent request without an answer from Arcade (a timeout, a dropped connection, a
// 5xx from Arcade or a gateway in front of it).
func outcomeUnknown(description string) *transaction.BroadcastFailure {
	return &transaction.BroadcastFailure{Code: CodeOutcomeUnknown, Description: description}
}

// terminalStatuses are the Arcade/ARC txStatus values that are final rejections: a broadcast answering one failed, and
// an /arc-ingest callback naming one queues the transaction for eviction (after re-confirmation, see TxStatus.Verdict).
//
// Narrower than ArcadeProvider.ts's TERMINAL_STATUSES (which the TS overlay, never deployed, still uses through
// isTerminalArcStatus). These are NOT final and are deliberately left out (IsDoubtfulStatus):
//   - MINED_IN_STALE_BLOCK: the block was orphaned by a reorg; the transaction normally goes back to the mempool and is
//     re-mined;
//   - a status naming ORPHAN (and, in IsDoubtfulStatus, an extraInfo naming one): the orphan mempool resolves once the
//     missing parent arrives;
//   - DOUBLE_SPEND_ATTEMPTED: ARC holds the transaction while a competitor exists, and either one may still be mined;
//     ARC reports REJECTED once the competitor wins.
//
// extraInfo plays no part here: a REJECTED whose extraInfo mentions an orphan is still a rejection (and
// TxStatus.Verdict agrees: it classifies by status first).
var terminalStatuses = map[string]bool{
	"REJECTED":  true,
	"INVALID":   true,
	"MALFORMED": true,
}

// IsTerminalStatus reports whether an Arcade txStatus is a final rejection (terminalStatuses). It is shared by the
// Broadcaster here (a 2xx answer with a final rejection is a failed broadcast, which /submit compensates) and by the
// /arc-ingest handler in internal/httpapi (a callback with one is queued for eviction). Any other status, including
// the non-final ones above, is not a failure: the synchronous broadcast succeeds and the submit stands.
func IsTerminalStatus(status string) bool {
	return terminalStatuses[strings.ToUpper(status)]
}

// IsDoubtfulStatus reports whether an Arcade status/extraInfo pair is one of the non-final answers that may still end
// in a rejection: DOUBLE_SPEND_ATTEMPTED, MINED_IN_STALE_BLOCK or a status naming ORPHAN; or an extraInfo naming ORPHAN
// on a status that is neither a final rejection nor mined (MINED, IMMUTABLE). Status decides first: a REJECTED or
// MINED answer is never doubtful because of its extraInfo. Neither the broadcast nor a callback treats a doubtful
// answer as a failure; both schedule a re-check, because Arcade may never deliver the rejection that follows (it
// delivers each status once).
func IsDoubtfulStatus(status, extraInfo string) bool {
	upper := strings.ToUpper(status)
	switch {
	case upper == "DOUBLE_SPEND_ATTEMPTED" || upper == "MINED_IN_STALE_BLOCK" || strings.Contains(upper, "ORPHAN"):
		return true
	case IsTerminalStatus(upper) || upper == "MINED" || upper == "IMMUTABLE":
		return false
	}
	return strings.Contains(strings.ToUpper(extraInfo), "ORPHAN")
}

// IsBroadcastFailureErr reports whether err is (or wraps) the
// *transaction.BroadcastFailure a transaction.Broadcaster produces. This is
// the submit handler's classification for "the engine marked inputs spent
// but the broadcast failed": go-overlay-services v1.3.7's broadcastIfNeeded
// (engine.go:575-584) returns the Broadcaster's failure value directly as
// Submit's error (`return failure` — *transaction.BroadcastFailure has an
// Error() method), and nothing else in the engine or this codebase creates
// values of that type — the Broadcaster interface pins the failure type, so
// we control both the producer (Broadcaster above) and this matcher.
// errors.As keeps the match robust should a future engine version wrap it.
func IsBroadcastFailureErr(err error) bool {
	var failure *transaction.BroadcastFailure
	return errors.As(err, &failure)
}

// arcTxResponse is the subset of Arcade's /tx response body this package
// reads (ArcadeProvider.ts's ArcadeTxResponse).
type arcTxResponse struct {
	Txid      string `json:"txid"`
	TxStatus  string `json:"txStatus"`
	ExtraInfo string `json:"extraInfo"`
	Detail    string `json:"detail"`
	Reason    string `json:"reason"`
	Error     string `json:"error"`
}

// describe picks the best available human-readable failure text, mirroring
// ArcadeProvider.ts's parseDescription fallback chain.
func (r arcTxResponse) describe(fallback string) string {
	switch {
	case r.Detail != "":
		return r.Detail
	case r.Reason != "":
		return r.Reason
	case r.Error != "":
		return r.Error
	}
	if joined := strings.TrimSpace(r.TxStatus + " " + r.ExtraInfo); joined != "" {
		return joined
	}
	return fallback
}

// rawTxForArcade renders tx the way Arcade wants it: EF (extended format,
// which embeds each input's previous output so Arcade can validate without
// looking anything up) when every input carries a source transaction/output,
// falling back to plain hex otherwise (ArcadeProvider.ts's rawTxForArcade).
func rawTxForArcade(tx *transaction.Transaction) string {
	ef, err := tx.EFHex()
	if err != nil {
		// The expected case is transaction.ErrEmptyPreviousTx (an input
		// missing SourceTransaction/output), matching the one fallback
		// case ArcadeProvider.ts special-cases; any other EFHex error is
		// vanishingly unlikely here (EF succeeded once all inputs pass the
		// same check), so this still degrades to plain hex rather than
		// failing the broadcast outright.
		return tx.Hex()
	}
	return ef
}

// Broadcaster posts transactions to an Arcade-compatible /tx endpoint and
// classifies the response — including terminal txStatus values returned
// with an HTTP 200 — into go-sdk's Broadcaster success/failure shapes.
// Implements transaction.Broadcaster.
type Broadcaster struct {
	baseURL       string
	apiKey        string
	callbackURL   string
	callbackToken string
	client        *http.Client
	onNonFinal    func(ctx context.Context, txid, status string)
}

var _ transaction.Broadcaster = (*Broadcaster)(nil)

// NewBroadcaster builds an Arcade-backed Broadcaster. apiKey, callbackURL
// and callbackToken are optional (empty string omits the corresponding
// header); a nil client gets one with DefaultBroadcastTimeout.
func NewBroadcaster(baseURL, apiKey, callbackURL, callbackToken string, client *http.Client) *Broadcaster {
	if client == nil {
		client = &http.Client{Timeout: DefaultBroadcastTimeout}
	}
	return &Broadcaster{
		baseURL:       strings.TrimRight(baseURL, "/"),
		apiKey:        apiKey,
		callbackURL:   callbackURL,
		callbackToken: callbackToken,
		client:        client,
	}
}

// OnNonFinal registers f to hear of every broadcast Arcade answered 2xx with a doubtful status (IsDoubtfulStatus), with
// the transaction's txid and that status. The broadcast still succeeds; f is how the overlay schedules a re-check.
// Call it before the Broadcaster is in use.
func (b *Broadcaster) OnNonFinal(f func(ctx context.Context, txid, status string)) {
	b.onNonFinal = f
}

// Broadcast implements transaction.Broadcaster using context.Background(); the client's timeout bounds it.
func (b *Broadcaster) Broadcast(tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	return b.BroadcastCtx(context.Background(), tx)
}

// BroadcastCtx POSTs {"rawTx": <hex>} to {baseURL}/tx and classifies the
// result (ArcadeProvider.ts's broadcast()): non-2xx is always a failure;
// 2xx with a final-rejection txStatus in the body (IsTerminalStatus) is also a
// failure; anything else 2xx, a non-final status such as
// DOUBLE_SPEND_ATTEMPTED included, is a success (a doubtful one is also
// reported to OnNonFinal).
func (b *Broadcaster) BroadcastCtx(ctx context.Context, tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	payload, err := json.Marshal(map[string]string{"rawTx": rawTxForArcade(tx)})
	if err != nil {
		return nil, &transaction.BroadcastFailure{Code: "500", Description: err.Error()}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/tx", bytes.NewReader(payload))
	if err != nil {
		return nil, &transaction.BroadcastFailure{Code: "500", Description: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if b.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+b.apiKey)
	}
	if b.callbackURL != "" {
		req.Header.Set("X-CallbackUrl", b.callbackURL)
	}
	if b.callbackToken != "" {
		req.Header.Set("X-CallbackToken", b.callbackToken)
	}

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, outcomeUnknown(err.Error())
	}
	defer func() { _ = resp.Body.Close() }()

	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, outcomeUnknown(err.Error())
	}

	var data arcTxResponse
	_ = json.Unmarshal(rawBody, &data) // tolerate empty/non-JSON bodies; data stays zero-valued

	if resp.StatusCode >= 500 {
		return nil, outcomeUnknown(data.describe(resp.Status))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := data.TxStatus
		if code == "" {
			code = fmt.Sprintf("%d", resp.StatusCode)
		}
		return nil, &transaction.BroadcastFailure{Code: code, Description: data.describe(resp.Status)}
	}

	if IsTerminalStatus(data.TxStatus) {
		return nil, &transaction.BroadcastFailure{
			Code:        data.TxStatus,
			Description: strings.TrimSpace(data.TxStatus + " " + data.ExtraInfo),
		}
	}
	if b.onNonFinal != nil && IsDoubtfulStatus(data.TxStatus, data.ExtraInfo) {
		b.onNonFinal(ctx, tx.TxID().String(), data.TxStatus)
	}

	txid := data.Txid
	if txid == "" {
		txid = tx.TxID().String()
	}
	return &transaction.BroadcastSuccess{
		Txid:    txid,
		Message: strings.TrimSpace(data.TxStatus + " " + data.ExtraInfo),
	}, nil
}
