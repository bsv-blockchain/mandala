package mandala

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The asset state (AssetAdminState) is stored in two collections. mandalaAssetStates holds one document per token
// with the scalars (pause, access mode, fee rate, fold position). The four lists (blocked and allowed identities,
// frozen and evicted outpoints) live in mandalaAssetStateEntries, one document per entry keyed (tokenId, kind, key),
// so no token's state can reach Mongo's 16 MB document limit (about 250k allowlisted keys as arrays) and a submit
// reads only the entries it asks about (GetAssetStateFor) instead of every list of the token. GetAssetState
// assembles the same AssetAdminState as before for the routes and the refold; list order is kept by a position
// counter.

// AssetStateEntriesCollection holds the asset-state list entries.
const AssetStateEntriesCollection = "mandalaAssetStateEntries"

// The entry kinds, one per AssetAdminState list.
const (
	entryBlocked = "blocked"
	entryAllowed = "allowed"
	entryFrozen  = "frozen"
	entryEvicted = "evicted"
)

var entryKinds = []string{entryBlocked, entryAllowed, entryFrozen, entryEvicted}

// assetEntryPosID is the mandalaCounters id the entry positions are drawn from.
const assetEntryPosID = "assetEntryPos"

// assetStateScalars is the mandalaAssetStates document: AssetAdminState minus its lists.
type assetStateScalars struct {
	TokenID             string `bson:"tokenId"`
	IsPaused            bool   `bson:"isPaused"`
	AccessMode          string `bson:"accessMode"`
	FeeRatePerKb        *int64 `bson:"feeRatePerKb"` // no omitempty: null round-trips
	LastProcessedHeight int64  `bson:"lastProcessedHeight"`
	LastProcessedOffset int64  `bson:"lastProcessedOffset"`
	LastAdmitSeq        int64  `bson:"lastAdmitSeq"`
}

func scalarsOf(st AssetAdminState) assetStateScalars {
	return assetStateScalars{TokenID: st.TokenID, IsPaused: st.IsPaused, AccessMode: st.AccessMode, FeeRatePerKb: st.FeeRatePerKb,
		LastProcessedHeight: st.LastProcessedHeight, LastProcessedOffset: st.LastProcessedOffset, LastAdmitSeq: st.LastAdmitSeq}
}

// scalarDelta splits next's scalars into the ones a fold from prev changed, plus the fold position ($set), and the
// rest ($setOnInsert: written only when the token has no state document yet). Two folds that read the same state
// then never overwrite each other's scalar: a block folded beside a pause leaves isPaused alone.
func scalarDelta(prev, next AssetAdminState) (set, onInsert bson.D) {
	same := func(a, b *int64) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }
	for _, f := range []struct {
		key     string
		value   any
		changed bool
	}{
		{"isPaused", next.IsPaused, prev.IsPaused != next.IsPaused},
		{"accessMode", next.AccessMode, prev.AccessMode != next.AccessMode},
		{"feeRatePerKb", next.FeeRatePerKb, !same(prev.FeeRatePerKb, next.FeeRatePerKb)},
		{"lastProcessedHeight", next.LastProcessedHeight, true},
		{"lastProcessedOffset", next.LastProcessedOffset, true},
		{"lastAdmitSeq", next.LastAdmitSeq, true},
	} {
		if f.changed {
			set = append(set, bson.E{Key: f.key, Value: f.value})
		} else {
			onInsert = append(onInsert, bson.E{Key: f.key, Value: f.value})
		}
	}
	return set, onInsert
}

// assetEntry is one mandalaAssetStateEntries document. Key is the lowercased value every membership test compares;
// Value keeps the spelling the state was written with. Amount and Owner are a frozen entry's fold context.
type assetEntry struct {
	TokenID string  `bson:"tokenId"`
	Kind    string  `bson:"kind"`
	Key     string  `bson:"key"`
	Value   string  `bson:"value"`
	Amount  *Amount `bson:"amount,omitempty"`
	Owner   string  `bson:"owner,omitempty"`
	Pos     int64   `bson:"pos"`
}

// sameData: the entry would read back as the same list element.
func (e assetEntry) sameData(o assetEntry) bool {
	if e.Value != o.Value || e.Owner != o.Owner || (e.Amount == nil) != (o.Amount == nil) {
		return false
	}
	return e.Amount == nil || e.Amount.Cmp(*o.Amount) == 0
}

