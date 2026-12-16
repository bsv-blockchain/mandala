package mandala

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// The package eviction/refold API (F/ts-storage §4.5). RebuildState reads and then writes the state, so its caller
// holds the token's exclusive section (no live fold of the token may run beside it). RefoldToken is the routine
// refold: it reads and folds outside the section and enters it only to check and write.

// Section runs fn inside a lock section the caller chose: a token's exclusive keys, a topic's shared keys, or the
// overlay-wide quiesce (wiring builds them from maintenance.Locks).
type Section func(ctx context.Context, fn func(context.Context) error) error

// RebuildState refolds tokenID's state from its history in fold order, leaving out excludeTxid
// ("" leaves out nothing), from the deploy's fee rate (fees off once the metadata is gone), with each
// freeze's recorded fold context. A history row whose details no longer decode aborts the rebuild
// before anything is written. An empty history writes the default state.
func RebuildState(ctx context.Context, store *Store, tokenID, excludeTxid string) error {
	state, _, _, err := foldState(ctx, store, tokenID, excludeTxid)
	if err != nil {
		return err
	}
	return store.PutAssetState(ctx, state)
}

// foldState is RebuildState without the write. live reports a freeze row with no recorded fold context, whose context
// was read from the live token row: such a fold is only exact while the token's writers are held off. stamp is the
// refoldStamp of exactly the metadata and rows this fold read (every row, excluded or not).
func foldState(ctx context.Context, store *Store, tokenID, excludeTxid string) (state AssetAdminState, live bool, stamp string, err error) {
	md, err := store.FindMetadata(ctx, tokenID)
	if err != nil {
		return state, false, "", err
	}
	var fee *int64
	if md != nil {
		fee = foldCloneInt64(md.FeeRatePerKb)
	}
	state = DefaultAssetState(tokenID, fee)
	history, err := store.FindAdminHistory(ctx, tokenID, 0, 0)
	if err != nil {
		return state, false, "", err
	}
	var n, sum, maxSeq int64
	for _, e := range history {
		n, sum, maxSeq = n+1, sum+e.AdmitSeq, max(maxSeq, e.AdmitSeq)
		if excludeTxid != "" && e.Txid == excludeTxid {
			continue
		}
		d, _, err := DecodeAdminDetails(e.DetailsHex, AdminKinds, e.OutputIndex)
		if err != nil {
			return state, false, "", err
		}
		fc, err := recordedFoldContext(ctx, store, d, e)
		if err != nil {
			return state, false, "", err
		}
		live = live || (e.FrozenAmount == nil && d.Kind == "freezeOutput")
		state = foldEntry(state, d, e, fc)
	}
	return state, live, formatStamp(n, sum, maxSeq, md), nil
}

// refoldAttempts is how many times RefoldToken folds outside the section before it replays inside it.
const refoldAttempts = 3

// RefoldToken is the routine owner-index refold of one token (finding P1). Its stamp covers everything the fold reads
// that a writer can change: the history (rows are only ever appended, each with a fresh admitSeq above every earlier
// one, or deleted by an eviction) and the deploy's fee rate. So two equal stamps name the same row set: an append moves
// the max, a deletion alone moves the count. A stamp equal to since ("" never is) means nothing changed since the last
// refold: nothing is folded or written. Otherwise it folds the history outside exclusive, then inside it reads the
// stamp again and writes the state only if it equals the stamp of the rows the fold read (finding F1: a stamp read
// before the fold is not enough, a row appended after it and evicted before the section brings it back), so the
// section is held for two reads and a write, however long the history. A moved stamp folds again; after refoldAttempts, or when a freeze row reads its context
// from the live token row, it replays the history inside the section instead (RebuildState, the full-rebuild path).
// It returns the stamp it folded and whether it wrote.
func RefoldToken(ctx context.Context, store *Store, tokenID, since string, exclusive Section) (stamp string, refolded bool, err error) {
	for range refoldAttempts {
		stamp, err = refoldStamp(ctx, store, tokenID)
		if err != nil || stamp == since {
			return stamp, false, err
		}
		var state AssetAdminState
		var live bool
		state, live, stamp, err = foldState(ctx, store, tokenID, "")
		if err != nil {
			return "", false, err
		}
		if live {
			break
		}
		err = exclusive(ctx, func(ctx context.Context) error {
			now, err := refoldStamp(ctx, store, tokenID)
			if err != nil || now != stamp {
				return err
			}
			refolded = true
			return store.PutAssetState(ctx, state)
		})
		if err != nil || refolded {
			return stamp, refolded, err
		}
	}
	err = exclusive(ctx, func(ctx context.Context) error {
		if stamp, err = refoldStamp(ctx, store, tokenID); err != nil {
			return err
		}
		return RebuildState(ctx, store, tokenID, "")
	})
	if err != nil {
		return "", false, err
	}
	return stamp, true, nil
}

