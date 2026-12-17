package httpapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"log"
	"strings"
	"unicode/utf16"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/gofiber/fiber/v2"

	"github.com/sirdeggen/mandala/overlay-go/internal/arcade"
)

// MerkleProofHandler is the narrow slice of *engine.Engine that POST
// /arc-ingest depends on for proof ingestion (engine.HandleNewMerkleProof
// per overlay-go/README.md "Pinned API notes"). *engine.Engine satisfies
// it; tests substitute a stub so they never need Mongo or a real engine.
type MerkleProofHandler interface {
	HandleNewMerkleProof(ctx context.Context, txid *chainhash.Hash, proof *transaction.MerklePath) error
}

var _ MerkleProofHandler = (*engine.Engine)(nil)

// EvictionQueue is /arc-ingest's view of the eviction worker (wiring.EvictionWorker): it queues a reported
// transaction for re-checking with Arcade, and says whether a transaction was evicted. The handler itself never
// evicts.
type EvictionQueue interface {
	Enqueue(ctx context.Context, txid, txStatus string) error
	Evicted(ctx context.Context, txid string) (bool, error)
}

// registerArcIngestRoutes wires POST /arc-ingest (OverlayExpress.ts
// ~1578-1653) — the Arcade broadcast-status/proof callback. Callers
// register this only when Arcade is configured (see WithArcade); a
// non-empty callbackToken gates every request behind
// "Authorization: Bearer <token>" or "x-callback-token: <token>".
func registerArcIngestRoutes(f *fiber.App, h MerkleProofHandler, callbackToken string, queue EvictionQueue) {
	f.Post("/arc-ingest", arcIngestHandler(h, callbackToken, queue))
}

// arcIngestBody mirrors the JSON body Arcade posts to /arc-ingest
// (OverlayExpress.ts destructures txid, merklePath, blockHeight, txStatus,
// extraInfo from req.body).
type arcIngestBody struct {
	Txid        string `json:"txid"`
	MerklePath  string `json:"merklePath"`
	BlockHeight *int64 `json:"blockHeight"`
	TxStatus    string `json:"txStatus"`
	ExtraInfo   string `json:"extraInfo"`
}

