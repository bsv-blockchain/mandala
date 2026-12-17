// Command overlay is the mandala overlay-go server entrypoint: BRC-162 Mandala tokens laid out as token topics on
// one overlay. It reads config from the environment and fails fast on any bad variable, assembles the engine with
// wiring.Build, runs the boot (App.Start: the token-topic boot union, which must finish before it listens, and the
// owner-index boot run, which starts in the background), builds the Fiber app with httpapi.New and serves it on $PORT
// (default 8080), shutting down gracefully on SIGINT/SIGTERM. Shutdown drains the listener before it closes the App: the
// writer lease is released cleanly only when the drain finished in time, otherwise the next writer waits the takeover
// delay.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/sirdeggen/mandala/overlay-go/internal/httpapi"
	"github.com/sirdeggen/mandala/overlay-go/internal/wiring"
)

// shutdownTimeout bounds how long graceful shutdown waits for in-flight requests.
const shutdownTimeout = 10 * time.Second

// defaultPort keeps the historical :8080 when PORT is unset (V-8).
const defaultPort = "8080"

// minArcadeCallbackTokenBytes is the shortest ARCADE_CALLBACK_TOKEN accepted with Arcade on (the TS overlay's floor).
const minArcadeCallbackTokenBytes = 32

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	port, err := parsePort(os.Getenv("PORT"))
	if err != nil {
		return err
	}
	// The overlay key must not also be a trusted issuer. Refused on main; on test, one loud warning.
	source := keySource(os.Getenv)
	warn, err := checkKeySplit(cfg.Network, source, cfg.ServerPrivKeyHex, cfg.IssuerKeys)
	if err != nil {
		return err
	}
	if warn != "" {
		log.Print(warn)
	}

	limits, err := httpapi.LimitsFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	clientKey := "the TCP peer address"
	if limits.ProxyHeader != "" {
		clientKey = fmt.Sprintf("%s from %v", limits.ProxyHeader, limits.TrustedProxies)
	}
	log.Printf("mandala overlay-go: http body limit %d bytes, %d connections (%d per IP), request timeout %s, rate limits submit %d/min lookup %d/min admin %d/min per client keyed on %s",
		limits.BodyLimit, limits.MaxConnections, limits.MaxConnsPerIP, limits.RequestTimeout, limits.SubmitPerMinute, limits.LookupPerMinute, limits.AdminPerMinute, clientKey)
	if w := limits.ProxyWarning(); w != "" {
		log.Print("mandala overlay-go: " + w)
	}

	// S4: the identity-bearing admin routes fail closed. They take a wallet-signed request from a MANDALA_ISSUER_KEYS
	// identity; ADMIN_API_TOKEN, when set, also admits that bearer (service callers such as fuelkeeper). Say once
	// which.
	if cfg.AdminAPIToken == "" {
		log.Print("mandala overlay-go: /admin/registry, /admin/activity and /admin/admission/:txid accept only issuer-signed requests (ADMIN_API_TOKEN is not set, so no service bearer is accepted).")
	}
	// FIX E: with Arcade on but no callback token, httpapi.New refuses to mount /arc-ingest. Say so once at boot.
	if cfg.ArcadeURL != "" && cfg.ArcadeCallbackToken == "" {
		log.Print("mandala overlay-go: ARCADE_CALLBACK_TOKEN is not set — /arc-ingest will NOT be mounted, so merkle proofs and terminal transaction statuses from Arcade are ignored. Set ARCADE_CALLBACK_TOKEN.")
	}

	// PPROF_ADDR (optional, e.g. 127.0.0.1:6060) serves net/http/pprof on a separate listener for load tests.
	pprofSrv, err := startPprof(os.Getenv("PPROF_ADDR"))
	if err != nil {
		return err
	}
	if pprofSrv != nil {
		defer func() { _ = pprofSrv.Close() }()
	}

	if w := sanctionsWarning(cfg); w != "" {
		log.Print(w)
	}

	app, err := wiring.Build(context.Background(), cfg)
	if err != nil {
		return fmt.Errorf("wiring.Build: %w", err)
	}
	// stop releases what Build and Start acquired (the writer lease, the owner-index timer, the Mongo client). Every exit
	// path after Build calls it exactly once; drained says no request this replica admitted is still running (false
	// after a listener shutdown that timed out: the next writer then waits the takeover delay).
	stop := func(ctx context.Context, drained bool) error {
		app.Shutdown(drained)
		return app.Mongo.Client().Disconnect(ctx)
	}

	// The boot union, before the listener exists: a Mongo read fault in it fails here instead of answering
	// unknown-topic for every token (Review Focus 4). The owner-index boot run (O(history) and O(outputs)) does not hold
	// the listener (finding P2): it runs in the background, /health/live answers at once, /health/ready reads degraded
	// until it ends, and a submit naming a token whose refold has not run yet gets a retryable 503.
	if err := app.Start(context.Background()); err != nil {
		_ = stop(context.Background(), true)
		return fmt.Errorf("boot: %w", err)
	}

	arcadeState := "off"
	if app.ArcadeEnabled {
		arcadeState = "on"
	}
	// wiring.Build already parsed SERVER_PRIVATE_KEY, so this cannot fail. The identity key is what the app's
	// VITE_OVERLAY_IDENTITY_KEY must hold.
	priv, err := ec.PrivateKeyFromHex(cfg.ServerPrivKeyHex)
	if err != nil {
		_ = stop(context.Background(), true)
		return fmt.Errorf("%s: %w", source, err)
	}
	log.Printf(
		"mandala overlay-go: node=%s network=%s arcade=%s mongo_db=%s identity=%s tokens=%d port=%s instance=%s role=%s",
		cfg.NodeName, cfg.Network, arcadeState, app.Mongo.Name(), priv.PubKey().ToDERHex(), len(app.Tokens.Registered()), port,
		app.Replica.ID(), app.Replica.Role(),
	)

	fiberApp := httpapi.New(app, httpapi.WithLimits(limits))

	serverErr := make(chan error, 1)
	go func() {
		if err := fiberApp.Listen(":" + port); err != nil {
			serverErr <- err
		}
		close(serverErr)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err, ok := <-serverErr:
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		_ = stop(ctx, false)
		if ok && err != nil {
			return fmt.Errorf("listen: %w", err)
		}
		return nil
	case sig := <-sigCh:
		log.Printf("mandala overlay-go: received %s, shutting down", sig)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	shutdownErr := fiberApp.ShutdownWithContext(shutdownCtx)
	if err := stop(shutdownCtx, shutdownErr == nil); err != nil && shutdownErr == nil {
		return fmt.Errorf("mongo disconnect: %w", err)
	}
	if shutdownErr != nil {
		return fmt.Errorf("shutdown: %w", shutdownErr)
	}
	return nil
}

