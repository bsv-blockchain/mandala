package fuel

import (
	"context"
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
	"github.com/stretchr/testify/require"
)

type fakeReader struct {
	rows      wdk.TableOutputs
	err       error
	gotAuth   wdk.AuthID
	gotFilter wdk.FindOutputsArgs

	baskets   map[string]int    // basket name → id
	beefs     map[string][]byte // txid → BEEF; a missing txid is an error
	beefCalls []string
}

func (r *fakeReader) FindOutputsAuth(_ context.Context, auth wdk.AuthID, f wdk.FindOutputsArgs) (wdk.TableOutputs, error) {
	r.gotAuth, r.gotFilter = auth, f
	return r.rows, r.err
}

func (r *fakeReader) FindOutputBasketsAuth(_ context.Context, _ wdk.AuthID, f wdk.FindOutputBasketsArgs) (wdk.TableOutputBaskets, error) {
	if f.Name == nil {
		return nil, errors.New("fake reader: basket lookup without a name")
	}
	id, ok := r.baskets[*f.Name]
	if !ok {
		return nil, nil
	}
	b := wdk.TableOutputBasket{BasketID: id}
	b.Name = primitives.StringUnder300(*f.Name)
	return wdk.TableOutputBaskets{b}, nil
}

func (r *fakeReader) GetBeefForTransaction(_ context.Context, txid string, opts wdk.StorageGetBeefOptions) (*transaction.Beef, error) {
	r.beefCalls = append(r.beefCalls, txid)
	if !opts.IgnoreServices {
		return nil, errors.New("fake reader: the keeper must not reach out to chain services for its own fuel")
	}
	b, ok := r.beefs[txid]
	if !ok {
		return nil, errors.New("fake reader: no beef")
	}
	return transaction.NewBeefFromBytes(b)
}

func tableRow(r Row) wdk.TableOutput {
	txid, prefix, suffix := r.Txid, r.DerivationPrefix, r.DerivationSuffix
	return wdk.TableOutput{
		OutputID:         r.OutputID,
		TxID:             &txid,
		Vout:             r.Vout,
		Satoshis:         int64(r.Satoshis),
		Spendable:        true,
		Change:           true,
		DerivationPrefix: &prefix,
		DerivationSuffix: &suffix,
		LockingScript:    r.LockingScript,
	}
}

func TestWalletSourceStillSpendable(t *testing.T) {
	ctx := context.Background()
	priv, err := ec.NewPrivateKey()
	require.NoError(t, err)
	kd := sdk.NewKeyDeriver(priv)
	reader := &fakeReader{}
	s := NewWalletSource(nil, reader, kd, 7, nil)
	op := "8c4f6b4a0ef0e0d6a4d9d47d0c3b7c0f0b2f5d1d1a1a3c3e7f6e5d4c3b2a1908.3"
	spent := uint(99)

	reader.rows = wdk.TableOutputs{{Spendable: true}}
	ok, err := s.StillSpendable(ctx, op)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, reader.gotAuth.UserID)
	require.Equal(t, 7, *reader.gotAuth.UserID)
	require.Equal(t, kd.IdentityKeyHex(), reader.gotAuth.IdentityKey)
	require.Equal(t, op[:64], *reader.gotFilter.TxID)
	require.Equal(t, uint32(3), *reader.gotFilter.Vout)

	reader.rows = wdk.TableOutputs{{Spendable: true, SpentBy: &spent}}
	ok, err = s.StillSpendable(ctx, op)
	require.NoError(t, err)
	require.False(t, ok)

	reader.rows = wdk.TableOutputs{{Spendable: false}}
	ok, err = s.StillSpendable(ctx, op)
	require.NoError(t, err)
	require.False(t, ok)

	// Unknown or ambiguous rows fail closed: an error, never "spent".
	reader.rows = nil
	_, err = s.StillSpendable(ctx, op)
	require.Error(t, err)
	reader.rows = wdk.TableOutputs{{Spendable: true}, {Spendable: true}}
	_, err = s.StillSpendable(ctx, op)
	require.Error(t, err)

	reader.rows, reader.err = nil, errors.New("db down")
	_, err = s.StillSpendable(ctx, op)
	require.Error(t, err)

	_, err = s.StillSpendable(ctx, "not-an-outpoint")
	require.Error(t, err)
}

