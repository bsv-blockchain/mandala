package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
)

// tsVector is a signed admin request produced by @bsv/sdk 4.0.1's ProtoWallet.createSignature: the issuer
// (mandalatest.Issuer, 0x66…) signs, counterparty the overlay (mandalatest.Overlay, 0x0a…). lib/src/adminRequest.test.ts
// asserts the lib produces these exact bytes, so the two sides are pinned to one vector.
var tsVector = struct {
	origin, method, target, timestamp, nonce, signature string
}{
	origin:    testAdminOrigin,
	method:    "GET",
	target:    "/admin/activity?tokenId=abababababababababababababababababababababababababababababababab_0&limit=100",
	timestamp: "1765000000000",
	nonce:     "000102030405060708090a0b0c0d0e0f",
	signature: "304402207d1f5d61632db603fc8722e360f6e92570bcfa840e41daf939392530c5a7cd84022026ec3a1edd710a3121b0ddc6136a9392535cdada5e88d2a600887bdba5e7729b",
}

// testAdminOrigin is the overlay origin the test verifiers are built for (HOSTING_URL https://overlay.example).
const testAdminOrigin = "https://overlay.example"

// memNonces is the in-memory AdminNonceStore double (production uses the Mongo TTL collection).
type memNonces struct {
	mu   sync.Mutex
	seen map[string]time.Time
	err  error
}

func (m *memNonces) ClaimAdminNonce(_ context.Context, identity, nonce string, expiresAt time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	if m.seen == nil {
		m.seen = map[string]time.Time{}
	}
	k := identity + ":" + nonce
	if _, dup := m.seen[k]; dup {
		return false, nil
	}
	m.seen[k] = expiresAt
	return true, nil
}

func fixedClock(ms int64) func() time.Time { return func() time.Time { return time.UnixMilli(ms) } }

func testAdminVerifier(t *testing.T, nonces AdminNonceStore, now func() time.Time) *AdminRequestVerifier {
	t.Helper()
	v, err := NewAdminRequestVerifier(mandalatest.Overlay.PrivHex(), testAdminOrigin+"/", []string{mandalatest.Issuer.Identity}, nonces, now)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// signAdmin signs (testAdminOrigin, method, target, ts, nonce) as p with go-sdk's ProtoWallet, the way the lib does
// with its wallet.
func signAdmin(t *testing.T, p mandalatest.Party, method, target, ts, nonce string) string {
	t.Helper()
	return signAdminFor(t, p, testAdminOrigin, method, target, ts, nonce)
}

func signAdminFor(t *testing.T, p mandalatest.Party, origin, method, target, ts, nonce string) string {
	t.Helper()
	pw, err := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypePrivateKey, PrivateKey: p.Priv})
	if err != nil {
		t.Fatal(err)
	}
	res, err := pw.CreateSignature(context.Background(), wallet.CreateSignatureArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID:   AdminRequestProtocol,
			KeyID:        nonce,
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: mandalatest.Overlay.Priv.PubKey()},
		},
		Data: AdminRequestMessage(origin, method, target, ts, nonce),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	der, err := res.Signature.ToDER()
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(der)
}

func adminHeaders(identity, ts, nonce, sig string) map[string]string {
	return map[string]string{
		HeaderAdminIdentity: identity, HeaderAdminTimestamp: ts, HeaderAdminNonce: nonce, HeaderAdminSignature: sig,
	}
}

func headerGetter(h map[string]string) func(string) string {
	return func(k string) string { return h[k] }
}

