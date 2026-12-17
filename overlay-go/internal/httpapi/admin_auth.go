package httpapi

// A13 / S4 — auth + narrowed CORS for the identity-bearing admin routes:
// GET /admin/registry, GET /admin/activity, and GET /admin/admission/:txid
// (registerAdmissionRoute in admin.go). GET /admin/registry returns the KYC
// identity list and /admin/activity returns linkage-derived counterparties.
// Every other /admin/* route (asset-state*, admin-history*, admin-summary*,
// authorities*, registry/beef/*, /admin/tokens) is the public audit surface R29
// wants and keeps the wildcard CORS in server.go's corsMiddleware with no auth —
// recovery must keep working without a console credential. The v2
// /admin/asset-auth* routes are not registered.
//
// The gate fails closed. A request passes with either
//   - a wallet-signed request from a MANDALA_ISSUER_KEYS identity (the console;
//     AdminRequestVerifier), or
//   - `Authorization: Bearer <ADMIN_API_TOKEN>` when that server-side token is
//     set (service callers such as fuelkeeper's sweeper; it never reaches a
//     browser).
// With neither configured nothing passes. The 401 body is
// {"error":"unauthorized"}, the shape overlay/src/adminAuth.ts also uses; the
// TS reference overlay still has the bearer-only gate.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/gofiber/fiber/v2"
)

const bearerPrefix = "Bearer "

// The signed-request headers (lib/src/adminRequest.ts sends them).
const (
	HeaderAdminIdentity  = "X-Mandala-Identity"
	HeaderAdminTimestamp = "X-Mandala-Timestamp"
	HeaderAdminNonce     = "X-Mandala-Nonce"
	HeaderAdminSignature = "X-Mandala-Signature"
)

// adminRequestTag versions the signed message; a new layout gets a new tag.
const adminRequestTag = "mandala-admin-v1"

// AdminRequestProtocol is the BRC-43 protocol the console signs admin requests under (lib/src/adminRequest.ts
// ADMIN_REQUEST_PROTOCOL), keyID = the request nonce, counterparty = this overlay's identity key. Security level 2 binds
// the derived key to the overlay key; the origin line in AdminRequestMessage binds the request to one overlay even
// where several share SERVER_PRIVATE_KEY (and so a key, but not a nonce store).
var AdminRequestProtocol = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "mandala admin request"}

// AdminRequestWindow is how far a signed request's timestamp may sit from the overlay's clock, either way.
const AdminRequestWindow = 120 * time.Second

// ErrAdminUnauthorized is every reason a signed request is refused (401). Any other Verify error is a nonce-store
// fault (503), so a Mongo outage is never reported as bad credentials.
var ErrAdminUnauthorized = errors.New("unauthorized")

// ErrAdminClockSkew is the one refusal the 401 names (CodeAdminClockSkew): an issuer's timestamp outside
// AdminRequestWindow. It is the failure an honest console hits (a VM clock after host sleep) and cannot otherwise tell
// from a revoked key or a replay. errors.Is(err, ErrAdminUnauthorized) holds for it.
var ErrAdminClockSkew = fmt.Errorf("%w: timestamp outside the %v window", ErrAdminUnauthorized, AdminRequestWindow)

// CodeAdminClockSkew is the 401 body's code for ErrAdminClockSkew.
const CodeAdminClockSkew = "ERR_ADMIN_CLOCK_SKEW"

// adminNonceTimeout bounds the nonce claim, so a stalled Mongo answers 503 instead of holding the request for the
// driver's server-selection timeout.
const adminNonceTimeout = 3 * time.Second

var (
	adminTimestampPattern = regexp.MustCompile(`^[0-9]{1,15}$`)
	// The nonce is also the BRC-43 keyID: hex or base64url, 16..128 characters.
	adminNoncePattern    = regexp.MustCompile(`^[0-9A-Za-z_-]{16,128}$`)
	adminIdentityPattern = regexp.MustCompile(`^0[23][0-9a-f]{64}$`)
)

// AdminRequestMessage is the byte string a console signs:
// "mandala-admin-v1\n<origin>\n<METHOD>\n<request target>\n<timestamp ms>\n<nonce>", where origin is the overlay's
// CanonicalOrigin (the console's configured overlay URL, the overlay's HOSTING_URL) and the request target is the path
// and query exactly as sent (Fiber's OriginalURL).
func AdminRequestMessage(origin, method, requestTarget, timestamp, nonce string) []byte {
	return []byte(adminRequestTag + "\n" + origin + "\n" + method + "\n" + requestTarget + "\n" + timestamp + "\n" + nonce)
}

