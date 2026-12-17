package config

import (
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

// testFuelKey is FK_FUEL_ROOT_KEY in every test; testIssuerKey is the private
// key behind FK_ISSUER_IDENTITY_KEY, which the keeper itself never holds.
const (
	testFuelKey   = "dc745c57de627a6d3a3ca549e0f9fb6b8f779108a1fe6fe290cc4df3461125d6"
	testIssuerKey = "6a1f0c2f5d7e3b4a99887766554433221100ffeeddccbbaa0011223344556677"
)

func pubHex(t *testing.T, privHex string) string {
	t.Helper()
	k, err := ec.PrivateKeyFromHex(privHex)
	require.NoError(t, err)
	return k.PubKey().ToDERHex()
}

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func minimal() map[string]string {
	issuer, _ := ec.PrivateKeyFromHex(testIssuerKey)
	return map[string]string{
		"FK_FUEL_ROOT_KEY":       testFuelKey,
		"FK_ISSUER_IDENTITY_KEY": issuer.PubKey().ToDERHex(),
		"FK_API_KEY":             "0123456789abcdef0123456789abcdef",
		"FK_STORAGE_CONFIG":      "/etc/fk/infra.yaml",
		"FK_NETWORK":             "test",
		"FUEL_ASSET_IDS":         "abababababababababababababababababababababababababababababababab_0",
	}
}

func TestLoad_DefaultsAndRequired(t *testing.T) {
	cfg, err := Load(env(minimal()))
	require.NoError(t, err)
	require.Equal(t, uint64(200), cfg.Denomination)
	require.Equal(t, uint64(100), cfg.BSVRatePerKb)
	require.Equal(t, 4, cfg.KMax)
	require.Equal(t, 20, cfg.NMax)
	require.Equal(t, 10, cfg.MMax)
	require.Equal(t, int64(600), cfg.TTLSeconds)
	require.Equal(t, int64(60), cfg.ReservingTTLSeconds)
	require.Equal(t, 2, cfg.MaxOutstanding)
	require.Equal(t, 20, cfg.DailyPairs)
	require.Equal(t, 60, cfg.PairsPerMinute)
	require.Equal(t, "http://127.0.0.1:8100", cfg.StorageURL)
	require.Equal(t, 8090, cfg.APIPort)
	require.Equal(t, "sqlite", cfg.DBDriver)
	require.Equal(t, "fuelkeeper.sqlite", cfg.DBDSN)
	require.Equal(t, "fuel", cfg.PoolBasket)
	require.Equal(t, "reserve", cfg.ReserveBasket)
	require.Equal(t, uint64(100), cfg.PoolTarget)
	require.Equal(t, []string{"abababababababababababababababababababababababababababababababab_0"}, cfg.AssetIDs)
	require.True(t, cfg.AllowsAsset("abababababababababababababababababababababababababababababababab_0"))
	require.False(t, cfg.AllowsAsset("cd_0"))
}

func TestLoad_Rejects(t *testing.T) {
	cases := []struct {
		name string
		mut  func(map[string]string)
		want string
	}{
		{"missing fuel key", func(m map[string]string) { delete(m, "FK_FUEL_ROOT_KEY") }, "FK_FUEL_ROOT_KEY"},
		{"bad fuel key", func(m map[string]string) { m["FK_FUEL_ROOT_KEY"] = "zz" }, "FK_FUEL_ROOT_KEY"},
		{"missing issuer identity", func(m map[string]string) { delete(m, "FK_ISSUER_IDENTITY_KEY") }, "FK_ISSUER_IDENTITY_KEY"},
		{"issuer identity not a public key", func(m map[string]string) { m["FK_ISSUER_IDENTITY_KEY"] = strings.Repeat("ab", 33) }, "FK_ISSUER_IDENTITY_KEY"},
		{"issuer private key supplied", func(m map[string]string) { m["ISSUER_ROOT_KEY"] = testIssuerKey }, "ISSUER_ROOT_KEY"},
		{"short api key", func(m map[string]string) { m["FK_API_KEY"] = "short" }, "FK_API_KEY"},
		{"bad network", func(m map[string]string) { m["FK_NETWORK"] = "moon" }, "FK_NETWORK"},
		{"port below 1025", func(m map[string]string) { m["FK_API_PORT"] = "80" }, "FK_API_PORT"},
		{"bad asset id", func(m map[string]string) { m["FUEL_ASSET_IDS"] = "nope" }, "FUEL_ASSET_IDS"},
		{"zero denomination", func(m map[string]string) { m["FUEL_D"] = "0" }, "FUEL_D"},
		{"kmax zero", func(m map[string]string) { m["FUEL_K_MAX"] = "0" }, "FUEL_K_MAX"},
		{"bad driver", func(m map[string]string) { m["FK_DB_DRIVER"] = "mysql" }, "FK_DB_DRIVER"},
		{"overlay url without admin token", func(m map[string]string) { m["FK_OVERLAY_URL"] = "https://overlay.example" }, "FK_OVERLAY_ADMIN_TOKEN"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := minimal()
			c.mut(m)
			_, err := Load(env(m))
			require.Error(t, err)
			require.Contains(t, err.Error(), c.want)
		})
	}
}

