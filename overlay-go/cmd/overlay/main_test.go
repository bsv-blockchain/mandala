package main

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirdeggen/mandala/overlay-go/internal/wiring"
)

const (
	keyG  = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798" // secp256k1 G
	key2G = "02c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5" // 2G
)

// envMap adapts a map into the envLookup shape loadConfig expects, so tests never touch the process environment.
func envMap(vars map[string]string) envLookup {
	return func(name string) string { return vars[name] }
}

// requiredEnv is the minimal set loadConfig needs; MANDALA_ISSUER_KEYS is required since Q3.
func requiredEnv() map[string]string {
	return map[string]string{
		"NODE_NAME":           "mandala_q3",
		"SERVER_PRIVATE_KEY":  "deadbeef",
		"HOSTING_URL":         "http://localhost:8081",
		"MONGO_URL":           "mongodb://localhost:27017",
		"NETWORK":             "test",
		"MANDALA_ISSUER_KEYS": `["` + keyG + `"]`,
	}
}

func TestLoadConfigReadsArcadeCallbackToken(t *testing.T) {
	vars := requiredEnv()
	vars["ARCADE_CALLBACK_TOKEN"] = "shh-secret"
	cfg, err := loadConfig(envMap(vars))
	if err != nil || cfg.ArcadeCallbackToken != "shh-secret" {
		t.Fatalf("cfg.ArcadeCallbackToken = %q, err %v", cfg.ArcadeCallbackToken, err)
	}
}

func TestLoadConfigArcadeCallbackTokenDefaultsEmpty(t *testing.T) {
	cfg, err := loadConfig(envMap(requiredEnv()))
	if err != nil || cfg.ArcadeCallbackToken != "" {
		t.Fatalf("cfg.ArcadeCallbackToken = %q, err %v", cfg.ArcadeCallbackToken, err)
	}
}

// EVICTION_SETTLE_DELAY is a Go duration; unset leaves the worker's default (0); anything else is refused.
func TestLoadConfigEvictionSettleDelay(t *testing.T) {
	cfg, err := loadConfig(envMap(requiredEnv()))
	if err != nil || cfg.EvictionSettleDelay != 0 {
		t.Fatalf("unset: %v, %v", cfg.EvictionSettleDelay, err)
	}
	vars := requiredEnv()
	vars["EVICTION_SETTLE_DELAY"] = "90s"
	if cfg, err := loadConfig(envMap(vars)); err != nil || cfg.EvictionSettleDelay != 90*time.Second {
		t.Fatalf("90s: %v, %v", cfg.EvictionSettleDelay, err)
	}
	for _, bad := range []string{"ten minutes", "-1m", "0"} {
		vars["EVICTION_SETTLE_DELAY"] = bad
		if _, err := loadConfig(envMap(vars)); err == nil || !strings.Contains(err.Error(), "EVICTION_SETTLE_DELAY") {
			t.Fatalf("%q: err %v, want a refusal naming the variable", bad, err)
		}
	}
}

