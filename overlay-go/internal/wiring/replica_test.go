package wiring

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/sirdeggen/mandala/overlay-go/internal/lease"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
)

// Replica timings for the two-process tests: a 600 ms lease renewed every 150 ms (the holder stops 450 ms after the
// last renewal it sent), so the takeover delay is 600 ms too.
const (
	testLeaseTTL   = 600 * time.Millisecond
	testLeaseRenew = 150 * time.Millisecond
)

func replicaConfig(node, instance string) Config {
	cfg := v3Config(node)
	cfg.InstanceID = instance
	cfg.LeaseTTL = testLeaseTTL
	cfg.LeaseRenewInterval = testLeaseRenew
	cfg.TopicPollInterval = 100 * time.Millisecond
	return cfg
}

// eventually polls cond every 10 ms until it holds or within elapses.
func eventually(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s", what, within)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startApp(t *testing.T, app *App) {
	t.Helper()
	if err := app.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

// A single replica takes the lease at boot and is the writer before Start returns: its maintenance is armed, as before
// the lease existed.
func TestReplicaAloneIsTheWriterAtBoot(t *testing.T) {
	app := buildV3App(t, replicaConfig("mandala3_test_wiring_replica_alone", "a"))
	startApp(t, app)
	if got := app.Replica.Role(); got != RoleWriter {
		t.Fatalf("Role() = %q, want %q right after Start", got, RoleWriter)
	}
	if app.Replica.Tenure() == nil || !app.OwnerIndex.armed() {
		t.Fatalf("tenure = %v, owner index armed = %v; want both", app.Replica.Tenure(), app.OwnerIndex.armed())
	}
	<-app.OwnerIndex.FirstRun()
}

// A second replica on the same database is a reader: no tenure, no maintenance, however long it waits; the first stays
// the writer.
func TestReplicaSecondIsAReaderAndRunsNoMaintenance(t *testing.T) {
	const node = "mandala3_test_wiring_replica_reader"
	a := buildV3App(t, replicaConfig(node, "a"))
	b := rebuildV3App(t, replicaConfig(node, "b"))
	startApp(t, a)
	startApp(t, b)
	time.Sleep(4 * testLeaseRenew)
	if a.Replica.Role() != RoleWriter || b.Replica.Role() != RoleReader {
		t.Fatalf("roles a=%q b=%q, want writer and reader", a.Replica.Role(), b.Replica.Role())
	}
	if b.Replica.Tenure() != nil || b.OwnerIndex.armed() || b.OwnerIndex.Status().Ran {
		t.Fatalf("reader: tenure %v, owner index armed %v, ran %v; want none", b.Replica.Tenure(), b.OwnerIndex.armed(), b.OwnerIndex.Status().Ran)
	}
}

// A graceful Close releases the lease after its maintenance stopped, and the reader takes over without waiting out the
// TTL or the takeover delay.
func TestReplicaGracefulHandover(t *testing.T) {
	const node = "mandala3_test_wiring_replica_handover"
	a := buildV3App(t, replicaConfig(node, "a"))
	b := rebuildV3App(t, replicaConfig(node, "b"))
	startApp(t, a)
	startApp(t, b)
	closed := time.Now()
	a.Close()
	if a.OwnerIndex.armed() || a.Replica.Tenure() != nil {
		t.Fatal("Close left the old writer's tenure or maintenance running")
	}
	eventually(t, 3*testLeaseRenew, "b takes over a released lease", func() bool { return b.Replica.Role() == RoleWriter })
	if waited := time.Since(closed); waited >= testLeaseTTL {
		t.Fatalf("takeover of a released lease took %s, want under the TTL (no takeover delay)", waited)
	}
	if !b.OwnerIndex.armed() {
		t.Fatal("the new writer's owner index is not armed")
	}
}

// A writer that cannot renew (its Mongo is gone) ends its tenure on its own clock before the lease expires on Mongo's:
// the tenure's Done closes, it stops admitting and its maintenance stops. The reader takes over only after the expiry and
// then the takeover delay, so the new writer starts at least a TTL after the old one stopped.
func TestReplicaLostLeaseStopsAdmittingBeforeExpiry(t *testing.T) {
	const node = "mandala3_test_wiring_replica_lost"
	a := buildV3App(t, replicaConfig(node, "a"))
	b := rebuildV3App(t, replicaConfig(node, "b"))
	startApp(t, a)
	startApp(t, b)
	tenure := a.Replica.Tenure()
	if tenure == nil || !tenure.Valid() {
		t.Fatal("a is not the writer")
	}
	ls, err := lease.New(b.Mongo, testLeaseTTL, testLeaseTTL-testLeaseRenew)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Mongo.Client().Disconnect(context.Background()); err != nil {
		t.Fatal(err)
	}

	var stopped time.Time
	select {
	case <-tenure.Done():
		stopped = time.Now()
	case <-time.After(testLeaseTTL):
		t.Fatal("the writer kept its tenure for a whole TTL without renewing")
	}
	st, _, err := ls.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Live || st.Holder != "a" {
		t.Fatalf("lease when a stopped = %+v, want a's lease still live on Mongo's clock (a stops first)", st)
	}
	if tenure.Valid() || a.Replica.Tenure() != nil || a.Replica.Role() != RoleReader {
		t.Fatalf("after the loss: valid %v, tenure %v, role %q", tenure.Valid(), a.Replica.Tenure(), a.Replica.Role())
	}
	eventually(t, testLeaseRenew, "the old writer's maintenance stops", func() bool { return !a.OwnerIndex.armed() })

	eventually(t, 4*testLeaseTTL, "b takes over the expired lease", func() bool { return b.Replica.Role() == RoleWriter })
	if gap := time.Since(stopped); gap < testLeaseTTL {
		t.Fatalf("b became the writer %s after a stopped, want at least the takeover delay %s", gap, testLeaseTTL)
	}
}

// A writer whose lease was taken behind its back (another holder, another epoch) ends its tenure at its next renewal,
// without waiting for its own deadline.
func TestReplicaTakenLeaseEndsTheTenureAtTheNextRenewal(t *testing.T) {
	a := buildV3App(t, replicaConfig("mandala3_test_wiring_replica_taken", "a"))
	startApp(t, a)
	tenure := a.Replica.Tenure()
	if _, err := a.Mongo.Collection(lease.Collection).UpdateOne(context.Background(), bson.D{{Key: "_id", Value: "writer"}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "holder", Value: "x"}, {Key: "epoch", Value: int64(99)}, {Key: "expiresAt", Value: time.Now().Add(time.Hour)}}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-tenure.Done():
	case <-time.After(3 * testLeaseRenew):
		t.Fatal("the tenure outlived a refused renewal")
	}
	eventually(t, testLeaseRenew, "maintenance stops after the lease was taken", func() bool { return !a.OwnerIndex.armed() })
}

