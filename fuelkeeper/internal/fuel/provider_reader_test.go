package fuel

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/stretchr/testify/require"
)

// beefStub keeps the real provider's row queries and answers BEEF from the
// fuel rows' own BEEF (getting a proven tx into storage needs chain
// services). Only the BEEF read is faked: the basket and status filters run
// as SQL on a real toolbox database.
type beefStub struct {
	ProviderReader
	beefs map[string][]byte
}

func (b beefStub) GetBeefForTransaction(_ context.Context, txid string, _ wdk.StorageGetBeefOptions) (*transaction.Beef, error) {
	return transaction.NewBeefFromBytes(b.beefs[txid])
}

// ListProven and CountProven against a real go-wallet-toolbox GORM provider
// on SQLite: basket membership must come from the outputs' basket, which the
// provider's wdk.TableOutput conversion never carries, so a fake that sets it
// by hand cannot stand in for this.
func TestWalletSourceOverRealProvider(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.DiscardHandler)
	db := defs.DefaultDBConfig()
	db.SQLite.ConnectionString = filepath.Join(t.TempDir(), "storage.sqlite")
	p, err := storage.NewGORMProvider(defs.NetworkTestnet, services.New(logger, defs.DefaultServicesConfig(defs.NetworkTestnet)),
		storage.WithDBConfig(db), storage.WithLogger(logger))
	require.NoError(t, err)
	t.Cleanup(p.Stop)
	serverKey, err := ec.NewPrivateKey()
	require.NoError(t, err)
	_, err = p.Migrate(ctx, "fuel-test", serverKey.PubKey().ToDERHex())
	require.NoError(t, err)

	f := newFake(t)
	user, err := p.FindOrInsertUser(ctx, f.IdentityKeyHex())
	require.NoError(t, err)
	uid := user.User.UserID
	for _, name := range []string{"fuel", "other"} {
		require.NoError(t, p.OutputBasketsEntity().Create(ctx, &entity.OutputBasket{Name: name, UserID: uid}))
	}

	beefs := map[string][]byte{}
	add := func(sats uint64, basket string, status wdk.TxStatus) Row {
		r := f.AddFuel(t, sats)
		beefs[r.Txid] = r.Beef
		txid := r.Txid
		tx := &entity.Transaction{UserID: uid, Status: status, Reference: "ref-" + r.Txid[:16], Satoshis: int64(sats), Description: "fuel fan-out", TxID: &txid}
		require.NoError(t, p.TransactionEntity().Create(ctx, tx))
		rows, err := p.TransactionEntity().Read().TxID().Equals(txid).Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		prefix, suffix := r.DerivationPrefix, r.DerivationSuffix
		require.NoError(t, p.OutputsEntity().Create(ctx, &entity.Output{
			UserID: uid, TransactionID: rows[0].ID, Satoshis: int64(sats), Vout: r.Vout, LockingScript: r.LockingScript,
			DerivationPrefix: &prefix, DerivationSuffix: &suffix, BasketName: &basket, Spendable: true, Change: true,
			Description: "fuel", ProvidedBy: "storage", Purpose: "change", Type: "P2PKH",
		}))
		return r
	}
	inPool := add(200, "fuel", wdk.TxStatusCompleted)
	add(200, "other", wdk.TxStatusCompleted)
	add(200, "fuel", wdk.TxStatusUnproven)
	newest := add(200, "fuel", wdk.TxStatusCompleted)

	// The root cause the entity query avoids: the provider's TableOutput rows
	// carry no basket, so a BasketID filter over them drops every row.
	all, err := p.FindOutputsAuth(ctx, wdk.AuthID{IdentityKey: f.IdentityKeyHex(), UserID: &uid}, wdk.FindOutputsArgs{})
	require.NoError(t, err)
	require.Len(t, all, 4)
	for _, o := range all {
		require.Nil(t, o.BasketID)
	}

	src := NewWalletSource(nil, beefStub{ProviderReader{p}, beefs}, sdk.NewKeyDeriver(f.priv), uid, logger)
	n, err := src.CountProven(ctx, "fuel", 0)
	require.NoError(t, err)
	require.Equal(t, 2, n, "the completed outputs of the fuel basket")
	rows, err := src.ListProven(ctx, "fuel", 10, 0)
	require.NoError(t, err)
	require.Equal(t, []string{newest.Outpoint, inPool.Outpoint}, outpoints(rows))
	n, err = src.CountProven(ctx, "missing", 0)
	require.NoError(t, err)
	require.Zero(t, n)
}