// The replica variables: OVERLAY_INSTANCE_ID is passed through when it is a valid id ("" lets wiring.Build use the
// hostname);
// OVERLAY_LEASE_TTL and OVERLAY_LEASE_RENEW_INTERVAL are positive Go durations (unset = wiring's defaults), and the TTL
// must be at least three renewal intervals once both are known.
func TestLoadConfigReplicaVariables(t *testing.T) {
	cfg, err := loadConfig(envMap(requiredEnv()))
	if err != nil || cfg.InstanceID != "" || cfg.LeaseTTL != 0 || cfg.LeaseRenewInterval != 0 {
		t.Fatalf("unset: %+v, %v", cfg, err)
	}
	vars := requiredEnv()
	vars["OVERLAY_INSTANCE_ID"] = "overlay-0"
	vars["OVERLAY_LEASE_TTL"] = "30s"
	vars["OVERLAY_LEASE_RENEW_INTERVAL"] = "10s"
	cfg, err = loadConfig(envMap(vars))
	if err != nil || cfg.InstanceID != "overlay-0" || cfg.LeaseTTL != 30*time.Second || cfg.LeaseRenewInterval != 10*time.Second {
		t.Fatalf("set: %+v, %v", cfg, err)
	}
	for _, bad := range []string{"$HOSTNAME", "$(POD_NAME)", "-x", "a b", strings.Repeat("x", 129)} {
		vars := requiredEnv()
		vars["OVERLAY_INSTANCE_ID"] = bad
		if _, err := loadConfig(envMap(vars)); err == nil || !strings.Contains(err.Error(), "OVERLAY_INSTANCE_ID") {
			t.Fatalf("OVERLAY_INSTANCE_ID=%q: err %v, want a refusal naming the variable", bad, err)
		}
	}
	for _, name := range []string{"OVERLAY_LEASE_TTL", "OVERLAY_LEASE_RENEW_INTERVAL"} {
		for _, bad := range []string{"soon", "-5s", "0"} {
			vars := requiredEnv()
			vars[name] = bad
			if _, err := loadConfig(envMap(vars)); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("%s=%q: err %v, want a refusal naming the variable", name, bad, err)
			}
		}
	}
	for _, pair := range [][2]string{{"10s", "5s"}, {"10s", ""}, {"", "6s"}} {
		vars := requiredEnv()
		if pair[0] != "" {
			vars["OVERLAY_LEASE_TTL"] = pair[0]
		}
		if pair[1] != "" {
			vars["OVERLAY_LEASE_RENEW_INTERVAL"] = pair[1]
		}
		if _, err := loadConfig(envMap(vars)); err == nil || !strings.Contains(err.Error(), "three") {
			t.Fatalf("TTL %q renew %q: err %v, want the 3:1 refusal", pair[0], pair[1], err)
		}
	}
}

func TestLoadConfigMissingRequiredVarFails(t *testing.T) {
	vars := requiredEnv()
	delete(vars, "NODE_NAME")
	if _, err := loadConfig(envMap(vars)); err == nil || err.Error() != "missing required environment variable: NODE_NAME" {
		t.Fatalf("err = %v", err)
	}
}

const strongAdminToken = "0123456789abcdef0123456789abcdef" // 32 bytes

func TestLoadConfigReadsAdminAPIToken(t *testing.T) {
	vars := requiredEnv()
	vars["ADMIN_API_TOKEN"] = strongAdminToken
	cfg, err := loadConfig(envMap(vars))
	if err != nil || cfg.AdminAPIToken != strongAdminToken {
		t.Fatalf("cfg.AdminAPIToken = %q, err %v", cfg.AdminAPIToken, err)
	}
}

// The bearer bypasses the signed gate, so a guessable or mangled one is a boot error, not a silent weakness.
func TestLoadConfigRejectsWeakAdminAPIToken(t *testing.T) {
	for name, tok := range map[string]string{
		"short":            "shh-console-token",
		"trailing newline": strongAdminToken + "\n",
		"inner space":      "0123456789abcdef 0123456789abcdef",
		"leading tab":      "\t" + strongAdminToken,
	} {
		t.Run(name, func(t *testing.T) {
			vars := requiredEnv()
			vars["ADMIN_API_TOKEN"] = tok
			if _, err := loadConfig(envMap(vars)); err == nil || !strings.Contains(err.Error(), "ADMIN_API_TOKEN") {
				t.Fatalf("err = %v, want an ADMIN_API_TOKEN boot error", err)
			}
		})
	}
}

// Signed admin requests are bound to HOSTING_URL's origin, so it must have one.
func TestLoadConfigRejectsHostingURLWithoutOrigin(t *testing.T) {
	for _, raw := range []string{"localhost:8081", "overlay.example", "ftp://overlay.example"} {
		vars := requiredEnv()
		vars["HOSTING_URL"] = raw
		if _, err := loadConfig(envMap(vars)); err == nil || !strings.Contains(err.Error(), "HOSTING_URL") {
			t.Fatalf("HOSTING_URL %q: err = %v, want a HOSTING_URL boot error", raw, err)
		}
	}
}

