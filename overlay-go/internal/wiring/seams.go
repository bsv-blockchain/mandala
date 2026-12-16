package wiring

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/sirdeggen/mandala/overlay-go/internal/enginestore"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
)

var lowerTxid = regexp.MustCompile(`^[0-9a-f]{64}$`)

// spendCheckerFunc adapts a func to mandala.SpendChecker.
type spendCheckerFunc func(ctx context.Context, topic, txid string, vout uint32) (string, error)

func (f spendCheckerFunc) SpentBy(ctx context.Context, topic, txid string, vout uint32) (string, error) {
	return f(ctx, topic, txid, vout)
}

var _ mandala.SpendChecker = spendCheckerFunc(nil)

// spendChecker is the conflicting-spend guard's view (D-6), shared by every token topic: the engine says which
// transaction marked (topic, txid.vout) spent, and the admission record says whether that transaction was later
// evicted, in which case its spend was undone and the coin reads live. "" means live or absent.
func spendChecker(es *enginestore.Store, store *mandala.Store) mandala.SpendChecker {
	return spendCheckerFunc(func(ctx context.Context, topic, txid string, vout uint32) (string, error) {
		spendTxid, err := es.SpendStateOf(ctx, topic, txid, vout)
		if err != nil {
			return "", fmt.Errorf("wiring: spend state of %s.%d on %s: %w", txid, vout, topic, err)
		}
		if spendTxid == "" {
			return "", nil
		}
		rec, err := store.GetAdmission(ctx, spendTxid)
		if err != nil {
			return "", fmt.Errorf("wiring: admission record of %s: %w", spendTxid, err)
		}
		if rec != nil && rec.EvictedAt != "" {
			return "", nil
		}
		return spendTxid, nil
	})
}

// appliedAdmissionProof is the engine's own durable proof of admission, per topic: every topic with an applied record
// for txid, mapped to the output indexes it holds for it (ascending, spent included; [] when none). A non-txid has
// nothing applied. /submit's known-verdict rule (D-8) and GET /admin/admission/:txid read it.
func appliedAdmissionProof(es *enginestore.Store) func(ctx context.Context, txid string) (map[string][]uint32, error) {
	return func(ctx context.Context, txid string) (map[string][]uint32, error) {
		proof := map[string][]uint32{}
		if !lowerTxid.MatchString(txid) {
			return proof, nil
		}
		topics, err := es.AppliedTopics(ctx, txid)
		if err != nil {
			return nil, fmt.Errorf("wiring: applied topics of %s: %w", txid, err)
		}
		for _, topic := range topics {
			outs, err := es.AdmittedOutputIndexes(ctx, topic, txid)
			if err != nil {
				return nil, fmt.Errorf("wiring: admitted outputs of %s on %s: %w", txid, topic, err)
			}
			proof[topic] = outs
		}
		return proof, nil
	}
}

// prepareSubmitCompensation snapshots, before Submit, every input the transaction spends (the restore snapshot the
// admission record keeps, D-7) and returns the compensation /submit runs only on a broadcast failure: the pinned engine
// marks inputs spent before it broadcasts and never unwinds. An applied record on any topic, named by this submit or
// not, means an earlier submit of this transaction already broadcast it (the engine writes applied records only after
// a successful broadcast), so nothing is undone; a fault reading the applied topics undoes nothing either. Otherwise
// the transaction's spends are unmarked (every topic) and the owner rows of coins that are live again come back from
// the journal.
//
// fence is the writer's tenure check (nil: always holds), made before each write. Once it fails the old writer writes
// nothing more of the compensation: it records a hand-off in owed (keyed by the spend txid, idempotent, on a
// short detached ctx) and returns ErrCompensationHandedOff; the next writer runs the compensation when it begins
// (repairOwedCompensations). With owed nil the compensation is simply abandoned with the error.
func prepareSubmitCompensation(es *enginestore.Store, store *mandala.Store, owed *mongo.Collection) func(ctx context.Context, beef []byte, topics []string) (func(context.Context, func() bool) error, *mandala.RestoreSnapshot, error) {
	return func(ctx context.Context, beefBytes []byte, topics []string) (func(context.Context, func() bool) error, *mandala.RestoreSnapshot, error) {
		_, tx, id, err := transaction.ParseBeef(beefBytes)
		if err != nil || tx == nil {
			// Engine.Submit parses the same bytes first and refuses them before marking anything.
			return nil, nil, nil
		}
		if id == nil {
			id = tx.TxID()
		}
		spendTxid := id.String()
		spent := make([]string, 0, len(tx.Inputs))
		for _, in := range tx.Inputs {
			if in.SourceTXID == nil {
				continue
			}
			spent = append(spent, fmt.Sprintf("%s.%d", in.SourceTXID.String(), in.SourceTxOutIndex))
		}
		restore := &mandala.RestoreSnapshot{SpentOutpoints: spent}
		named := strings.Join(topics, ",")
		return func(ctx context.Context, fence func() bool) error {
			if fence == nil {
				fence = func() bool { return true }
			}
			err := compensateSpend(ctx, es, store, spendTxid, spent, named, fence)
			if !errors.Is(err, errFenceLost) {
				return err
			}
			if owed == nil {
				return fmt.Errorf("%w (no hand-off store): %s", ErrCompensationHandedOff, spendTxid)
			}
			hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), owedCompensationTimeout)
			defer cancel()
			if _, err := owed.UpdateOne(hctx, bson.D{{Key: "_id", Value: spendTxid}},
				bson.D{{Key: "$set", Value: bson.D{{Key: "spent", Value: spent}, {Key: "named", Value: named}}}},
				options.UpdateOne().SetUpsert(true)); err != nil {
				return fmt.Errorf("wiring: handing the compensation of %s to the next writer failed (its inputs stay marked; repair by hand): %w", spendTxid, err)
			}
			return fmt.Errorf("%w: %s", ErrCompensationHandedOff, spendTxid)
		}, restore, nil
	}
}