// entriesOf lists a state's entries of kind in list order; a later duplicate of a key (a spelling that differs only
// in case, which no fold writes) is dropped.
func entriesOf(st AssetAdminState, kind string) []assetEntry {
	var out []assetEntry
	seen := map[string]bool{}
	add := func(e assetEntry) {
		e.TokenID, e.Kind, e.Key = st.TokenID, kind, strings.ToLower(e.Value)
		if !seen[e.Key] {
			seen[e.Key] = true
			out = append(out, e)
		}
	}
	switch kind {
	case entryBlocked:
		for _, v := range st.BlockedIdentities {
			add(assetEntry{Value: v})
		}
	case entryAllowed:
		for _, v := range st.AllowedIdentities {
			add(assetEntry{Value: v})
		}
	case entryFrozen:
		for _, f := range st.FrozenOutpoints {
			a := f.Amount
			add(assetEntry{Value: f.Outpoint, Amount: &a, Owner: f.Owner})
		}
	case entryEvicted:
		for _, v := range st.EvictedOutpoints {
			add(assetEntry{Value: v})
		}
	}
	return out
}

// withEntries returns st with its lists set from entries (already in position order), every list non-nil.
func withEntries(st AssetAdminState, entries []assetEntry) AssetAdminState {
	st.BlockedIdentities, st.AllowedIdentities, st.FrozenOutpoints, st.EvictedOutpoints = []string{}, []string{}, []FrozenRef{}, []string{}
	for _, e := range entries {
		switch e.Kind {
		case entryBlocked:
			st.BlockedIdentities = append(st.BlockedIdentities, e.Value)
		case entryAllowed:
			st.AllowedIdentities = append(st.AllowedIdentities, e.Value)
		case entryFrozen:
			ref := FrozenRef{Outpoint: e.Value, Amount: zeroAmount(), Owner: e.Owner}
			if e.Amount != nil {
				ref.Amount = *e.Amount
			}
			st.FrozenOutpoints = append(st.FrozenOutpoints, ref)
		case entryEvicted:
			st.EvictedOutpoints = append(st.EvictedOutpoints, e.Value)
		}
	}
	return st
}

func lowerAll(xs []string) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = strings.ToLower(x)
	}
	return out
}

// assetEntriesForFilter selects the token's frozen and evicted entries of the given outpoints and its blocked and
// allowed entries of the given identities, case-insensitively; nil when nothing is asked. Both arms are ranges of
// the {tokenId, kind, key} index.
func assetEntriesForFilter(tokenID string, outpoints, identities []string) bson.D {
	var or bson.A
	if len(outpoints) > 0 {
		or = append(or, bson.D{{Key: "tokenId", Value: tokenID}, {Key: "kind", Value: bson.D{{Key: "$in", Value: bson.A{entryFrozen, entryEvicted}}}},
			{Key: "key", Value: bson.D{{Key: "$in", Value: lowerAll(outpoints)}}}})
	}
	if len(identities) > 0 {
		or = append(or, bson.D{{Key: "tokenId", Value: tokenID}, {Key: "kind", Value: bson.D{{Key: "$in", Value: bson.A{entryBlocked, entryAllowed}}}},
			{Key: "key", Value: bson.D{{Key: "$in", Value: lowerAll(identities)}}}})
	}
	switch len(or) {
	case 0:
		return nil
	case 1:
		return or[0].(bson.D)
	}
	return bson.D{{Key: "$or", Value: or}}
}

// readAssetEntries reads the entries filter selects in position order.
func (s *Store) readAssetEntries(ctx context.Context, filter bson.D) ([]assetEntry, error) {
	cur, err := s.stateEntries.Find(ctx, filter, options.Find().SetProjection(bson.D{{Key: "_id", Value: 0}}))
	entries, err := storeAll[assetEntry](ctx, cur, err)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(entries, func(a, b assetEntry) int { return cmp.Compare(a.Pos, b.Pos) })
	return entries, nil
}

// readAssetState reads the token's scalars and the entries entryFilter selects (nil: none); a token with no state
// document reads the scalars of DefaultAssetState(tokenID, nil), which is not persisted, with its stored entries.
func (s *Store) readAssetState(ctx context.Context, tokenID string, entryFilter bson.D) (AssetAdminState, error) {
	var sc assetStateScalars
	found, err := storeFindOne(ctx, s.states, bson.D{{Key: "tokenId", Value: tokenID}}, &sc)
	if err != nil {
		return AssetAdminState{}, err
	}
	// No state document: the default scalars, but the stored entries still count (a frozen coin stays frozen).
	st := DefaultAssetState(tokenID, nil)
	if found {
		st = AssetAdminState{TokenID: sc.TokenID, IsPaused: sc.IsPaused, AccessMode: sc.AccessMode, FeeRatePerKb: sc.FeeRatePerKb,
			LastProcessedHeight: sc.LastProcessedHeight, LastProcessedOffset: sc.LastProcessedOffset, LastAdmitSeq: sc.LastAdmitSeq}
	}
	var entries []assetEntry
	if entryFilter != nil {
		if entries, err = s.readAssetEntries(ctx, entryFilter); err != nil {
			return AssetAdminState{}, err
		}
	}
	return withEntries(st, entries), nil
}