// envLookup is os.Getenv's shape: the seam that lets tests exercise loadConfig without the process environment.
type envLookup func(string) string

// requireEnv reads a required variable, failing fast by name.
func requireEnv(getenv envLookup, name string) (string, error) {
	v := getenv(name)
	if v == "" {
		return "", fmt.Errorf("missing required environment variable: %s", name)
	}
	return v, nil
}

// loadConfig builds a wiring.Config from the environment. Order: the required NODE_NAME, SERVER_PRIVATE_KEY (or
// SERVER_PRIVATE_KEY_FILE, see serverPrivateKey), HOSTING_URL, MONGO_URL, NETWORK (first missing wins), the NETWORK value, MANDALA_ISSUER_KEYS (required; TS
// parseIssuerKeys errors byte for byte), MANDALA_TOKEN_ALLOWLIST (optional; unset or blank follows every token,
// [] hosts none), then the optional Arcade, Chaintracks, ENGINE_RETENTION_DEPTH (wiring.ParseRetentionDepth) and admin
// variables (wiring.Build applies their defaults), then SANCTIONS_DISABLED and SANCTIONS_LIST_FILE (loadSanctions).
// NETWORK=main requires ARCADE_URL and ARCADE_CALLBACK_TOKEN; a set token must be at least 32 bytes when Arcade is on (S5).
func loadConfig(getenv envLookup) (wiring.Config, error) {
	var cfg wiring.Config

	required := []struct {
		name string
		dst  *string
	}{
		{"NODE_NAME", &cfg.NodeName},
		{"SERVER_PRIVATE_KEY", &cfg.ServerPrivKeyHex},
		{"HOSTING_URL", &cfg.HostingURL},
		{"MONGO_URL", &cfg.MongoURL},
		{"NETWORK", &cfg.Network},
	}
	for _, r := range required {
		var v string
		var err error
		if r.name == "SERVER_PRIVATE_KEY" {
			v, err = serverPrivateKey(getenv)
		} else {
			v, err = requireEnv(getenv, r.name)
		}
		if err != nil {
			return wiring.Config{}, err
		}
		*r.dst = v
	}
	if cfg.Network != "main" && cfg.Network != "test" {
		return wiring.Config{}, fmt.Errorf(`NETWORK must be "main" or "test", got %q`, cfg.Network)
	}
	// S4: signed admin requests are bound to HOSTING_URL's origin.
	if _, err := httpapi.CanonicalOrigin(cfg.HostingURL); err != nil {
		return wiring.Config{}, fmt.Errorf("HOSTING_URL must be an http(s) URL with a host: %w", err)
	}

	keys, err := wiring.ParseIssuerKeys(getenv("MANDALA_ISSUER_KEYS"))
	if err != nil {
		return wiring.Config{}, err
	}
	cfg.IssuerKeys = keys
	allow, allowSet, err := wiring.ParseTokenAllowlist(getenv("MANDALA_TOKEN_ALLOWLIST"))
	if err != nil {
		return wiring.Config{}, err
	}
	cfg.TokenAllowlist, cfg.TokenAllowlistSet = allow, allowSet

	cfg.ArcadeURL = getenv("ARCADE_URL")
	cfg.ArcadeAPIKey = getenv("ARCADE_API_KEY")
	cfg.ArcadeCallbackToken = getenv("ARCADE_CALLBACK_TOKEN")
	cfg.ChaintracksURL = getenv("CHAINTRACKS_URL")
	cfg.ChaintracksPrefix = getenv("CHAINTRACKS_API_PREFIX")
	if raw := getenv("EVICTION_SETTLE_DELAY"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return wiring.Config{}, fmt.Errorf("EVICTION_SETTLE_DELAY must be a positive Go duration such as 10m, got %q", raw)
		}
		cfg.EvictionSettleDelay = d
	}
	if cfg.RetentionDepth, err = wiring.ParseRetentionDepth(getenv("ENGINE_RETENTION_DEPTH"), cfg.ArcadeURL); err != nil {
		return wiring.Config{}, err
	}
	// S5: without Arcade the tracker is scripts-only (every merkle root accepted) and nothing is broadcast, and
	// without a callback token proofs and terminal statuses are never ingested, so main refuses both. A set token
	// gates eviction on /arc-ingest and must not be guessable; on test an unset one keeps the unmounted route and the
	// boot log line.
	if cfg.Network == "main" && cfg.ArcadeURL == "" {
		return wiring.Config{}, fmt.Errorf("NETWORK=main requires ARCADE_URL: without Arcade every merkle root is accepted and nothing is broadcast")
	}
	if cfg.Network == "main" && cfg.ArcadeCallbackToken == "" {
		return wiring.Config{}, fmt.Errorf("NETWORK=main requires ARCADE_CALLBACK_TOKEN (at least %d bytes): without it /arc-ingest is not mounted, so proofs are never ingested and terminal transactions never evicted", minArcadeCallbackTokenBytes)
	}
	if cfg.ArcadeURL != "" && cfg.ArcadeCallbackToken != "" && len(cfg.ArcadeCallbackToken) < minArcadeCallbackTokenBytes {
		return wiring.Config{}, fmt.Errorf("ARCADE_CALLBACK_TOKEN must be at least %d bytes, got %d", minArcadeCallbackTokenBytes, len(cfg.ArcadeCallbackToken))
	}

	// The writer lease (one replica writes, every replica reads). OVERLAY_INSTANCE_ID must be unique per replica and
	// stable across its restarts; blank lets wiring.Build use the hostname.
	cfg.InstanceID = getenv("OVERLAY_INSTANCE_ID")
	if cfg.InstanceID != "" && !wiring.ValidInstanceID(cfg.InstanceID) {
		return wiring.Config{}, fmt.Errorf("OVERLAY_INSTANCE_ID must be 1-128 letters, digits, '.', '_', ':' or '-' starting with a letter or digit, got %q", cfg.InstanceID)
	}
	for _, d := range []struct {
		name string
		dst  *time.Duration
	}{{"OVERLAY_LEASE_TTL", &cfg.LeaseTTL}, {"OVERLAY_LEASE_RENEW_INTERVAL", &cfg.LeaseRenewInterval}} {
		if raw := getenv(d.name); raw != "" {
			v, err := time.ParseDuration(raw)
			if err != nil || v <= 0 {
				return wiring.Config{}, fmt.Errorf("%s must be a positive Go duration such as 15s, got %q", d.name, raw)
			}
			*d.dst = v
		}
	}
	ttl, renew := cfg.LeaseTTL, cfg.LeaseRenewInterval
	if ttl == 0 {
		ttl = wiring.DefaultLeaseTTL
	}
	if renew == 0 {
		renew = wiring.DefaultLeaseRenewInterval
	}
	if ttl < 3*renew {
		return wiring.Config{}, fmt.Errorf("OVERLAY_LEASE_TTL (%s) must be at least three OVERLAY_LEASE_RENEW_INTERVAL (%s)", ttl, renew)
	}

	// A13/S4: ADMIN_API_TOKEN is the optional service bearer on the identity-bearing admin routes (beside issuer-signed
	// requests); ADMIN_CORS_ORIGINS narrows their CORS (resolution lives in httpapi.ParseAdminCORSOrigins).
	cfg.AdminAPIToken = getenv("ADMIN_API_TOKEN")
	if err := checkAdminAPIToken(cfg.AdminAPIToken); err != nil {
		return wiring.Config{}, err
	}
	cfg.AdminCORSOrigins = httpapi.ParseAdminCORSOrigins(getenv("ADMIN_CORS_ORIGINS"), cfg.HostingURL)

	if err := loadSanctions(getenv, &cfg); err != nil {
		return wiring.Config{}, err
	}

	return cfg, nil
}

