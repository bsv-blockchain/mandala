package mandala

import (
	"context"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// stFullState is a state with every list populated (mixed case on the way in: the store keeps the spelling).
func stFullState(tok string) AssetAdminState {
	fee := int64(7)
	return AssetAdminState{
		TokenID: tok, IsPaused: true, AccessMode: "allowlist",
		BlockedIdentities: []string{stKeyB, stKeyA},
		AllowedIdentities: []string{stKeyA},
		FrozenOutpoints: []FrozenRef{
			{Outpoint: stHex(2) + ".1", Amount: amt(20), Owner: stKeyA},
			{Outpoint: stHex(1) + ".0", Amount: amt(10), Owner: stKeyB},
		},
		EvictedOutpoints:    []string{stHex(3) + ".0", stHex(4) + ".2"},
		FeeRatePerKb:        &fee,
		LastProcessedHeight: 5, LastProcessedOffset: 6, LastAdmitSeq: 7,
	}
}

func stGetState(t *testing.T, s *Store, tok string) AssetAdminState {
	t.Helper()
	st, err := s.GetAssetState(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// P7: the four lists live one entry per document in mandalaAssetStateEntries, not as arrays in the state document,
// so the state can never reach Mongo's 16 MB limit; GetAssetState assembles the same AssetAdminState, lists in order.
func TestAssetStateListsLiveInTheirOwnCollection(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t)
	tok, other := stHex(0xaa)+"_0", stHex(0xbb)+"_0"
	want := stFullState(tok)
	if err := s.PutAssetState(ctx, want); err != nil {
		t.Fatal(err)
	}
	if err := s.PutAssetState(ctx, DefaultAssetState(other, nil)); err != nil {
		t.Fatal(err)
	}
	raw, err := db.Collection(AssetStatesCollection).FindOne(ctx, bson.D{{Key: "tokenId", Value: tok}}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"blockedIdentities", "allowedIdentities", "frozenOutpoints", "evictedOutpoints"} {
		if _, err := raw.LookupErr(f); err == nil {
			t.Fatalf("the state document still carries %s", f)
		}
	}
	if n := stCount(t, db, AssetStateEntriesCollection, bson.D{{Key: "tokenId", Value: tok}}); n != 7 {
		t.Fatalf("entries = %d, want 7 (2 blocked, 1 allowed, 2 frozen, 2 evicted)", n)
	}
	if got := stGetState(t, s, tok); !sameJSON(got, want) {
		t.Fatalf("round trip:\n got %+v\nwant %+v", got, want)
	}
	if got := stGetState(t, s, other); !sameJSON(got, DefaultAssetState(other, nil)) {
		t.Fatalf("another token's entries leaked: %+v", got)
	}

	// Replace: drop one, append one, change a frozen ref's context; then a reorder. Order is kept exactly.
	next := stFullState(tok)
	next.BlockedIdentities = []string{stKeyA, "02" + stHex(0xcd)[:64]}
	next.FrozenOutpoints = []FrozenRef{{Outpoint: stHex(2) + ".1", Amount: amt(21), Owner: stKeyB}, {Outpoint: stHex(5) + ".0", Amount: amt(1), Owner: stKeyA}}
	next.EvictedOutpoints = []string{stHex(4) + ".2", stHex(3) + ".0"}
	next.AllowedIdentities = nil
	if err := s.PutAssetState(ctx, next); err != nil {
		t.Fatal(err)
	}
	next.AllowedIdentities = []string{}
	if got := stGetState(t, s, tok); !sameJSON(got, next) {
		t.Fatalf("replace:\n got %+v\nwant %+v", got, next)
	}
	if err := s.PutAssetState(ctx, DefaultAssetState(tok, nil)); err != nil {
		t.Fatal(err)
	}
	if n := stCount(t, db, AssetStateEntriesCollection, bson.D{{Key: "tokenId", Value: tok}}); n != 0 {
		t.Fatalf("a default state left %d entries", n)
	}
}

// A submit reads the state's scalars and only the entries it asks about (case-insensitively), from the
// {tokenId, kind, key} index.
func TestGetAssetStateForReadsOnlyTheAskedEntries(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t)
	tok := stHex(0xaa) + "_0"
	full := stFullState(tok)
	if err := s.PutAssetState(ctx, full); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAssetStateFor(ctx, tok, []string{stHex(1) + ".0", stHex(4) + ".2", stHex(9) + ".9"}, []string{stKeyA})
	if err != nil {
		t.Fatal(err)
	}
	want := full
	want.BlockedIdentities = []string{stKeyA}
	want.AllowedIdentities = []string{stKeyA}
	want.FrozenOutpoints = []FrozenRef{full.FrozenOutpoints[1]}
	want.EvictedOutpoints = []string{stHex(4) + ".2"}
	if !sameJSON(got, want) {
		t.Fatalf("partial:\n got %+v\nwant %+v", got, want)
	}
	upper := func(s string) string {
		b := []byte(s)
		for i, c := range b {
			if c >= 'a' && c <= 'f' {
				b[i] = c - 32
			}
		}
		return string(b)
	}
	if got, err := s.GetAssetStateFor(ctx, tok, []string{upper(stHex(3)) + ".0"}, []string{upper(stKeyB)}); err != nil ||
		!sameJSON(got.EvictedOutpoints, []string{stHex(3) + ".0"}) || !sameJSON(got.BlockedIdentities, []string{stKeyB}) {
		t.Fatalf("case-insensitive partial = %+v, %v", got, err)
	}
	if got, err := s.GetAssetStateFor(ctx, stHex(0xee)+"_0", []string{stHex(1) + ".0"}, nil); err != nil || !sameJSON(got, DefaultAssetState(stHex(0xee)+"_0", nil)) {
		t.Fatalf("no state = %+v, %v", got, err)
	}
	filter := assetEntriesForFilter(tok, []string{stHex(1) + ".0"}, []string{stKeyA})
	requireIndexServed(t, "GetAssetStateFor", winningPlan(t, db, findCmd(AssetStateEntriesCollection, filter, nil, 0, 0)), "tokenId_1_kind_1_key_1")
}

// The live fold writes only what the action changed: entries it did not read are kept.
func TestApplyAssetStateWritesTheFoldDelta(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)
	tok := stHex(0xaa) + "_0"
	full := stFullState(tok)
	if err := s.PutAssetState(ctx, full); err != nil {
		t.Fatal(err)
	}
	fold := func(d AdminDetails, fc FoldContext, seq int64) {
		t.Helper()
		ops, ids := foldKeys(d)
		prev, err := s.GetAssetStateFor(ctx, tok, ops, ids)
		if err != nil {
			t.Fatal(err)
		}
		next := foldEntry(prev, d, AdminHistoryEntry{Height: 1, Offset: 2, AdmitSeq: seq}, fc)
		if err := s.ApplyAssetState(ctx, prev, next); err != nil {
			t.Fatal(err)
		}
		full = foldEntry(full, d, AdminHistoryEntry{Height: 1, Offset: 2, AdmitSeq: seq}, fc)
		if got := stGetState(t, s, tok); !sameJSON(got, full) {
			t.Fatalf("after %s:\n got %+v\nwant %+v", d.Kind, got, full)
		}
	}
	newKey := "03" + stHex(0x77)
	ten, owner := amt(10), stKeyA
	fold(AdminDetails{Kind: "blockIdentity", IdentityKey: newKey}, FoldContext{}, 8)
	fold(AdminDetails{Kind: "unblockIdentity", IdentityKey: stKeyB}, FoldContext{}, 9)
	fold(AdminDetails{Kind: "allowIdentity", IdentityKey: stKeyA}, FoldContext{}, 10) // already allowed: no-op
	fold(AdminDetails{Kind: "freezeOutput", Outpoint: stHex(6) + ".0"}, FoldContext{FrozenAmount: &ten, FrozenOwner: &owner}, 11)
	fold(AdminDetails{Kind: "reissue", Outpoint: stHex(2) + ".1"}, FoldContext{}, 12)
	fold(AdminDetails{Kind: "unfreezeOutput", Outpoint: stHex(1) + ".0"}, FoldContext{}, 13)
	fold(AdminDetails{Kind: "unpause"}, FoldContext{}, 14)
	fold(AdminDetails{Kind: "setAccessMode", Mode: "denylist"}, FoldContext{}, 15)
}

// A store written before P7 carries the lists as arrays: NewStore moves them into entries, in order, once.
func TestNewStoreMovesLegacyAssetStateLists(t *testing.T) {
	ctx := context.Background()
	db := storeDB(t)
	tok := stHex(0xaa) + "_0"
	want := stFullState(tok)
	if _, err := db.Collection(AssetStatesCollection).InsertOne(ctx, want); err != nil {
		t.Fatal(err)
	}
	s := mustStore(t, db)
	if got := stGetState(t, s, tok); !sameJSON(got, want) {
		t.Fatalf("migrated:\n got %+v\nwant %+v", got, want)
	}
	raw, err := db.Collection(AssetStatesCollection).FindOne(ctx, bson.D{{Key: "tokenId", Value: tok}}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.LookupErr("frozenOutpoints"); err == nil {
		t.Fatal("the legacy arrays were not removed")
	}
	again := mustStore(t, db) // idempotent
	if got := stGetState(t, again, tok); !sameJSON(got, want) {
		t.Fatalf("second boot:\n got %+v\nwant %+v", got, want)
	}
}
