package lease

import (
	"context"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

func newStore(t *testing.T, ttl time.Duration) *Store {
	t.Helper()
	db := testmongo.DB(t, "mandala3_test_lease")
	s, err := New(db, ttl, ttl/2)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// H is the holder of process "name" (its nonce fixed per name, as one process keeps one nonce).
func H(name string) Holder { return Holder{Name: name, Nonce: name + "#1"} }

func mustAcquire(t *testing.T, s *Store, holder string, epoch int64, pending []string) Grant {
	t.Helper()
	g, ok, err := s.Acquire(context.Background(), H(holder), epoch, pending)
	if err != nil || !ok {
		t.Fatalf("Acquire(%s, %d) = %+v, %v, %v; want it granted", holder, epoch, g, ok, err)
	}
	return g
}

func mustRefuse(t *testing.T, s *Store, holder string, epoch int64) {
	t.Helper()
	g, ok, err := s.Acquire(context.Background(), H(holder), epoch, nil)
	if err != nil || ok {
		t.Fatalf("Acquire(%s, %d) = %+v, %v, %v; want it refused", holder, epoch, g, ok, err)
	}
}

// The first grant on an empty collection is epoch 1 with no previous holder; a live lease refuses everyone else; a
// renewal by the holder of the epoch keeps the epoch and publishes its pending set.
func TestAcquireRenewAndRefuse(t *testing.T) {
	s := newStore(t, time.Minute)
	ctx := context.Background()

	g := mustAcquire(t, s, "a", 0, nil)
	if g != (Grant{Epoch: 1}) {
		t.Fatalf("first grant = %+v, want epoch 1, no previous holder", g)
	}
	mustRefuse(t, s, "b", 0)
	// The holder's name alone is not enough: a second process with the same id (no epoch) cannot steal a live lease.
	mustRefuse(t, s, "a", 0)

	g = mustAcquire(t, s, "a", 1, []string{"tm_x", "tm_y"})
	if g.Epoch != 1 {
		t.Fatalf("renewal = %+v, want epoch 1 kept", g)
	}
	st, found, err := s.Read(ctx)
	if err != nil || !found {
		t.Fatalf("Read = %v, %v", found, err)
	}
	if st.Holder != "a" || st.Epoch != 1 || !st.Live || st.Released || !reflect.DeepEqual(st.Pending, []string{"tm_x", "tm_y"}) {
		t.Fatalf("state = %+v, want a@1 live with the published pending set", st)
	}
	// A renewal with nil pending leaves the published set as it is.
	mustAcquire(t, s, "a", 1, nil)
	if st, _, _ := s.Read(ctx); !reflect.DeepEqual(st.Pending, []string{"tm_x", "tm_y"}) {
		t.Fatalf("pending after a nil renewal = %v", st.Pending)
	}
	if err := s.Publish(ctx, H("a"), 1, []string{"tm_y"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(ctx, H("b"), 1, []string{"tm_z"}); err != nil {
		t.Fatal(err) // not the holder: a no-op, not an error
	}
	if st, _, _ := s.Read(ctx); !reflect.DeepEqual(st.Pending, []string{"tm_y"}) {
		t.Fatalf("pending after Publish = %v, want [tm_y] (b is not the holder)", st.Pending)
	}
}

// An expired lease goes to the next caller under a new epoch, which learns the holder it replaced did not release.
// The old holder's renewal of its old epoch is refused.
func TestExpiredLeaseIsTakenUnderANewEpoch(t *testing.T) {
	s := newStore(t, 300*time.Millisecond)
	ctx := context.Background()
	mustAcquire(t, s, "a", 0, nil)
	mustRefuse(t, s, "b", 0)
	time.Sleep(400 * time.Millisecond)
	if st, _, _ := s.Read(ctx); st.Live {
		t.Fatalf("state after the TTL = %+v, want not live", st)
	}
	g := mustAcquire(t, s, "b", 0, nil)
	if g != (Grant{Epoch: 2, PrevHolder: "a", PrevNonce: "a#1"}) {
		t.Fatalf("takeover = %+v, want epoch 2 from a, not released", g)
	}
	mustRefuse(t, s, "a", 1)
}

// A holder that renews after its own lease lapsed (nobody took it) gets a new epoch: the lapse is a takeover too.
func TestSelfRenewalAfterExpiryIsANewEpoch(t *testing.T) {
	s := newStore(t, 200*time.Millisecond)
	mustAcquire(t, s, "a", 0, nil)
	time.Sleep(300 * time.Millisecond)
	g := mustAcquire(t, s, "a", 1, nil)
	if g != (Grant{Epoch: 2, PrevHolder: "a", PrevNonce: "a#1"}) {
		t.Fatalf("renewal after the lapse = %+v, want epoch 2 from a, not released", g)
	}
}

// Release hands the lease over at once and says so to the next holder; it never touches someone else's epoch.
func TestReleaseHandsOverAtOnce(t *testing.T) {
	s := newStore(t, time.Minute)
	ctx := context.Background()
	mustAcquire(t, s, "a", 0, nil)
	if err := s.Release(ctx, H("b"), 1, true); err != nil {
		t.Fatal(err)
	}
	mustRefuse(t, s, "b", 0)
	if err := s.Release(ctx, H("a"), 1, true); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := s.Read(ctx); st.Live || !st.Released {
		t.Fatalf("state after Release = %+v, want released and not live", st)
	}
	// The released holder cannot renew the epoch it gave up.
	g := mustAcquire(t, s, "b", 0, nil)
	if g != (Grant{Epoch: 2, PrevHolder: "a", PrevNonce: "a#1", PrevReleased: true}) {
		t.Fatalf("grant after a release = %+v, want epoch 2 from a, released", g)
	}
	mustRefuse(t, s, "a", 1)
}

// Expiry is judged on Mongo's clock: a lease document whose expiresAt is in the past by the server's clock is free
// whatever the caller's clock says.
func TestExpiryUsesTheServerClock(t *testing.T) {
	s := newStore(t, time.Minute)
	ctx := context.Background()
	mustAcquire(t, s, "a", 0, nil)
	if _, err := s.c.UpdateOne(ctx, bson.D{{Key: "_id", Value: docID}}, bson.D{{Key: "$set", Value: bson.D{{Key: "expiresAt", Value: time.Now().Add(-time.Second)}}}}); err != nil {
		t.Fatal(err)
	}
	if g := mustAcquire(t, s, "b", 0, nil); g.Epoch != 2 {
		t.Fatalf("grant = %+v, want epoch 2", g)
	}
}

// F14: a holder name is a literal, never a field path: "$HOSTNAME" left unexpanded is stored as written and renews.
func TestHolderNameIsALiteral(t *testing.T) {
	s := newStore(t, time.Minute)
	mustAcquire(t, s, "$holder", 0, nil)
	st, _, err := s.Read(context.Background())
	if err != nil || st.Holder != "$holder" {
		t.Fatalf("stored holder = %q, %v; want \"$holder\"", st.Holder, err)
	}
	mustAcquire(t, s, "$holder", 1, nil)
}

// F2/F13: an unclean release frees the lease at once but tells the next holder it was NOT released, so it owes the
// takeover delay.
func TestUncleanReleaseFreesTheLeaseWithoutTheReleasedFlag(t *testing.T) {
	s := newStore(t, time.Minute)
	ctx := context.Background()
	mustAcquire(t, s, "a", 0, nil)
	if err := s.Release(ctx, H("a"), 1, false); err != nil {
		t.Fatal(err)
	}
	if g := mustAcquire(t, s, "b", 0, nil); g != (Grant{Epoch: 2, PrevHolder: "a", PrevNonce: "a#1"}) {
		t.Fatalf("grant after an unclean release = %+v, want epoch 2 from a, not released", g)
	}
}

// F15: a new process with the holder's name (another nonce) reclaims the lease once the holder has not renewed for
// the reclaim span, before the TTL; while the holder renews, it cannot. The grant names the previous nonce.
func TestSameNameReclaimsAStaleLease(t *testing.T) {
	s := newStore(t, 600*time.Millisecond) // reclaim after 300 ms
	ctx := context.Background()
	mustAcquire(t, s, "a", 0, nil)
	restarted := Holder{Name: "a", Nonce: "a#2"}
	if _, ok, err := s.Acquire(ctx, restarted, 0, nil); err != nil || ok {
		t.Fatalf("reclaim of a fresh renewal = %v, %v; want refused", ok, err)
	}
	time.Sleep(350 * time.Millisecond)
	// Naming the holder's epoch does not make it a renewal: the nonce differs, so the epoch moves on.
	g, ok, err := s.Acquire(ctx, restarted, 1, nil)
	if err != nil || !ok || g != (Grant{Epoch: 2, PrevHolder: "a", PrevNonce: "a#1"}) {
		t.Fatalf("reclaim after the span = %+v, %v, %v; want epoch 2 from a#1", g, ok, err)
	}
	mustRefuse(t, s, "a", 1) // the old process cannot renew any more
	// another name never reclaims early
	other := Holder{Name: "b", Nonce: "b#1"}
	time.Sleep(350 * time.Millisecond)
	if _, ok, _ := s.Acquire(ctx, other, 0, nil); ok {
		t.Fatal("another name took a lease that has not expired")
	}
}

// F5: the published pending set carries the epoch it was published for; a takeover leaves the old one, so a reader
// can tell an epoch that has not published yet.
func TestPendingEpochFollowsThePublisher(t *testing.T) {
	s := newStore(t, 300*time.Millisecond)
	ctx := context.Background()
	mustAcquire(t, s, "a", 0, nil)
	if st, _, _ := s.Read(ctx); st.PendingEpoch != 0 {
		t.Fatalf("pending epoch before any publish = %d", st.PendingEpoch)
	}
	mustAcquire(t, s, "a", 1, []string{"tm_x"})
	if st, _, _ := s.Read(ctx); st.PendingEpoch != 1 {
		t.Fatalf("pending epoch after a renewal publish = %d, want 1", st.PendingEpoch)
	}
	time.Sleep(350 * time.Millisecond)
	mustAcquire(t, s, "b", 0, nil)
	if st, _, _ := s.Read(ctx); st.Epoch != 2 || st.PendingEpoch != 1 {
		t.Fatalf("after the takeover: epoch %d pending epoch %d, want 2 and 1", st.Epoch, st.PendingEpoch)
	}
	if err := s.Publish(ctx, H("b"), 2, []string{}); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := s.Read(ctx); st.PendingEpoch != 2 {
		t.Fatalf("pending epoch after Publish = %d, want 2", st.PendingEpoch)
	}
}

// F17: a grant whose response was lost is recognised from the document: Read names the holder, its nonce and the
// previous holder the takeover replaced.
func TestReadReportsTheGrantForALostResponse(t *testing.T) {
	s := newStore(t, 300*time.Millisecond)
	ctx := context.Background()
	mustAcquire(t, s, "a", 0, nil)
	time.Sleep(350 * time.Millisecond)
	mustAcquire(t, s, "b", 0, nil)
	st, _, err := s.Read(ctx)
	if err != nil || st.Holder != "b" || st.Nonce != "b#1" || st.Epoch != 2 || st.PrevHolder != "a" || st.PrevNonce != "a#1" || st.PrevReleased {
		t.Fatalf("Read = %+v, %v", st, err)
	}
}