// serverPrivateKey reads the overlay key from SERVER_PRIVATE_KEY or, for a mounted secret that keeps the key out of
// the process environment, from the file SERVER_PRIVATE_KEY_FILE names. Exactly one of the two may be set. Surrounding
// whitespace (a trailing newline, a CRLF .env) is stripped from either source; a blank SERVER_PRIVATE_KEY counts as
// unset, and an empty file is an error.
func serverPrivateKey(getenv envLookup) (string, error) {
	inline, path := strings.TrimSpace(getenv("SERVER_PRIVATE_KEY")), getenv("SERVER_PRIVATE_KEY_FILE")
	switch {
	case inline != "" && path != "":
		return "", errors.New("set only one of SERVER_PRIVATE_KEY and SERVER_PRIVATE_KEY_FILE")
	case inline != "":
		return inline, nil
	case path == "":
		return "", errors.New("missing required environment variable: SERVER_PRIVATE_KEY (or SERVER_PRIVATE_KEY_FILE)")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("SERVER_PRIVATE_KEY_FILE: %w", err)
	}
	key := strings.TrimSpace(string(b))
	if key == "" {
		return "", errors.New("SERVER_PRIVATE_KEY_FILE: file is empty")
	}
	return key, nil
}

// keySource names the variable the overlay key came from, for boot messages. loadConfig has already checked that
// exactly one of the two is set.
func keySource(getenv envLookup) string {
	if getenv("SERVER_PRIVATE_KEY_FILE") != "" {
		return "SERVER_PRIVATE_KEY_FILE"
	}
	return "SERVER_PRIVATE_KEY"
}

