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
	if got := n.Load(); got != 5 {
		t.Fatalf("commands for the transfer's lookup = %d, want 5 (take, debit, linkage, tokens, credits)", got)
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

// A journal batch that was already on disk (a resubmit) is not handed over: its rows may not be the
// ones this identify wrote.
func TestRecordOwnersHandsOverOnlyBatchesItInsertedWhole(t *testing.T) {
	f, _, _ := newBatchFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f.journal(t, ctx)
	if f.st.fresh.take(f.ls.Topic(), f.xfer.Txid) == nil {
		t.Fatal("a whole new batch must be handed over")
	}
	f.journal(t, ctx) // a new batch, not taken
	f.journal(t, ctx) // every row exists now: the earlier batch is dropped too
	if f.st.fresh.take(f.ls.Topic(), f.xfer.Txid) != nil {
		t.Fatal("a batch of existing rows must not be handed over")
	}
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