func randomNonce(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// signedAdminReq builds a GET target request signed now by p.
func signedAdminReq(t *testing.T, p mandalatest.Party, target string) *http.Request {
	t.Helper()
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	nonce := randomNonce(t)
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for k, v := range adminHeaders(p.Identity, ts, nonce, signAdmin(t, p, http.MethodGet, target, ts, nonce)) {
		req.Header.Set(k, v)
	}
	return req
}

func TestAdminRequest_TSSDKVectorVerifies(t *testing.T) {
	ts, _ := strconv.ParseInt(tsVector.timestamp, 10, 64)
	v := testAdminVerifier(t, &memNonces{}, fixedClock(ts))
	h := adminHeaders(mandalatest.Issuer.Identity, tsVector.timestamp, tsVector.nonce, tsVector.signature)
	if err := v.Verify(context.Background(), tsVector.method, tsVector.target, headerGetter(h)); err != nil {
		t.Fatalf("the @bsv/sdk-signed vector must verify: %v", err)
	}
}

// BRC-42 symmetry, Go side: go-sdk signing as the issuer toward the overlay yields the same RFC 6979 signature @bsv/sdk
// produced, and the overlay verifies it with counterparty = the issuer.
func TestAdminRequest_GoRoundTripMatchesTheTSVector(t *testing.T) {
	got := signAdmin(t, mandalatest.Issuer, tsVector.method, tsVector.target, tsVector.timestamp, tsVector.nonce)
	if got != tsVector.signature {
		t.Fatalf("go-sdk signature = %s\nwant @bsv/sdk's  %s", got, tsVector.signature)
	}
}

func TestAdminRequest_Rejections(t *testing.T) {
	const now = int64(1765000000000)
	nowStr := strconv.FormatInt(now, 10)
	issuer, rogue := mandalatest.Issuer, mandalatest.Rogue
	target := "/admin/registry"
	nonce := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	good := signAdmin(t, issuer, "GET", target, nowStr, nonce)
	at := func(ms int64) string { return strconv.FormatInt(ms, 10) }
	cases := []struct {
		name           string
		method, target string
		h              map[string]string
	}{
		{"no headers", "GET", target, map[string]string{}},
		{"identity not an issuer", "GET", target, adminHeaders(rogue.Identity, nowStr, nonce, signAdmin(t, rogue, "GET", target, nowStr, nonce))},
		{"issuer key claimed, rogue signed", "GET", target, adminHeaders(issuer.Identity, nowStr, nonce, signAdmin(t, rogue, "GET", target, nowStr, nonce))},
		{"uppercase identity", "GET", target, adminHeaders(strings.ToUpper(issuer.Identity), nowStr, nonce, good)},
		{"other path", "GET", "/admin/activity", adminHeaders(issuer.Identity, nowStr, nonce, good)},
		{"other query", "GET", target + "?x=1", adminHeaders(issuer.Identity, nowStr, nonce, good)},
		{"other method", "POST", target, adminHeaders(issuer.Identity, nowStr, nonce, good)},
		{"other nonce", "GET", target, adminHeaders(issuer.Identity, nowStr, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", good)},
		{"signed for another overlay sharing the key", "GET", target, adminHeaders(issuer.Identity, nowStr, nonce, signAdminFor(t, issuer, "https://other.example", "GET", target, nowStr, nonce))},
		{"too old", "GET", target, adminHeaders(issuer.Identity, at(now-121_000), nonce, signAdmin(t, issuer, "GET", target, at(now-121_000), nonce))},
		{"too new", "GET", target, adminHeaders(issuer.Identity, at(now+121_000), nonce, signAdmin(t, issuer, "GET", target, at(now+121_000), nonce))},
		{"timestamp not decimal", "GET", target, adminHeaders(issuer.Identity, "+"+nowStr, nonce, signAdmin(t, issuer, "GET", target, "+"+nowStr, nonce))},
		{"short nonce", "GET", target, adminHeaders(issuer.Identity, nowStr, "abc", signAdmin(t, issuer, "GET", target, nowStr, "abc"))},
		{"signature not hex", "GET", target, adminHeaders(issuer.Identity, nowStr, nonce, "zz")},
		{"signature not DER", "GET", target, adminHeaders(issuer.Identity, nowStr, nonce, "3044")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := testAdminVerifier(t, &memNonces{}, fixedClock(now))
			if err := v.Verify(context.Background(), tc.method, tc.target, headerGetter(tc.h)); !errors.Is(err, ErrAdminUnauthorized) {
				t.Fatalf("err = %v, want ErrAdminUnauthorized", err)
			}
		})
	}
	t.Run("out of window is ErrAdminClockSkew, before any signature work", func(t *testing.T) {
		for _, ms := range []int64{now - 121_000, now + 121_000} {
			v := testAdminVerifier(t, &memNonces{}, fixedClock(now))
			// A garbage signature: the skew must be reported without looking at it.
			h := adminHeaders(issuer.Identity, at(ms), nonce, "zz")
			if err := v.Verify(context.Background(), "GET", target, headerGetter(h)); !errors.Is(err, ErrAdminClockSkew) || !errors.Is(err, ErrAdminUnauthorized) {
				t.Fatalf("ts %d: err = %v, want ErrAdminClockSkew (an ErrAdminUnauthorized)", ms, err)
			}
		}
		// A non-issuer is refused as unauthorized even when its clock is off: membership is checked first.
		v := testAdminVerifier(t, &memNonces{}, fixedClock(now))
		h := adminHeaders(rogue.Identity, at(now-121_000), nonce, "zz")
		if err := v.Verify(context.Background(), "GET", target, headerGetter(h)); errors.Is(err, ErrAdminClockSkew) || !errors.Is(err, ErrAdminUnauthorized) {
			t.Fatalf("non-issuer: err = %v, want plain ErrAdminUnauthorized", err)
		}
	})
	t.Run("edges of the window pass", func(t *testing.T) {
		for _, ms := range []int64{now - 120_000, now + 120_000} {
			v := testAdminVerifier(t, &memNonces{}, fixedClock(now))
			h := adminHeaders(issuer.Identity, at(ms), nonce, signAdmin(t, issuer, "GET", target, at(ms), nonce))
			if err := v.Verify(context.Background(), "GET", target, headerGetter(h)); err != nil {
				t.Fatalf("ts %d: %v", ms, err)
			}
		}
	})
}

func TestAdminRequest_ReplayIsRefused(t *testing.T) {
	const now = int64(1765000000000)
	nonces := &memNonces{}
	v := testAdminVerifier(t, nonces, fixedClock(now))
	ts := strconv.FormatInt(now, 10)
	nonce := randomNonce(t)
	h := adminHeaders(mandalatest.Issuer.Identity, ts, nonce, signAdmin(t, mandalatest.Issuer, "GET", "/admin/registry", ts, nonce))
	if err := v.Verify(context.Background(), "GET", "/admin/registry", headerGetter(h)); err != nil {
		t.Fatalf("first use: %v", err)
	}
	if err := v.Verify(context.Background(), "GET", "/admin/registry", headerGetter(h)); !errors.Is(err, ErrAdminUnauthorized) {
		t.Fatalf("replay: err = %v, want ErrAdminUnauthorized", err)
	}
	// The nonce is held past the far edge of the window, so it cannot be replayed while its timestamp still passes.
	exp := nonces.seen[mandalatest.Issuer.Identity+":"+nonce]
	if !exp.After(time.UnixMilli(now).Add(AdminRequestWindow)) {
		t.Fatalf("nonce expiresAt = %v, want after ts + window", exp)
	}
}

func TestAdminRequest_BadSignatureNeverReachesTheNonceStore(t *testing.T) {
	const now = int64(1765000000000)
	nonces := &memNonces{}
	v := testAdminVerifier(t, nonces, fixedClock(now))
	h := adminHeaders(mandalatest.Issuer.Identity, strconv.FormatInt(now, 10), randomNonce(t),
		signAdmin(t, mandalatest.Rogue, "GET", "/admin/registry", strconv.FormatInt(now, 10), "x"))
	_ = v.Verify(context.Background(), "GET", "/admin/registry", headerGetter(h))
	if len(nonces.seen) != 0 {
		t.Fatal("an unauthenticated request must not write a nonce")
	}
}

func TestAdminRequest_NonceStoreFaultIsNotUnauthorized(t *testing.T) {
	const now = int64(1765000000000)
	v := testAdminVerifier(t, &memNonces{err: errors.New("mongo down")}, fixedClock(now))
	ts, nonce := strconv.FormatInt(now, 10), randomNonce(t)
	h := adminHeaders(mandalatest.Issuer.Identity, ts, nonce, signAdmin(t, mandalatest.Issuer, "GET", "/admin/registry", ts, nonce))
	err := v.Verify(context.Background(), "GET", "/admin/registry", headerGetter(h))
	if err == nil || errors.Is(err, ErrAdminUnauthorized) {
		t.Fatalf("err = %v, want a store fault distinct from ErrAdminUnauthorized", err)
	}
}

func TestNewAdminRequestVerifier_RefusesMissingParts(t *testing.T) {
	if _, err := NewAdminRequestVerifier("zz", testAdminOrigin, []string{mandalatest.Issuer.Identity}, &memNonces{}, nil); err == nil {
		t.Fatal("bad server key: want an error")
	}
	if _, err := NewAdminRequestVerifier(mandalatest.Overlay.PrivHex(), testAdminOrigin, []string{mandalatest.Issuer.Identity}, nil, nil); err == nil {
		t.Fatal("nil nonce store: want an error")
	}
	for _, bad := range []string{"", "localhost:8081", "overlay.example", "ftp://overlay.example"} {
		if _, err := NewAdminRequestVerifier(mandalatest.Overlay.PrivHex(), bad, []string{mandalatest.Issuer.Identity}, &memNonces{}, nil); err == nil {
			t.Fatalf("hosting URL %q: want an error (no http(s) origin to bind signatures to)", bad)
		}
	}
}

// --- the gate on the routes -------------------------------------------------------------------------------------

func TestAdminGate_FailsClosedWithNothingConfigured(t *testing.T) {
	app := newServer(&stubSubmitter{}, &stubLookuper{}, &stubAdminStore{}, nil,
		WithAdmissionStore(&stubAdmissionStore{}, nil))
	for _, target := range []string{"/admin/registry", "/admin/admission/" + strings.Repeat("a", 64)} {
		resp := doRequest(t, app, httptest.NewRequest(http.MethodGet, target, nil))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401 with neither ADMIN_API_TOKEN nor a verifier", target, resp.StatusCode)
		}
	}
}

func TestAdminGate_SignedRequestPassesAndIsSingleUse(t *testing.T) {
	store := &stubAdminStore{rows: []mandala.KYCRow{{IdentityKey: "02aa", Status: "admitted"}}}
	app := newServer(&stubSubmitter{}, &stubLookuper{}, store, nil,
		WithAdminRequestVerifier(testAdminVerifier(t, &memNonces{}, time.Now)))
	req := signedAdminReq(t, mandalatest.Issuer, "/admin/registry")
	replay := req.Clone(context.Background())
	if resp := doRequest(t, app, req); resp.StatusCode != http.StatusOK {
		t.Fatalf("signed: status = %d, want 200", resp.StatusCode)
	}
	if resp := doRequest(t, app, replay); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed: status = %d, want 401", resp.StatusCode)
	}
}

