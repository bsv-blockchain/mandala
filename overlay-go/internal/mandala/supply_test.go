package mandala

import (
	"context"
	"math/big"
	"slices"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/sirdeggen/mandala/overlay-go/internal/amount"
	"github.com/sirdeggen/mandala/overlay-go/internal/brc162"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
)

// scanSupply is the pre-counter CirculatingSupply, kept as the oracle: every live value row of the token summed,
// evicted outpoints left out.
func scanSupply(t *testing.T, s *Store, tokenID string) *big.Int {
	t.Helper()
	ctx := context.Background()
	filter, err := s.liveTokenFilter(ctx, tokenID)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := s.tokens.Find(ctx, filter, options.Find().SetProjection(bson.D{{Key: "amount", Value: 1}}))
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Amount Amount `bson:"amount"`
	}
	if err := cur.All(ctx, &rows); err != nil {
		t.Fatal(err)
	}
	sum := new(big.Int)
	for _, r := range rows {
		sum.Add(sum, r.Amount.Big())
	}
	return sum
}

func requireSupply(t *testing.T, s *Store, tokenID string, want int64, step string) {
	t.Helper()
	got, err := s.CirculatingSupply(context.Background(), tokenID)
	if err != nil {
		t.Fatalf("%s: CirculatingSupply: %v", step, err)
	}
	scan := scanSupply(t, s, tokenID)
	if got.Cmp(scan) != 0 || got.Cmp(big.NewInt(want)) != 0 {
		t.Fatalf("%s: counter %s, scan %s, want %d", step, got, scan, want)
	}
}

// P4: the supply counter equals the row scan after every kind of row write: issue, transfer, redeem, freeze and
// reissue (an evicted outpoint keeps its row), and the eviction of a transfer and of the reissue (rows retired,
// spent inputs restored, the refold un-evicting the reissued outpoint).
func TestSupplyCounterMatchesTheScanAcrossEveryFlow(t *testing.T) {
	f := newEngineFlow(t, "mandala3_test_flow_supply")
	issuer, holder, receiver := mandalatest.Issuer, mandalatest.Holder, mandalatest.Receiver
	d := mandalatest.Deploy(t, issuer, "USD")
	id := brc162.DeployTokenID(d.Txid, 0)
	topic := f.hostWithLookup(id)
	f.mustSubmit(d, MandalaTopic, topic)
	requireSupply(t, f.store, id, 0, "deploy")

	iss := mandalatest.Issue(t, d, 0, issuer, holder, 100)
	f.mustSubmit(iss, topic)
	requireSupply(t, f.store, id, 100, "issue")

	transfer := mandalatest.Transfer(t, iss, 1, receiver, 40) // 40 to the receiver, 60 change
	f.mustSubmit(transfer, topic)
	requireSupply(t, f.store, id, 100, "transfer")

	frozenOp := transfer.Txid + ".0"
	freeze := mandalatest.Build(t, []mandalatest.In{{Src: iss, Vout: 0}},
		[]mandalatest.Out{mgrActionOut(t, id, AdminDetails{Kind: "freezeOutput", Outpoint: frozenOp})}, nil)
	f.mustSubmit(freeze, topic)
	requireSupply(t, f.store, id, 100, "freeze")

	reissue := mandalatest.Build(t, []mandalatest.In{{Src: freeze, Vout: 0}}, []mandalatest.Out{
		mgrActionOut(t, id, AdminDetails{Kind: "reissue", Outpoint: frozenOp, Recipient: holder.Identity}),
		{Owner: holder, Prover: issuer, TokenID: id, Amount: 40},
	}, nil)
	f.mustSubmit(reissue, topic)
	requireSupply(t, f.store, id, 100, "reissue (the reissued row stays, out of the supply)")

	redeem := mandalatest.Build(t, []mandalatest.In{{Src: reissue, Vout: 0}, {Src: reissue, Vout: 1}},
		[]mandalatest.Out{mgrActionOut(t, id, AdminDetails{Kind: "redeem"})}, nil)
	f.mustSubmit(redeem, topic)
	requireSupply(t, f.store, id, 60, "redeem")

	// Evict the redeem: its spent inputs come back from the journal, its outputs are retired, its history purged.
	evict := func(b *mandalatest.Built, inputs []Outpoint) {
		t.Helper()
		if _, err := PurgeAndRefold(f.ctx, f.store, b.Txid); err != nil {
			t.Fatal(err)
		}
		if _, err := RetireOutputs(f.ctx, f.store, b.Txid); err != nil {
			t.Fatal(err)
		}
		for _, in := range inputs {
			j, err := f.store.GetOwnerJournal(f.ctx, in.Txid, in.OutputIndex, topic)
			if err != nil || j == nil {
				t.Fatalf("journal of %s.%d: %+v %v", in.Txid, in.OutputIndex, j, err)
			}
			if _, err := RestoreInputRow(f.ctx, f.store, *j); err != nil {
				t.Fatal(err)
			}
		}
	}
	evict(redeem, []Outpoint{{Txid: reissue.Txid, OutputIndex: 0}, {Txid: reissue.Txid, OutputIndex: 1}})
	requireSupply(t, f.store, id, 100, "redeem evicted")

	// Evict the reissue: its minted row is retired and the refold un-evicts the frozen outpoint, whose row counts again.
	evict(reissue, []Outpoint{{Txid: freeze.Txid, OutputIndex: 0}})
	requireSupply(t, f.store, id, 100, "reissue evicted")

	// Evict the transfer: the frozen output is retired with it and the issue's value output is restored.
	evict(transfer, []Outpoint{{Txid: iss.Txid, OutputIndex: 1}})
	requireSupply(t, f.store, id, 100, "transfer evicted")
}