func TestLoad_EmptyAllowlistIsAllowed(t *testing.T) {
	m := minimal()
	m["FUEL_ASSET_IDS"] = ""
	cfg, err := Load(env(m))
	require.NoError(t, err)
	require.Empty(t, cfg.AssetIDs)
	require.False(t, cfg.AllowsAsset("abababababababababababababababababababababababababababababababab_0"))
}

func TestLoad_OverlayURLWithAdminToken(t *testing.T) {
	m := minimal()
	m["FK_OVERLAY_URL"] = "https://overlay.example/"
	m["FK_OVERLAY_ADMIN_TOKEN"] = "0123456789abcdef0123456789abcdef"
	cfg, err := Load(env(m))
	require.NoError(t, err)
	require.Equal(t, "https://overlay.example", cfg.OverlayURL)
}

// The keeper must never run on the issuer's key: a fuel key whose identity is
// the issuer identity is refused at boot.
func TestLoad_RejectsFuelKeyEqualToIssuer(t *testing.T) {
	m := minimal()
	m["FK_ISSUER_IDENTITY_KEY"] = pubHex(t, testFuelKey)
	_, err := Load(env(m))
	require.Error(t, err)
	require.Contains(t, err.Error(), "FK_FUEL_ROOT_KEY")
	require.Contains(t, err.Error(), "issuer")
}

func TestLoad_FuelAndIssuerKeys(t *testing.T) {
	m := minimal()
	m["FK_ISSUER_IDENTITY_KEY"] = strings.ToUpper(pubHex(t, testIssuerKey))
	cfg, err := Load(env(m))
	require.NoError(t, err)
	require.Equal(t, testFuelKey, cfg.FuelRootKeyHex)
	require.Equal(t, pubHex(t, testIssuerKey), cfg.IssuerIdentityKey, "canonical lowercase compressed form")
}

func TestLoad_SybilBounds(t *testing.T) {
	cfg, err := Load(env(minimal()))
	require.NoError(t, err)
	require.Equal(t, 2000, cfg.GlobalDailyPairs)
	require.Empty(t, cfg.RequesterAllowlist, "no allowlist: any signed requester")
	require.True(t, cfg.AllowsRequester(pubHex(t, testIssuerKey)))

	m := minimal()
	a, b := pubHex(t, testIssuerKey), pubHex(t, testFuelKey)
	m["FUEL_REQUESTER_ALLOWLIST"] = strings.ToUpper(a) + ", " + b
	m["FUEL_GLOBAL_DAILY_PAIRS"] = "50"
	cfg, err = Load(env(m))
	require.NoError(t, err)
	require.Equal(t, 50, cfg.GlobalDailyPairs)
	require.Equal(t, []string{a, b}, cfg.RequesterAllowlist, "canonical lowercase")
	require.True(t, cfg.AllowsRequester(a))
	require.False(t, cfg.AllowsRequester("02"+strings.Repeat("11", 32)))

	m["FUEL_REQUESTER_ALLOWLIST"] = "nope"
	_, err = Load(env(m))
	require.ErrorContains(t, err, "FUEL_REQUESTER_ALLOWLIST")
}