func TestLoadConfigAdminAPITokenDefaultsEmpty(t *testing.T) {
	cfg, err := loadConfig(envMap(requiredEnv()))
	if err != nil || cfg.AdminAPIToken != "" {
		t.Fatalf("cfg.AdminAPIToken = %q, err %v", cfg.AdminAPIToken, err)
	}
}

func TestLoadConfigReadsAdminCORSOrigins(t *testing.T) {
	vars := requiredEnv()
	vars["ADMIN_CORS_ORIGINS"] = "https://a.example, https://b.example"
	cfg, err := loadConfig(envMap(vars))
	if err != nil || !slices.Equal(cfg.AdminCORSOrigins, []string{"https://a.example", "https://b.example"}) {
		t.Fatalf("AdminCORSOrigins = %v, err %v", cfg.AdminCORSOrigins, err)
	}
}

func TestLoadConfigAdminCORSOriginsDefaultsToHostingURL(t *testing.T) {
	cfg, err := loadConfig(envMap(requiredEnv()))
	want := []string{"http://localhost:8081", "http://127.0.0.1:5173", "http://localhost:5173"}
	if err != nil || !slices.Equal(cfg.AdminCORSOrigins, want) {
		t.Fatalf("AdminCORSOrigins = %v, err %v", cfg.AdminCORSOrigins, err)
	}
}