func TestAdminGate_SignatureCoversTheQueryAsSent(t *testing.T) {
	fx, _, _, _, _ := actTwoTokens(t)
	app := newServer(nil, nil, nil, nil, WithActivity(fx, fx.findRawTxs),
		WithAdminRequestVerifier(testAdminVerifier(t, &memNonces{}, time.Now)))
	req := signedAdminReq(t, mandalatest.Issuer, "/admin/activity?limit=5")
	req.URL.RawQuery = "limit=6"
	req.RequestURI = ""
	if resp := doRequest(t, app, req); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("query changed after signing: status = %d, want 401", resp.StatusCode)
	}
}

func TestAdminGate_BearerStillServesServiceCallers(t *testing.T) {
	app := newServer(&stubSubmitter{}, &stubLookuper{}, &stubAdminStore{}, nil,
		WithAdminAPIToken("svc"), WithAdminRequestVerifier(testAdminVerifier(t, &memNonces{}, time.Now)))
	req := httptest.NewRequest(http.MethodGet, "/admin/registry", nil)
	req.Header.Set("Authorization", "Bearer svc")
	if resp := doRequest(t, app, req); resp.StatusCode != http.StatusOK {
		t.Fatalf("bearer: status = %d, want 200", resp.StatusCode)
	}
	if resp := doRequest(t, app, signedAdminReq(t, mandalatest.Issuer, "/admin/registry")); resp.StatusCode != http.StatusOK {
		t.Fatalf("signed beside a bearer token: status = %d, want 200", resp.StatusCode)
	}
}