// refoldStamp is "<rows>/<sum admitSeq>/<max admitSeq>/<fee rate or ->" for tokenID.
func refoldStamp(ctx context.Context, store *Store, tokenID string) (string, error) {
	cur, err := store.history.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: bson.D{{Key: "tokenId", Value: tokenID}}}},
		{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: nil},
			{Key: "n", Value: bson.D{{Key: "$sum", Value: 1}}},
			{Key: "sum", Value: bson.D{{Key: "$sum", Value: "$admitSeq"}}},
			{Key: "max", Value: bson.D{{Key: "$max", Value: "$admitSeq"}}},
		}}},
	})
	if err != nil {
		return "", err
	}
	var groups []struct {
		N   int64 `bson:"n"`
		Sum int64 `bson:"sum"`
		Max int64 `bson:"max"`
	}
	if err := cur.All(ctx, &groups); err != nil {
		return "", err
	}
	md, err := store.FindMetadata(ctx, tokenID)
	if err != nil {
		return "", err
	}
	if len(groups) == 0 {
		return formatStamp(0, 0, 0, md), nil
	}
	return formatStamp(groups[0].N, groups[0].Sum, groups[0].Max, md), nil
}

func formatStamp(n, sum, maxSeq int64, md *MetadataRecord) string {
	fee := "-"
	if md != nil && md.FeeRatePerKb != nil {
		fee = strconv.FormatInt(*md.FeeRatePerKb, 10)
	}
	return fmt.Sprintf("%d/%d/%d/%s", n, sum, maxSeq, fee)
}

// PurgeAndRefold refolds every token txid has history for without it, THEN deletes txid's history,
// so an interrupted run can be repeated. Returns the refolded token ids (sorted).
func PurgeAndRefold(ctx context.Context, store *Store, txid string) ([]string, error) {
	ids, err := store.TokensTouchedBy(ctx, txid)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err := RebuildState(ctx, store, id, txid); err != nil {
			return nil, err
		}
	}
	if err := store.DeleteAdminHistoryByTxid(ctx, txid); err != nil {
		return nil, err
	}
	return ids, nil
}

// RestoreInputRow restores a spent input's row from its journal row, credited once. It does not
// check liveness: the caller confirms the engine holds the coin unspent on journal.Topic first.
func RestoreInputRow(ctx context.Context, store *Store, journal OwnerRecord) (bool, error) {
	return store.RepairOwnerRow(ctx, journal)
}

// RetireOutputs (D-10) takes the value or authority row of every indexed vout of txid plus vout 0;
// at vout 0 it also drops the deploy metadata and the registry record of <txid>_0, and when
// <txid>_0 is the claimed KYC registry it retires it (every identity row, then the claim). The KYC
// identity rows txid's registry action wrote go back to what it replaced (S18: an evicted
// admitIdentity no longer admits). Idempotent; returns how many vouts had a row.
func RetireOutputs(ctx context.Context, store *Store, txid string) (int, error) {
	if err := store.RevertKYCByTxid(ctx, txid); err != nil {
		return 0, err
	}
	vouts, err := store.IndexedVoutsByTxid(ctx, txid)
	if err != nil {
		return 0, err
	}
	if !slices.Contains(vouts, 0) {
		vouts = append([]uint32{0}, vouts...)
	}
	retired := 0
	for _, vout := range vouts {
		took, err := takeRow(ctx, store, txid, vout)
		if err != nil {
			return retired, err
		}
		if took {
			retired++
		}
		if vout == 0 {
			tokenID := txid + "_0"
			if err := store.DeleteMetadata(ctx, tokenID); err != nil {
				return retired, err
			}
			if err := store.DeleteRegistryRecord(ctx, tokenID); err != nil {
				return retired, err
			}
			if err := store.RetireKYCRegistry(ctx, tokenID); err != nil {
				return retired, err
			}
		}
	}
	return retired, nil
}

// takeRow removes the outpoint's value row (debiting its owner once) or else its authority row.
func takeRow(ctx context.Context, store *Store, txid string, vout uint32) (bool, error) {
	row, err := store.TakeToken(ctx, txid, vout)
	if row != nil {
		// Debit whenever the row came back, even with a supply-counter fault: the row is gone either way.
		return true, errors.Join(err, store.AdjustBalance(ctx, row.IdentityKey, row.Amount.Neg()))
	}
	if err != nil {
		return false, err
	}
	a, err := store.TakeAuthority(ctx, txid, vout)
	if err != nil {
		return false, err
	}
	return a != nil, nil
}
