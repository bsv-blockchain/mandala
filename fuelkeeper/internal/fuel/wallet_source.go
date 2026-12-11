package fuel

import (
	"context"
	"fmt"
	"log/slog"
	"sort"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// The in-process GORM provider, adapted, is the production ProvenReader.
var _ ProvenReader = ProviderReader{}

// ProvenReader is the storage view WalletSource reads fuel through: the
// row-level OutputsReader, the pool query and the per-transaction BEEF
// builder of the same in-process provider.
type ProvenReader interface {
	OutputsReader
	// PoolOutputs returns userID's spendable change outputs in basket whose
	// transaction is completed (proven), as the storage entities.
	PoolOutputs(ctx context.Context, userID int, basket string) ([]*entity.Output, error)
	GetBeefForTransaction(ctx context.Context, txID string, options wdk.StorageGetBeefOptions) (*transaction.Beef, error)
}

// ProviderReader adapts the toolbox GORM provider to ProvenReader. The pool
// query goes through the outputs entity, filtering on the basket name in
// SQL: the provider's wdk.TableOutput conversion (FindOutputsAuth) never
// carries the basket (go-wallet-toolbox v0.186.3), so basket membership
// cannot be read off those rows.
type ProviderReader struct{ *storage.Provider }

// PoolOutputs implements ProvenReader.
func (p ProviderReader) PoolOutputs(ctx context.Context, userID int, basket string) ([]*entity.Output, error) {
	rows, err := p.OutputsEntity().Read().
		UserID().Equals(userID).
		BasketName().Equals(basket).
		Spendable().Equals(true).
		Change().Equals(true).
		TxStatus().In(wdk.TxStatusCompleted).
		Find(ctx)
	if err != nil {
		return nil, fmt.Errorf("pool outputs: %w", err)
	}
	return rows, nil
}

// WalletSource is the production Source. Wallet operations go through the
// toolbox wallet (HTTP storage); row-level reads go through reader, which
// must see the same storage the wallet writes to.
type WalletSource struct {
	w      *wallet.Wallet
	reader ProvenReader
	kd     *sdk.KeyDeriver
	auth   wdk.AuthID
	logger *slog.Logger
}

var _ Source = (*WalletSource)(nil)

// NewWalletSource wires a Source over the keeper's toolbox wallet. kd must be
// the key deriver of the wallet's own identity key and userID that identity's
// storage user (provider.FindOrInsertUser): Provider.FindOutputsAuth rejects
// an AuthID without a UserID. A nil logger means slog.Default().
func NewWalletSource(w *wallet.Wallet, reader ProvenReader, kd *sdk.KeyDeriver, userID int, logger *slog.Logger) *WalletSource {
	if logger == nil {
		logger = slog.Default()
	}
	uid := userID
	return &WalletSource{
		w:      w,
		reader: reader,
		kd:     kd,
		auth:   wdk.AuthID{IdentityKey: kd.IdentityKeyHex(), UserID: &uid},
		logger: logger,
	}
}

// IdentityKeyHex is the wallet's identity public key (compressed DER hex).
func (s *WalletSource) IdentityKeyHex() string { return s.kd.IdentityKeyHex() }

// ListProven returns up to max usable fuel rows of basket, highest OutputID
// first. It reads the storage rows directly (self-owned change, spendable,
// unspent, in basket, worth at least minSats, of a completed tx) and then
// builds BEEF from storage one source transaction at a time, only until it
// has max rows with proof material: a draft that needs 4k rows reads 4k
// transactions, not the whole basket with entire transactions.
func (s *WalletSource) ListProven(ctx context.Context, basket string, max int, minSats uint64) ([]Row, error) {
	if max <= 0 {
		return nil, nil
	}
	cands, err := s.provenCandidates(ctx, basket, minSats)
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	out, skipped, err := selectProven(cands, max, func(txid string) ([]byte, error) {
		b, err := s.reader.GetBeefForTransaction(ctx, txid, wdk.StorageGetBeefOptions{IgnoreServices: true, IgnoreNewProven: true})
		if err != nil {
			return nil, err
		}
		return proofBeef(b, txid), nil
	})
	if err != nil {
		return nil, fmt.Errorf("list fuel: %w", err)
	}
	if skipped > 0 {
		s.logger.WarnContext(ctx, "fuel rows skipped: no proof material in storage BEEF",
			slog.String("basket", basket),
			slog.Int("skipped", skipped),
			slog.Int("usable", len(out)),
		)
	}
	return out, nil
}

// CountProven is the number of rows ListProven would consider (every check
// but the BEEF read, which a completed tx passes), without reading any BEEF.
func (s *WalletSource) CountProven(ctx context.Context, basket string, minSats uint64) (int, error) {
	cands, err := s.provenCandidates(ctx, basket, minSats)
	return len(cands), err
}

// provenCandidates is the cheap part of ListProven: the pool rows usable as
// fuel by every check that needs no BEEF, sorted OutputID desc.
func (s *WalletSource) provenCandidates(ctx context.Context, basket string, minSats uint64) ([]*entity.Output, error) {
	rows, err := s.reader.PoolOutputs(ctx, *s.auth.UserID, basket)
	if err != nil {
		return nil, fmt.Errorf("find proven outputs: %w", err)
	}
	return candidateRows(rows, basket, s.IdentityKeyHex(), minSats), nil
}

// candidateRows keeps the rows usable as fuel by every check that needs no
// BEEF, sorted OutputID desc: in the basket, of a completed tx, spendable,
// unspent, change, positive value of at least minSats, with a BRC-29
// derivation, and not locked by a foreign sender (the unlocker assumes a
// self→self lock). The query already filters basket, status, spendable and
// change; they are checked again so a reader that does not cannot leak rows.
func candidateRows(rows []*entity.Output, basket, self string, minSats uint64) []*entity.Output {
	var out []*entity.Output
	for _, r := range rows {
		if r == nil || r.TxID == nil || r.SpentBy != nil || !r.Spendable || !r.Change || r.Satoshis <= 0 || uint64(r.Satoshis) < minSats {
			continue
		}
		if r.BasketName == nil || *r.BasketName != basket || r.TxStatus != wdk.TxStatusCompleted {
			continue
		}
		if r.SenderIdentityKey != nil && *r.SenderIdentityKey != self {
			continue
		}
		if deref(r.DerivationPrefix) == "" || deref(r.DerivationSuffix) == "" {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out
}

// selectProven walks the candidates in order and returns at most max rows
// whose source tx beefFor proves (BEEF of the tx with its own BUMP), reading
// each source tx at most once and none after the max-th usable row. skipped
// counts candidates whose BEEF carries no proof (an unproven or txid-only
// entry). A failed BEEF read is returned as an error: a storage outage must
// not look like an empty pool.
func selectProven(cands []*entity.Output, max int, beefFor func(txid string) ([]byte, error)) (out []Row, skipped int, err error) {
	read := map[string][]byte{}
	for _, r := range cands {
		if len(out) >= max {
			break
		}
		srcBeef, ok := read[*r.TxID]
		if !ok {
			b, err := beefFor(*r.TxID)
			if err != nil {
				return nil, skipped, fmt.Errorf("beef for %s: %w", *r.TxID, err)
			}
			read[*r.TxID], srcBeef = b, b
		}
		if len(srcBeef) == 0 {
			skipped++ // no proof material → not usable as fuel (spec §4.3 step 4)
			continue
		}
		out = append(out, Row{
			Outpoint:         fmt.Sprintf("%s.%d", *r.TxID, r.Vout),
			Txid:             *r.TxID,
			Vout:             r.Vout,
			Satoshis:         uint64(r.Satoshis),
			OutputID:         r.ID,
			LockingScript:    r.LockingScript,
			DerivationPrefix: *r.DerivationPrefix,
			DerivationSuffix: *r.DerivationSuffix,
			Beef:             srcBeef,
		})
	}
	return out, skipped, nil
}

// proofBeef is the BEEF of txid alone with its own BUMP, or nil when b does
// not carry txid with a merkle path.
func proofBeef(b *transaction.Beef, txid string) []byte {
	if b == nil {
		return nil
	}
	tx := b.FindTransaction(txid)
	if tx == nil || tx.MerklePath == nil {
		return nil
	}
	out, err := tx.BEEF()
	if err != nil {
		return nil
	}
	return out
}

// Detach relinquishes the output from whatever basket holds it. The storage
// clears basket_name and drops the unreserved user-UTXO row; the output
// stays spendable, and relinquishing an already-detached output succeeds.
func (s *WalletSource) Detach(ctx context.Context, outpoint string) error {
	op, err := transaction.OutpointFromString(outpoint)
	if err != nil {
		return fmt.Errorf("detach %q: %w", outpoint, err)
	}
	if _, err = s.w.RelinquishOutput(ctx, sdk.RelinquishOutputArgs{Basket: "", Output: *op}, originator); err != nil {
		return fmt.Errorf("detach %s: %w", outpoint, err)
	}
	return nil
}

// StillSpendable reads the storage row: true only when exactly one row
// exists and it is spendable with spent_by NULL. Zero or several rows are an
// error, so an output the reader cannot see is never treated as spent.
func (s *WalletSource) StillSpendable(ctx context.Context, outpoint string) (bool, error) {
	op, err := transaction.OutpointFromString(outpoint)
	if err != nil {
		return false, fmt.Errorf("still spendable %q: %w", outpoint, err)
	}
	txid := op.Txid.String()
	vout := op.Index
	rows, err := s.reader.FindOutputsAuth(ctx, s.auth, wdk.FindOutputsArgs{TxID: &txid, Vout: &vout})
	if err != nil {
		return false, fmt.Errorf("still spendable %s: %w", outpoint, err)
	}
	if len(rows) != 1 {
		return false, fmt.Errorf("still spendable %s: storage returned %d rows, want 1", outpoint, len(rows))
	}
	return rows[0].Spendable && rows[0].SpentBy == nil, nil
}

// FeePubKeyHash derives the keeper-side fee key via the wallet (spec §1.2).
func (s *WalletSource) FeePubKeyHash(ctx context.Context, assetID, prefix, suffix string, requester *ec.PublicKey) ([]byte, error) {
	return feePubKeyHash(ctx, s.w, assetID, prefix, suffix, requester)
}

// Unlocker signs a toolbox change output (self→self BRC-29) with FuelSigHash.
func (s *WalletSource) Unlocker(prefix, suffix string) (transaction.UnlockingScriptTemplate, error) {
	return unlocker(s.IdentityKeyHex(), prefix, suffix, s.kd)
}

// Internalize hands a transaction to the wallet (e.g. a sweep's change).
func (s *WalletSource) Internalize(ctx context.Context, args sdk.InternalizeActionArgs) error {
	if _, err := s.w.InternalizeAction(ctx, args, originator); err != nil {
		return fmt.Errorf("internalize: %w", err)
	}
	return nil
}

// BalanceSats is the spendable total of the wallet's default change basket.
func (s *WalletSource) BalanceSats(ctx context.Context) (uint64, error) {
	b, err := s.w.Balance(ctx)
	if err != nil {
		return 0, fmt.Errorf("balance: %w", err)
	}
	return b, nil
}