// arcIngestHandler implements OverlayExpress.ts's /arc-ingest route: token
// check, then classify by txStatus/merklePath presence. As on the TS overlay's
// route (overlay/src/eviction.ts), the txid is lowercased and refused 400
// unless it is 64 hex characters, and the terminal reason is
// "<txStatus> <extraInfo>" trimmed and bounded to 256 UTF-16 units, so the
// §9.12 body is the same on both engines.
//
// A terminal txStatus (arcade.IsTerminalStatus: REJECTED, INVALID, MALFORMED) is never evicted on the callback's
// say-so: it is queued (queue.Enqueue) and answered 200 at once with the txid, status and reason. The eviction worker
// decides later, from Arcade's own record read twice a settle delay apart (wiring.EvictionWorker), and evicts the
// transaction with its admitted descendants. A doubtful status (arcade.IsDoubtfulStatus: DOUBLE_SPEND_ATTEMPTED,
// MINED_IN_STALE_BLOCK, anything naming ORPHAN) is queued for the same re-check and answered 202, before the proof
// branch, so a stale-block merkle path is never ingested. A queue that cannot record the report answers 503 so Arcade
// re-delivers. With no queue wired a terminal status is log-only (200).
//
// A MINED report, or any merkle path, for a transaction this overlay evicted is logged as an ALERT: the eviction was
// wrong and needs an operator; nothing un-evicts automatically.
//
// Divergence from the TS overlay (overlay/src/eviction.ts, not deployed): it evicts at once on overlay-express's wider
// isTerminalArcStatus set (DOUBLE_SPEND_ATTEMPTED, MINED_IN_STALE_BLOCK, *ORPHAN*) and answers the §9.12 body with
// restoredOutpoints / restoredTokenRows / alreadyEvicted, which this route no longer knows when it answers.
func arcIngestHandler(h MerkleProofHandler, callbackToken string, queue EvictionQueue) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if callbackToken != "" && !hasValidCallbackToken(c, callbackToken) {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
				"status":  "error",
				"message": "Unauthorized callback",
			})
		}

		var body arcIngestBody
		if err := c.BodyParser(&body); err != nil {
			return errorResponse(c, fiber.StatusBadRequest, "invalid request body: "+err.Error())
		}
		if body.Txid == "" {
			return errorResponse(c, fiber.StatusBadRequest, "Provider callback is missing txid")
		}
		// As on TS (overlay/src/eviction.ts): lowercased, then refused unless
		// it is 64 hex characters, before any store is touched — the record
		// is keyed by the lowercase txid, and a stamp for a txid that is no tx
		// would otherwise be written before anything noticed.
		body.Txid = strings.ToLower(body.Txid)
		if !isTxidHex(body.Txid) {
			return errorResponse(c, fiber.StatusBadRequest, "Provider callback txid must be 64 hex characters")
		}

		if arcade.IsTerminalStatus(body.TxStatus) {
			reason := evictionReason(body.TxStatus, body.ExtraInfo)
			if queue == nil {
				log.Printf("arc-ingest: terminal status %q for txid %s (eviction not wired — state left in place)", body.TxStatus, body.Txid)
			} else if err := queue.Enqueue(c.UserContext(), body.Txid, body.TxStatus); err != nil {
				log.Printf("arc-ingest: terminal status %q for txid %s could not be queued (nothing changed; Arcade will retry): %v", body.TxStatus, body.Txid, err)
				return errorResponse(c, fiber.StatusServiceUnavailable, "failed to queue the terminal status of "+body.Txid+"; retry")
			} else {
				log.Printf("arc-ingest: terminal status %q for txid %s queued for confirmation", body.TxStatus, body.Txid)
			}
			return c.Status(fiber.StatusOK).JSON(fiber.Map{
				"status":  "success",
				"message": "Terminal status queued for confirmation",
				"data": fiber.Map{
					"txid":     body.Txid,
					"txStatus": body.TxStatus,
					"reason":   reason,
				},
			})
		}

		// The status alone can make a callback doubtful (MINED_IN_STALE_BLOCK keeps its 202 even with a merkle path);
		// extraInfo only when there is no proof to ingest, since Arcade delivers each status once.
		if arcade.IsDoubtfulStatus(body.TxStatus, "") || (body.MerklePath == "" && arcade.IsDoubtfulStatus(body.TxStatus, body.ExtraInfo)) {
			if queue != nil {
				if err := queue.Enqueue(c.UserContext(), body.Txid, body.TxStatus); err != nil {
					log.Printf("arc-ingest: status %q for txid %s could not be queued for a re-check (Arcade will retry): %v", body.TxStatus, body.Txid, err)
					return errorResponse(c, fiber.StatusServiceUnavailable, "failed to queue the status of "+body.Txid+"; retry")
				}
			}
			return c.Status(fiber.StatusAccepted).JSON(fiber.Map{
				"status":  "success",
				"message": "Non-final status queued for a re-check",
			})
		}

		if queue != nil && (body.MerklePath != "" || strings.EqualFold(body.TxStatus, "MINED") || strings.EqualFold(body.TxStatus, "IMMUTABLE")) {
			if evicted, err := queue.Evicted(c.UserContext(), body.Txid); err != nil {
				log.Printf("arc-ingest: could not check whether %s (reported %q) was evicted: %v", body.Txid, body.TxStatus, err)
			} else if evicted {
				log.Printf("ALERT arc-ingest: %s is reported %q (merklePath=%t) but this overlay EVICTED it; its inputs read unspent here and its bytes are refused. Operator repair needed: nothing un-evicts automatically",
					body.Txid, body.TxStatus, body.MerklePath != "")
			}
		}

		if body.MerklePath == "" {
			return c.Status(fiber.StatusAccepted).JSON(fiber.Map{
				"status":  "success",
				"message": "Transaction status received without proof",
			})
		}

		txid, err := chainhash.NewHashFromHex(body.Txid)
		if err != nil {
			return errorResponse(c, fiber.StatusBadRequest, "invalid txid: "+err.Error())
		}
		proof, err := transaction.NewMerklePathFromHex(body.MerklePath)
		if err != nil {
			return errorResponse(c, fiber.StatusBadRequest, "invalid merklePath: "+err.Error())
		}
		// A writer whose tenure ended (or a request cancelled with it) answers notWriter's retryable 503, before the
		// proof is written and when the write was cut off, so Arcade re-delivers to the next writer. Any other fault
		// (a store fault, or a chain tracker that does not know the block yet) is a retryable 503 too, so Arcade
		// re-delivers instead of dropping the proof. The cause is logged, never sent (S19).
		ctx := c.UserContext()
		if !writerFenceHolds(ctx) || ctx.Err() != nil {
			return notWriter(c)
		}
		if err := h.HandleNewMerkleProof(ctx, txid, proof); err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !writerFenceHolds(ctx) {
				log.Printf("arc-ingest: the proof of %s was cut off (%v); Arcade will retry", body.Txid, err)
				return notWriter(c)
			}
			return errorResponse(c, fiber.StatusServiceUnavailable, logCause(c, "failed to apply merkle proof", err))
		}

		return c.Status(fiber.StatusOK).JSON(fiber.Map{
			"status":  "success",
			"message": "Transaction status updated",
		})
	}
}