// GetAssetState reads the token's whole state, every list in order; a token with none reads
// DefaultAssetState(tokenID, nil), which is not persisted. It reads every entry of the token: the /admin/asset-state
// route and the refold use it, a submit uses GetAssetStateFor.
func (s *Store) GetAssetState(ctx context.Context, tokenID string) (AssetAdminState, error) {
	return s.readAssetState(ctx, tokenID, bson.D{{Key: "tokenId", Value: tokenID}})
}

// GetAssetStateFor reads the token's state with its lists cut down to the entries about the given outpoints
// (frozen, evicted) and identities (blocked, allowed), compared case-insensitively. Every membership test on those
// values answers exactly as on the whole state, and the read costs the asked values, not the lists.
func (s *Store) GetAssetStateFor(ctx context.Context, tokenID string, outpoints, identities []string) (AssetAdminState, error) {
	return s.readAssetState(ctx, tokenID, assetEntriesForFilter(tokenID, outpoints, identities))
}

// foldKeys are the values an admin action's fold can touch: its outpoint and its identity key. FoldAction changes no
// list entry but those, so the state GetAssetStateFor reads for them folds to the same change as the whole state.
func foldKeys(d AdminDetails) (outpoints, identities []string) {
	if d.Outpoint != "" {
		outpoints = []string{d.Outpoint}
	}
	if d.IdentityKey != "" {
		identities = []string{d.IdentityKey}
	}
	return outpoints, identities
}

// ApplyAssetState writes next over prev: only the scalars that differ from prev plus the fold position (scalarDelta),
// and per list only the change from prev's entries to next's (removed keys deleted, changed entries rewritten in
// place, new keys appended after every stored entry). prev must hold every stored entry of the keys next lists or
// drops (GetAssetState, or GetAssetStateFor over the fold's keys); entries prev does not hold are left as they are.
func (s *Store) ApplyAssetState(ctx context.Context, prev, next AssetAdminState) error {
	if err := s.syncAssetEntries(ctx, next.TokenID, prev, next); err != nil {
		return err
	}
	set, onInsert := scalarDelta(prev, next)
	update := bson.D{{Key: "$set", Value: set}}
	if len(onInsert) > 0 {
		update = append(update, bson.E{Key: "$setOnInsert", Value: onInsert})
	}
	_, err := s.states.UpdateOne(ctx, bson.D{{Key: "tokenId", Value: next.TokenID}}, update, options.UpdateOne().SetUpsert(true))
	return err
}

// PutAssetState replaces the token's state: every scalar ($set upsert by tokenId) and every list.
func (s *Store) PutAssetState(ctx context.Context, st AssetAdminState) error {
	prev, err := s.storedEntriesState(ctx, st.TokenID)
	if err != nil {
		return err
	}
	if err := s.syncAssetEntries(ctx, st.TokenID, prev, st); err != nil {
		return err
	}
	return storeUpsertSet(ctx, s.states, bson.D{{Key: "tokenId", Value: st.TokenID}}, scalarsOf(st))
}

// PutAssetStateIfAbsent stores the state unless the token has one: true iff this call inserted.
func (s *Store) PutAssetStateIfAbsent(ctx context.Context, st AssetAdminState) (bool, error) {
	inserted, err := storeInsertIfAbsent(ctx, s.states, bson.D{{Key: "tokenId", Value: st.TokenID}}, scalarsOf(st))
	if err != nil || !inserted {
		return inserted, err
	}
	prev, err := s.storedEntriesState(ctx, st.TokenID)
	if err != nil {
		return true, err
	}
	return true, s.syncAssetEntries(ctx, st.TokenID, prev, st)
}

// storedEntriesState is a state holding every stored entry of the token, whether or not it has a state document.
func (s *Store) storedEntriesState(ctx context.Context, tokenID string) (AssetAdminState, error) {
	entries, err := s.readAssetEntries(ctx, bson.D{{Key: "tokenId", Value: tokenID}})
	if err != nil {
		return AssetAdminState{}, err
	}
	return withEntries(AssetAdminState{TokenID: tokenID}, entries), nil
}

