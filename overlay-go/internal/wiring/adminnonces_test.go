package wiring

import (
	"context"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

// Two stores on one database stand in for two overlay replicas: a nonce claimed through one is refused by the other.
func TestAdminNonceStore_ClaimIsOncePerIdentityAcrossReplicas(t *testing.T) {
	db := testmongo.DB(t, "mandala3_test_adminnonces")
	a, err := NewAdminNonceStore(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewAdminNonceStore(context.Background(), db)
	if err != nil {
		t.Fatalf("second replica (index already present): %v", err)
	}
	ctx := context.Background()
	exp := time.Now().Add(4 * time.Minute)
	if fresh, err := a.ClaimAdminNonce(ctx, "02aa", "n1", exp); err != nil || !fresh {
		t.Fatalf("first claim = %v, %v; want fresh", fresh, err)
	}
	if fresh, err := b.ClaimAdminNonce(ctx, "02aa", "n1", exp); err != nil || fresh {
		t.Fatalf("replay on the other replica = %v, %v; want not fresh, no error", fresh, err)
	}
	if fresh, err := b.ClaimAdminNonce(ctx, "02bb", "n1", exp); err != nil || !fresh {
		t.Fatalf("same nonce, other identity = %v, %v; want fresh", fresh, err)
	}
}

func TestAdminNonceStore_HasATTLIndexOnExpiresAt(t *testing.T) {
	db := testmongo.DB(t, "mandala3_test_adminnonces_ttl")
	if _, err := NewAdminNonceStore(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	cur, err := db.Collection(AdminNoncesCollection).Indexes().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var specs []struct {
		Key                bson.D `bson:"key"`
		ExpireAfterSeconds *int32 `bson:"expireAfterSeconds"`
	}
	if err := cur.All(context.Background(), &specs); err != nil {
		t.Fatal(err)
	}
	for _, s := range specs {
		if len(s.Key) == 1 && s.Key[0].Key == "expiresAt" {
			if s.ExpireAfterSeconds == nil || *s.ExpireAfterSeconds != 0 {
				t.Fatalf("expiresAt index has expireAfterSeconds %v, want 0", s.ExpireAfterSeconds)
			}
			return
		}
	}
	t.Fatalf("no TTL index on expiresAt in %+v", specs)
}