// OwedCompensationsCollection holds the compensations a writer could not finish because its tenure ended
// (prepareSubmitCompensation); the next writer runs them when it begins.
const OwedCompensationsCollection = "mandalaOwedCompensations"

// owedCompensationTimeout bounds the hand-off write of a writer whose tenure ended.
const owedCompensationTimeout = 5 * time.Second

// ErrCompensationHandedOff: the writer's tenure ended before its compensation could run; the next writer runs it.
var ErrCompensationHandedOff = errors.New("wiring: tenure ended; compensation handed to the next writer")

var errFenceLost = errors.New("fence lost")

// compensateSpend is the compensation's body (prepareSubmitCompensation), checking fence before each write.
func compensateSpend(ctx context.Context, es *enginestore.Store, store *mandala.Store, spendTxid string, spent []string, named string, fence func() bool) error {
	// Any applied topic, named by this submit or not: UnmarkSpentBySpendTxid filters on spendTxid alone,
	// so it would also unmark the spends of a topic an earlier submit committed.
	applied, err := es.AppliedTopics(ctx, spendTxid)
	if err != nil {
		return fmt.Errorf("wiring: applied topics of %s: %w", spendTxid, err)
	}
	if len(applied) > 0 {
		log.Printf("wiring: skipping compensation: %s is already applied on %s (resubmit naming %s)",
			spendTxid, strings.Join(applied, ","), named)
		return nil
	}
	if !fence() {
		return errFenceLost
	}
	if _, err := es.UnmarkSpentBySpendTxid(ctx, spendTxid); err != nil {
		return fmt.Errorf("wiring: unmark spends of %s: %w", spendTxid, err)
	}
	if !fence() {
		return errFenceLost
	}
	if _, err := restoreLiveInputs(ctx, es, store, spent); err != nil {
		return fmt.Errorf("wiring: restore inputs spent by %s: %w", spendTxid, err)
	}
	if !fence() {
		return errFenceLost
	}
	// tm_mandala_kyc claims the registry before the broadcast: a registry deploy that never got out releases it (a
	// no-op unless <txid>_0 holds the claim).
	if err := store.ReleaseKYCRegistryClaim(ctx, spendTxid+"_0"); err != nil {
		return fmt.Errorf("wiring: release the registry claim of %s: %w", spendTxid, err)
	}
	return nil
}

// repairOwedCompensations runs, at the start of a tenure and before anything is admitted, every compensation an
// earlier writer handed off (prepareSubmitCompensation), and deletes each hand-off once it ran. The fence is ctx (the
// tenure's): a tenure that ends midway leaves the rest for the next one.
func repairOwedCompensations(ctx context.Context, es *enginestore.Store, store *mandala.Store, owed *mongo.Collection, logf func(string, ...any)) error {
	cur, err := owed.Find(ctx, bson.D{})
	if err != nil {
		return fmt.Errorf("wiring: owed compensations: %w", err)
	}
	var docs []struct {
		ID    string   `bson:"_id"`
		Spent []string `bson:"spent"`
		Named string   `bson:"named"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return fmt.Errorf("wiring: owed compensations: %w", err)
	}
	fence := func() bool { return ctx.Err() == nil }
	for _, d := range docs {
		if err := compensateSpend(ctx, es, store, d.ID, d.Spent, d.Named, fence); err != nil {
			return fmt.Errorf("wiring: owed compensation of %s: %w", d.ID, err)
		}
		if _, err := owed.DeleteOne(ctx, bson.D{{Key: "_id", Value: d.ID}}); err != nil {
			return fmt.Errorf("wiring: owed compensation of %s ran, clearing it failed: %w", d.ID, err)
		}
		logf("wiring: ran the compensation of %s an earlier writer handed off", d.ID)
	}
	return nil
}

// journalTokenIDs is the boot union's second source (TT §6.2.1): every token whose topic appears in the owner journal,
// which covers a token whose tm_mandala record write failed after its token topic admitted outputs. KYC and malformed
// topics are filtered out.
func journalTokenIDs(store *mandala.Store) TokenIDSource {
	return func(ctx context.Context) ([]string, error) {
		topics, err := store.DistinctOwnerTopics(ctx)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(topics))
		for _, topic := range topics {
			if id, ok := mandala.TokenIDOfTopic(topic); ok {
				ids = append(ids, id)
			}
		}
		return ids, nil
	}
}