// A token deployed through the writer (its registry record lands in Mongo) becomes hosted on the reader by the poll,
// with no request; and Discover finds one at once, before any poll.
func TestReplicaReaderPicksUpNewTokenTopics(t *testing.T) {
	const node = "mandala3_test_wiring_replica_topics"
	a := buildV3App(t, replicaConfig(node, "a"))
	b := rebuildV3App(t, replicaConfig(node, "b"))
	slow := replicaConfig(node, "c")
	slow.TopicPollInterval = time.Hour
	c := rebuildV3App(t, slow)
	for _, app := range []*App{a, b, c} {
		startApp(t, app)
	}
	ctx := context.Background()
	dep := mandalatest.Deploy(t, mandalatest.Issuer, "NEW")
	id := dep.Txid + "_0"
	if _, err := a.Store.StoreRegistryRecord(ctx, mandala.TokenRegistryRecord{TokenID: id, DeployTxid: dep.Txid, Sym: "NEW", Dec: 2,
		Label: "N", Issuer: mandalatest.Issuer.Identity, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	eventually(t, time.Second, "the poll registers the new token on the reader", func() bool { return b.Tokens.Hosted(id) })
	if !b.Engine.HasTopicManager(mandala.TokenTopicOfTxid(dep.Txid)) {
		t.Fatal("hosted but no topic manager")
	}

	if c.Tokens.Hosted(id) {
		t.Fatal("c polled although its poll is an hour away")
	}
	if ok, err := c.Tokens.Discover(ctx, id); err != nil || !ok || !c.Tokens.Hosted(id) {
		t.Fatalf("Discover(%s) = %v, %v; want it registered from the registry record", id, ok, err)
	}
	unknown := strings.Repeat("9", 64) + "_0"
	if ok, err := c.Tokens.Discover(ctx, unknown); err != nil || ok || c.Tokens.Hosted(unknown) {
		t.Fatalf("Discover(unknown) = %v, %v; want false", ok, err)
	}
}

// A reader holds a token's reads back while the writer still waits for that token's first refold: the writer
// publishes its pending set with the lease, and the reader follows it.
func TestReplicaReaderFollowsTheWritersPendingSet(t *testing.T) {
	const node = "mandala3_test_wiring_replica_pending"
	a := buildV3App(t, replicaConfig(node, "a"))
	b := rebuildV3App(t, replicaConfig(node, "b"))
	ctx := context.Background()
	dep := mandalatest.Deploy(t, mandalatest.Issuer, "PND")
	id, topic := dep.Txid+"_0", mandala.TokenTopicOfTxid(dep.Txid)
	if _, err := a.Store.StoreRegistryRecord(ctx, mandala.TokenRegistryRecord{TokenID: id, DeployTxid: dep.Txid, Sym: "PND", Dec: 2,
		Label: "P", Issuer: mandalatest.Issuer.Identity, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	raw, err := mandala.EncodeAdminDetails(mandala.AdminDetails{Kind: "pause"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.AppendAdminHistory(ctx, mandala.AdminHistoryEntry{TokenID: id, Txid: strings.Repeat("5", 64), Kind: "pause",
		DetailsHex: fmt.Sprintf("%x", raw), Height: 1, AdmitSeq: 1, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	held, err := a.Locks.Exclusive(ctx, []string{topic}) // the writer's refold of the token cannot start
	if err != nil {
		t.Fatal(err)
	}
	startApp(t, a)
	startApp(t, b)
	if !a.TokenPending(topic) {
		t.Fatalf("the writer does not hold its own pending token: role %q pending %v", a.Replica.Role(), a.OwnerIndex.PendingTopics())
	}
	eventually(t, time.Second, "the reader sees the writer's pending token", func() bool { return b.TokenPending(topic) })
	held()
	<-a.OwnerIndex.FirstRun()
	eventually(t, time.Second, "the reader lets the token go after the writer's refold", func() bool { return !b.TokenPending(topic) })
}

// The holder stops a renewal interval before its lease expires, so the TTL must leave room for one missed renewal:
// Build refuses a TTL under three renewal intervals.
func TestBuildRefusesALeaseRenewedTooRarely(t *testing.T) {
	cfg := v3Config("mandala3_test_wiring_replica_config")
	cfg.LeaseTTL, cfg.LeaseRenewInterval = time.Second, 500*time.Millisecond
	if _, err := Build(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "at least three") {
		t.Fatalf("Build = %v, want a TTL/renewal refusal", err)
	}
}

// A writer that lost its lease becomes the writer again when the lease frees up, after the takeover delay, with its
// maintenance armed afresh (Halt then Start).
func TestReplicaRegainsTheLeaseAfterLosingIt(t *testing.T) {
	a := buildV3App(t, replicaConfig("mandala3_test_wiring_replica_regain", "a"))
	startApp(t, a)
	tenure := a.Replica.Tenure()
	if _, err := a.Mongo.Collection(lease.Collection).UpdateOne(context.Background(), bson.D{{Key: "_id", Value: "writer"}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "holder", Value: "x"}, {Key: "epoch", Value: int64(7)}, {Key: "expiresAt", Value: time.Now().Add(200 * time.Millisecond)}}}}); err != nil {
		t.Fatal(err)
	}
	<-tenure.Done()
	lost := time.Now()
	eventually(t, 4*testLeaseTTL, "a is the writer again", func() bool { return a.Replica.Role() == RoleWriter })
	if gap := time.Since(lost); gap < testLeaseTTL {
		t.Fatalf("a regained the lease %s after losing it, want at least the takeover delay %s", gap, testLeaseTTL)
	}
	if again := a.Replica.Tenure(); again == nil || again.Epoch() != 8 || !a.OwnerIndex.armed() {
		t.Fatalf("new tenure %v (want epoch 8), owner index armed %v", again, a.OwnerIndex.armed())
	}
}

// A tenure that ended while the replica still holds its epoch (its deadline passed: renewals failed but the lease did
// not lapse on Mongo) is a crash of that tenure's writes: before the replica writes again under the same epoch, every
// token with history is pending again, as on a new epoch.
func TestReplicaSameEpochAfterALostTenureMarksPendingAgain(t *testing.T) {
	a := buildV3App(t, replicaConfig("mandala3_test_wiring_replica_reprepare", "a"))
	ctx := context.Background()
	dep := mandalatest.Deploy(t, mandalatest.Issuer, "RPP")
	id, topic := dep.Txid+"_0", mandala.TokenTopicOfTxid(dep.Txid)
	raw, err := mandala.EncodeAdminDetails(mandala.AdminDetails{Kind: "pause"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.AppendAdminHistory(ctx, mandala.AdminHistoryEntry{TokenID: id, Txid: strings.Repeat("6", 64), Kind: "pause",
		DetailsHex: fmt.Sprintf("%x", raw), Height: 1, AdmitSeq: 1, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	startApp(t, a)
	<-a.OwnerIndex.FirstRun()
	if a.TokenPending(topic) {
		t.Fatal("still pending after the first run")
	}
	first := a.Replica.Tenure()
	held, err := a.Locks.Exclusive(ctx, []string{topic}) // the next refold of the token cannot run
	if err != nil {
		t.Fatal(err)
	}
	defer held()
	a.Replica.endTenure(first) // what the deadline timer does
	ended := time.Now()
	eventually(t, 4*testLeaseTTL, "a is the writer again", func() bool { return a.Replica.Role() == RoleWriter })
	if gap := time.Since(ended); gap < testLeaseTTL {
		t.Fatalf("a wrote again %s after its own tenure ended, want at least the takeover delay %s", gap, testLeaseTTL)
	}
	if again := a.Replica.Tenure(); again == nil || again.Epoch() != first.Epoch() {
		t.Fatalf("new tenure %v, want the same epoch %d", again, first.Epoch())
	}
	if !a.TokenPending(topic) {
		t.Fatal("the token is not pending again under the new tenure")
	}
}

// F6 end to end: a broadcast failure whose compensation comes after the writer's tenure ended leaves the inputs marked
// and hands the compensation off; the next writer runs it when it begins.
func TestReplicaNextWriterRunsAHandedOffCompensation(t *testing.T) {
	const node = "mandala3_test_wiring_replica_handoff"
	a := buildV3App(t, replicaConfig(node, "a"))
	b := rebuildV3App(t, replicaConfig(node, "b"))
	startApp(t, a)
	startApp(t, b)
	ctx := context.Background()
	topic := seamTopic("d")
	src := seamHash(t, 0xa1)
	beef, txid := seamSpendTx(t, transaction.Outpoint{Txid: *src, Index: 0})
	seamSeedCoin(t, a.EngineStore, topic, src, 0)
	seamMarkSpent(t, a.EngineStore, topic, src, 0, txid) // the engine marked it before the broadcast failed

	compensate, _, err := a.PrepareSubmitCompensation(ctx, beef, []string{topic})
	if err != nil {
		t.Fatal(err)
	}
	if err := compensate(ctx, func() bool { return false }); !errors.Is(err, ErrCompensationHandedOff) {
		t.Fatalf("compensate after the tenure ended = %v", err)
	}
	if live, _ := a.EngineStore.IsUnspent(ctx, topic, src.String(), 0); live {
		t.Fatal("the old writer unmarked the input")
	}
	a.Close()
	eventually(t, 3*testLeaseTTL, "b becomes the writer", func() bool { return b.Replica.Role() == RoleWriter })
	if live, err := b.EngineStore.IsUnspent(ctx, topic, src.String(), 0); err != nil || !live {
		t.Fatalf("the next writer did not run the compensation: live=%v %v", live, err)
	}
}

// W7: with Arcade, the eviction worker runs on the writer only: armed when a tenure begins, halted when it ends.
func TestReplicaEvictionWorkerFollowsTheTenure(t *testing.T) {
	const node = "mandala3_test_wiring_replica_evictions"
	cfgA, cfgB := replicaConfig(node, "a"), replicaConfig(node, "b")
	cfgA.ArcadeURL, cfgB.ArcadeURL = "http://127.0.0.1:1", "http://127.0.0.1:1"
	a := buildV3App(t, cfgA, WithChainTracker(mandalatest.ScriptsOnlyTracker()))
	b := rebuildV3App(t, cfgB, WithChainTracker(mandalatest.ScriptsOnlyTracker()))
	startApp(t, a)
	startApp(t, b)
	if a.Evictions == nil || !a.Evictions.armed() || b.Evictions.armed() {
		t.Fatalf("eviction worker armed: writer %v, reader %v; want only the writer's", a.Evictions != nil && a.Evictions.armed(), b.Evictions.armed())
	}
	a.Replica.endTenure(a.Replica.Tenure()) // what a lost lease does, without Close's own halt
	if a.Evictions.armed() {
		t.Fatal("the eviction worker is still armed after the tenure ended")
	}
	a.Close()
	eventually(t, 3*testLeaseTTL, "b becomes the writer", func() bool { return b.Replica.Role() == RoleWriter })
	if !b.Evictions.armed() {
		t.Fatal("the new writer's eviction worker is not armed")
	}
}

// W15: a reader whose topic poll has not run since a deploy syncs the token topics when it becomes the writer, before
// it admits anything.
func TestReplicaNewWriterSyncsTheTokenTopics(t *testing.T) {
	const node = "mandala3_test_wiring_replica_sync"
	cfgB := replicaConfig(node, "b")
	cfgB.TopicPollInterval = time.Hour
	a := buildV3App(t, replicaConfig(node, "a"))
	b := rebuildV3App(t, cfgB)
	startApp(t, a)
	startApp(t, b)
	dep, _ := hostDeploy(t, a, "SYN")
	id := dep.Txid + "_0"
	if b.Tokens.Hosted(id) {
		t.Fatal("b hosts the token already; the test needs it not to")
	}
	a.Close()
	eventually(t, 3*testLeaseTTL, "b becomes the writer", func() bool { return b.Replica.Role() == RoleWriter })
	if !b.Tokens.Hosted(id) {
		t.Fatal("the new writer does not host a token deployed before it took over")
	}
}