// CanonicalOrigin reduces an http(s) URL to scheme://host[:port]: lower case, no userinfo, no default port (80 for
// http, 443 for https). lib/src/adminRequest.ts canonicalOrigin applies the same rules to the console's overlay URL.
// A URL without an http(s) scheme and a host is an error.
func CanonicalOrigin(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", fmt.Errorf("not a URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if (scheme != "http" && scheme != "https") || host == "" {
		return "", fmt.Errorf("%q is not an http(s) URL with a host", rawURL)
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host, nil
}

// AdminNonceStore records each signed request's (identity, nonce) so it is accepted once. It must be shared by every
// overlay replica (wiring.AdminNonceStore keeps it in Mongo under a TTL index).
type AdminNonceStore interface {
	// ClaimAdminNonce records the pair until expiresAt. fresh is false when it was already recorded.
	ClaimAdminNonce(ctx context.Context, identity, nonce string, expiresAt time.Time) (fresh bool, err error)
}

// AdminRequestVerifier checks a signed admin request against MANDALA_ISSUER_KEYS with this overlay's key.
type AdminRequestVerifier struct {
	pw           *wallet.ProtoWallet
	origin       string
	issuers      map[string]bool
	nonces       AdminNonceStore
	now          func() time.Time
	nonceTimeout time.Duration
}

// NewAdminRequestVerifier builds the verifier from SERVER_PRIVATE_KEY, HOSTING_URL (its CanonicalOrigin is the origin
// line every signature must carry), the parsed MANDALA_ISSUER_KEYS (canonical lowercase) and the shared nonce store. A
// nil now is time.Now.
func NewAdminRequestVerifier(serverPrivHex, hostingURL string, issuerKeys []string, nonces AdminNonceStore, now func() time.Time) (*AdminRequestVerifier, error) {
	if nonces == nil {
		return nil, errors.New("admin request verifier: nonce store is required")
	}
	origin, err := CanonicalOrigin(hostingURL)
	if err != nil {
		return nil, fmt.Errorf("admin request verifier: HOSTING_URL: %w", err)
	}
	priv, err := ec.PrivateKeyFromHex(serverPrivHex)
	if err != nil {
		return nil, fmt.Errorf("admin request verifier: server key: %w", err)
	}
	pw, err := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypePrivateKey, PrivateKey: priv})
	if err != nil {
		return nil, fmt.Errorf("admin request verifier: %w", err)
	}
	issuers := make(map[string]bool, len(issuerKeys))
	for _, k := range issuerKeys {
		issuers[k] = true
	}
	if now == nil {
		now = time.Now
	}
	return &AdminRequestVerifier{pw: pw, origin: origin, issuers: issuers, nonces: nonces, now: now, nonceTimeout: adminNonceTimeout}, nil
}

// Verify checks, cheapest first: the four headers' shapes, the identity is a trusted issuer, the timestamp is within
// AdminRequestWindow (ErrAdminClockSkew), then the BRC-42 signature over AdminRequestMessage (counterparty = the claimed
// identity), and only then claims the nonce, so an unauthenticated request never writes to the store. No EC work
// happens before the issuer and window checks pass; what remains (one derivation and one ECDSA verify for a request
// naming a public issuer key with a current timestamp) is for the per-IP limiter in front of the routes to bound.
func (v *AdminRequestVerifier) Verify(ctx context.Context, method, requestTarget string, header func(string) string) error {
	identity, ts, nonce, sigHex := header(HeaderAdminIdentity), header(HeaderAdminTimestamp), header(HeaderAdminNonce), header(HeaderAdminSignature)
	if !adminIdentityPattern.MatchString(identity) || !v.issuers[identity] {
		return ErrAdminUnauthorized
	}
	if !adminTimestampPattern.MatchString(ts) || !adminNoncePattern.MatchString(nonce) {
		return ErrAdminUnauthorized
	}
	ms, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrAdminUnauthorized
	}
	signedAt := time.UnixMilli(ms)
	if skew := v.now().Sub(signedAt); skew > AdminRequestWindow || skew < -AdminRequestWindow {
		return ErrAdminClockSkew
	}
	der, err := hex.DecodeString(sigHex)
	if err != nil {
		return ErrAdminUnauthorized
	}
	sig, err := ec.FromDER(der)
	if err != nil {
		return ErrAdminUnauthorized
	}
	signer, err := ec.PublicKeyFromString(identity)
	if err != nil {
		return ErrAdminUnauthorized
	}
	res, err := v.pw.VerifySignature(ctx, wallet.VerifySignatureArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID:   AdminRequestProtocol,
			KeyID:        nonce,
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: signer},
		},
		Data:      AdminRequestMessage(v.origin, method, requestTarget, ts, nonce),
		Signature: sig,
	}, "")
	if err != nil || res == nil || !res.Valid {
		return ErrAdminUnauthorized
	}
	// Held until the timestamp has left the window on every replica's clock, plus the same again for skew between
	// replicas; the TTL monitor only ever deletes late.
	claimCtx, cancel := context.WithTimeout(ctx, v.nonceTimeout)
	defer cancel()
	fresh, err := v.nonces.ClaimAdminNonce(claimCtx, identity, nonce, signedAt.Add(2*AdminRequestWindow))
	if err != nil {
		return fmt.Errorf("admin nonce store: %w", err)
	}
	if !fresh {
		return ErrAdminUnauthorized
	}
	return nil
}