func TestAdminGate_NonceStoreFaultIs503(t *testing.T) {
	app := newServer(&stubSubmitter{}, &stubLookuper{}, &stubAdminStore{}, nil,
		WithAdminRequestVerifier(testAdminVerifier(t, &memNonces{err: errors.New("mongo down")}, time.Now)))
	resp := doRequest(t, app, signedAdminReq(t, mandalatest.Issuer, "/admin/registry"))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
}

// Fiber routes case-insensitively and ignores trailing slashes, so every spelling that reaches a gated handler must
// also get the gated CORS (no wildcard, no Private-Network) and the auth gate.
func TestAdminGate_PathVariantsGetNarrowedCORSAndAuth(t *testing.T) {
	fx, _, _, _, _ := actTwoTokens(t)
	app := newServer(&stubSubmitter{}, &stubLookuper{}, &stubAdminStore{}, nil,
		WithActivity(fx, fx.findRawTxs), WithAdmissionStore(&stubAdmissionStore{}, nil),
		WithAdminCORSOrigins([]string{"https://console.example"}))
	for _, target := range []string{
		"/ADMIN/activity", "/admin/activity/", "/admin/activity//", "/Admin/Registry", "/admin/registry/",
		"/admin/ADMISSION/" + strings.Repeat("a", 64), "/admin/admission/" + strings.Repeat("a", 64) + "/",
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Origin", "https://evil.example")
		resp := doRequest(t, app, req)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", target, resp.StatusCode)
		}
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s: Access-Control-Allow-Origin = %q, want none", target, got)
		}
		if got := resp.Header.Get("Access-Control-Allow-Private-Network"); got != "" {
			t.Errorf("%s: Access-Control-Allow-Private-Network = %q, want none", target, got)
		}
	}
}