// syncAssetEntries writes the list change from prev to next as one ordered bulk. Per kind: when the entries next
// keeps are, in prev's order, a prefix of next, the kept ones stay in place (rewritten only if their data changed)
// and the rest of next is appended; otherwise (a reorder, which only a refold produces) the kept ones are rewritten
// at new positions too. Positions come from one counter, so appended entries sort after every stored one.
func (s *Store) syncAssetEntries(ctx context.Context, tokenID string, prev, next AssetAdminState) error {
	var models []mongo.WriteModel
	var appended []assetEntry
	for _, kind := range entryKinds {
		was, will := entriesOf(prev, kind), entriesOf(next, kind)
		willKeys := make(map[string]bool, len(will))
		for _, e := range will {
			willKeys[e.Key] = true
		}
		var kept []assetEntry
		var dropped []string
		for _, e := range was {
			if willKeys[e.Key] {
				kept = append(kept, e)
			} else {
				dropped = append(dropped, e.Key)
			}
		}
		inPlace := len(kept) <= len(will)
		for i := 0; inPlace && i < len(kept); i++ {
			inPlace = kept[i].Key == will[i].Key
		}
		if inPlace {
			for i, e := range kept {
				if !e.sameData(will[i]) {
					models = append(models, mongo.NewUpdateOneModel().
						SetFilter(bson.D{{Key: "tokenId", Value: tokenID}, {Key: "kind", Value: kind}, {Key: "key", Value: e.Key}}).
						SetUpdate(bson.D{{Key: "$set", Value: entryData(will[i])}}))
				}
			}
			appended = append(appended, will[len(kept):]...)
		} else {
			appended = append(appended, will...)
		}
		if len(dropped) > 0 {
			models = append(models, mongo.NewDeleteManyModel().SetFilter(bson.D{{Key: "tokenId", Value: tokenID}, {Key: "kind", Value: kind},
				{Key: "key", Value: bson.D{{Key: "$in", Value: dropped}}}}))
		}
	}
	if len(appended) > 0 {
		last, err := s.addSeq(ctx, assetEntryPosID, int64(len(appended)))
		if err != nil {
			return err
		}
		for i, e := range appended {
			set := append(entryData(e), bson.E{Key: "pos", Value: last - int64(len(appended)) + 1 + int64(i)})
			models = append(models, mongo.NewUpdateOneModel().
				SetFilter(bson.D{{Key: "tokenId", Value: tokenID}, {Key: "kind", Value: e.Kind}, {Key: "key", Value: e.Key}}).
				SetUpdate(bson.D{{Key: "$set", Value: set}}).SetUpsert(true))
		}
	}
	if len(models) == 0 {
		return nil
	}
	_, err := s.stateEntries.BulkWrite(ctx, models)
	return err
}

// entryData is the $set of an entry's data fields (a frozen entry's amount and owner included).
func entryData(e assetEntry) bson.D {
	d := bson.D{{Key: "value", Value: e.Value}}
	if e.Amount != nil {
		d = append(d, bson.E{Key: "amount", Value: *e.Amount}, bson.E{Key: "owner", Value: e.Owner})
	}
	return d
}

// evictedOutpoints lists the token's evicted (reissued) outpoints as written. A token has one per reissue.
func (s *Store) evictedOutpoints(ctx context.Context, tokenID string) ([]string, error) {
	entries, err := s.readAssetEntries(ctx, bson.D{{Key: "tokenId", Value: tokenID}, {Key: "kind", Value: entryEvicted}})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Value)
	}
	return out, nil
}

// migrateAssetStateLists moves the lists of every state document written before the entries collection into entries,
// in order, then removes the arrays. Idempotent: a run interrupted between the two writes repeats the move, which
// finds the entries already there.
func (s *Store) migrateAssetStateLists(ctx context.Context) error {
	var has bson.A
	for _, f := range []string{"blockedIdentities", "allowedIdentities", "frozenOutpoints", "evictedOutpoints"} {
		has = append(has, bson.D{{Key: f, Value: bson.D{{Key: "$exists", Value: true}}}})
	}
	cur, err := s.states.Find(ctx, bson.D{{Key: "$or", Value: has}}, options.Find().SetProjection(bson.D{{Key: "_id", Value: 0}}))
	legacy, err := storeAll[AssetAdminState](ctx, cur, err)
	if err != nil {
		return err
	}
	for _, st := range legacy {
		prev, err := s.storedEntriesState(ctx, st.TokenID)
		if err != nil {
			return err
		}
		if err := s.syncAssetEntries(ctx, st.TokenID, prev, st); err != nil {
			return err
		}
		if _, err := s.states.UpdateOne(ctx, bson.D{{Key: "tokenId", Value: st.TokenID}}, bson.D{{Key: "$unset", Value: bson.D{
			{Key: "blockedIdentities", Value: ""}, {Key: "allowedIdentities", Value: ""}, {Key: "frozenOutpoints", Value: ""}, {Key: "evictedOutpoints", Value: ""},
		}}}); err != nil {
			return err
		}
	}
	return nil
}