// ParseBearerToken extracts the token from an `Authorization: Bearer
// <token>` header value. ok is false for any other shape (missing scheme,
// empty token).
func ParseBearerToken(header string) (token string, ok bool) {
	if !strings.HasPrefix(header, bearerPrefix) {
		return "", false
	}
	token = header[len(bearerPrefix):]
	return token, token != ""
}

// IsAdminAuthorized reports whether authorizationHeader carries the server-side
// bearer token. An unset token authorizes nothing (fail closed). The compare
// is arcingest.go's constantTimeEqual (same package) — the fast, non-secret
// length pre-check it does before subtle.ConstantTimeCompare's constant-time
// byte comparison is the same trade-off already accepted there for the Arcade
// callback token.
func IsAdminAuthorized(authorizationHeader, token string) bool {
	if token == "" {
		return false
	}
	provided, ok := ParseBearerToken(authorizationHeader)
	if !ok {
		return false
	}
	return constantTimeEqual(provided, token)
}

// AdminAuthMiddleware gates a route: the ADMIN_API_TOKEN bearer (when token is set) or a request signed for signed
// (when non-nil) passes; anything else is 401 {"error":"unauthorized"}, with "code": CodeAdminClockSkew added only for
// an issuer's out-of-window timestamp. A nonce-store fault or timeout is 503 {"error":"unavailable"}. With an empty token and a nil verifier every request is refused.
func AdminAuthMiddleware(token string, signed *AdminRequestVerifier) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if IsAdminAuthorized(c.Get(fiber.HeaderAuthorization), token) {
			return c.Next()
		}
		if signed != nil {
			err := signed.Verify(c.UserContext(), c.Method(), c.OriginalURL(), func(k string) string { return c.Get(k) })
			if err == nil {
				return c.Next()
			}
			if !errors.Is(err, ErrAdminUnauthorized) {
				log.Printf("httpapi: admin request refused, nonce store unavailable: %v", err)
				return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "unavailable"})
			}
			if errors.Is(err, ErrAdminClockSkew) {
				return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized", "code": CodeAdminClockSkew})
			}
		}
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
}

// adminGatedPath reports whether path is one of the identity-bearing admin
// routes narrowed CORS applies to. /admin/admission/ is matched by prefix
// (GET /admin/admission/:txid, registered by registerAdmissionRoute). Fiber
// routes case-insensitively and with trailing slashes stripped (CaseSensitive
// and StrictRouting are off), so the path is folded the same way first:
// /ADMIN/activity and /admin/activity/ reach the gated handler and must get the
// gated CORS too.
func adminGatedPath(path string) bool {
	p := strings.ToLower(path)
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	return p == "/admin/registry" || p == "/admin/activity" || strings.HasPrefix(p, "/admin/admission/")
}

func originOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return rawURL
	}
	return u.Scheme + "://" + u.Host
}

// isLoopbackURL reports whether rawURL's host is localhost or a loopback address.
func isLoopbackURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// ParseAdminCORSOrigins resolves ADMIN_CORS_ORIGINS: a trimmed, comma-separated
// list when non-blank, else hostingURL's origin — plus the two local Vite dev
// origins only when hostingURL itself is local, so a deployed overlay never
// admits a localhost console by default.
func ParseAdminCORSOrigins(raw, hostingURL string) []string {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		parts := strings.Split(trimmed, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if isLoopbackURL(hostingURL) {
		return []string{originOf(hostingURL), "http://127.0.0.1:5173", "http://localhost:5173"}
	}
	return []string{originOf(hostingURL)}
}

func containsOrigin(origins []string, origin string) bool {
	for _, o := range origins {
		if o == origin {
			return true
		}
	}
	return false
}