// The rebuild recomputes the counter from the rows, whatever it held; EnsureSupplyCounters rebuilds once, when the
// store has never built it (a store written before the counter).
func TestRebuildSupplyRecomputesTheCounterFromTheRows(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t)
	tok, other := stHex(0xaa)+"_0", stHex(0xbb)+"_0"
	for _, r := range []TokenRecord{
		stToken(stHex(1), 0, tok, amt(100), stKeyA),
		stToken(stHex(2), 1, tok, amt(50), stKeyB),
		stToken(stHex(3), 0, other, amt(9), stKeyA),
	} {
		if _, err := s.StoreTokenIfAbsent(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	st := DefaultAssetState(tok, nil)
	st.EvictedOutpoints = []string{stHex(2) + ".1"}
	if err := s.PutAssetState(ctx, st); err != nil {
		t.Fatal(err)
	}
	requireSupply(t, s, tok, 100, "written")

	// A store from before the counter: no counter documents, no built marker.
	if _, err := db.Collection(SupplyCollection).DeleteMany(ctx, bson.D{}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection(CountersCollection).DeleteMany(ctx, bson.D{}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection(SupplyCollection).InsertOne(ctx, bson.D{{Key: "tokenId", Value: stHex(0xcc) + "_0"}, {Key: "shard", Value: 3}, {Key: "supply", Value: amt(77)}}); err != nil {
		t.Fatal(err)
	}
	built, err := s.EnsureSupplyCounters(ctx)
	if err != nil || !built {
		t.Fatalf("EnsureSupplyCounters = %v, %v; want a rebuild", built, err)
	}
	requireSupply(t, s, tok, 100, "rebuilt")
	requireSupply(t, s, other, 9, "rebuilt other")
	requireSupply(t, s, stHex(0xcc)+"_0", 0, "a counter with no rows left")
	if built, err := s.EnsureSupplyCounters(ctx); err != nil || built {
		t.Fatalf("second EnsureSupplyCounters = %v, %v; want no rebuild", built, err)
	}

	// Drift (a crash between a row write and its counter write) is healed by RebuildSupply.
	if _, err := db.Collection(SupplyCollection).UpdateMany(ctx, bson.D{{Key: "tokenId", Value: tok}}, bson.D{{Key: "$set", Value: bson.D{{Key: "supply", Value: amt(1)}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RebuildSupply(ctx); err != nil {
		t.Fatal(err)
	}
	requireSupply(t, s, tok, 100, "healed")
}

// RebuildSupplyIn (finding P1): the scan takes no lock; only a drifted token enters its own exclusive section, and
// there it is summed again, so a counter that a writer in flight had settled by then is left as it is.
func TestRebuildSupplyInLocksOnlyADriftedToken(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t)
	tok, other, settled := stHex(0xaa)+"_0", stHex(0xbb)+"_0", stHex(0xdd)+"_0"
	for _, r := range []TokenRecord{
		stToken(stHex(1), 0, tok, amt(100), stKeyA),
		stToken(stHex(2), 0, other, amt(9), stKeyA),
		stToken(stHex(3), 0, settled, amt(7), stKeyB),
	} {
		if _, err := s.StoreTokenIfAbsent(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{tok, settled} { // both drift
		if _, err := db.Collection(SupplyCollection).UpdateMany(ctx, bson.D{{Key: "tokenId", Value: id}}, bson.D{{Key: "$set", Value: bson.D{{Key: "supply", Value: amt(1)}}}}); err != nil {
			t.Fatal(err)
		}
	}
	var entered []string
	exclusive := func(id string) Section {
		return func(ctx context.Context, fn func(context.Context) error) error {
			entered = append(entered, id)
			if id == settled { // a writer settles the counter after the scan, before the lock is granted
				if _, err := db.Collection(SupplyCollection).DeleteMany(ctx, bson.D{{Key: "tokenId", Value: id}}); err != nil {
					return err
				}
				if _, err := db.Collection(SupplyCollection).InsertOne(ctx, bson.D{{Key: "tokenId", Value: id}, {Key: "shard", Value: 0}, {Key: "supply", Value: amt(7)}}); err != nil {
					return err
				}
			}
			return fn(ctx)
		}
	}
	res, err := s.RebuildSupplyIn(ctx, exclusive)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{tok, settled}; !slices.Equal(entered, want) {
		t.Fatalf("sections entered for %v, want %v (an in-step token takes no lock)", entered, want)
	}
	if res.Changed != 1 || len(res.Unsafe) != 0 {
		t.Fatalf("RebuildSupplyIn = %+v, want 1 changed (the settled token re-sums equal)", res)
	}
	requireSupply(t, s, tok, 100, "healed in its section")
	requireSupply(t, s, other, 9, "untouched")
	requireSupply(t, s, settled, 7, "settled by its writer")
}

// The supply read is O(shards + reissues): served by the {tokenId, shard} index, and the evicted rows by the token-row
// index.
func TestCirculatingSupplyIsIndexServed(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t)
	tok := stHex(0xaa) + "_0"
	seedTokenRows(t, s, tok, 20)
	requireIndexServed(t, "supply shards", winningPlan(t, db, findCmd(SupplyCollection, bson.D{{Key: "tokenId", Value: tok}}, nil, 0, 0)), "tokenId_1_shard_1")
	ev, ok := evictedRowsFilter(tok, []string{stHex(1) + ".0", stHex(2) + ".1"})
	if !ok {
		t.Fatal("no evicted filter")
	}
	requireIndexServed(t, "evicted rows", winningPlan(t, db, findCmd(TokensCollection, ev, nil, 0, 0)), tokenRowsIndex)
	_ = ctx
}

// poisonSupply makes every $inc on the counter shard of (tokenID, txid) fail: the shard holds a string.
func poisonSupply(t *testing.T, s *Store, tokenID, txid string) {
	t.Helper()
	if _, err := s.supply.UpdateOne(context.Background(), bson.D{{Key: "tokenId", Value: tokenID}, {Key: "shard", Value: supplyShard(txid)}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "supply", Value: "poison"}}}}, options.UpdateOne().SetUpsert(true)); err != nil {
		t.Fatal(err)
	}
}

func requireBalance(t *testing.T, s *Store, key string, want int64, step string) {
	t.Helper()
	if b, err := s.GetBalance(context.Background(), key); err != nil || b.Cmp(amt(want)) != 0 {
		t.Fatalf("%s: balance %v, %v; want %d", step, b, err, want)
	}
}

// Review P1-2: a counter write that fails after the row write still leaves the balance adjusted (the row write
// happened, and a retry finds nothing to do); the counter fault is returned.
func TestACounterFaultNeverSuppressesTheBalance(t *testing.T) {
	st, _, ctx := lkStore(t)
	d := mandalatest.Deploy(t, mandalatest.Issuer, "USD")
	id := brc162.DeployTokenID(d.Txid, 0)
	ls := lkToken(t, st, id)
	iss := mandalatest.Issue(t, d, 0, mandalatest.Issuer, mandalatest.Holder, 100)
	holder := mandalatest.Holder.Identity
	lkAdmit(t, ls, d, ls.Topic(), 0)

	// The lookup's store of an issued row: credited although the counter write fails.
	poisonSupply(t, st, id, iss.Txid)
	p := &engine.OutputAdmittedByTopic{Topic: ls.Topic(), OutputIndex: 1, AtomicBEEF: iss.Beef, OffChainValues: iss.OffChain}
	if err := ls.OutputAdmittedByTopic(ctx, p); err == nil {
		t.Fatal("a counter fault on the store was not returned")
	}
	requireBalance(t, st, holder, 100, "stored")

	// The lookup's spend (takeRow): debited although the counter write fails; a retry takes nothing.
	if err := ls.OutputSpent(ctx, &engine.OutputSpent{Topic: ls.Topic(), Outpoint: lkOutpoint(t, iss.Txid, 1)}); err == nil {
		t.Fatal("a counter fault on the take was not returned")
	}
	requireBalance(t, st, holder, 0, "taken")
	if err := ls.OutputSpent(ctx, &engine.OutputSpent{Topic: ls.Topic(), Outpoint: lkOutpoint(t, iss.Txid, 1)}); err != nil {
		t.Fatal(err)
	}
	requireBalance(t, st, holder, 0, "retried take")

	// The repair: credited although the counter write fails; TakeBackRepair debits likewise.
	j := OwnerRecord{Txid: iss.Txid, OutputIndex: 1, Topic: ls.Topic(), TokenID: id, Role: brc162.RoleValue, Amount: amt(100), IdentityKey: holder, CreatedAt: stEpoch}
	if inserted, err := st.RepairOwnerRow(ctx, j); !inserted || err == nil {
		t.Fatalf("repair = %v, %v; want inserted and the counter fault", inserted, err)
	}
	requireBalance(t, st, holder, 100, "repaired")
	if err := TakeBackRepair(ctx, st, iss.Txid, 1, brc162.RoleValue); err == nil {
		t.Fatal("a counter fault on the take-back was not returned")
	}
	requireBalance(t, st, holder, 0, "taken back")
}

// Review P2-1: a token whose row sum is beyond the storage range gets a counter that never reads (CirculatingSupply
// fails closed, also after live adjustments of any shard), and the built marker is not set, so the next boot tries
// again. Once the rows are back in range a rebuild makes the counter exact.
func TestAnUnsafeRowSumFailsTheSupplyClosed(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t)
	tok, other := stHex(0xaa)+"_0", stHex(0xbb)+"_0"
	half, err := amount.FromBig(new(big.Int).Rsh(amount.MaxStorable(), 1))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []TokenRecord{
		stToken(stHex(0x10), 0, tok, half, stKeyA),
		stToken(stHex(0x20), 0, tok, half, stKeyA),
		stToken(stHex(0x30), 0, tok, amt(5), stKeyB), // half+half+5 > MaxStorable
		stToken(stHex(0x40), 0, other, amt(9), stKeyA),
	} {
		if _, err := s.StoreTokenIfAbsent(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []string{SupplyCollection, CountersCollection} {
		if _, err := db.Collection(c).DeleteMany(ctx, bson.D{}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 {
		if built, err := s.EnsureSupplyCounters(ctx); err != nil || !built {
			t.Fatalf("EnsureSupplyCounters #%d = %v, %v; want a rebuild every boot while a token is unsafe", i, built, err)
		}
	}
	requireSupply(t, s, other, 9, "the safe token")
	requireUnreadable := func(step string) {
		t.Helper()
		if v, err := s.CirculatingSupply(ctx, tok); err == nil {
			t.Fatalf("%s: CirculatingSupply of the unsafe token = %v, want an error", step, v)
		}
	}
	requireUnreadable("rebuilt")
	// Live writes on its shards (a take, an insert) never make it readable.
	if _, err := s.TakeToken(ctx, stHex(0x30), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StoreTokenIfAbsent(ctx, stToken(stHex(0x31), 0, tok, amt(5), stKeyB)); err != nil {
		t.Fatal(err)
	}
	requireUnreadable("after live writes")
	res, err := s.RebuildSupply(ctx)
	if err != nil || len(res.Unsafe) != 1 || res.Unsafe[0] != tok {
		t.Fatalf("RebuildSupply = %+v, %v; want %s unsafe", res, err, tok)
	}
	requireUnreadable("rebuilt again")

	// Back in range: the rebuild makes it exact and the marker is set.
	if _, err := s.TakeToken(ctx, stHex(0x20), 0); err != nil {
		t.Fatal(err)
	}
	if built, err := s.EnsureSupplyCounters(ctx); err != nil || !built {
		t.Fatalf("EnsureSupplyCounters = %v, %v; want a rebuild", built, err)
	}
	if got, err := s.CirculatingSupply(ctx, tok); err != nil || got.Cmp(new(big.Int).Add(half.Big(), big.NewInt(5))) != 0 {
		t.Fatalf("back in range: %v, %v", got, err)
	}
	if built, err := s.EnsureSupplyCounters(ctx); err != nil || built {
		t.Fatalf("EnsureSupplyCounters = %v, %v; want the marker set", built, err)
	}
}