// isTxidHex reports whether s is exactly 64 lowercase hex characters.
func isTxidHex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// maxReasonUnits is the TS route's bound on the eviction reason: 256 UTF-16
// code units (at most 768 UTF-8 bytes, under the TS engine's 1024-byte cap).
const maxReasonUnits = 256

// evictionReason is the terminal-status reason exactly as the TS route (and
// upstream overlay-express) builds it — "<txStatus> <extraInfo>", trimmed —
// then cut to maxReasonUnits UTF-16 code units, so the §9.12 body is the same
// on both engines. One unavoidable edge: where the cut splits a surrogate
// pair, TS keeps the lone high surrogate and Go (whose strings are UTF-8)
// drops it.
func evictionReason(txStatus, extraInfo string) string {
	reason := strings.TrimSpace(txStatus + " " + extraInfo)
	units := utf16.Encode([]rune(reason))
	if len(units) <= maxReasonUnits {
		return reason
	}
	units = units[:maxReasonUnits]
	if last := units[len(units)-1]; last >= 0xd800 && last < 0xdc00 {
		// a high surrogate whose low half was cut off
		units = units[:len(units)-1]
	}
	return string(utf16.Decode(units))
}

// hasValidCallbackToken checks the Authorization: Bearer <token> and
// x-callback-token: <token> header forms Arcade may present (either one
// matching is sufficient), mirroring OverlayExpress.ts's /arc-ingest token
// check. Comparisons are constant-time so a mistimed guess can't leak how
// many leading bytes of the configured token it got right.
func hasValidCallbackToken(c *fiber.Ctx, token string) bool {
	auth := c.Get(fiber.HeaderAuthorization)
	bearer := strings.TrimPrefix(auth, "Bearer ")
	if constantTimeEqual(bearer, token) {
		return true
	}
	return constantTimeEqual(c.Get("x-callback-token"), token)
}

// constantTimeEqual reports whether a and b are equal without leaking
// timing information about a mismatch's position (subtle.ConstantTimeCompare
// requires equal-length inputs, so the length check is a fast, non-secret
// gate before the constant-time byte comparison).
func constantTimeEqual(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