// The TS parseIssuerKeys strings (overlay/src/bootConfig.ts:30-46, F/p2-parity §6), byte for byte, in input order.
func TestLoadConfigIssuerKeys(t *testing.T) {
	notCompressed := "MANDALA_ISSUER_KEYS[0] is not a compressed public key (02/03 + 64 hex)"
	for _, c := range []struct {
		name, raw, wantErr string
		want               []string
	}{
		{"unset", "", "MANDALA_ISSUER_KEYS is required (JSON array of compressed identity public keys)", nil},
		{"blank", "   ", "MANDALA_ISSUER_KEYS is required (JSON array of compressed identity public keys)", nil},
		{"not JSON", "02abc", "MANDALA_ISSUER_KEYS must be a JSON array of compressed public keys", nil},
		{"object", `{"k":1}`, "MANDALA_ISSUER_KEYS must be a JSON array of compressed public keys", nil},
		{"empty array", "[]", "MANDALA_ISSUER_KEYS must name at least one issuer key", nil},
		{"number element", "[7]", notCompressed, nil},
		{"uncompressed", `["04` + strings.Repeat("ab", 64) + `"]`, notCompressed, nil},
		{"uppercase", `["02` + strings.ToUpper(keyG[2:]) + `"]`, "MANDALA_ISSUER_KEYS[0] must be lowercase hex", nil},
		{"no curve point (x = 5)", `["02` + strings.Repeat("00", 31) + `05"]`, "MANDALA_ISSUER_KEYS[0] is not a valid public key", nil},
		{"duplicate", `["` + keyG + `","` + keyG + `"]`, "MANDALA_ISSUER_KEYS[1] is a duplicate", nil},
		{"second element bad", `["` + keyG + `",7]`, "MANDALA_ISSUER_KEYS[1] is not a compressed public key (02/03 + 64 hex)", nil},
		{"valid, input order kept", `["` + key2G + `","` + keyG + `"]`, "", []string{key2G, keyG}},
	} {
		t.Run(c.name, func(t *testing.T) {
			vars := requiredEnv()
			vars["MANDALA_ISSUER_KEYS"] = c.raw
			cfg, err := loadConfig(envMap(vars))
			if c.wantErr != "" {
				if err == nil || err.Error() != c.wantErr {
					t.Fatalf("err = %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil || !slices.Equal(cfg.IssuerKeys, c.want) {
				t.Fatalf("IssuerKeys = %v, err %v; want %v", cfg.IssuerKeys, err, c.want)
			}
		})
	}
}

// The plan-defined MANDALA_TOKEN_ALLOWLIST strings (V-3, A1.5).
func TestLoadConfigTokenAllowlist(t *testing.T) {
	txA := strings.Repeat("ab", 32)
	for _, c := range []struct {
		name, raw, wantErr string
		want               []string
		wantSet            bool
	}{
		{"unset follows every token", "", "", nil, false},
		{"blank follows every token", "  ", "", nil, false},
		{"[] hosts no token", "[]", "", []string{}, true},
		{"one txid", `["` + txA + `"]`, "", []string{txA}, true},
		{"not an array", `{}`, "MANDALA_TOKEN_ALLOWLIST must be a JSON array of deploy txids", nil, false},
		{"a token id, not a txid", `["` + txA + `_0"]`, "MANDALA_TOKEN_ALLOWLIST[0] is not a deploy txid (64 lowercase hex)", nil, false},
		{"uppercase", `["` + strings.ToUpper(txA) + `"]`, "MANDALA_TOKEN_ALLOWLIST[0] is not a deploy txid (64 lowercase hex)", nil, false},
		{"duplicate", `["` + txA + `","` + txA + `"]`, "MANDALA_TOKEN_ALLOWLIST[1] is a duplicate", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			vars := requiredEnv()
			vars["MANDALA_TOKEN_ALLOWLIST"] = c.raw
			cfg, err := loadConfig(envMap(vars))
			if c.wantErr != "" {
				if err == nil || err.Error() != c.wantErr {
					t.Fatalf("err = %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil || cfg.TokenAllowlistSet != c.wantSet || !slices.Equal(cfg.TokenAllowlist, c.want) ||
				(c.wantSet && cfg.TokenAllowlist == nil) {
				t.Fatalf("allowlist = %v set %v, err %v; want %v set %v", cfg.TokenAllowlist, cfg.TokenAllowlistSet, err, c.want, c.wantSet)
			}
		})
	}
}

// Required vars and NETWORK are checked before the issuer keys, which are checked before the allowlist.
func TestLoadConfigCheckOrder(t *testing.T) {
	vars := requiredEnv()
	delete(vars, "NETWORK")
	vars["MANDALA_ISSUER_KEYS"] = "[]"
	if _, err := loadConfig(envMap(vars)); err == nil || err.Error() != "missing required environment variable: NETWORK" {
		t.Fatalf("missing NETWORK first: %v", err)
	}
	vars = requiredEnv()
	vars["NETWORK"] = "regtest"
	vars["MANDALA_ISSUER_KEYS"] = "[]"
	if _, err := loadConfig(envMap(vars)); err == nil || err.Error() != `NETWORK must be "main" or "test", got "regtest"` {
		t.Fatalf("NETWORK value before the keys: %v", err)
	}
	vars = requiredEnv()
	vars["MANDALA_ISSUER_KEYS"] = "[]"
	vars["MANDALA_TOKEN_ALLOWLIST"] = "{}"
	if _, err := loadConfig(envMap(vars)); err == nil || err.Error() != "MANDALA_ISSUER_KEYS must name at least one issuer key" {
		t.Fatalf("issuer keys before the allowlist: %v", err)
	}
}

// SANCTIONS_LIST_FILE is required on main unless SANCTIONS_DISABLED=true says so explicitly; on test it is optional.
// loadConfig takes the path as given: Build reads and validates the file.
func TestLoadConfigSanctions(t *testing.T) {
	const required = `SANCTIONS_LIST_FILE is required on NETWORK=main (set SANCTIONS_DISABLED=true to run without sanctions screening)`
	cases := []struct {
		name     string
		network  string
		file     string
		disabled string
		wantFile string
		err      string
	}{
		{"main without a list", "main", "", "", "", required},
		{"main with disabled=false", "main", "", "false", "", required},
		{"main with a list", "main", "/etc/mandala/sanctions.json", "", "/etc/mandala/sanctions.json", ""},
		{"main disabled explicitly", "main", "", "true", "", ""},
		{"test without a list", "test", "", "", "", ""},
		{"test with a list", "test", "/s.json", "", "/s.json", ""},
		{"disabled is not a boolean", "test", "", "yes", "", `SANCTIONS_DISABLED must be "true", "false" or unset, got "yes"`},
		{"disabled and a list", "main", "/s.json", "true", "", "SANCTIONS_DISABLED=true and SANCTIONS_LIST_FILE are both set; pick one"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vars := requiredEnv()
			vars["NETWORK"] = tc.network
			vars["SANCTIONS_LIST_FILE"] = tc.file
			vars["SANCTIONS_DISABLED"] = tc.disabled
			if tc.network == "main" { // main also requires Arcade and its callback token (S5), checked before the list
				vars["ARCADE_URL"] = "https://arcade.example"
				vars["ARCADE_CALLBACK_TOKEN"] = strings.Repeat("t", 32)
			}
			cfg, err := loadConfig(envMap(vars))
			if tc.err != "" {
				if err == nil || err.Error() != tc.err {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || cfg.SanctionsListFile != tc.wantFile {
				t.Fatalf("SanctionsListFile = %q, err %v; want %q", cfg.SanctionsListFile, err, tc.wantFile)
			}
		})
	}
}

// Running without a list is a startup warning on either network; with one there is none.
func TestSanctionsWarning(t *testing.T) {
	if w := sanctionsWarning(wiring.Config{Network: "main"}); !strings.Contains(w, "SANCTIONS_DISABLED=true") {
		t.Fatalf("main, disabled: %q", w)
	}
	if w := sanctionsWarning(wiring.Config{Network: "test"}); !strings.Contains(w, "SANCTIONS_LIST_FILE is not set") {
		t.Fatalf("test, no list: %q", w)
	}
	if w := sanctionsWarning(wiring.Config{Network: "main", SanctionsListFile: "/s.json"}); w != "" {
		t.Fatalf("with a list: %q", w)
	}
}

func TestParsePort(t *testing.T) {
	for _, c := range []struct{ raw, want string }{{"", "8080"}, {"8081", "8081"}, {"1", "1"}, {"65535", "65535"}} {
		if got, err := parsePort(c.raw); err != nil || got != c.want {
			t.Fatalf("parsePort(%q) = %q, %v; want %q", c.raw, got, err, c.want)
		}
	}
	for _, raw := range []string{"0", "65536", "99999", "123456", "-1", "+80", "080", " 8081", "8081 ", "80a", "1e3", "http"} {
		_, err := parsePort(raw)
		want := `PORT must be an integer from 1 to 65535, got "` + raw + `"`
		if err == nil || err.Error() != want {
			t.Fatalf("parsePort(%q) err = %v, want %q", raw, err, want)
		}
	}
}

// The boot runs before the listener accepts a submit, and shutdown closes the app after the server drains
// (TS indexWiring.test.ts pins the same order). A source-order check: run() itself needs a live Mongo.
func TestRunBootsBeforeItListensAndClosesAfterShutdown(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	start := strings.Index(body, "func run() error {")
	if start < 0 {
		t.Fatal("main.go has no func run() error")
	}
	body = body[start:]
	prev := -1
	for _, s := range []string{
		"loadConfig(os.Getenv)",
		`parsePort(os.Getenv("PORT"))`,
		"checkKeySplit(",
		"httpapi.LimitsFromEnv(os.Getenv)",
		"wiring.Build(",
		"app.Start(",
		"len(app.Tokens.Registered())",
		"httpapi.New(app, httpapi.WithLimits(limits))",
		`fiberApp.Listen(":" + port)`,
		"fiberApp.ShutdownWithContext(",
		"stop(shutdownCtx, shutdownErr == nil)",
	} {
		i := strings.Index(body, s)
		if i < 0 {
			t.Fatalf("run() no longer contains %q", s)
		}
		if i <= prev {
			t.Fatalf("%q is out of boot order", s)
		}
		prev = i
	}
}

// SERVER_PRIVATE_KEY_FILE is the mounted-secret alternative to SERVER_PRIVATE_KEY: the file holds the hex key, and
// surrounding whitespace (a trailing newline from echo or a k8s secret) is stripped. Exactly one of the two is set.
func TestLoadConfigServerPrivateKeyFile(t *testing.T) {
	keyHex := strings.Repeat("0a", 32)
	write := func(t *testing.T, body string) string {
		t.Helper()
		path := t.TempDir() + "/overlay.key"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("file read and trimmed", func(t *testing.T) {
		vars := requiredEnv()
		delete(vars, "SERVER_PRIVATE_KEY")
		vars["SERVER_PRIVATE_KEY_FILE"] = write(t, keyHex+"\n")
		cfg, err := loadConfig(envMap(vars))
		if err != nil || cfg.ServerPrivKeyHex != keyHex {
			t.Fatalf("ServerPrivKeyHex = %q, err %v", cfg.ServerPrivKeyHex, err)
		}
	})
	t.Run("both set", func(t *testing.T) {
		vars := requiredEnv()
		vars["SERVER_PRIVATE_KEY_FILE"] = write(t, keyHex)
		want := "set only one of SERVER_PRIVATE_KEY and SERVER_PRIVATE_KEY_FILE"
		if _, err := loadConfig(envMap(vars)); err == nil || err.Error() != want {
			t.Fatalf("err = %v, want %q", err, want)
		}
	})
	t.Run("neither set", func(t *testing.T) {
		vars := requiredEnv()
		delete(vars, "SERVER_PRIVATE_KEY")
		want := "missing required environment variable: SERVER_PRIVATE_KEY (or SERVER_PRIVATE_KEY_FILE)"
		if _, err := loadConfig(envMap(vars)); err == nil || err.Error() != want {
			t.Fatalf("err = %v, want %q", err, want)
		}
	})
	t.Run("missing file", func(t *testing.T) {
		vars := requiredEnv()
		delete(vars, "SERVER_PRIVATE_KEY")
		vars["SERVER_PRIVATE_KEY_FILE"] = t.TempDir() + "/absent"
		if _, err := loadConfig(envMap(vars)); err == nil || !strings.HasPrefix(err.Error(), "SERVER_PRIVATE_KEY_FILE: ") {
			t.Fatalf("err = %v, want a SERVER_PRIVATE_KEY_FILE read error", err)
		}
	})
	t.Run("empty file", func(t *testing.T) {
		vars := requiredEnv()
		delete(vars, "SERVER_PRIVATE_KEY")
		vars["SERVER_PRIVATE_KEY_FILE"] = write(t, " \n")
		want := "SERVER_PRIVATE_KEY_FILE: file is empty"
		if _, err := loadConfig(envMap(vars)); err == nil || err.Error() != want {
			t.Fatalf("err = %v, want %q", err, want)
		}
	})
	// The key slot keeps its place in the first-missing order: after NODE_NAME, before HOSTING_URL.
	t.Run("order kept", func(t *testing.T) {
		vars := requiredEnv()
		delete(vars, "NODE_NAME")
		delete(vars, "SERVER_PRIVATE_KEY")
		delete(vars, "HOSTING_URL")
		want := "missing required environment variable: NODE_NAME"
		if _, err := loadConfig(envMap(vars)); err == nil || err.Error() != want {
			t.Fatalf("NODE_NAME first: err = %v, want %q", err, want)
		}
		vars = requiredEnv()
		delete(vars, "SERVER_PRIVATE_KEY")
		delete(vars, "HOSTING_URL")
		want = "missing required environment variable: SERVER_PRIVATE_KEY (or SERVER_PRIVATE_KEY_FILE)"
		if _, err := loadConfig(envMap(vars)); err == nil || err.Error() != want {
			t.Fatalf("key before HOSTING_URL: err = %v, want %q", err, want)
		}
	})
	// The inline variable is trimmed like the file: a CRLF .env or a trailing space boots the same key.
	t.Run("inline trimmed", func(t *testing.T) {
		vars := requiredEnv()
		vars["SERVER_PRIVATE_KEY"] = " " + keyHex + "\r\n"
		cfg, err := loadConfig(envMap(vars))
		if err != nil || cfg.ServerPrivKeyHex != keyHex {
			t.Fatalf("ServerPrivKeyHex = %q, err %v", cfg.ServerPrivKeyHex, err)
		}
	})
	t.Run("inline blank is unset", func(t *testing.T) {
		vars := requiredEnv()
		vars["SERVER_PRIVATE_KEY"] = " \n"
		vars["SERVER_PRIVATE_KEY_FILE"] = write(t, keyHex)
		cfg, err := loadConfig(envMap(vars))
		if err != nil || cfg.ServerPrivKeyHex != keyHex {
			t.Fatalf("ServerPrivKeyHex = %q, err %v", cfg.ServerPrivKeyHex, err)
		}
	})
}

// keySource names the variable the key came from, so boot errors point at what the operator actually set.
func TestKeySource(t *testing.T) {
	if got := keySource(envMap(map[string]string{"SERVER_PRIVATE_KEY": "ab"})); got != "SERVER_PRIVATE_KEY" {
		t.Fatalf("inline: %q", got)
	}
	if got := keySource(envMap(map[string]string{"SERVER_PRIVATE_KEY_FILE": "/k"})); got != "SERVER_PRIVATE_KEY_FILE" {
		t.Fatalf("file: %q", got)
	}
}

// The overlay key must not be a trusted issuer. On main that is a boot error; on test it is one loud warning and
// the boot continues (the shared-key testnet keeps running until it migrates).
func TestCheckKeySplit(t *testing.T) {
	gPriv := "0000000000000000000000000000000000000000000000000000000000000001"    // pub = keyG
	twoGPriv := "0000000000000000000000000000000000000000000000000000000000000002" // pub = key2G

	if warn, err := checkKeySplit("main", "SERVER_PRIVATE_KEY", twoGPriv, []string{keyG}); err != nil || warn != "" {
		t.Fatalf("distinct keys on main: warn %q, err %v", warn, err)
	}
	if warn, err := checkKeySplit("test", "SERVER_PRIVATE_KEY", twoGPriv, []string{keyG}); err != nil || warn != "" {
		t.Fatalf("distinct keys on test: warn %q, err %v", warn, err)
	}

	_, err := checkKeySplit("main", "SERVER_PRIVATE_KEY", gPriv, []string{key2G, keyG})
	if err == nil || !strings.Contains(err.Error(), keyG) || !strings.Contains(err.Error(), "MANDALA_ISSUER_KEYS") ||
		!strings.Contains(err.Error(), "NETWORK=main") {
		t.Fatalf("shared key on main: err = %v, want a boot error naming the key, MANDALA_ISSUER_KEYS and NETWORK=main", err)
	}

	warn, err := checkKeySplit("test", "SERVER_PRIVATE_KEY", gPriv, []string{keyG})
	if err != nil || !strings.Contains(warn, keyG) || !strings.Contains(warn, "MANDALA_ISSUER_KEYS") {
		t.Fatalf("shared key on test: warn %q, err %v; want a warning naming the key and MANDALA_ISSUER_KEYS", warn, err)
	}

	if _, err := checkKeySplit("test", "SERVER_PRIVATE_KEY", "not-hex", []string{keyG}); err == nil || !strings.HasPrefix(err.Error(), "SERVER_PRIVATE_KEY: ") {
		t.Fatalf("bad key: err = %v, want a SERVER_PRIVATE_KEY error", err)
	}

	// The messages name the source the key came from.
	if _, err := checkKeySplit("test", "SERVER_PRIVATE_KEY_FILE", "not-hex", []string{keyG}); err == nil ||
		!strings.HasPrefix(err.Error(), "SERVER_PRIVATE_KEY_FILE: ") {
		t.Fatalf("bad key from file: err = %v, want a SERVER_PRIVATE_KEY_FILE error", err)
	}
	if _, err := checkKeySplit("main", "SERVER_PRIVATE_KEY_FILE", gPriv, []string{keyG}); err == nil ||
		!strings.Contains(err.Error(), "(SERVER_PRIVATE_KEY_FILE)") {
		t.Fatalf("shared key from file on main: err = %v, want it to name SERVER_PRIVATE_KEY_FILE", err)
	}
	if warn, _ := checkKeySplit("test", "SERVER_PRIVATE_KEY_FILE", gPriv, []string{keyG}); !strings.Contains(warn, "(SERVER_PRIVATE_KEY_FILE)") {
		t.Fatalf("shared key from file on test: warn %q, want it to name SERVER_PRIVATE_KEY_FILE", warn)
	}
}

// P5: ENGINE_RETENTION_DEPTH is opt-in (blank or 0 = off), at least wiring.MinRetentionDepth, and needs ARCADE_URL:
// the depth is counted from Chaintracks' tip.
func TestLoadConfigEngineRetentionDepth(t *testing.T) {
	for _, c := range []struct {
		depth, arcade string
		want          uint32
		wantErr       bool
	}{
		{"", "", 0, false},
		{"0", "", 0, false},
		{"1000", "https://arcade.example", 1000, false},
		{"1000", "", 0, true},
		{"99", "https://arcade.example", 0, true},
		{"-5", "https://arcade.example", 0, true},
		{"1e3", "https://arcade.example", 0, true},
		{"01000", "https://arcade.example", 0, true},
	} {
		vars := requiredEnv()
		vars["ENGINE_RETENTION_DEPTH"] = c.depth
		vars["ARCADE_URL"] = c.arcade
		cfg, err := loadConfig(envMap(vars))
		if (err != nil) != c.wantErr || (err == nil && cfg.RetentionDepth != c.want) {
			t.Fatalf("depth %q arcade %q: RetentionDepth=%d err=%v", c.depth, c.arcade, cfg.RetentionDepth, err)
		}
	}
}

// S5: on main the overlay refuses to boot without Arcade (the scripts-only tracker accepts every merkle root and
// nothing is broadcast); with Arcade, a callback token is either unset (today: /arc-ingest unmounted, one log line)
// or at least 32 bytes.
func TestLoadConfigArcadeRules(t *testing.T) {
	token32 := strings.Repeat("t", 32)
	for _, c := range []struct {
		name, network, arcade, token, wantErr string
	}{
		{"main without Arcade", "main", "", "", "NETWORK=main requires ARCADE_URL: without Arcade every merkle root is accepted and nothing is broadcast"},
		{"main without Arcade, token set", "main", "", token32, "NETWORK=main requires ARCADE_URL: without Arcade every merkle root is accepted and nothing is broadcast"},
		{"main with Arcade and a 32-byte token", "main", "https://arcade.example", token32, ""},
		{"main with Arcade, token unset", "main", "https://arcade.example", "", "NETWORK=main requires ARCADE_CALLBACK_TOKEN (at least 32 bytes): without it /arc-ingest is not mounted, so proofs are never ingested and terminal transactions never evicted"},
		{"test without Arcade", "test", "", "", ""},
		{"short token with Arcade", "test", "https://arcade.example", strings.Repeat("t", 31), "ARCADE_CALLBACK_TOKEN must be at least 32 bytes, got 31"},
		{"short token on main", "main", "https://arcade.example", "short", "ARCADE_CALLBACK_TOKEN must be at least 32 bytes, got 5"},
		{"short token without Arcade is unused", "test", "", "short", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			vars := requiredEnv()
			vars["NETWORK"] = c.network
			vars["ARCADE_URL"] = c.arcade
			vars["ARCADE_CALLBACK_TOKEN"] = c.token
			if c.network == "main" { // main also requires a sanctions list or the explicit opt-out, checked after Arcade
				vars["SANCTIONS_DISABLED"] = "true"
			}
			_, err := loadConfig(envMap(vars))
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != c.wantErr {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
		})
	}
}
