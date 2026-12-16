package mandala

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

func refoldStore(t *testing.T) (*Store, *mongo.Database, context.Context) {
	t.Helper()
	db := testmongo.DB(t, "mandala3_test_refold")
	st, err := NewStore(db)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return st, db, ctx
}

func refoldTx(n byte) string { return strings.Repeat(fmt.Sprintf("%02x", n), 32) }

func refoldEntry(t *testing.T, tokenID, txid string, vout uint32, seq int64, d AdminDetails) AdminHistoryEntry {
	t.Helper()
	raw, err := EncodeAdminDetails(d)
	if err != nil {
		t.Fatalf("encode %s: %v", d.Kind, err)
	}
	sum := sha256.Sum256(raw)
	return AdminHistoryEntry{TokenID: tokenID, Txid: txid, OutputIndex: vout, Kind: d.Kind, DetailsHex: hex.EncodeToString(raw),
		Commitment: hex.EncodeToString(sum[:]), Height: 800000, Offset: seq, AdmitSeq: seq, CreatedAt: time.Now().UTC()}
}

func refoldAppend(t *testing.T, ctx context.Context, st *Store, entries ...AdminHistoryEntry) {
	t.Helper()
	for _, e := range entries {
		if inserted, err := st.AppendAdminHistory(ctx, e); err != nil || !inserted {
			t.Fatalf("append %s.%d: inserted=%v err=%v", e.Txid, e.OutputIndex, inserted, err)
		}
	}
}

func refoldCount(t *testing.T, ctx context.Context, db *mongo.Database, coll string, filter bson.D) int64 {
	t.Helper()
	n, err := db.Collection(coll).CountDocuments(ctx, filter)
	if err != nil {
		t.Fatalf("count %s: %v", coll, err)
	}
	return n
}

func TestRebuildStateStartsFromTheDeployFeeRate(t *testing.T) {
	st, db, ctx := refoldStore(t)
	tok := refoldTx(0x11) + "_0"
	fee := int64(25)
	if err := st.StoreMetadata(ctx, MetadataRecord{TokenID: tok, Txid: refoldTx(0x11), OutputIndex: 0, Sym: "USD", Dec: 2, Label: "US Dollar", FeeRatePerKb: &fee}); err != nil {
		t.Fatal(err)
	}
	if err := RebuildState(ctx, st, tok, ""); err != nil {
		t.Fatal(err)
	}
	s, err := st.GetAssetState(ctx, tok)
	if err != nil || s.FeeRatePerKb == nil || *s.FeeRatePerKb != 25 {
		t.Fatalf("state = %+v, %v; want fee 25 from the deploy metadata", s, err)
	}
	if n := refoldCount(t, ctx, db, AssetStatesCollection, bson.D{{Key: "tokenId", Value: tok}}); n != 1 {
		t.Fatalf("%d state docs, want 1", n)
	}
}

func TestRebuildStateWithNoHistoryWritesADefaultState(t *testing.T) {
	st, db, ctx := refoldStore(t)
	tok := refoldTx(0x12) + "_0"
	if err := RebuildState(ctx, st, tok, ""); err != nil {
		t.Fatal(err)
	}
	s, err := st.GetAssetState(ctx, tok)
	if err != nil || !reflect.DeepEqual(s, DefaultAssetState(tok, nil)) {
		t.Fatalf("state = %+v, %v; want the default", s, err)
	}
	if n := refoldCount(t, ctx, db, AssetStatesCollection, bson.D{{Key: "tokenId", Value: tok}}); n != 1 {
		t.Fatalf("%d state docs, want 1 (the default is written)", n)
	}
}

func TestRebuildStateSkipsTheExcludedTxid(t *testing.T) {
	st, _, ctx := refoldStore(t)
	tok := refoldTx(0x13) + "_0"
	tx1, tx2 := refoldTx(0x21), refoldTx(0x22)
	refoldAppend(t, ctx, st, refoldEntry(t, tok, tx1, 0, 1, AdminDetails{Kind: "pause"}), refoldEntry(t, tok, tx2, 0, 2, AdminDetails{Kind: "unpause"}))
	if err := RebuildState(ctx, st, tok, tx2); err != nil {
		t.Fatal(err)
	}
	if s, _ := st.GetAssetState(ctx, tok); !s.IsPaused || s.LastAdmitSeq != 1 {
		t.Fatalf("without %s: %+v; want paused at admitSeq 1", tx2, s)
	}
	if err := RebuildState(ctx, st, tok, ""); err != nil {
		t.Fatal(err)
	}
	if s, _ := st.GetAssetState(ctx, tok); s.IsPaused || s.LastAdmitSeq != 2 {
		t.Fatalf("full refold: %+v; want unpaused at admitSeq 2", s)
	}
}

