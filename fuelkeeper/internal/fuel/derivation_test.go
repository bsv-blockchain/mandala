package fuel

import (
	"context"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"

	"github.com/sirdeggen/mandala/fuelkeeper/internal/token"
)

// The keeper's fee key (forSelf, counterparty = requester) is the key the
// requester derives for the issuer (counterparty = issuer) under the same
// BRC-207 `p color` tuple: the payer locks to it and reveals the linkage.
func TestFeeKeyMatchesRequesterSideDerivation(t *testing.T) {
	assetID := strings.Repeat("ab", 32) + "_0"
	long := strings.Repeat("z", token.MaxRemittanceBytes)
	for _, tc := range []struct{ prefix, suffix string }{
		{"pre", "suf"},
		{"AAECAwQFBgcICQoLDA0ODw==", "EBESExQVFhcYGRobHB0eHw=="},
		{long, long}, // the longest protocol name BRC-207 allows (≤ 280 chars)
	} {
		issuerPriv, _ := ec.NewPrivateKey()
		requesterPriv, _ := ec.NewPrivateKey()
		f := NewFake(issuerPriv)
		pkh, err := f.FeePubKeyHash(context.Background(), assetID, tc.prefix, tc.suffix, requesterPriv.PubKey())
		require.NoError(t, err)
		require.Len(t, pkh, 20)

		protocol, err := token.ColorProtocol(assetID, tc.prefix, tc.suffix)
		require.NoError(t, err)
		rw, err := sdk.NewProtoWallet(sdk.ProtoWalletArgs{Type: sdk.ProtoWalletArgsTypePrivateKey, PrivateKey: requesterPriv})
		require.NoError(t, err)
		res, err := rw.GetPublicKey(context.Background(), sdk.GetPublicKeyArgs{EncryptionArgs: sdk.EncryptionArgs{
			ProtocolID:   protocol,
			KeyID:        token.ColorKeyID,
			Counterparty: sdk.Counterparty{Type: sdk.CounterpartyTypeOther, Counterparty: issuerPriv.PubKey()},
		}}, "test")
		require.NoError(t, err)
		require.Equal(t, res.PublicKey.Hash(), pkh)

		// Another remittance gives another key.
		other, err := f.FeePubKeyHash(context.Background(), assetID, "other", tc.suffix, requesterPriv.PubKey())
		require.NoError(t, err)
		require.NotEqual(t, pkh, other)
	}
}

func TestFeeKeyRefusesBadDerivation(t *testing.T) {
	issuerPriv, _ := ec.NewPrivateKey()
	requesterPriv, _ := ec.NewPrivateKey()
	f := NewFake(issuerPriv)
	for _, tc := range []struct{ asset, prefix, suffix string }{
		{strings.Repeat("ab", 32) + ".0", "pre", "suf"},
		{strings.Repeat("ab", 32) + "_0", "", "suf"},
		{strings.Repeat("ab", 32) + "_0", "pre", "a b"},
		{strings.Repeat("ab", 32) + "_0", strings.Repeat("z", token.MaxRemittanceBytes+1), "suf"},
	} {
		_, err := f.FeePubKeyHash(context.Background(), tc.asset, tc.prefix, tc.suffix, requesterPriv.PubKey())
		require.Error(t, err, "%+v", tc)
	}
}

func TestFakeUnlockerSignsItsOwnFuel(t *testing.T) {
	issuerPriv, _ := ec.NewPrivateKey()
	f := NewFake(issuerPriv)
	row := f.AddFuel(t, 200)
	rows, err := f.ListProven(context.Background(), "fuel", 10, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, row.Outpoint, rows[0].Outpoint)
	require.NoError(t, f.Detach(context.Background(), row.Outpoint))
	ok, err := f.StillSpendable(context.Background(), row.Outpoint)
	require.NoError(t, err)
	require.True(t, ok)
	f.SpendExternally(row.Outpoint)
	ok, _ = f.StillSpendable(context.Background(), row.Outpoint)
	require.False(t, ok)
}
