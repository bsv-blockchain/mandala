package wiring

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// AdminNoncesCollection holds one document per accepted signed admin request (S4 replay guard).
const AdminNoncesCollection = "adminRequestNonces"

// AdminNonceStore is httpapi.AdminNonceStore on Mongo: the unique _id makes a claim atomic across every replica on
// the same database, and the TTL index on expiresAt drops claims once their timestamp can no longer pass the window.
type AdminNonceStore struct {
	coll *mongo.Collection
}

// NewAdminNonceStore creates the TTL index (idempotent; a failure aborts boot like the other stores' indexes).
func NewAdminNonceStore(ctx context.Context, db *mongo.Database) (*AdminNonceStore, error) {
	coll := db.Collection(AdminNoncesCollection)
	_, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "expiresAt", Value: 1}},
		Options: options.Index().SetExpireAfterSeconds(0),
	})
	if err != nil {
		return nil, fmt.Errorf("wiring: index creation failed on %s: %w", AdminNoncesCollection, err)
	}
	return &AdminNonceStore{coll: coll}, nil
}

// ClaimAdminNonce inserts {_id: identity:nonce, expiresAt}. A duplicate key is a replay (fresh false, no error).
func (s *AdminNonceStore) ClaimAdminNonce(ctx context.Context, identity, nonce string, expiresAt time.Time) (bool, error) {
	_, err := s.coll.InsertOne(ctx, bson.D{{Key: "_id", Value: identity + ":" + nonce}, {Key: "expiresAt", Value: expiresAt}})
	if mongo.IsDuplicateKeyError(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