func TestAdminCORS_PreflightAllowsTheSignedRequestHeaders(t *testing.T) {
	app := newServer(&stubSubmitter{}, &stubLookuper{}, &stubAdminStore{}, nil, WithAdminCORSOrigins([]string{"https://console.example"}))
	req := httptest.NewRequest(http.MethodOptions, "/admin/registry", nil)
	req.Header.Set("Origin", "https://console.example")
	resp := doRequest(t, app, req)
	allowed := resp.Header.Get("Access-Control-Allow-Headers")
	for _, h := range []string{HeaderAdminIdentity, HeaderAdminTimestamp, HeaderAdminNonce, HeaderAdminSignature} {
		if !strings.Contains(allowed, h) {
			t.Errorf("Access-Control-Allow-Headers = %q, missing %s", allowed, h)
		}
	}
}

// testAdminToken is the bearer the handler tests pass the gate with, so they exercise the real gate rather than an
// open one.
const testAdminToken = "test-admin-token"

func withTestAdmin() ServerOption { return WithAdminAPIToken(testAdminToken) }

// adminGet is a GET carrying the test bearer.
func adminGet(target string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	return req
}

// testAdminHdr is adminGet's bearer as a header map (actGet/tokGet).
var testAdminHdr = map[string]string{"Authorization": "Bearer " + testAdminToken}

