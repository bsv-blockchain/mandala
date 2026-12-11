// Package token holds the BRC-162 1Color rules the fuel keeper needs: the
// value-output locking script, the token id form, and the BRC-207 key
// derivation, basket and receipt of a `p color` output. It mirrors
// overlay-go internal/brc162 (codec.go) and internal/mandalatest (build.go),
// lib/src/brc162.ts and @bsv/color-permission-module identifiers.ts. Those
// packages cannot be imported from this module, so the minimum is copied here
// and pinned to overlay-go/testdata/brc162.json.
package token

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/bsv-blockchain/go-sdk/script"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// ColorKeyID is the keyID of every `p color` derivation (BRC-207, contract §5.1).
const ColorKeyID = "color"

// MaxRemittanceBytes bounds each derivation prefix and suffix (UTF-8 bytes),
// so `p color <assetTag> <hex> <hex>` stays within 280 characters (0207:548).
const MaxRemittanceBytes = 48

// tokenIDRe is lib/src/brc162.ts TOKEN_ID_RE: the only token id the Mandala
// overlay accepts is `<64 lowercase hex deploy txid>_0`.
var tokenIDRe = regexp.MustCompile(`^[0-9a-f]{64}_0$`)

// ValidAssetID accepts the canonical `<64 lowercase hex txid>_0` form only.
func ValidAssetID(s string) bool { return tokenIDRe.MatchString(s) }

// AssetTag is the derivation and basket tag of a token id:
// `<64hex>_0` -> `<64hex>v0` (0207:540-546).
func AssetTag(assetID string) (string, error) {
	if !ValidAssetID(assetID) {
		return "", fmt.Errorf("assetId must be <64 lowercase hex txid>_0, got %q", assetID)
	}
	return assetID[:64] + "v0", nil
}

// ColorBasket is the per-asset wallet basket `p color <assetTag>` that a
// BRC-207 wallet keeps value outputs of the asset in.
func ColorBasket(assetID string) (string, error) {
	tag, err := AssetTag(assetID)
	if err != nil {
		return "", err
	}
	return "p color " + tag, nil
}

// ValidRemittance reports whether s is a usable derivation prefix or suffix:
// 1..48 UTF-8 bytes and no whitespace.
func ValidRemittance(s string) bool {
	if s == "" || len(s) > MaxRemittanceBytes {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsSpace)
}

// ColorProtocol is the BRC-207 derivation protocol
// [2, "p color <assetTag> <hex(utf8(prefix))> <hex(utf8(suffix))>"].
func ColorProtocol(assetID, prefix, suffix string) (sdk.Protocol, error) {
	tag, err := AssetTag(assetID)
	if err != nil {
		return sdk.Protocol{}, err
	}
	if !ValidRemittance(prefix) || !ValidRemittance(suffix) {
		return sdk.Protocol{}, fmt.Errorf("derivation prefix and suffix must be 1..%d UTF-8 bytes without whitespace", MaxRemittanceBytes)
	}
	return sdk.Protocol{
		SecurityLevel: sdk.SecurityLevelEveryAppAndCounterparty,
		Protocol:      "p color " + tag + " " + hex.EncodeToString([]byte(prefix)) + " " + hex.EncodeToString([]byte(suffix)),
	}, nil
}

// NewRemittance returns a fresh derivation string: base64 of 16 random bytes
// (24 characters), the BRC-207 default.
func NewRemittance() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("remittance: %w", err)
	}
	return base64.StdEncoding.EncodeToString(b[:]), nil
}

// Receipt is the BRC-207 custody record a wallet stores as an output's
// customInstructions: exactly these five members, under 1000 bytes
// (docs/superpowers/plans/2026-10-22-1color-00-interfaces.md, receipts).
type Receipt struct {
	Version           int    `json:"version"`
	AssetID           string `json:"assetId"`
	DerivationPrefix  string `json:"derivationPrefix"`
	DerivationSuffix  string `json:"derivationSuffix"`
	SenderIdentityKey string `json:"senderIdentityKey"`
}

// TokenIDBytes is the 32-byte wire id of a `<txid>_0` token id: the txid in
// natural (internal) byte order (overlay-go brc162.TokenIDFromString).
func TokenIDBytes(assetID string) ([]byte, error) {
	if !ValidAssetID(assetID) {
		return nil, fmt.Errorf("assetId must be <64 lowercase hex txid>_0, got %q", assetID)
	}
	raw, err := hex.DecodeString(assetID[:64])
	if err != nil {
		return nil, err
	}
	slices.Reverse(raw)
	return raw, nil
}

// AmountChunk is the minimal BRC-162 amount push for a uint64 (overlay-go
// brc162.EncodeAmountChunk): OP_0, OP_1..OP_16, else little-endian bytes with
// a 0x00 sign pad when the top byte has its high bit set (up to 9 bytes).
func AmountChunk(amount uint64) []byte {
	if amount == 0 {
		return []byte{script.Op0}
	}
	if amount <= 16 {
		return []byte{script.Op1 + byte(amount) - 1}
	}
	var data []byte
	var top byte
	for v := amount; v > 0; v >>= 8 {
		top = byte(v)
		data = append(data, top)
	}
	if top&0x80 != 0 {
		data = append(data, 0x00)
	}
	return append([]byte{byte(len(data))}, data...)
}

// LockValue builds a BRC-162 1Color value output with no payload:
// `<32-byte id> <amount> OP_2DROP OP_DUP OP_HASH160 <pkh> OP_EQUALVERIFY OP_CHECKSIG`.
// A value output carries an amount of at least 1 (amount 0 is an authority).
func LockValue(assetID string, amount uint64, pubKeyHash []byte) (*script.Script, error) {
	if len(pubKeyHash) != 20 {
		return nil, errors.New("pubKeyHash must be 20 bytes")
	}
	if amount < 1 {
		return nil, errors.New("a value output needs an amount of at least 1")
	}
	id, err := TokenIDBytes(assetID)
	if err != nil {
		return nil, err
	}
	b := make([]byte, 0, 33+10+25)
	b = append(b, byte(len(id)))
	b = append(b, id...)
	b = append(b, AmountChunk(amount)...)
	b = append(b, script.Op2DROP, script.OpDUP, script.OpHASH160, byte(len(pubKeyHash)))
	b = append(b, pubKeyHash...)
	b = append(b, script.OpEQUALVERIFY, script.OpCHECKSIG)
	return script.NewFromBytes(b), nil
}

// ScriptHash returns the WhatsOnChain script hash of a locking script:
// SHA-256 of the script bytes, byte-reversed, hex (go-wallet-toolbox
// pkg/internal/txutils.HashOutputScript, which is not importable).
func ScriptHash(lockingScript []byte) string {
	sum := sha256.Sum256(lockingScript)
	slices.Reverse(sum[:])
	return hex.EncodeToString(sum[:])
}