func TestRebuildStateFoldContexts(t *testing.T) {
	st, _, ctx := refoldStore(t)
	holder, receiver := mandalatest.Holder.Identity, mandalatest.Receiver.Identity
	tokA, tokB, tokC := refoldTx(0x14)+"_0", refoldTx(0x15)+"_0", refoldTx(0x16)+"_0"
	rowTx, rowTxC := refoldTx(0x31), refoldTx(0x32)
	for _, r := range []TokenRecord{
		{Txid: rowTx, OutputIndex: 1, TokenID: tokA, Amount: amt(100), IdentityKey: holder, CreatedAt: time.Now().UTC()},
		{Txid: rowTxC, OutputIndex: 1, TokenID: tokC, Amount: amt(50), IdentityKey: holder, CreatedAt: time.Now().UTC()},
	} {
		if _, err := st.StoreTokenIfAbsent(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	recorded := refoldEntry(t, tokA, refoldTx(0x41), 0, 1, AdminDetails{Kind: "freezeOutput", Outpoint: rowTx + ".1"})
	recorded.FrozenAmount, recorded.FrozenOwner = foldAmount(7), foldString(strings.ToUpper(receiver))
	refoldAppend(t, ctx, st, recorded,
		refoldEntry(t, tokB, refoldTx(0x42), 0, 2, AdminDetails{Kind: "freezeOutput", Outpoint: rowTx + ".1"}),
		refoldEntry(t, tokC, refoldTx(0x43), 0, 3, AdminDetails{Kind: "freezeOutput", Outpoint: rowTxC + ".1"}))
	cases := []struct {
		tok  string
		want FrozenRef
	}{
		{tokA, FrozenRef{Outpoint: rowTx + ".1", Amount: amt(7), Owner: receiver}}, // the recorded context wins over the live row
		{tokB, FrozenRef{Outpoint: rowTx + ".1", Amount: amt(0), Owner: ""}},       // another token's row is no target
		{tokC, FrozenRef{Outpoint: rowTxC + ".1", Amount: amt(50), Owner: holder}}, // nothing recorded: read live
	}
	for _, c := range cases {
		if err := RebuildState(ctx, st, c.tok, ""); err != nil {
			t.Fatal(err)
		}
		s, _ := st.GetAssetState(ctx, c.tok)
		if !sameJSON(s.FrozenOutpoints, []FrozenRef{c.want}) {
			t.Fatalf("%s frozen = %+v, want [%+v]", c.tok, s.FrozenOutpoints, c.want)
		}
	}
}

func TestRebuildStateAbortsOnCorruptDetailsWithoutWriting(t *testing.T) {
	st, _, ctx := refoldStore(t)
	tok := refoldTx(0x17) + "_0"
	paused := DefaultAssetState(tok, nil)
	paused.IsPaused, paused.LastAdmitSeq = true, 9
	if err := st.PutAssetState(ctx, paused); err != nil {
		t.Fatal(err)
	}
	bad := refoldEntry(t, tok, refoldTx(0x51), 0, 1, AdminDetails{Kind: "unpause"})
	bad.DetailsHex = "zz"
	refoldAppend(t, ctx, st, bad)
	err := RebuildState(ctx, st, tok, "")
	var rej *RejectError
	if !errors.As(err, &rej) || rej.Code != CodeShape {
		t.Fatalf("corrupt details: %v; want an ERR_SHAPE schema refusal", err)
	}
	if s, _ := st.GetAssetState(ctx, tok); !s.IsPaused || s.LastAdmitSeq != 9 {
		t.Fatalf("state rewritten after an aborted refold: %+v", s)
	}
}

func TestPurgeAndRefoldRefoldsBeforeDeleting(t *testing.T) {
	st, _, ctx := refoldStore(t)
	tokA, tokB := refoldTx(0x18)+"_0", refoldTx(0x19)+"_0"
	tx1, tx2 := refoldTx(0x61), refoldTx(0x62)
	nine := int64(9)
	refoldAppend(t, ctx, st,
		refoldEntry(t, tokA, tx1, 0, 1, AdminDetails{Kind: "pause"}),
		refoldEntry(t, tokA, tx2, 0, 2, AdminDetails{Kind: "unpause"}),
		refoldEntry(t, tokB, tx2, 1, 3, AdminDetails{Kind: "setFeeRate", FeeRatePerKb: &nine, HasFeeRatePerKb: true}))
	// an eviction interrupted after its refold and before its delete
	if err := RebuildState(ctx, st, tokA, tx2); err != nil {
		t.Fatal(err)
	}
	ids, err := PurgeAndRefold(ctx, st, tx2)
	if err != nil || !slices.Equal(ids, []string{tokA, tokB}) {
		t.Fatalf("PurgeAndRefold = %v, %v; want [%s %s]", ids, err, tokA, tokB)
	}
	if s, _ := st.GetAssetState(ctx, tokA); !s.IsPaused {
		t.Fatalf("%s not paused after purging the unpause", tokA)
	}
	if s, _ := st.GetAssetState(ctx, tokB); s.FeeRatePerKb != nil {
		t.Fatalf("%s fee rate %v survived its purged action", tokB, *s.FeeRatePerKb)
	}
	history, err := st.FindAdminHistory(ctx, tokA, 0, 0)
	if err != nil || len(history) != 1 || history[0].Txid != tx1 {
		t.Fatalf("history of %s = %+v, %v; want only %s", tokA, history, err, tx1)
	}
	if ids, err := PurgeAndRefold(ctx, st, tx2); err != nil || len(ids) != 0 {
		t.Fatalf("replayed purge = %v, %v; want nothing touched", ids, err)
	}
}

func TestRestoreInputRowCreditsOnce(t *testing.T) {
	st, _, ctx := refoldStore(t)
	holder := mandalatest.Holder.Identity
	j := OwnerRecord{Txid: refoldTx(0x71), OutputIndex: 1, Topic: TokenTopicOfTxid(refoldTx(0x1a)), TokenID: refoldTx(0x1a) + "_0",
		Role: "value", Amount: amt(100), IdentityKey: holder, CreatedAt: time.Now().UTC()}
	for i, want := range []bool{true, false} {
		inserted, err := RestoreInputRow(ctx, st, j)
		if err != nil || inserted != want {
			t.Fatalf("restore #%d: inserted=%v err=%v, want %v", i+1, inserted, err, want)
		}
	}
	if bal, err := st.GetBalance(ctx, holder); err != nil || bal.Cmp(amt(100)) != 0 {
		t.Fatalf("balance = %d, %v; want 100 (credited once)", bal, err)
	}
}

// S18: retiring a txid also reverts the registry rows its action wrote and releases the registry
// claim of <txid>_0.
func TestRetireOutputsDebitsOnceRevertsKYCAndReleasesTheClaim(t *testing.T) {
	st, db, ctx := refoldStore(t)
	tx := refoldTx(0x81)
	tok := tx + "_0"
	holder, issuer := mandalatest.Holder.Identity, mandalatest.Issuer.Identity
	now := time.Now().UTC()
	if _, err := st.StoreTokenIfAbsent(ctx, TokenRecord{Txid: tx, OutputIndex: 1, TokenID: tok, Amount: amt(100), IdentityKey: holder, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.AdjustBalance(ctx, holder, amt(100)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StoreAuthorityIfAbsent(ctx, AuthorityRecord{Txid: tx, OutputIndex: 0, Topic: TokenTopicOfTxid(tx), TokenID: tok, IdentityKey: issuer, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.StoreMetadata(ctx, MetadataRecord{TokenID: tok, Txid: tx, OutputIndex: 0, Sym: "USD", Dec: 2, Label: "US Dollar"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StoreRegistryRecord(ctx, TokenRegistryRecord{TokenID: tok, DeployTxid: tx, Sym: "USD", Dec: 2, Label: "US Dollar", Issuer: issuer, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	// a KYC row folded from an action of this txid (Task 17 writes these; inserted directly here)
	if _, err := db.Collection(KYCRegistryCollection).InsertOne(ctx, bson.D{
		{Key: "identityKey", Value: holder}, {Key: "status", Value: "admitted"}, {Key: "txid", Value: tx},
		{Key: "outputIndex", Value: 2}, {Key: "admitSeq", Value: 1}, {Key: "createdAt", Value: now},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := st.ClaimKYCRegistryTokenID(ctx, tok); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyKYC(ctx, mandalatest.Receiver.Identity, "admitted", refoldTx(0x82), 0); err != nil { // a later action of the chain
		t.Fatal(err)
	}

	n, err := RetireOutputs(ctx, st, tx)
	if err != nil || n != 2 {
		t.Fatalf("RetireOutputs = %d, %v; want 2 rows retired", n, err)
	}
	if row, _ := st.GetTokenRow(ctx, tx, 1); row != nil {
		t.Fatalf("token row kept: %+v", row)
	}
	if row, _ := st.GetAuthorityRow(ctx, tx, 0); row != nil {
		t.Fatalf("authority row kept: %+v", row)
	}
	if md, _ := st.FindMetadata(ctx, tok); md != nil {
		t.Fatalf("metadata kept: %+v", md)
	}
	if r, _ := st.FindRegistryRecord(ctx, tok); r != nil {
		t.Fatalf("registry record kept: %+v", r)
	}
	if n := refoldCount(t, ctx, db, KYCRegistryCollection, bson.D{{Key: "identityKey", Value: holder}}); n != 0 {
		t.Fatalf("%d KYC rows, want the admit reverted", n)
	}
	if _, ok, _ := st.KYCRegistryTokenID(ctx); ok {
		t.Fatal("the registry claim of the retired deploy was kept")
	}
	if active, _ := st.KYCActive(ctx); active {
		t.Fatal("the retired registry's identity rows were kept")
	}
	for i := 0; i < 2; i++ {
		if bal, _ := st.GetBalance(ctx, holder); bal.Cmp(amt(0)) != 0 {
			t.Fatalf("balance = %d, want 0 (debited exactly once)", bal)
		}
		if n, err := RetireOutputs(ctx, st, tx); err != nil || n != 0 {
			t.Fatalf("replayed retire = %d, %v; want 0", n, err)
		}
	}
}

// sectionProbe is a Section that runs before(n) (n = 1 for the first call) and then fn, counting its calls.
type sectionProbe struct {
	calls  int
	before func(ctx context.Context, n int)
}

func (p *sectionProbe) run(ctx context.Context, fn func(context.Context) error) error {
	p.calls++
	if p.before != nil {
		p.before(ctx, p.calls)
	}
	return fn(ctx)
}

// Finding P1: the refold reads and folds the history outside the token's exclusive section and enters it only to
// check that nothing changed and write; an unchanged stamp is skipped without entering it at all.
func TestRefoldTokenWritesOnlyInsideTheSectionAndSkipsAnUnchangedToken(t *testing.T) {
	st, _, ctx := refoldStore(t)
	tok := refoldTx(0x61) + "_0"
	refoldAppend(t, ctx, st, refoldEntry(t, tok, refoldTx(0x62), 0, 1, AdminDetails{Kind: "pause"}))
	probe := &sectionProbe{before: func(ctx context.Context, n int) {
		if s, err := st.GetAssetState(ctx, tok); n == 1 && (err != nil || s.IsPaused) {
			t.Errorf("state %+v (%v) already written before the section", s, err)
		}
	}}
	stamp, refolded, err := RefoldToken(ctx, st, tok, "", probe.run)
	if err != nil || !refolded || stamp == "" {
		t.Fatalf("RefoldToken = %q %v %v", stamp, refolded, err)
	}
	if s, _ := st.GetAssetState(ctx, tok); !s.IsPaused || s.LastAdmitSeq != 1 || probe.calls != 1 {
		t.Fatalf("state %+v after %d section(s); want paused at 1 after 1", s, probe.calls)
	}
	again, refolded, err := RefoldToken(ctx, st, tok, stamp, probe.run)
	if err != nil || refolded || again != stamp || probe.calls != 1 {
		t.Fatalf("unchanged token: %q %v %v after %d section(s); want skipped", again, refolded, err, probe.calls)
	}
	refoldAppend(t, ctx, st, refoldEntry(t, tok, refoldTx(0x63), 0, 2, AdminDetails{Kind: "unpause"}))
	next, refolded, err := RefoldToken(ctx, st, tok, stamp, probe.run)
	if err != nil || !refolded || next == stamp {
		t.Fatalf("changed token: %q %v %v; want a new stamp", next, refolded, err)
	}
	fee := int64(5)
	if err := st.StoreMetadata(ctx, MetadataRecord{TokenID: tok, Txid: refoldTx(0x61), Sym: "USD", Dec: 2, Label: "US Dollar", FeeRatePerKb: &fee}); err != nil {
		t.Fatal(err)
	}
	if feeStamp, refolded, err := RefoldToken(ctx, st, tok, next, probe.run); err != nil || !refolded || feeStamp == next {
		t.Fatalf("fee change: %q %v %v; the deploy fee rate is part of the stamp", feeStamp, refolded, err)
	}
}

// A history row that lands between the unlocked fold and the section (a submit on the token) is never overwritten:
// the section sees the stamp move, writes nothing and the refold folds again.
func TestRefoldTokenRefoldsWhenTheHistoryMovesBeforeTheSection(t *testing.T) {
	st, _, ctx := refoldStore(t)
	tok := refoldTx(0x64) + "_0"
	refoldAppend(t, ctx, st, refoldEntry(t, tok, refoldTx(0x65), 0, 1, AdminDetails{Kind: "pause"}))
	probe := &sectionProbe{before: func(ctx context.Context, n int) {
		if n == 1 {
			refoldAppend(t, ctx, st, refoldEntry(t, tok, refoldTx(0x66), 0, 2, AdminDetails{Kind: "unpause"}))
		}
	}}
	if _, refolded, err := RefoldToken(ctx, st, tok, "", probe.run); err != nil || !refolded {
		t.Fatalf("RefoldToken = %v %v", refolded, err)
	}
	if s, _ := st.GetAssetState(ctx, tok); s.IsPaused || s.LastAdmitSeq != 2 || probe.calls != 2 {
		t.Fatalf("state %+v after %d section(s); want unpaused at 2 after 2", s, probe.calls)
	}
}

// When the history keeps moving, or a legacy freeze row reads its context from the live row, the replay runs inside
// the section (the full-rebuild path), so it is exact.
func TestRefoldTokenFallsBackToAReplayInsideTheSection(t *testing.T) {
	st, _, ctx := refoldStore(t)
	tok := refoldTx(0x67) + "_0"
	seq := int64(1)
	refoldAppend(t, ctx, st, refoldEntry(t, tok, refoldTx(0x68), 0, seq, AdminDetails{Kind: "pause"}))
	busy := &sectionProbe{before: func(ctx context.Context, n int) {
		if n <= refoldAttempts {
			seq++
			kind := "unpause"
			if seq%2 == 1 {
				kind = "pause"
			}
			refoldAppend(t, ctx, st, refoldEntry(t, tok, refoldTx(byte(0x68+seq)), 0, seq, AdminDetails{Kind: kind}))
		}
	}}
	if _, refolded, err := RefoldToken(ctx, st, tok, "", busy.run); err != nil || !refolded {
		t.Fatalf("RefoldToken = %v %v", refolded, err)
	}
	if s, _ := st.GetAssetState(ctx, tok); s.LastAdmitSeq != seq || busy.calls != refoldAttempts+1 {
		t.Fatalf("state %+v after %d section(s); want admitSeq %d after %d", s, busy.calls, seq, refoldAttempts+1)
	}

	legacy := refoldTx(0x71) + "_0"
	rowTx := refoldTx(0x72)
	if _, err := st.StoreTokenIfAbsent(ctx, TokenRecord{Txid: rowTx, OutputIndex: 1, TokenID: legacy, Amount: amt(10), IdentityKey: mandalatest.Holder.Identity, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	refoldAppend(t, ctx, st, refoldEntry(t, legacy, refoldTx(0x73), 0, 1, AdminDetails{Kind: "freezeOutput", Outpoint: rowTx + ".1"}))
	moved := &sectionProbe{before: func(ctx context.Context, _ int) {
		// The live row changes after any unlocked read could have happened.
		if _, err := st.TakeToken(ctx, rowTx, 1); err != nil {
			t.Error(err)
		}
		if _, err := st.StoreTokenIfAbsent(ctx, TokenRecord{Txid: rowTx, OutputIndex: 1, TokenID: legacy, Amount: amt(20), IdentityKey: mandalatest.Holder.Identity, CreatedAt: time.Now().UTC()}); err != nil {
			t.Error(err)
		}
	}}
	if _, refolded, err := RefoldToken(ctx, st, legacy, "", moved.run); err != nil || !refolded {
		t.Fatalf("legacy RefoldToken = %v %v", refolded, err)
	}
	if s, _ := st.GetAssetState(ctx, legacy); !sameJSON(s.FrozenOutpoints, []FrozenRef{{Outpoint: rowTx + ".1", Amount: amt(20), Owner: mandalatest.Holder.Identity}}) {
		t.Fatalf("frozen = %+v; the live context must be read inside the section", s.FrozenOutpoints)
	}
}

// Finding F1 (review repro): the section must compare the stamp of the rows the fold read, not a stamp read before the
// fold. A pause row appended after that first read (so the unlocked fold reads it) and evicted before the section brings
// the stamp back to its first value; the section then wrote a state that folds the evicted row. Submits and evictions
// race the refold here for a bounded time; any stored state that is not the fold of the history fails.
func TestRefoldTokenNeverWritesTheFoldOfAnEvictedRow(t *testing.T) {
	db := testmongo.DB(t, "mandala3_test_refold_aba")
	st, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tok := refoldTx(0xa1) + "_0"
	xTx := refoldTx(0xa2)

	// A long settled history H (all "unpause"), so the unlocked fold takes a while, as on a real token.
	const base = 3000
	for i := int64(1); i <= base; i++ {
		txid := fmt.Sprintf("%064x", 0x1000000+i)
		refoldAppend(t, ctx, st, refoldEntry(t, tok, txid, 0, i, AdminDetails{Kind: "unpause"}))
	}
	if err := RebuildState(ctx, st, tok, ""); err != nil {
		t.Fatal(err)
	}

	// mu is the token topic's lock: a submit holds it shared, an eviction and the refold's section exclusively.
	var mu sync.RWMutex
	var bad atomic.Int64
	var detail atomic.Value
	section := func(ctx context.Context, fn func(context.Context) error) error {
		mu.Lock()
		defer mu.Unlock()
		if err := fn(ctx); err != nil {
			return err
		}
		// Still exclusive: no submit or eviction is midway, so the stored state must be the fold of the history.
		want, _, _, err := foldState(ctx, st, tok, "")
		if err != nil {
			return err
		}
		got, err := st.GetAssetState(ctx, tok)
		if err != nil {
			return err
		}
		if got.IsPaused != want.IsPaused || got.LastAdmitSeq != want.LastAdmitSeq {
			bad.Add(1)
			detail.Store(fmt.Sprintf("stored state paused=%v lastAdmitSeq=%d, the history folds to paused=%v lastAdmitSeq=%d",
				got.IsPaused, got.LastAdmitSeq, want.IsPaused, want.LastAdmitSeq))
		}
		return nil
	}

	pause := AdminDetails{Kind: "pause"}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var cycles atomic.Int64
	var toggleErr atomic.Value
	wg.Add(1)
	go func() {
		defer wg.Done()
		for seq := int64(base + 1); ; seq++ {
			select {
			case <-stop:
				return
			default:
			}
			e := AdminHistoryEntry{TokenID: tok, Txid: xTx, OutputIndex: 0, Kind: "pause", Height: 800000, Offset: seq, AdmitSeq: seq, CreatedAt: time.Now().UTC()}
			raw, err := EncodeAdminDetails(pause)
			if err != nil {
				toggleErr.Store(err)
				return
			}
			e.DetailsHex = fmt.Sprintf("%x", raw)
			// The submit arrives whenever it arrives (not tied to the refold's section ending).
			time.Sleep(time.Duration(rand.Intn(40000)) * time.Microsecond)
			// A submit of X (a pause) on the token: its shared slot, the history row, then the live fold.
			mu.RLock()
			_, err = st.AppendAdminHistory(ctx, e)
			if err == nil {
				var s AssetAdminState
				if s, err = st.GetAssetState(ctx, tok); err == nil {
					err = st.PutAssetState(ctx, foldEntry(s, pause, e, FoldContext{}))
				}
			}
			mu.RUnlock()
			if err != nil {
				toggleErr.Store(err)
				return
			}
			// Arcade finally rejects X: its eviction, holding the topic exclusively.
			mu.Lock()
			_, err = PurgeAndRefold(ctx, st, xTx)
			mu.Unlock()
			if err != nil {
				toggleErr.Store(err)
				return
			}
			cycles.Add(1)
		}
	}()

	deadline := time.Now().Add(4 * time.Second)
	refolds := 0
	for bad.Load() == 0 && time.Now().Before(deadline) && toggleErr.Load() == nil {
		if _, _, err := RefoldToken(ctx, st, tok, "", section); err != nil {
			t.Fatal(err)
		}
		refolds++
	}
	close(stop)
	wg.Wait()
	if e := toggleErr.Load(); e != nil {
		t.Fatalf("toggler: %v", e)
	}
	if bad.Load() != 0 {
		t.Fatalf("after %d refolds beside %d submit+evict cycles: %s", refolds, cycles.Load(), detail.Load())
	}
	if refolds < 2 || cycles.Load() < 2 {
		t.Fatalf("only %d refolds beside %d submit+evict cycles; the race was not exercised", refolds, cycles.Load())
	}
}
