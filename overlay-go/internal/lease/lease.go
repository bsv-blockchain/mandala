// Package lease is the writer lease of a multi-replica overlay: one Mongo document that names the one replica allowed
// to admit submits and run maintenance. It assumes a standalone Mongo (no transactions, no change streams): every
// change is one atomic conditional update of that document.
//
// Expiry is judged on Mongo's clock alone ($$NOW in the update), so replicas never compare wall clocks with each other.
// A holder bounds its own tenure with its local monotonic clock, measured from before it sent the renewal that granted
// it (wiring.Replica); that bound is the fencing side of the lease, and this package only stores the grant.
package lease

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Collection holds the one lease document.
const Collection = "mandalaWriterLease"

// docID is the lease document's _id.
const docID = "writer"

// Store reads and writes the lease document.
type Store struct {
	c   *mongo.Collection
	ttl time.Duration
}

// New returns the lease store on db; every grant lasts ttl on Mongo's clock (ttl must be at least a millisecond).
func New(db *mongo.Database, ttl time.Duration) (*Store, error) {
	if ttl < time.Millisecond {
		return nil, fmt.Errorf("lease: ttl %s is below a millisecond", ttl)
	}
	return &Store{c: db.Collection(Collection), ttl: ttl}, nil
}

// Grant is a successful Acquire: the epoch the caller now holds and, for a new epoch, whom it replaced and whether that
// holder released the lease (PrevHolder "" = the document did not exist). A renewal returns the caller's epoch.
type Grant struct {
	Epoch        int64
	PrevHolder   string
	PrevReleased bool
}

// State is the lease document as Read sees it. Live is expiresAt > $$NOW on the server.
type State struct {
	Holder   string
	Epoch    int64
	Live     bool
	Released bool
	Pending  []string
}

type grantDoc struct {
	Epoch        int64  `bson:"epoch"`
	PrevHolder   string `bson:"prevHolder"`
	PrevReleased bool   `bson:"prevReleased"`
}

// Acquire grants holder the lease, or renews it, in one atomic update:
//   - a renewal: holder already holds epoch, the lease is live and not released. The epoch is kept, the expiry moves
//     to $$NOW + ttl, and pending (unless nil) replaces the published pending set;
//   - a takeover: the lease is expired or released (or the document does not exist). The epoch becomes the old one + 1
//     and the grant reports the previous holder; the published pending set is left as it was.
//
// Anything else (a live lease of another holder, or of another epoch of the same holder) is refused: ok false, no
// error. Mongo refuses $expr in an upsert's filter, so the document is first created empty (no holder, expired) if it
// does not exist; a takeover of that empty document reports PrevHolder "".
func (s *Store) Acquire(ctx context.Context, holder string, epoch int64, pending []string) (Grant, bool, error) {
	if _, err := s.c.InsertOne(ctx, bson.D{{Key: "_id", Value: docID}, {Key: "holder", Value: ""}, {Key: "epoch", Value: int64(0)},
		{Key: "expiresAt", Value: time.Unix(0, 0)}, {Key: "pending", Value: bson.A{}}}); err != nil && !mongo.IsDuplicateKeyError(err) {
		return Grant{}, false, fmt.Errorf("lease: acquire: %w", err)
	}
	live := bson.D{{Key: "$gt", Value: bson.A{"$expiresAt", "$$NOW"}}}
	notReleased := bson.D{{Key: "$ne", Value: bson.A{"$released", true}}}
	renewal := bson.D{{Key: "$and", Value: bson.A{
		bson.D{{Key: "$eq", Value: bson.A{"$holder", holder}}},
		bson.D{{Key: "$eq", Value: bson.A{"$epoch", epoch}}},
		live,
		notReleased,
	}}}
	var pendingExpr any = "$pending"
	if pending != nil {
		pendingExpr = bson.D{{Key: "$cond", Value: bson.A{renewal, bson.D{{Key: "$literal", Value: pending}}, "$pending"}}}
	}
	filter := bson.D{
		{Key: "_id", Value: docID},
		{Key: "$or", Value: bson.A{
			bson.D{{Key: "holder", Value: holder}, {Key: "epoch", Value: epoch}},
			bson.D{{Key: "$expr", Value: bson.D{{Key: "$lte", Value: bson.A{"$expiresAt", "$$NOW"}}}}},
			bson.D{{Key: "released", Value: true}},
		}},
	}
	// One $set stage: every expression reads the document as it was before the stage.
	update := mongo.Pipeline{{{Key: "$set", Value: bson.D{
		{Key: "prevHolder", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$holder", ""}}}},
		{Key: "prevReleased", Value: bson.D{{Key: "$eq", Value: bson.A{"$released", true}}}},
		{Key: "epoch", Value: bson.D{{Key: "$cond", Value: bson.A{renewal, "$epoch",
			bson.D{{Key: "$add", Value: bson.A{bson.D{{Key: "$ifNull", Value: bson.A{"$epoch", int64(0)}}}, int64(1)}}}}}}},
		{Key: "holder", Value: holder},
		{Key: "released", Value: false},
		{Key: "expiresAt", Value: bson.D{{Key: "$add", Value: bson.A{"$$NOW", s.ttl.Milliseconds()}}}},
		{Key: "pending", Value: pendingExpr},
	}}}}
	var doc grantDoc
	err := s.c.FindOneAndUpdate(ctx, filter, update,
		options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&doc)
	switch {
	case errors.Is(err, mongo.ErrNoDocuments):
		return Grant{}, false, nil
	case err != nil:
		return Grant{}, false, fmt.Errorf("lease: acquire: %w", err)
	}
	g := Grant{Epoch: doc.Epoch}
	if doc.Epoch != epoch {
		g.PrevHolder, g.PrevReleased = doc.PrevHolder, doc.PrevReleased
	}
	return g, true, nil
}

// Publish replaces the published pending set, only while holder holds epoch (otherwise it is a no-op).
func (s *Store) Publish(ctx context.Context, holder string, epoch int64, pending []string) error {
	if pending == nil {
		pending = []string{}
	}
	_, err := s.c.UpdateOne(ctx, bson.D{{Key: "_id", Value: docID}, {Key: "holder", Value: holder}, {Key: "epoch", Value: epoch}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "pending", Value: pending}}}})
	if err != nil {
		return fmt.Errorf("lease: publish: %w", err)
	}
	return nil
}