// listFixture is a storage view with one row per selection rule. Rows are
// added in this order, so OutputID grows down the list.
type listFixture struct {
	src                                                  *WalletSource
	reader                                               *fakeReader
	accepted, selfSender, spentRow, notInBasket, foreign Row
	txidOnly, unproven, absent, notChange, noDerivation  Row
}

const fuelBasketID = 3

func newListFixture(t *testing.T) *listFixture {
	t.Helper()
	f := newFake(t)
	self := f.IdentityKeyHex()
	other, err := ec.NewPrivateKey()
	require.NoError(t, err)
	otherHex := other.PubKey().ToDERHex()

	x := &listFixture{}
	x.accepted = f.AddFuel(t, 100)
	x.selfSender = f.AddFuel(t, 110)
	x.spentRow = f.AddFuel(t, 120)
	x.notInBasket = f.AddFuel(t, 130)
	x.foreign = f.AddFuel(t, 140)
	x.txidOnly = f.AddFuel(t, 150)
	x.unproven = f.AddFuel(t, 160)
	x.absent = f.AddFuel(t, 170)
	x.notChange = f.AddFuel(t, 180)
	x.noDerivation = f.AddFuel(t, 190)

	beefs := map[string][]byte{}
	for _, r := range []Row{x.accepted, x.selfSender, x.spentRow, x.notInBasket, x.foreign, x.notChange, x.noDerivation} {
		beefs[r.Txid] = r.Beef
	}
	h, err := chainhash.NewHashFromHex(x.txidOnly.Txid)
	require.NoError(t, err)
	txidOnly := transaction.NewBeefV2()
	txidOnly.MergeTxidOnly(h)
	beefs[x.txidOnly.Txid], err = txidOnly.Bytes()
	require.NoError(t, err)
	utx, err := transaction.NewTransactionFromBEEF(x.unproven.Beef)
	require.NoError(t, err)
	utx.MerklePath = nil
	unproven := transaction.NewBeefV2()
	_, err = unproven.MergeTransaction(utx)
	require.NoError(t, err)
	beefs[x.unproven.Txid], err = unproven.Bytes()
	require.NoError(t, err)

	spentBy := uint(1)
	rows := wdk.TableOutputs{}
	for _, r := range []Row{x.accepted, x.selfSender, x.spentRow, x.notInBasket, x.foreign, x.txidOnly, x.unproven, x.absent, x.notChange, x.noDerivation} {
		tr := tableRow(r)
		basket := fuelBasketID
		tr.BasketID = &basket
		switch r.Outpoint {
		case x.selfSender.Outpoint:
			tr.SenderIdentityKey = &self
		case x.spentRow.Outpoint:
			tr.SpentBy = &spentBy
		case x.notInBasket.Outpoint:
			otherBasket := fuelBasketID + 1
			tr.BasketID = &otherBasket
		case x.foreign.Outpoint:
			tr.SenderIdentityKey = &otherHex
		case x.notChange.Outpoint:
			tr.Change = false
		case x.noDerivation.Outpoint:
			tr.DerivationSuffix = nil
		}
		rows = append(rows, tr)
	}
	x.reader = &fakeReader{rows: rows, baskets: map[string]int{"fuel": fuelBasketID}, beefs: beefs}
	x.src = NewWalletSource(nil, x.reader, f.kd, 7, nil)
	return x
}

