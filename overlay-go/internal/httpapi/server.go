// Package httpapi is the HTTP entry point: POST /submit, POST /lookup, the admin read routes, /health* and the Arcade
// callback, all on one Fiber app so the global middleware (CORS, body limit, 404 fallback) applies uniformly.
package httpapi

import (
	"context"
	"log"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/gofiber/fiber/v2"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
	"github.com/sirdeggen/mandala/overlay-go/internal/wiring"
)

// bodyLimit mirrors the TS overlay's express.raw({limit: '1gb'}).
const bodyLimit = 1 << 30

// Lookuper is the slice of *engine.Engine POST /lookup needs.
type Lookuper interface {
	Lookup(ctx context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error)
}

var _ Lookuper = (*engine.Engine)(nil)

// New builds the production Fiber app from a wired App. The compensation seam is always applied (its snapshot is what
// the admission record keeps); /arc-ingest is mounted only with Arcade and a callback token.
func New(app *wiring.App) *fiber.App {
	opts := []ServerOption{
		WithOutputBeefWhere(app.OutputBeefWhere),
		WithAdminAPIToken(app.AdminAPIToken),
		WithAdminCORSOrigins(app.AdminCORSOrigins),
		WithAdmissionStore(app.Store, app.AppliedAdmissionProof),
		WithBroadcastCompensation(app.PrepareSubmitCompensation),
		WithDeployHook(app.Tokens, registryPrecheck(app.Registry)),
		WithSubmitGate(app.SubmitGate),
		WithActivity(app.Store, app.FindRawTxs),
		WithTokenHosting(app.Tokens.Hosted),
	}
	if app.OwnerIndex != nil {
		opts = append(opts, WithTokenPending(func(tokenID string) bool {
			topic, err := mandala.TokenTopic(tokenID)
			return err == nil && app.OwnerIndex.Pending(topic)
		}))
	}
	// S4: the console's wallet-signed admin requests. Without a verifier the gated routes accept only the
	// ADMIN_API_TOKEN bearer, or nothing (fail closed).
	var nonces AdminNonceStore
	if app.AdminNonces != nil { // a nil *wiring.AdminNonceStore must stay a nil interface
		nonces = app.AdminNonces
	}
	if v, err := NewAdminRequestVerifier(app.ServerPrivKeyHex, app.HostingURL, app.IssuerKeys, nonces, nil); err == nil {
		opts = append(opts, WithAdminRequestVerifier(v))
	} else {
		log.Printf("httpapi: signed admin requests unavailable, the identity-bearing admin routes accept only ADMIN_API_TOKEN: %v", err)
	}
	if app.ServerPrivKeyHex != "" {
		if s, err := mandala.NewECAdmissionSigner(app.ServerPrivKeyHex); err == nil {
			opts = append(opts, WithAdmissionSigner(s))
		} else {
			log.Printf("httpapi: admission signer unavailable, admitted submits will carry no σI: %v", err)
		}
	}
	if app.OwnerIndex != nil {
		opts = append(opts, WithReadiness(app.OwnerIndex.Readiness))
	}
	if app.Sanctions != nil {
		opts = append(opts, WithSanctionsReadiness(app.Sanctions.Readiness))
	}
	if app.ArcadeEnabled {
		var queue EvictionQueue
		if app.Evictions != nil {
			queue = app.Evictions
		}
		opts = append(opts, WithArcade(app.Engine, app.ArcadeCallbackToken, queue))
	}
	return newServer(app.Engine, app.Engine, app.Store, func(ctx context.Context) error {
		return app.Mongo.Client().Ping(ctx, nil)
	}, opts...)
}

// serverOptions carries newServer's optional seams.
type serverOptions struct {
	arcadeEnabled       bool
	merkleHandler       MerkleProofHandler
	arcCallbackToken    string
	evictionQueue       EvictionQueue
	prepareCompensation PrepareSubmitCompensation
	admissionSigner     mandala.AdmissionSigner
	admissionRecorder   AdmissionRecorder
	appliedProof        AppliedAdmissionProof
	outputBeefWhere     OutputBeefWhereFunc
	adminAPIToken       string
	adminVerifier       *AdminRequestVerifier
	adminCORSOrigins    []string
	readiness           Readiness
	sanctionsReadiness  Readiness       // WithSanctionsReadiness
	submitGate          SubmitGate      // WithSubmitGate (Task 23)
	tokenRegistrar      TokenRegistrar  // WithDeployHook (Task 23)
	deployPrecheck      DeployPrecheck  // WithDeployHook (Task 23)
	activityLinkage     ActivityLinkage // WithActivity (Task 24)
	activityFindRawTxs  FindRawTxsFunc  // WithActivity (Task 24)
	tokenHosting        TokenHosting    // WithTokenHosting (Task 24)
	tokenPending        TokenPending    // WithTokenPending
}

