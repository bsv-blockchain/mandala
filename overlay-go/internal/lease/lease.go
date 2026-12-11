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
	c       *mongo.Collection
	ttl     time.Duration
	reclaim time.Duration
}

// New returns the lease store on db; every grant lasts ttl on Mongo's clock (ttl must be at least a millisecond).
// reclaim is how long after its last renewal a lease may be taken by another process of the same holder name (a
// restart of a replica with a stable OVERLAY_INSTANCE_ID): the holder's own tenure ends that long after its last
// renewal at the latest, so 0 < reclaim <= ttl.
func New(db *mongo.Database, ttl, reclaim time.Duration) (*Store, error) {
	if ttl < time.Millisecond {
		return nil, fmt.Errorf("lease: ttl %s is below a millisecond", ttl)
	}
	if reclaim <= 0 || reclaim > ttl {
		return nil, fmt.Errorf("lease: reclaim span %s is not in (0, ttl %s]", reclaim, ttl)
	}
	return &Store{c: db.Collection(Collection), ttl: ttl, reclaim: reclaim}, nil
}

// Holder names one process: Name is the replica's instance id (stable across restarts), Nonce is random per process.
// A renewal needs both; a process of the same Name with another Nonce is a restart of that replica.
type Holder struct {
	Name  string
	Nonce string
}

// Grant is a successful Acquire: the epoch the caller now holds and, for a new epoch, whom it replaced and whether that
// holder released the lease (PrevHolder "" = the document had no holder). A renewal returns the caller's epoch only.
type Grant struct {
	Epoch        int64
	PrevHolder   string
	PrevNonce    string
	PrevReleased bool
}

// State is the lease document as Read sees it. Live is expiresAt > $$NOW on the server. PendingEpoch is the epoch
// whose holder published Pending (0 = never published); the Prev fields are those of the last takeover.
type State struct {
	Holder       string
	Nonce        string
	Epoch        int64
	Live         bool
	Released     bool
	Pending      []string
	PendingEpoch int64
	PrevHolder   string
	PrevNonce    string
	PrevReleased bool
}

type leaseDoc struct {
	Holder       string   `bson:"holder"`
	Nonce        string   `bson:"nonce"`
	Epoch        int64    `bson:"epoch"`
	Pending      []string `bson:"pending"`
	PendingEpoch int64    `bson:"pendingEpoch"`
	Released     bool     `bson:"released"`
	Live         bool     `bson:"live"`
	PrevHolder   string   `bson:"prevHolder"`
	PrevNonce    string   `bson:"prevNonce"`
	PrevReleased bool     `bson:"prevReleased"`
}

func lit(v any) bson.D { return bson.D{{Key: "$literal", Value: v}} }

