package token

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// brc162Vectors is the subset of overlay-go/testdata/brc162.json this package
// is pinned to: the shared golden fixtures of the TS and Go codecs.
type brc162Vectors struct {
	Scripts []struct {
		ID         string  `json:"id"`
		TokenID    *string `json:"tokenId"`
		Amount     string  `json:"amount"`
		PubKeyHash string  `json:"pubKeyHash"`
		Payload    *string `json:"payload"`
		ScriptHex  string  `json:"scriptHex"`
		Role       string  `json:"role"`
	} `json:"scripts"`
	AmountChunks []struct {
		ID       string `json:"id"`
		Amount   string `json:"amount"`
		ChunkHex string `json:"chunkHex"`
	} `json:"amountChunks"`
}

func loadVectors(t *testing.T) brc162Vectors {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "overlay-go", "testdata", "brc162.json"))
	require.NoError(t, err, "overlay-go/testdata/brc162.json must exist (shared golden fixtures)")
	var v brc162Vectors
	require.NoError(t, json.Unmarshal(raw, &v))
	require.NotEmpty(t, v.Scripts)
	require.NotEmpty(t, v.AmountChunks)
	return v
}

func TestLockValue_ParityWithBRC162Vectors(t *testing.T) {
	n := 0
	for _, tc := range loadVectors(t).Scripts {
		if tc.Role != "value" || tc.Payload != nil || tc.TokenID == nil || !ValidAssetID(*tc.TokenID) {
			continue
		}
		amount, err := strconv.ParseUint(tc.Amount, 10, 64)
		require.NoError(t, err, tc.ID)
		pkh, err := hex.DecodeString(tc.PubKeyHash)
		require.NoError(t, err, tc.ID)
		s, err := LockValue(*tc.TokenID, amount, pkh)
		require.NoError(t, err, tc.ID)
		require.Equal(t, tc.ScriptHex, hex.EncodeToString(*s), tc.ID)
		n++
	}
	require.GreaterOrEqual(t, n, 10, "expected the value-amount-* vectors, including 2^64-1")
}

func TestAmountChunk_ParityWithBRC162Vectors(t *testing.T) {
	for _, tc := range loadVectors(t).AmountChunks {
		amount, err := strconv.ParseUint(tc.Amount, 10, 64)
		require.NoError(t, err, tc.ID)
		require.Equal(t, tc.ChunkHex, hex.EncodeToString(AmountChunk(amount)), tc.ID)
	}
}

func TestLockValue_Bounds(t *testing.T) {
	id := strings.Repeat("ab", 32) + "_0"
	pkh := make([]byte, 20)
	_, err := LockValue(id, 0, pkh) // amount 0 is an authority, never a fee
	require.Error(t, err)
	_, err = LockValue(id, 1, pkh[:19])
	require.Error(t, err)
	_, err = LockValue(strings.Repeat("ab", 32)+".0", 1, pkh)
	require.Error(t, err)
	_, err = LockValue(strings.Repeat("ab", 32)+"_1", 1, pkh) // legacy 36-byte id
	require.Error(t, err)
	_, err = LockValue(id, ^uint64(0), pkh)
	require.NoError(t, err)
}

func TestValidAssetID(t *testing.T) {
	require.True(t, ValidAssetID(strings.Repeat("ab", 32)+"_0"))
	require.False(t, ValidAssetID(strings.Repeat("AB", 32)+"_0"))
	require.False(t, ValidAssetID(strings.Repeat("ab", 32)+".0"))
	require.False(t, ValidAssetID(strings.Repeat("ab", 32)+"_1"))
	require.False(t, ValidAssetID(strings.Repeat("ab", 32)+"_00"))
	require.False(t, ValidAssetID("abab_0"))
	require.False(t, ValidAssetID(strings.Repeat("ab", 32)))
}

func TestColorIdentifiers(t *testing.T) {
	txid := strings.Repeat("0f", 32)
	id := txid + "_0"

	tag, err := AssetTag(id)
	require.NoError(t, err)
	require.Equal(t, txid+"v0", tag)

	basket, err := ColorBasket(id)
	require.NoError(t, err)
	require.Equal(t, "p color "+txid+"v0", basket)

	p, err := ColorProtocol(id, "pre", "suf")
	require.NoError(t, err)
	require.EqualValues(t, 2, p.SecurityLevel)
	require.Equal(t, "p color "+txid+"v0 707265 737566", p.Protocol)

	// The longest accepted remittances keep the protocol name within 280 characters.
	long := strings.Repeat("x", MaxRemittanceBytes)
	p, err = ColorProtocol(id, long, long)
	require.NoError(t, err)
	require.LessOrEqual(t, len(p.Protocol), 280)

	for _, bad := range []string{"", long + "x", "a b", "a\tb"} {
		_, err = ColorProtocol(id, bad, "suf")
		require.Error(t, err, "prefix %q", bad)
		_, err = ColorProtocol(id, "pre", bad)
		require.Error(t, err, "suffix %q", bad)
	}
	_, err = ColorProtocol(txid+".0", "pre", "suf")
	require.Error(t, err)
}

func TestNewRemittance(t *testing.T) {
	a, err := NewRemittance()
	require.NoError(t, err)
	b, err := NewRemittance()
	require.NoError(t, err)
	require.NotEqual(t, a, b)
	require.Len(t, a, 24)
	require.True(t, ValidRemittance(a))
	raw, err := base64.StdEncoding.DecodeString(a)
	require.NoError(t, err)
	require.Len(t, raw, 16)
}

func TestReceiptJSON(t *testing.T) {
	b, err := json.Marshal(Receipt{Version: 1, AssetID: "x_0", DerivationPrefix: "p", DerivationSuffix: "s", SenderIdentityKey: "02aa"})
	require.NoError(t, err)
	require.JSONEq(t, `{"version":1,"assetId":"x_0","derivationPrefix":"p","derivationSuffix":"s","senderIdentityKey":"02aa"}`, string(b))
}

func TestScriptHash(t *testing.T) {
	scr := []byte{0x76, 0xa9}
	sum := sha256.Sum256(scr)
	want := make([]byte, 32)
	for i := range sum {
		want[31-i] = sum[i]
	}
	require.Equal(t, hex.EncodeToString(want), ScriptHash(scr))
}