// ListProven reads storage rows (no wallet listing), keeps the usable ones
// in the pool basket, highest OutputID first, and fetches BEEF one source
// transaction at a time only until it has max usable rows.
func TestWalletSourceListProven(t *testing.T) {
	ctx := context.Background()
	x := newListFixture(t)

	out, err := x.src.ListProven(ctx, "fuel", 10, 0)
	require.NoError(t, err)
	require.Equal(t, []string{x.selfSender.Outpoint, x.accepted.Outpoint}, outpoints(out))
	require.True(t, *x.reader.gotFilter.Spendable)
	require.True(t, *x.reader.gotFilter.Change)
	require.Equal(t, []wdk.TxStatus{wdk.TxStatusCompleted}, x.reader.gotFilter.TxStatus)
	require.Equal(t, []string{x.absent.Txid, x.unproven.Txid, x.txidOnly.Txid, x.selfSender.Txid, x.accepted.Txid}, x.reader.beefCalls,
		"BEEF is read only for rows that pass every cheap check, newest first")

	got := out[1]
	require.Equal(t, x.accepted.Satoshis, got.Satoshis)
	require.Equal(t, x.accepted.DerivationPrefix, got.DerivationPrefix)
	require.Equal(t, x.accepted.DerivationSuffix, got.DerivationSuffix)
	require.Equal(t, x.accepted.LockingScript, got.LockingScript)
	src, err := transaction.NewTransactionFromBEEF(got.Beef)
	require.NoError(t, err)
	require.Equal(t, x.accepted.Txid, src.TxID().String())
	require.NotNil(t, src.MerklePath)

	// A draft that needs one row reads no BEEF past the first usable row.
	x.reader.beefCalls = nil
	out, err = x.src.ListProven(ctx, "fuel", 1, 0)
	require.NoError(t, err)
	require.Equal(t, []string{x.selfSender.Outpoint}, outpoints(out))
	require.Len(t, x.reader.beefCalls, 4)

	// minSats drops rows before any BEEF is read.
	x.reader.beefCalls = nil
	out, err = x.src.ListProven(ctx, "fuel", 10, 155)
	require.NoError(t, err)
	require.Empty(t, out)
	require.Equal(t, []string{x.absent.Txid, x.unproven.Txid}, x.reader.beefCalls)

	// Unknown basket: nothing, and no BEEF read.
	x.reader.beefCalls = nil
	out, err = x.src.ListProven(ctx, "other", 10, 0)
	require.NoError(t, err)
	require.Empty(t, out)
	require.Empty(t, x.reader.beefCalls)

	x.reader.err = errors.New("db down")
	_, err = x.src.ListProven(ctx, "fuel", 10, 0)
	require.Error(t, err)
}

// Fan-out outputs share a source transaction: its BEEF is read once per call.
func TestWalletSourceListProvenReadsEachTxOnce(t *testing.T) {
	x := newListFixture(t)
	second := x.reader.rows[0] // accepted
	second.OutputID += 1000
	second.Vout++
	x.reader.rows = append(x.reader.rows, second)
	out, err := x.src.ListProven(context.Background(), "fuel", 10, 0)
	require.NoError(t, err)
	require.Len(t, out, 3)
	n := 0
	for _, txid := range x.reader.beefCalls {
		if txid == x.accepted.Txid {
			n++
		}
	}
	require.Equal(t, 1, n, "two rows of one tx, one BEEF read")
}

// CountProven counts the pool rows ListProven could use without reading any
// BEEF (the /health and pool-watch counts).
func TestWalletSourceCountProven(t *testing.T) {
	x := newListFixture(t)
	n, err := x.src.CountProven(context.Background(), "fuel", 0)
	require.NoError(t, err)
	require.Equal(t, 5, n, "accepted, selfSender, txidOnly, unproven, absent: rows of completed txs")
	require.Empty(t, x.reader.beefCalls)
	n, err = x.src.CountProven(context.Background(), "fuel", 155)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	n, err = x.src.CountProven(context.Background(), "other", 0)
	require.NoError(t, err)
	require.Zero(t, n)
}