// Acquire grants h the lease, or renews it, in one atomic update:
//   - a renewal: h (name and nonce) already holds epoch, the lease is live and not released. The epoch is kept, the
//     expiry moves to $$NOW + ttl, and pending (unless nil) replaces the published pending set for this epoch;
//   - a takeover: the lease is expired or released, or held by another process of h's name that has not renewed for
//     the reclaim span (or the document has no holder). The epoch becomes the old one + 1 and the grant reports the
//     previous holder; the published pending set is left as it was (still marked with the old epoch).
//
// Anything else (a live lease of another holder, or of another epoch or nonce of the same name) is refused: ok false,
// no error. Mongo refuses $expr in an upsert's filter, so the document is first created empty (no holder, expired) if
// it does not exist. Every caller value is a $literal: a name such as "$HOSTNAME" is never read as a field path.
func (s *Store) Acquire(ctx context.Context, h Holder, epoch int64, pending []string) (Grant, bool, error) {
	if _, err := s.c.InsertOne(ctx, bson.D{{Key: "_id", Value: docID}, {Key: "holder", Value: ""}, {Key: "epoch", Value: int64(0)},
		{Key: "expiresAt", Value: time.Unix(0, 0)}, {Key: "pending", Value: bson.A{}}}); err != nil && !mongo.IsDuplicateKeyError(err) {
		return Grant{}, false, fmt.Errorf("lease: acquire: %w", err)
	}
	live := bson.D{{Key: "$gt", Value: bson.A{"$expiresAt", "$$NOW"}}}
	notReleased := bson.D{{Key: "$ne", Value: bson.A{"$released", true}}}
	renewal := bson.D{{Key: "$and", Value: bson.A{
		bson.D{{Key: "$eq", Value: bson.A{"$holder", lit(h.Name)}}},
		bson.D{{Key: "$eq", Value: bson.A{"$nonce", lit(h.Nonce)}}},
		bson.D{{Key: "$eq", Value: bson.A{"$epoch", epoch}}},
		live,
		notReleased,
	}}}
	var pendingExpr, pendingEpochExpr any = "$pending", "$pendingEpoch"
	if pending != nil {
		pendingExpr = bson.D{{Key: "$cond", Value: bson.A{renewal, lit(pending), "$pending"}}}
		pendingEpochExpr = bson.D{{Key: "$cond", Value: bson.A{renewal, epoch, "$pendingEpoch"}}}
	}
	filter := bson.D{
		{Key: "_id", Value: docID},
		{Key: "$or", Value: bson.A{
			bson.D{{Key: "holder", Value: h.Name}, {Key: "nonce", Value: h.Nonce}, {Key: "epoch", Value: epoch}},
			bson.D{{Key: "$expr", Value: bson.D{{Key: "$lte", Value: bson.A{"$expiresAt", "$$NOW"}}}}},
			bson.D{{Key: "released", Value: true}},
			bson.D{{Key: "holder", Value: h.Name}, {Key: "$expr", Value: bson.D{{Key: "$lte", Value: bson.A{
				bson.D{{Key: "$add", Value: bson.A{"$renewedAt", s.reclaim.Milliseconds()}}}, "$$NOW"}}}}},
		}},
	}
	// One $set stage: every expression reads the document as it was before the stage.
	update := mongo.Pipeline{{{Key: "$set", Value: bson.D{
		{Key: "prevHolder", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$holder", ""}}}},
		{Key: "prevNonce", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$nonce", ""}}}},
		{Key: "prevReleased", Value: bson.D{{Key: "$eq", Value: bson.A{"$released", true}}}},
		{Key: "epoch", Value: bson.D{{Key: "$cond", Value: bson.A{renewal, "$epoch",
			bson.D{{Key: "$add", Value: bson.A{bson.D{{Key: "$ifNull", Value: bson.A{"$epoch", int64(0)}}}, int64(1)}}}}}}},
		{Key: "holder", Value: lit(h.Name)},
		{Key: "nonce", Value: lit(h.Nonce)},
		{Key: "released", Value: false},
		{Key: "renewedAt", Value: "$$NOW"},
		{Key: "expiresAt", Value: bson.D{{Key: "$add", Value: bson.A{"$$NOW", s.ttl.Milliseconds()}}}},
		{Key: "pending", Value: pendingExpr},
		{Key: "pendingEpoch", Value: pendingEpochExpr},
	}}}}
	var doc leaseDoc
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
		g.PrevHolder, g.PrevNonce, g.PrevReleased = doc.PrevHolder, doc.PrevNonce, doc.PrevReleased
	}
	return g, true, nil
}

// Publish replaces the published pending set and marks it as epoch's, only while h holds epoch (otherwise a no-op).
func (s *Store) Publish(ctx context.Context, h Holder, epoch int64, pending []string) error {
	if pending == nil {
		pending = []string{}
	}
	_, err := s.c.UpdateOne(ctx, s.held(h, epoch),
		bson.D{{Key: "$set", Value: bson.D{{Key: "pending", Value: pending}, {Key: "pendingEpoch", Value: epoch}}}})
	if err != nil {
		return fmt.Errorf("lease: publish: %w", err)
	}
	return nil
}

// Release gives the lease up at once (expiresAt = $$NOW), only while h holds epoch. clean says the holder owes
// nothing: it served any takeover delay it owed and every write it admitted has ended. A clean release lets the next
// holder write without waiting; an unclean one frees the lease but leaves it marked not released, so the next holder
// waits the takeover delay.
func (s *Store) Release(ctx context.Context, h Holder, epoch int64, clean bool) error {
	_, err := s.c.UpdateOne(ctx, s.held(h, epoch),
		mongo.Pipeline{{{Key: "$set", Value: bson.D{{Key: "released", Value: clean}, {Key: "expiresAt", Value: "$$NOW"}}}}})
	if err != nil {
		return fmt.Errorf("lease: release: %w", err)
	}
	return nil
}

func (s *Store) held(h Holder, epoch int64) bson.D {
	return bson.D{{Key: "_id", Value: docID}, {Key: "holder", Value: h.Name}, {Key: "nonce", Value: h.Nonce}, {Key: "epoch", Value: epoch}}
}

// Read returns the lease document (found false when there is none), with Live judged on the server's clock.
func (s *Store) Read(ctx context.Context) (State, bool, error) {
	cur, err := s.c.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: bson.D{{Key: "_id", Value: docID}}}},
		{{Key: "$project", Value: bson.D{
			{Key: "holder", Value: 1}, {Key: "nonce", Value: 1}, {Key: "epoch", Value: 1}, {Key: "pending", Value: 1},
			{Key: "pendingEpoch", Value: 1}, {Key: "prevHolder", Value: 1}, {Key: "prevNonce", Value: 1}, {Key: "prevReleased", Value: 1},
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
	var doc leaseDoc
	if err := cur.Decode(&doc); err != nil {
		return State{}, false, fmt.Errorf("lease: read: %w", err)
	}
	return State{Holder: doc.Holder, Nonce: doc.Nonce, Epoch: doc.Epoch, Live: doc.Live, Released: doc.Released, Pending: doc.Pending,
		PendingEpoch: doc.PendingEpoch, PrevHolder: doc.PrevHolder, PrevNonce: doc.PrevNonce, PrevReleased: doc.PrevReleased}, true, nil
}