// ServerOption customizes newServer without changing its required parameters.
type ServerOption func(*serverOptions)

// WithOutputBeefWhere backs the BEEF recovery routes with the engine store's per-output BEEF, filtered by topic.
func WithOutputBeefWhere(f OutputBeefWhereFunc) ServerOption {
	return func(o *serverOptions) { o.outputBeefWhere = f }
}

// WithArcade mounts POST /arc-ingest (only with a non-empty callback token). queue receives terminal and doubtful
// statuses for the eviction worker; without it a terminal status is log-only.
func WithArcade(handler MerkleProofHandler, callbackToken string, queue EvictionQueue) ServerOption {
	return func(o *serverOptions) {
		o.arcadeEnabled = true
		o.merkleHandler = handler
		o.arcCallbackToken = callbackToken
		o.evictionQueue = queue
	}
}

// WithBroadcastCompensation threads the pre-Submit snapshot / broadcast-failure compensation into POST /submit.
func WithBroadcastCompensation(prepare PrepareSubmitCompensation) ServerOption {
	return func(o *serverOptions) { o.prepareCompensation = prepare }
}

// WithAdmissionSigner signs admissions on admitted submits and the admission route, by topic scheme (attested v1 on
// tm_color_*, σI v3 on tm_mandala).
func WithAdmissionSigner(s mandala.AdmissionSigner) ServerOption {
	return func(o *serverOptions) { o.admissionSigner = s }
}

// WithAdmissionStore wires the admission record and the engine's applied proof into /submit and the admission route.
func WithAdmissionStore(rec AdmissionRecorder, proof AppliedAdmissionProof) ServerOption {
	return func(o *serverOptions) {
		o.admissionRecorder = rec
		o.appliedProof = proof
	}
}

// WithAdminAPIToken also admits the bearer token on the identity-bearing admin routes (service callers; empty = no
// bearer is accepted).
func WithAdminAPIToken(token string) ServerOption {
	return func(o *serverOptions) { o.adminAPIToken = token }
}

// WithAdminRequestVerifier admits wallet-signed requests from a trusted issuer on the identity-bearing admin routes.
func WithAdminRequestVerifier(v *AdminRequestVerifier) ServerOption {
	return func(o *serverOptions) { o.adminVerifier = v }
}

// WithAdminCORSOrigins sets the allowed console origins for the gated admin routes.
func WithAdminCORSOrigins(origins []string) ServerOption {
	return func(o *serverOptions) { o.adminCORSOrigins = origins }
}

// WithDeployHook mounts the /submit host rules (steps 2a and 2b): the pairing rule (V-1) and the deploy hook that
// registers tm_color_<txid>_0 after tm_mandala's dry run admits vout 0 (V-2). Unset, neither runs (stub tests); New(app)
// always sets it.
func WithDeployHook(reg TokenRegistrar, precheck DeployPrecheck) ServerOption {
	return func(o *serverOptions) {
		o.tokenRegistrar = reg
		o.deployPrecheck = precheck
	}
}

// WithSubmitGate holds g's shared slots on the named topics for every POST /submit (step 0). Unset, submits are not
// gated.
func WithSubmitGate(g SubmitGate) ServerOption {
	return func(o *serverOptions) { o.submitGate = g }
}

