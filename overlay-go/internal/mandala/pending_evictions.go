package mandala

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// PendingEviction is one mandalaPendingEvictions row: a transaction Arcade called final-rejected or answered with a
// doubtful status, waiting for the eviction worker (wiring.EvictionWorker) to re-check it. Until Closure is set the
// worker only reads Arcade; once set, the decision is durable and the worker evicts exactly that closure (children
// first, the txid last), resuming it after any failure without asking Arcade again.
type PendingEviction struct {
	Txid          string    `bson:"txid"`
	FirstStatus   string    `bson:"firstStatus"`
	Source        string    `bson:"source"` // "callback" (/arc-ingest) or "broadcast" (the synchronous answer)
	FirstSeenAt   time.Time `bson:"firstSeenAt"`
	NextCheckAt   time.Time `bson:"nextCheckAt"`
	Attempts      int       `bson:"attempts,omitempty"`
	RejectedSince time.Time `bson:"rejectedSince,omitempty"` // first of the consecutive Rejected reads
	LastStatus    string    `bson:"lastStatus,omitempty"`
	LastError     string    `bson:"lastError,omitempty"`
	Closure       []string  `bson:"closure,omitempty"`
	DecidedAt     time.Time `bson:"decidedAt,omitempty"`
	Exhausted     bool      `bson:"exhausted,omitempty"` // gave up (too old, or aborted on evidence); never due again
}

// Decided reports whether the eviction decision (and its closure) is recorded.
func (p *PendingEviction) Decided() bool { return len(p.Closure) > 0 }

// EnqueuePendingEviction records txid for a re-check, due at now. A repeat keeps the existing entry (first-seen status
// and schedule win), except that an exhausted, undecided entry starts over: a new report deserves a new look.
func (s *Store) EnqueuePendingEviction(ctx context.Context, txid, status, source string, now time.Time) error {
	if _, err := s.pending.UpdateOne(ctx,
		bson.D{{Key: "txid", Value: txid}, {Key: "exhausted", Value: true}, {Key: "closure", Value: admNotExists()}},
		bson.D{
			{Key: "$set", Value: bson.D{{Key: "firstStatus", Value: status}, {Key: "source", Value: source},
				{Key: "firstSeenAt", Value: now}, {Key: "nextCheckAt", Value: now}}},
			{Key: "$unset", Value: bson.D{{Key: "exhausted", Value: ""}, {Key: "attempts", Value: ""},
				{Key: "rejectedSince", Value: ""}, {Key: "lastStatus", Value: ""}, {Key: "lastError", Value: ""}}},
		}); err != nil {
		return err
	}
	_, err := s.pending.UpdateOne(ctx, bson.D{{Key: "txid", Value: txid}},
		bson.D{{Key: "$setOnInsert", Value: PendingEviction{Txid: txid, FirstStatus: status, Source: source, FirstSeenAt: now, NextCheckAt: now}}},
		options.UpdateOne().SetUpsert(true))
	return err
}

// GetPendingEviction reads txid's entry, nil when there is none.
func (s *Store) GetPendingEviction(ctx context.Context, txid string) (*PendingEviction, error) {
	var p PendingEviction
	err := s.pending.FindOne(ctx, bson.D{{Key: "txid", Value: txid}}).Decode(&p)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// DuePendingEvictions lists up to limit entries due at now (not exhausted), earliest check first.
func (s *Store) DuePendingEvictions(ctx context.Context, now time.Time, limit int) ([]PendingEviction, error) {
	cur, err := s.pending.Find(ctx,
		bson.D{{Key: "nextCheckAt", Value: bson.D{{Key: "$lte", Value: now}}}, {Key: "exhausted", Value: bson.D{{Key: "$ne", Value: true}}}},
		options.Find().SetSort(bson.D{{Key: "nextCheckAt", Value: 1}}).SetLimit(int64(limit)))
	if err != nil {
		return nil, err
	}
	var out []PendingEviction
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// SavePendingEviction writes p whole (keyed by txid).
func (s *Store) SavePendingEviction(ctx context.Context, p PendingEviction) error {
	_, err := s.pending.ReplaceOne(ctx, bson.D{{Key: "txid", Value: p.Txid}}, p, options.Replace().SetUpsert(true))
	return err
}

// DeletePendingEviction removes txid's entry; a missing one is a no-op.
func (s *Store) DeletePendingEviction(ctx context.Context, txid string) error {
	_, err := s.pending.DeleteOne(ctx, bson.D{{Key: "txid", Value: txid}})
	return err
}

// SpendersByRestore lists, sorted and once each, the transactions whose admission record's restore snapshot spends an
// outpoint of txid (64 lowercase hex). The snapshot is taken before the engine marks anything and is never cleared, so
// it names spenders the engine's marks cannot: one whose marks an eviction already released, one that admitted no
// outputs (empty consumedBy), and one spending an output of txid that no topic admitted (a fee or change output).
// A refused record took no effect and is left out.
func (s *Store) SpendersByRestore(ctx context.Context, txid string) ([]string, error) {
	cur, err := s.admissions.Find(ctx,
		bson.D{
			{Key: "restore.spentOutpoints", Value: bson.D{{Key: "$regex", Value: "^" + regexp.QuoteMeta(txid) + `\.`}}},
			{Key: "refusedCode", Value: admNotExists()},
		},
		options.Find().SetProjection(bson.D{{Key: "txid", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var recs []struct {
		Txid string `bson:"txid"`
	}
	if err := cur.All(ctx, &recs); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		if !slices.Contains(out, r.Txid) {
			out = append(out, r.Txid)
		}
	}
	slices.Sort(out)
	return out, nil
}