// checkKeySplit enforces key separation: the overlay key (decrypts every linkage, signs every admission) must not also be a
// trusted issuer, or one compromised overlay pod holds both the admission signature and the issuer's authority
// (mint, freeze, reissue, new deploys). On NETWORK=main a shared key is a boot error; on test it returns one warning
// for the caller to log and the boot continues, so a shared-key testnet keeps running until it migrates. Moving the
// overlay to a new key changes K, which every deploy's req names, so it needs new deploys (runbook.md). source names
// the variable the key came from (keySource), so the messages point at what the operator set.
func checkKeySplit(network, source, serverPrivHex string, issuerKeys []string) (string, error) {
	priv, err := ec.PrivateKeyFromHex(serverPrivHex)
	if err != nil {
		return "", fmt.Errorf("%s: %w", source, err)
	}
	k := priv.PubKey().ToDERHex()
	if !slices.Contains(issuerKeys, k) {
		return "", nil
	}
	if network == "main" {
		return "", fmt.Errorf("the overlay identity key %s (%s) is in MANDALA_ISSUER_KEYS: the overlay "+
			"key must not be a trusted issuer on NETWORK=main. Give the overlay its own key (see runbook.md)", k, source)
	}
	return fmt.Sprintf("mandala overlay-go: WARNING the overlay identity key %s (%s) is in "+
		"MANDALA_ISSUER_KEYS — a compromised overlay holds the issuer's authority. Refused on NETWORK=main; "+
		"give the overlay its own key (see runbook.md).", k, source), nil
}