// Release gives the lease up at once (expiresAt = $$NOW, released), only while holder holds epoch. The next Acquire
// is granted without waiting and is told the lease was released.
func (s *Store) Release(ctx context.Context, holder string, epoch int64) error {
	_, err := s.c.UpdateOne(ctx, bson.D{{Key: "_id", Value: docID}, {Key: "holder", Value: holder}, {Key: "epoch", Value: epoch}},
		mongo.Pipeline{{{Key: "$set", Value: bson.D{{Key: "released", Value: true}, {Key: "expiresAt", Value: "$$NOW"}}}}})
	if err != nil {
		return fmt.Errorf("lease: release: %w", err)
	}
	return nil
}

// Read returns the lease document (found false when there is none), with Live judged on the server's clock.
func (s *Store) Read(ctx context.Context) (State, bool, error) {
	cur, err := s.c.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: bson.D{{Key: "_id", Value: docID}}}},
		{{Key: "$project", Value: bson.D{
			{Key: "holder", Value: 1}, {Key: "epoch", Value: 1}, {Key: "pending", Value: 1},
			{Key: "released", Value: bson.D{{Key: "$eq", Value: bson.A{"$released", true}}}},
			{Key: "live", Value: bson.D{{Key: "$gt", Value: bson.A{"$expiresAt", "$$NOW"}}}},
		}}},
	})
	if err != nil {
		return State{}, false, fmt.Errorf("lease: read: %w", err)
	}
	defer func() { _ = cur.Close(ctx) }()
	if !cur.Next(ctx) {
		if err := cur.Err(); err != nil {
			return State{}, false, fmt.Errorf("lease: read: %w", err)
		}
		return State{}, false, nil
	}
	var doc struct {
		Holder   string   `bson:"holder"`
		Epoch    int64    `bson:"epoch"`
		Pending  []string `bson:"pending"`
		Released bool     `bson:"released"`
		Live     bool     `bson:"live"`
	}
	if err := cur.Decode(&doc); err != nil {
		return State{}, false, fmt.Errorf("lease: read: %w", err)
	}
	return State{Holder: doc.Holder, Epoch: doc.Epoch, Live: doc.Live, Released: doc.Released, Pending: doc.Pending}, true, nil
}

