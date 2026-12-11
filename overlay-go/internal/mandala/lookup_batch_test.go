package mandala

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/sirdeggen/mandala/overlay-go/internal/amount"
	"github.com/sirdeggen/mandala/overlay-go/internal/brc162"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

// countingStore is a Store on its own client whose commands are counted while counting is on.
func countingStore(t *testing.T) (*Store, *mongo.Database, *atomic.Int64, *atomic.Bool) {
	t.Helper()
	name := "mandala3_test_lookup_batch"
	testmongo.DB(t, name) // drops it now and on cleanup
	var n atomic.Int64
	var on atomic.Bool
	client, err := mongo.Connect(options.Client().ApplyURI(testmongo.URI).SetMonitor(&event.CommandMonitor{
		Started: func(context.Context, *event.CommandStartedEvent) {
			if on.Load() {
				n.Add(1)
			}
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	db := client.Database(name)
	st, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return st, db, &n, &on
}

type batchFixture struct {
	st               *Store
	db               *mongo.Database
	ls               *TokenLookupService
	iss, xfer        *mandalatest.Built
	tokenID          string
	holder, receiver string
}

// newBatchFixture indexes a deploy and an issue of 100 to Holder, then builds Holder -> Receiver 30
// (output 0 Receiver 30, output 1 Holder's change 70) spending the issue's value output 1.
func newBatchFixture(t *testing.T) (*batchFixture, *atomic.Int64, *atomic.Bool) {
	t.Helper()
	st, db, n, on := countingStore(t)
	d := mandalatest.Deploy(t, mandalatest.Issuer, "USD")
	id := brc162.DeployTokenID(d.Txid, 0)
	ls := lkToken(t, st, id)
	iss := mandalatest.Issue(t, d, 0, mandalatest.Issuer, mandalatest.Holder, 100)
	lkAdmit(t, ls, d, ls.Topic(), 0)
	lkAdmit(t, ls, iss, ls.Topic(), 0, 1)
	xfer := mandalatest.Transfer(t, iss, 1, mandalatest.Receiver, 30)
	return &batchFixture{st: st, db: db, ls: ls, iss: iss, xfer: xfer, tokenID: id,
		holder: mandalatest.Holder.Identity, receiver: mandalatest.Receiver.Identity}, n, on
}

// journal is what identify writes for the transfer's two outputs before the engine commits.
func (f *batchFixture) journal(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := JournalOwners(ctx, f.st, f.ls.Topic(), f.xfer.Txid, []VerifiedOwner{
		{Index: 0, TokenID: f.tokenID, Role: brc162.RoleValue, Amount: 30, IdentityKey: f.receiver},
		{Index: 1, TokenID: f.tokenID, Role: brc162.RoleValue, Amount: 70, IdentityKey: f.holder},
	}); err != nil {
		t.Fatal(err)
	}
}

// rows is the journal's two rows as RecordOwners takes them.
func (f *batchFixture) rows() []OwnerRecord {
	return []OwnerRecord{
		{Txid: f.xfer.Txid, OutputIndex: 0, Topic: f.ls.Topic(), TokenID: f.tokenID, Role: brc162.RoleValue, Amount: amount.FromUint64(30), IdentityKey: f.receiver},
		{Txid: f.xfer.Txid, OutputIndex: 1, Topic: f.ls.Topic(), TokenID: f.tokenID, Role: brc162.RoleValue, Amount: amount.FromUint64(70), IdentityKey: f.holder},
	}
}

// commit is the engine's notification order for the transfer: the spend, then each admitted output.
func (f *batchFixture) commit(t *testing.T, ctx context.Context) {
	t.Helper()
	spender, err := chainhash.NewHashFromHex(f.xfer.Txid)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.ls.OutputSpent(ctx, &engine.OutputSpent{Outpoint: lkOutpoint(t, f.iss.Txid, 1), Topic: f.ls.Topic(), SpendingTxid: spender}); err != nil {
		t.Fatal(err)
	}
	lkAdmit(t, f.ls, f.xfer, f.ls.Topic(), 0, 1)
}

func (f *batchFixture) requireIndexed(t *testing.T, ctx context.Context) {
	t.Helper()
	for who, want := range map[string]uint64{f.holder: 70, f.receiver: 30} {
		if bal, err := f.st.GetBalance(ctx, who); err != nil || bal.Cmp(amount.FromUint64(want)) != 0 {
			t.Fatalf("balance %s… = %v (%v), want %d", who[:8], bal, err, want)
		}
	}
	if row, _ := f.st.GetTokenRow(ctx, f.iss.Txid, 1); row != nil {
		t.Fatalf("spent row kept: %+v", row)
	}
	for vout, who := range map[uint32]string{0: f.receiver, 1: f.holder} {
		row, err := f.st.GetTokenRow(ctx, f.xfer.Txid, vout)
		if err != nil || row == nil || row.IdentityKey != who {
			t.Fatalf("token row %d = %+v (%v), want owner %s…", vout, row, err, who[:8])
		}
		if n := lkCount(t, ctx, f.db, LinkageCollection, bson.D{{Key: "txid", Value: f.xfer.Txid}, {Key: "outputIndex", Value: vout}}); n != 1 {
			t.Fatalf("linkage records for output %d = %d, want 1", vout, n)
		}
	}
	// The transfer moved value and minted none: the supply counter still equals the row scan, on either index path.
	requireSupply(t, f.st, f.tokenID, 100, "after the transfer")
}

// A transfer whose owners identify journalled is indexed in one bulk per collection. The spend keeps its
// own take and debit: a broadcast failure's compensation re-credits the restored rows, so a debit must
// never wait for an admission that may not come.
func TestTokenLookupBatchesAJournalledTransfer(t *testing.T) {
	f, n, on := newBatchFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f.journal(t, ctx)
	on.Store(true)
	f.commit(t, ctx)
	on.Store(false)
	f.requireIndexed(t, ctx)
	if got := n.Load(); got != 7 {
		t.Fatalf("commands for the transfer's lookup = %d, want 7 (take, its supply debit, debit, linkage, tokens, their supply credit, credits)", got)
	}
	// a replayed notification changes nothing and credits nothing twice
	lkAdmit(t, f.ls, f.xfer, f.ls.Topic(), 0, 1)
	f.requireIndexed(t, ctx)
}

// Without identify's journal batch (another node's history, a replay, a repair) the per-output path
// indexes the same state.
func TestTokenLookupUnjournalledTransferIsIndexedPerOutput(t *testing.T) {
	f, _, _ := newBatchFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f.commit(t, ctx)
	f.requireIndexed(t, ctx)
}

// Only rows one RecordOwners inserted are handed over: a write that finds some of the transaction's rows on disk
// drops the batch an earlier write handed over, and a write that finds all of them hands nothing over.
func TestRecordOwnersHandsOverOnlyBatchesItInsertedWhole(t *testing.T) {
	f, _, _ := newBatchFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	rows := f.rows()
	if err := f.st.RecordOwners(ctx, rows[:1]); err != nil {
		t.Fatal(err)
	}
	if b := f.st.fresh.get(f.ls.Topic(), f.xfer.Txid); b == nil || len(b.rows) != 1 {
		t.Fatalf("a whole new batch must be handed over: %+v", b)
	}
	if err := f.st.RecordOwners(ctx, rows); err != nil { // inserts output 1 only
		t.Fatal(err)
	}
	if f.st.fresh.get(f.ls.Topic(), f.xfer.Txid) != nil {
		t.Fatal("a partly new batch must drop the earlier one and hand nothing over")
	}
	if err := f.st.RecordOwners(ctx, rows); err != nil { // every row exists
		t.Fatal(err)
	}
	if f.st.fresh.get(f.ls.Topic(), f.xfer.Txid) != nil {
		t.Fatal("a batch of existing rows must not be handed over")
	}
	kyc := []OwnerRecord{{Txid: f.xfer.Txid, OutputIndex: 0, Topic: KYCTopic, TokenID: f.tokenID, Role: brc162.RoleValue,
		Amount: amount.FromUint64(1), IdentityKey: f.receiver}}
	if err := f.st.RecordOwners(ctx, kyc); err != nil {
		t.Fatal(err)
	}
	if f.st.fresh.get(KYCTopic, f.xfer.Txid) != nil {
		t.Fatal("no token lookup serves the KYC topic: its rows must not be handed over")
	}
}

// A journal row that does not describe its output (here: another amount and owner) sends the whole transaction
// down the per-output path, which proves the owner from the linkage instead of trusting the row.
func TestTokenLookupBatchFallsBackOnADisagreeingJournalRow(t *testing.T) {
	f, n, on := newBatchFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	rows := f.rows()
	rows[1].Amount, rows[1].IdentityKey = amount.FromUint64(71), mandalatest.Issuer.Identity
	if err := f.st.RecordOwners(ctx, rows); err != nil {
		t.Fatal(err)
	}
	on.Store(true)
	f.commit(t, ctx)
	on.Store(false)
	f.requireIndexed(t, ctx)
	if got := n.Load(); got <= 5 {
		t.Fatalf("commands = %d: the batch path ran on a disagreeing journal", got)
	}
}

// StoreTokensIfAbsent reports per row whether it inserted it; a row already there is a lost race, not a fault.
func TestStoreTokensIfAbsentReportsEachInsert(t *testing.T) {
	f, _, _ := newBatchFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	row := func(vout uint32) TokenRecord {
		return TokenRecord{Txid: f.xfer.Txid, OutputIndex: vout, TokenID: f.tokenID, Amount: amount.FromUint64(1), IdentityKey: f.holder}
	}
	if _, err := f.st.StoreTokenIfAbsent(ctx, row(1)); err != nil {
		t.Fatal(err)
	}
	got, err := f.st.StoreTokensIfAbsent(ctx, []TokenRecord{row(0), row(1), row(2)})
	if err != nil || len(got) != 3 || !got[0] || got[1] || !got[2] {
		t.Fatalf("inserted = %v (%v), want [true false true]", got, err)
	}
	// Every inserted row is in the supply counter exactly once: the fixture's issue of 100, one row from
	// StoreTokenIfAbsent and two from the bulk.
	requireSupply(t, f.st, f.tokenID, 103, "after the bulk insert")
	if _, err := f.st.StoreTokensIfAbsent(ctx, []TokenRecord{row(0), row(1), row(2)}); err != nil {
		t.Fatal(err)
	}
	requireSupply(t, f.st, f.tokenID, 103, "after a replayed bulk insert")
}

// The hand-over is bounded: batches of submits that never commit are evicted oldest first.
func TestFreshJournalsAreBounded(t *testing.T) {
	c := newFreshJournals(2)
	for _, txid := range []string{"a", "b", "c"} {
		c.put("t", txid, &journalBatch{})
	}
	if c.take("t", "a") != nil {
		t.Fatal("oldest batch should be evicted")
	}
	if c.take("t", "b") == nil || c.take("t", "c") == nil {
		t.Fatal("newer batches missing")
	}
}