// blockingNonces never answers until its context ends, like a Mongo with no reachable primary.
type blockingNonces struct{}

func (blockingNonces) ClaimAdminNonce(ctx context.Context, _, _ string, _ time.Time) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

func TestAdminRequest_NonceClaimIsBounded(t *testing.T) {
	v := testAdminVerifier(t, blockingNonces{}, time.Now)
	v.nonceTimeout = 50 * time.Millisecond
	app := newServer(&stubSubmitter{}, &stubLookuper{}, &stubAdminStore{}, nil, WithAdminRequestVerifier(v))
	start := time.Now()
	resp := doRequest(t, app, signedAdminReq(t, mandalatest.Issuer, "/admin/registry"))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v: the nonce claim must give up at its deadline", d)
	}
	if v2 := testAdminVerifier(t, &memNonces{}, time.Now); v2.nonceTimeout != 3*time.Second {
		t.Fatalf("default nonce deadline = %v, want 3s", v2.nonceTimeout)
	}
}

func TestAdminGate_ClockSkewHasItsOwnCode(t *testing.T) {
	app := newServer(&stubSubmitter{}, &stubLookuper{}, &stubAdminStore{}, nil,
		WithAdminRequestVerifier(testAdminVerifier(t, &memNonces{}, time.Now)))
	ts := strconv.FormatInt(time.Now().Add(-10*time.Minute).UnixMilli(), 10)
	nonce := randomNonce(t)
	req := httptest.NewRequest(http.MethodGet, "/admin/registry", nil)
	for k, v := range adminHeaders(mandalatest.Issuer.Identity, ts, nonce, signAdmin(t, mandalatest.Issuer, "GET", "/admin/registry", ts, nonce)) {
		req.Header.Set(k, v)
	}
	resp := doRequest(t, app, req)
	body := decodeJSON(t, resp)
	if resp.StatusCode != http.StatusUnauthorized || body["error"] != "unauthorized" || body["code"] != CodeAdminClockSkew {
		t.Fatalf("%d %v, want 401 {error: unauthorized, code: %s}", resp.StatusCode, body, CodeAdminClockSkew)
	}
	// Any other refusal keeps the bare body.
	resp = doRequest(t, app, httptest.NewRequest(http.MethodGet, "/admin/registry", nil))
	if body := decodeJSON(t, resp); len(body) != 1 || body["error"] != "unauthorized" {
		t.Fatalf("unsigned: %v, want exactly {error: unauthorized}", body)
	}
}

func TestAdminCORS_PreflightIsCached(t *testing.T) {
	app := newServer(&stubSubmitter{}, &stubLookuper{}, &stubAdminStore{}, nil, WithAdminCORSOrigins([]string{"https://console.example"}))
	req := httptest.NewRequest(http.MethodOptions, "/admin/registry", nil)
	req.Header.Set("Origin", "https://console.example")
	if got := doRequest(t, app, req).Header.Get("Access-Control-Max-Age"); got != "600" {
		t.Fatalf("Access-Control-Max-Age = %q, want 600 (every signed read would otherwise cost a preflight)", got)
	}
}

func TestCanonicalOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://Overlay.Example/x?y":  "https://overlay.example",
		"https://overlay.example:443/": "https://overlay.example",
		"http://localhost:80":          "http://localhost",
		"http://127.0.0.1:8081/":       "http://127.0.0.1:8081",
		"HTTP://user@host:9/":          "http://host:9",
		"http://[::1]:8081":            "http://[::1]:8081",
	} {
		if got, err := CanonicalOrigin(in); err != nil || got != want {
			t.Errorf("CanonicalOrigin(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}