// loadSanctions reads SANCTIONS_LIST_FILE and SANCTIONS_DISABLED. On main the list is required unless
// SANCTIONS_DISABLED=true opts out explicitly; on test it is optional. Setting both is refused rather than guessed.
func loadSanctions(getenv envLookup, cfg *wiring.Config) error {
	disabled := getenv("SANCTIONS_DISABLED")
	if disabled != "" && disabled != "true" && disabled != "false" {
		return fmt.Errorf(`SANCTIONS_DISABLED must be "true", "false" or unset, got %q`, disabled)
	}
	cfg.SanctionsListFile = getenv("SANCTIONS_LIST_FILE")
	if disabled == "true" && cfg.SanctionsListFile != "" {
		return errors.New("SANCTIONS_DISABLED=true and SANCTIONS_LIST_FILE are both set; pick one")
	}
	if cfg.Network == "main" && cfg.SanctionsListFile == "" && disabled != "true" {
		return errors.New("SANCTIONS_LIST_FILE is required on NETWORK=main (set SANCTIONS_DISABLED=true to run without sanctions screening)")
	}
	return nil
}

// minAdminAPITokenBytes matches the TS overlay's shared-secret floor (overlay/src/secrets.ts).
const minAdminAPITokenBytes = 32

// checkAdminAPIToken refuses a set ADMIN_API_TOKEN that is short or holds whitespace or control characters: the
// bearer bypasses the signed gate, so a guessable one opens it, and a mounted secret with a trailing newline never
// matches the caller's copy. Unset is fine (no bearer is accepted).
func checkAdminAPIToken(tok string) error {
	if tok == "" {
		return nil
	}
	if len(tok) < minAdminAPITokenBytes {
		return fmt.Errorf("ADMIN_API_TOKEN must be at least %d bytes when set", minAdminAPITokenBytes)
	}
	for _, r := range tok {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return errors.New("ADMIN_API_TOKEN must not contain whitespace or control characters")
		}
	}
	return nil
}

// sanctionsWarning is the startup warning for a node that screens nobody ("" when a list is configured). loadConfig
// lets that through on main only with SANCTIONS_DISABLED=true.
func sanctionsWarning(cfg wiring.Config) string {
	if cfg.SanctionsListFile != "" {
		return ""
	}
	if cfg.Network == "main" {
		return "mandala overlay-go: WARNING: SANCTIONS_DISABLED=true on NETWORK=main — sanctions screening is OFF and no identity is ever refused as sanctioned. Set SANCTIONS_LIST_FILE."
	}
	return "mandala overlay-go: SANCTIONS_LIST_FILE is not set — sanctions screening is off on this test node."
}

// portPattern admits a decimal port with no sign, spaces or leading zeros, so the accepted string is canonical.
var portPattern = regexp.MustCompile(`^[1-9][0-9]{0,4}$`)

// parsePort reads PORT (V-8): blank -> 8080; a canonical integer 1..65535 is returned unchanged; anything else is a
// boot error. The live Q3 boot runs beside the TS P2 overlay on 8080, on another port (8081 when free).
func parsePort(raw string) (string, error) {
	if raw == "" {
		return defaultPort, nil
	}
	if portPattern.MatchString(raw) {
		if n, err := strconv.Atoi(raw); err == nil && n <= 65535 {
			return raw, nil
		}
	}
	return "", fmt.Errorf("PORT must be an integer from 1 to 65535, got %q", raw)
}