// newServer assembles the Fiber app from narrow interfaces so tests can stub every dependency.
func newServer(submitter Submitter, lookuper Lookuper, store AdminStore, ping Pinger, opts ...ServerOption) *fiber.App {
	var o serverOptions
	for _, opt := range opts {
		opt(&o)
	}

	f := fiber.New(fiber.Config{BodyLimit: bodyLimit})
	f.Use(corsMiddleware(o.adminCORSOrigins))
	if o.submitGate != nil {
		f.Use("/submit", submitGateMiddleware(o.submitGate))
	}
	if o.tokenRegistrar != nil && o.deployPrecheck != nil && submitter != nil {
		f.Use("/submit", submitHostRulesMiddleware(hostRules{
			submitter: submitter,
			registrar: o.tokenRegistrar,
			precheck:  o.deployPrecheck,
			rec:       o.admissionRecorder, // the field WithAdmissionStore sets (Task 20)
		}))
	}

	registerSubmitRoutes(f, submitDeps{
		submitter: submitter,
		prepare:   o.prepareCompensation,
		signer:    o.admissionSigner,
		recorder:  o.admissionRecorder,
		proof:     o.appliedProof,
	})
	registerLookupRoutes(f, lookuper, o.tokenPending)
	adminGate := AdminAuthMiddleware(o.adminAPIToken, o.adminVerifier)
	registerAdminRoutes(f, store, o.outputBeefWhere, adminGate)
	registerAdmissionRoute(f, o.admissionRecorder, o.appliedProof, o.admissionSigner, adminGate)
	registerTokenRoutes(f, store, o.tokenHosting, o.tokenPending, o.outputBeefWhere) // o.outputBeefWhere: the field WithOutputBeefWhere sets
	if o.activityLinkage != nil {
		registerActivityRoute(f, o.activityLinkage, o.activityFindRawTxs, adminGate)
	}
	registerHealthRoutes(f, ping, []namedReadiness{
		{ownerIndexCheckName, o.readiness},
		{sanctionsListCheckName, o.sanctionsReadiness},
	})
	if o.arcadeEnabled {
		// An unauthenticated /arc-ingest would let anyone trigger an eviction: refuse to mount it without a token.
		if o.arcCallbackToken == "" {
			log.Printf("arc-ingest: NOT mounted — ARCADE_CALLBACK_TOKEN is empty; merkle-proof ingestion and terminal-status eviction are disabled until it is set")
		} else {
			registerArcIngestRoutes(f, o.merkleHandler, o.arcCallbackToken, o.evictionQueue)
		}
	}
	f.Use(notFoundMiddleware)
	return f
}

// adminAllowHeaders is the gated routes' Access-Control-Allow-Headers.
const adminAllowHeaders = "Authorization, Content-Type, " + HeaderAdminIdentity + ", " + HeaderAdminTimestamp + ", " +
	HeaderAdminNonce + ", " + HeaderAdminSignature

// adminPreflightMaxAge lets a browser reuse a gated route's preflight for 10 minutes: the signed-request headers make
// every admin read a non-simple request.
const adminPreflightMaxAge = "600"

// corsMiddleware sets wildcard CORS on every response and answers OPTIONS with 200, except on the identity-bearing
// admin routes (adminGatedPath), which get narrowed CORS: only an allowed Origin is echoed (with Vary: Origin),
// Authorization and the signed-request headers are listed, and Access-Control-Allow-Private-Network is omitted.
func corsMiddleware(adminOrigins []string) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if adminGatedPath(c.Path()) {
			if origin := c.Get(fiber.HeaderOrigin); origin != "" && containsOrigin(adminOrigins, origin) {
				c.Set("Access-Control-Allow-Origin", origin)
				c.Set("Vary", "Origin")
			}
			c.Set("Access-Control-Allow-Headers", adminAllowHeaders)
			c.Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			c.Set("Access-Control-Max-Age", adminPreflightMaxAge)
			if c.Method() == fiber.MethodOptions {
				return c.SendStatus(fiber.StatusOK)
			}
			return c.Next()
		}
		c.Set("Access-Control-Allow-Origin", "*")
		c.Set("Access-Control-Allow-Headers", "*")
		c.Set("Access-Control-Allow-Methods", "*")
		c.Set("Access-Control-Expose-Headers", "*")
		c.Set("Access-Control-Allow-Private-Network", "true")
		if c.Method() == fiber.MethodOptions {
			return c.SendStatus(fiber.StatusOK)
		}
		return c.Next()
	}
}

// notFoundMiddleware answers any unmatched request with the TS overlay's exact 404 shape.
func notFoundMiddleware(c *fiber.Ctx) error {
	return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
		"status":      "error",
		"code":        "ERR_ROUTE_NOT_FOUND",
		"description": "Route not found.",
	})
}
