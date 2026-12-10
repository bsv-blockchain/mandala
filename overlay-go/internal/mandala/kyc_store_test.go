package mandala

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

var (
	kycTokenA = strings.Repeat("a1", 32) + "_0"
	kycTokenB = strings.Repeat("b2", 32) + "_0"
	kycTx1    = strings.Repeat("c3", 32)
	kycTx2    = strings.Repeat("d4", 32)
)

func kycStore(t *testing.T) (*Store, *mongo.Database, context.Context) {
	t.Helper()
	db := testmongo.DB(t, "mandala3_test_kyc")
	st, err := NewStore(db)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return st, db, ctx
}

func TestKYCClaimFirstWins(t *testing.T) {
	st, _, ctx := kycStore(t)
	if id, ok, err := st.KYCRegistryTokenID(ctx); err != nil || ok || id != "" {
		t.Fatalf("before any claim = %q %v %v", id, ok, err)
	}
	if won, err := st.ClaimKYCRegistryTokenID(ctx, kycTokenA); err != nil || !won {
		t.Fatalf("first claim = %v, %v", won, err)
	}
	if won, err := st.ClaimKYCRegistryTokenID(ctx, kycTokenB); err != nil || won {
		t.Fatalf("second claim = %v, %v; want false", won, err)
	}
	if id, ok, err := st.KYCRegistryTokenID(ctx); err != nil || !ok || id != kycTokenA {
		t.Fatalf("claimed = %q %v %v; want %s", id, ok, err, kycTokenA)
	}
}

func TestKYCConcurrentClaimsHaveOneWinner(t *testing.T) {
	st, _, ctx := kycStore(t)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners []string
	)
	for i := 0; i < 8; i++ {
		id := strings.Repeat(fmt.Sprintf("%02x", 0x10+i), 32) + "_0"
		wg.Add(1)
		go func() {
			defer wg.Done()
			won, err := st.ClaimKYCRegistryTokenID(ctx, id)
			if err != nil {
				t.Errorf("claim %s: %v", id, err)
				return
			}
			if won {
				mu.Lock()
				winners = append(winners, id)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(winners) != 1 {
		t.Fatalf("winners = %v, want exactly one", winners)
	}
	if id, _, _ := st.KYCRegistryTokenID(ctx); id != winners[0] {
		t.Fatalf("claimed %s, winner %s", id, winners[0])
	}
}

func TestKYCClaimIsNeitherAMemberNorListed(t *testing.T) {
	st, _, ctx := kycStore(t)
	if _, err := st.ClaimKYCRegistryTokenID(ctx, kycTokenA); err != nil {
		t.Fatal(err)
	}
	if active, err := st.KYCActive(ctx); err != nil || active {
		t.Fatalf("active after a claim alone = %v, %v", active, err)
	}
	if rows, err := st.ListKYC(ctx); err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("list after a claim alone = %v, %v; want an empty non-nil list", rows, err)
	}
}

func TestKYCApplyFoldsIntoOneRowPerIdentity(t *testing.T) {
	st, db, ctx := kycStore(t)
	holder := mandalatest.Holder.Identity
	if err := st.ApplyKYC(ctx, holder, "admitted", kycTx1, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyKYC(ctx, holder, "revoked", kycTx2, 0); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListKYC(ctx)
	want := []KYCRow{{IdentityKey: holder, Status: "revoked", Txid: kycTx2, OutputIndex: 0, AdmitSeq: 2}}
	if err != nil || !slices.Equal(rows, want) {
		t.Fatalf("rows = %+v, %v; want %+v", rows, err, want)
	}
	if n, _ := db.Collection(KYCRegistryCollection).CountDocuments(ctx, bson.D{{Key: "identityKey", Value: holder}}); n != 1 {
		t.Fatalf("%d rows for one identity", n)
	}
	if ok, _ := st.KYCAdmitted(ctx, holder); ok {
		t.Fatal("a revoked identity reads admitted")
	}
}

func TestKYCReplayOfTheSameOutpointKeepsItsAdmitSeq(t *testing.T) {
	st, _, ctx := kycStore(t)
	holder, receiver := mandalatest.Holder.Identity, mandalatest.Receiver.Identity
	for i := 0; i < 2; i++ {
		if err := st.ApplyKYC(ctx, holder, "admitted", kycTx1, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ApplyKYC(ctx, receiver, "admitted", kycTx2, 1); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.ListKYC(ctx)
	want := []KYCRow{
		{IdentityKey: receiver, Status: "admitted", Txid: kycTx2, OutputIndex: 1, AdmitSeq: 2},
		{IdentityKey: holder, Status: "admitted", Txid: kycTx1, OutputIndex: 0, AdmitSeq: 1},
	}
	if !slices.Equal(rows, want) {
		t.Fatalf("rows = %+v, want %+v (newest first; a replay consumes no admitSeq)", rows, want)
	}
}

func TestKYCRevokedNeverAdmittedIsStillActive(t *testing.T) {
	st, _, ctx := kycStore(t)
	holder := mandalatest.Holder.Identity
	if err := st.ApplyKYC(ctx, holder, "revoked", kycTx1, 0); err != nil {
		t.Fatal(err)
	}
	if active, err := st.KYCActive(ctx); err != nil || !active {
		t.Fatalf("active = %v, %v; want true", active, err)
	}
	if ok, _ := st.KYCAdmitted(ctx, holder); ok {
		t.Fatal("revoked reads admitted")
	}
}

func TestKYCUsesItsOwnCounter(t *testing.T) {
	st, _, ctx := kycStore(t)
	if err := st.ApplyKYC(ctx, mandalatest.Holder.Identity, "admitted", kycTx1, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyKYC(ctx, mandalatest.Receiver.Identity, "admitted", kycTx2, 0); err != nil {
		t.Fatal(err)
	}
	if seq, err := st.NextAdmitSeq(ctx); err != nil || seq != 1 {
		t.Fatalf("admitSeq = %d, %v; want 1 (KYC folds use registryAdmitSeq)", seq, err)
	}
}

func TestKYCMembershipReadsTheStore(t *testing.T) {
	st, _, ctx := kycStore(t)
	m := KYCMembership{Store: st}
	holder, receiver := mandalatest.Holder.Identity, mandalatest.Receiver.Identity
	if active, err := m.IsActive(ctx); err != nil || active {
		t.Fatalf("empty registry active = %v, %v", active, err)
	}
	if _, err := st.ClaimKYCRegistryTokenID(ctx, kycTokenA); err != nil {
		t.Fatal(err)
	}
	if active, _ := m.IsActive(ctx); active {
		t.Fatal("a claim alone activated membership")
	}
	if err := st.ApplyKYC(ctx, holder, "admitted", kycTx1, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyKYC(ctx, receiver, "revoked", kycTx2, 0); err != nil {
		t.Fatal(err)
	}
	if active, _ := m.IsActive(ctx); !active {
		t.Fatal("membership inactive with identity rows")
	}
	for key, want := range map[string]bool{holder: true, receiver: false, mandalatest.Rogue.Identity: false} {
		if got, err := m.IsAdmitted(ctx, key); err != nil || got != want {
			t.Fatalf("IsAdmitted(%s) = %v, %v; want %v", key, got, err, want)
		}
	}
}

// S18: evicting a registry action reverts what it did to the identity's row: the row returns to the
// state the action replaced (or goes, when the action created it); an evicted action deeper in the
// row's past is dropped, so a later revert never restores it.
func TestKYCRevertByTxidRestoresWhatTheActionReplaced(t *testing.T) {
	st, db, ctx := kycStore(t)
	holder, receiver := mandalatest.Holder.Identity, mandalatest.Receiver.Identity
	tx3, tx4 := strings.Repeat("e5", 32), strings.Repeat("f6", 32)
	apply := func(key, status, txid string) {
		t.Helper()
		if err := st.ApplyKYC(ctx, key, status, txid, 0); err != nil {
			t.Fatal(err)
		}
	}
	revert := func(txid string) {
		t.Helper()
		if err := st.RevertKYCByTxid(ctx, txid); err != nil {
			t.Fatal(err)
		}
	}
	row := func(key string) *KYCRow {
		t.Helper()
		rows, err := st.ListKYC(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := range rows {
			if rows[i].IdentityKey == key {
				return &rows[i]
			}
		}
		return nil
	}

	apply(holder, "admitted", kycTx1) // seq 1
	revert(kycTx1)
	if r := row(holder); r != nil {
		t.Fatalf("an evicted first admit left %+v", r)
	}
	if active, _ := st.KYCActive(ctx); active {
		t.Fatal("membership stayed active after its only admit was evicted")
	}

	apply(holder, "admitted", kycTx1) // seq 2
	apply(holder, "revoked", kycTx2)  // seq 3
	revert(kycTx2)
	if r := row(holder); r == nil || *r != (KYCRow{IdentityKey: holder, Status: "admitted", Txid: kycTx1, AdmitSeq: 2}) {
		t.Fatalf("after reverting the revoke: %+v", r)
	}

	apply(holder, "revoked", tx3)  // seq 4
	apply(holder, "admitted", tx4) // seq 5
	revert(tx3)                    // deeper in the past: the current row stands
	if r := row(holder); r == nil || r.Txid != tx4 || r.Status != "admitted" {
		t.Fatalf("a deep revert moved the row: %+v", r)
	}
	revert(tx4) // back past tx3, which is gone, to kycTx1
	if r := row(holder); r == nil || *r != (KYCRow{IdentityKey: holder, Status: "admitted", Txid: kycTx1, AdmitSeq: 2}) {
		t.Fatalf("after reverting tx4: %+v", r)
	}

	apply(receiver, "admitted", kycTx2)
	revert(kycTx2) // only the rows that action wrote move
	if r := row(receiver); r != nil {
		t.Fatalf("receiver row = %+v, want gone", r)
	}
	if ok, _ := st.KYCAdmitted(ctx, holder); !ok {
		t.Fatal("an unrelated revert moved the holder")
	}
	if n, _ := db.Collection(KYCRegistryCollection).CountDocuments(ctx, bson.D{{Key: "_id", Value: kycMetaID}}); n != 0 {
		t.Fatalf("a revert created the meta doc")
	}
}

// S18: the registry claim is taken at admission; it moves only from a claimant whose claim is older
// than the cutoff, to one caller, and is released only by its own token.
func TestKYCClaimTakeOverAndRelease(t *testing.T) {
	st, _, ctx := kycStore(t)
	claimant, at, err := st.ClaimKYCRegistry(ctx, kycTokenA)
	if err != nil || claimant != kycTokenA || at.IsZero() {
		t.Fatalf("first claim = %q %v %v", claimant, at, err)
	}
	if claimant, at2, err := st.ClaimKYCRegistry(ctx, kycTokenB); err != nil || claimant != kycTokenA || !at2.Equal(at) {
		t.Fatalf("second claim = %q %v %v; want A's claim unchanged", claimant, at2, err)
	}
	if moved, err := st.TakeOverKYCRegistryClaim(ctx, kycTokenA, kycTokenB, at); err != nil || moved {
		t.Fatalf("takeover of a claim not older than the cutoff = %v, %v", moved, err)
	}
	cutoff := at.Add(time.Millisecond)
	if moved, err := st.TakeOverKYCRegistryClaim(ctx, kycTokenA, kycTokenB, cutoff); err != nil || !moved {
		t.Fatalf("takeover = %v, %v", moved, err)
	}
	if moved, _ := st.TakeOverKYCRegistryClaim(ctx, kycTokenA, kycTx1+"_0", cutoff); moved {
		t.Fatal("a second takeover from the old claimant moved the claim again")
	}
	if id, _, _ := st.KYCRegistryTokenID(ctx); id != kycTokenB {
		t.Fatalf("claimed = %s, want B", id)
	}
	if err := st.ReleaseKYCRegistryClaim(ctx, kycTokenA); err != nil {
		t.Fatal(err)
	}
	if id, _, _ := st.KYCRegistryTokenID(ctx); id != kycTokenB {
		t.Fatal("a release by another token dropped the claim")
	}
	if err := st.ReleaseKYCRegistryClaim(ctx, kycTokenB); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.KYCRegistryTokenID(ctx); ok {
		t.Fatal("the claimant's release kept the claim")
	}
}

// S18 review P1-1: the claimant re-claiming (a resubmit of its deploy) refreshes the claim, so a
// rival cannot take over a claim whose deploy is being admitted right now.
func TestKYCReclaimByTheClaimantRefreshesItsClaim(t *testing.T) {
	st, db, ctx := kycStore(t)
	if _, _, err := st.ClaimKYCRegistry(ctx, kycTokenA); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).UTC()
	if _, err := db.Collection(KYCRegistryCollection).UpdateOne(ctx, bson.D{{Key: "_id", Value: kycMetaID}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "createdAt", Value: old}}}}); err != nil {
		t.Fatal(err)
	}
	claimant, at, err := st.ClaimKYCRegistry(ctx, kycTokenA)
	if err != nil || claimant != kycTokenA || time.Since(at) > time.Minute {
		t.Fatalf("re-claim = %q %v %v; want A's claim refreshed", claimant, at, err)
	}
	if moved, err := st.TakeOverKYCRegistryClaim(ctx, kycTokenA, kycTokenB, time.Now().Add(-time.Minute)); err != nil || moved {
		t.Fatalf("takeover after the refresh = %v, %v; want refused", moved, err)
	}
	if claimant, at2, _ := st.ClaimKYCRegistry(ctx, kycTokenB); claimant != kycTokenA || !at2.Equal(at) {
		t.Fatalf("a rival's claim moved or refreshed A's claim: %q %v", claimant, at2)
	}
}

// S18 review P1-3: a row folded before the prior stack existed has unknown history. Reverting the
// action it carries leaves it (and logs), never deletes it; a row written now carries prior: [].
func TestKYCRevertLeavesAPreUpgradeRow(t *testing.T) {
	st, db, ctx := kycStore(t)
	holder, receiver := mandalatest.Holder.Identity, mandalatest.Receiver.Identity
	tx3 := strings.Repeat("e5", 32)
	if _, err := db.Collection(KYCRegistryCollection).InsertOne(ctx, bson.D{
		{Key: "identityKey", Value: holder}, {Key: "status", Value: "revoked"}, {Key: "txid", Value: kycTx2},
		{Key: "outputIndex", Value: 0}, {Key: "admitSeq", Value: int64(1)}, {Key: "createdAt", Value: time.Now().UTC()},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RevertKYCByTxid(ctx, kycTx2); err != nil {
		t.Fatal(err)
	}
	want := KYCRow{IdentityKey: holder, Status: "revoked", Txid: kycTx2, AdmitSeq: 1}
	if rows, _ := st.ListKYC(ctx); len(rows) != 1 || rows[0] != want {
		t.Fatalf("rows = %+v, want the pre-upgrade row left as %+v", rows, want)
	}
	if err := st.ApplyKYC(ctx, holder, "admitted", tx3, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.RevertKYCByTxid(ctx, tx3); err != nil {
		t.Fatal(err)
	}
	if rows, _ := st.ListKYC(ctx); len(rows) != 1 || rows[0] != want {
		t.Fatalf("after reverting the post-upgrade action: %+v, want %+v", rows, want)
	}
	if err := st.RevertKYCByTxid(ctx, kycTx2); err != nil {
		t.Fatal(err)
	}
	if rows, _ := st.ListKYC(ctx); len(rows) != 1 || rows[0] != want {
		t.Fatalf("a reverted pre-upgrade bottom deleted the row: %+v", rows)
	}

	if err := st.ApplyKYC(ctx, receiver, "admitted", kycTx1, 0); err != nil {
		t.Fatal(err)
	}
	var raw bson.M
	if err := db.Collection(KYCRegistryCollection).FindOne(ctx, bson.D{{Key: "identityKey", Value: receiver}}).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if prior, ok := raw["prior"].(bson.A); !ok || len(prior) != 0 {
		t.Fatalf("a new row's prior = %#v, want []", raw["prior"])
	}
}

// S18 review P2-9: two first actions for one identity folding at once both land on the stack: the
// row carries one, and its prior the other.
func TestKYCConcurrentFirstActionsKeepBothInTheStack(t *testing.T) {
	for round := 0; round < 5; round++ {
		st, db, ctx := kycStore(t)
		holder := mandalatest.Holder.Identity
		var wg sync.WaitGroup
		for _, tx := range []string{kycTx1, kycTx2} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := st.ApplyKYC(ctx, holder, "admitted", tx, 0); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		var row struct {
			Txid  string     `bson:"txid"`
			Prior []kycPrior `bson:"prior"`
		}
		if err := db.Collection(KYCRegistryCollection).FindOne(ctx, bson.D{{Key: "identityKey", Value: holder}}).Decode(&row); err != nil {
			t.Fatal(err)
		}
		if len(row.Prior) != 1 || row.Prior[0].Txid == row.Txid {
			t.Fatalf("round %d: row %s with prior %+v, want the other action on the stack", round, row.Txid, row.Prior)
		}
	}
}

// S18 review P1-2: retiring the claimed registry deploy retires the registry: every identity row
// (only the claimed chain folds) goes and the claim is released. Another token's retire moves nothing.
func TestKYCRetireRegistryDeletesItsRowsAndReleasesTheClaim(t *testing.T) {
	st, _, ctx := kycStore(t)
	if _, err := st.ClaimKYCRegistryTokenID(ctx, kycTokenA); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{mandalatest.Holder.Identity, mandalatest.Receiver.Identity} {
		if err := st.ApplyKYC(ctx, key, "admitted", kycTx1, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RetireKYCRegistry(ctx, kycTokenB); err != nil {
		t.Fatal(err)
	}
	if rows, _ := st.ListKYC(ctx); len(rows) != 2 {
		t.Fatalf("another token's retire moved rows: %+v", rows)
	}
	if err := st.RetireKYCRegistry(ctx, kycTokenA); err != nil {
		t.Fatal(err)
	}
	if rows, _ := st.ListKYC(ctx); len(rows) != 0 {
		t.Fatalf("rows after the registry's retire = %+v", rows)
	}
	if active, _ := st.KYCActive(ctx); active {
		t.Fatal("membership still active with no registry")
	}
	if _, ok, _ := st.KYCRegistryTokenID(ctx); ok {
		t.Fatal("claim kept")
	}
}
