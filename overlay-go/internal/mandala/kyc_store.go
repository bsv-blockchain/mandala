package mandala

import (
	"context"
	"errors"
	"log"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The identity registry's state (Q2/mandala-registry/RegistryStorage.ts): one mandalaRegistry row
// per identity plus the meta doc {_id: "registryTokenId", tokenId, createdAt} naming the claimed
// registry token, and its own counter "registryAdmitSeq".
const (
	kycMetaID     = "registryTokenId"
	kycAdmitSeqID = "registryAdmitSeq"
)

// kycIdentityRows: only identity rows carry an identityKey; the meta doc never counts as a member.
var kycIdentityRows = bson.D{{Key: "identityKey", Value: bson.D{{Key: "$exists", Value: true}}}}

// kycRows is the Store handle NewStore opened on KYCRegistryCollection (Task 9's field kyc).
func (s *Store) kycRows() *mongo.Collection { return s.kyc }

var _ KYCClaims = (*Store)(nil)

// KYCRegistryTokenID is the claimed registry token, or claimed=false before the first deploy.
func (s *Store) KYCRegistryTokenID(ctx context.Context) (string, bool, error) {
	var meta struct {
		TokenID string `bson:"tokenId"`
	}
	err := s.kycRows().FindOne(ctx, bson.D{{Key: "_id", Value: kycMetaID}}).Decode(&meta)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if meta.TokenID == "" {
		return "", false, nil
	}
	return meta.TokenID, true, nil
}

// ClaimKYCRegistryTokenID: first writer wins; true only to the call that created the claim.
func (s *Store) ClaimKYCRegistryTokenID(ctx context.Context, tokenID string) (bool, error) {
	res, err := s.kycRows().UpdateOne(ctx,
		bson.D{{Key: "_id", Value: kycMetaID}},
		bson.D{{Key: "$setOnInsert", Value: bson.D{{Key: "tokenId", Value: tokenID}, {Key: "createdAt", Value: time.Now().UTC()}}}},
		options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		return false, nil // a concurrent claim created it first
	}
	if err != nil {
		return false, err
	}
	return res.UpsertedCount == 1, nil
}

// ClaimKYCRegistry claims the registry for tokenID unless a token already holds the claim (first
// writer wins, atomically) and returns the claim as it stands: its token and when it was claimed.
// tm_mandala_kyc calls it at admission, so two concurrent registry deploys cannot both pass.
func (s *Store) ClaimKYCRegistry(ctx context.Context, tokenID string) (string, time.Time, error) {
	// The claimant re-claiming (its deploy resubmitted) refreshes the claim, so a rival's takeover,
	// which needs a claim older than the cutoff, cannot fire while that resubmit is in flight.
	if _, err := s.kycRows().UpdateOne(ctx, bson.D{{Key: "_id", Value: kycMetaID}, {Key: "tokenId", Value: tokenID}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "createdAt", Value: time.Now().UTC()}}}}); err != nil {
		return "", time.Time{}, err
	}
	if _, err := s.ClaimKYCRegistryTokenID(ctx, tokenID); err != nil {
		return "", time.Time{}, err
	}
	var meta struct {
		TokenID   string    `bson:"tokenId"`
		CreatedAt time.Time `bson:"createdAt"`
	}
	if err := s.kycRows().FindOne(ctx, bson.D{{Key: "_id", Value: kycMetaID}}).Decode(&meta); err != nil {
		return "", time.Time{}, err // ErrNoDocuments: released between the two calls; the caller retries
	}
	return meta.TokenID, meta.CreatedAt, nil
}

// TakeOverKYCRegistryClaim moves the claim from `from` to `to` only while `from` holds it and
// claimed it before cutoff; true to the one call that moved it.
func (s *Store) TakeOverKYCRegistryClaim(ctx context.Context, from, to string, cutoff time.Time) (bool, error) {
	res, err := s.kycRows().UpdateOne(ctx,
		bson.D{{Key: "_id", Value: kycMetaID}, {Key: "tokenId", Value: from}, {Key: "createdAt", Value: bson.D{{Key: "$lt", Value: cutoff}}}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "tokenId", Value: to}, {Key: "createdAt", Value: time.Now().UTC()}}}})
	if err != nil {
		return false, err
	}
	return res.ModifiedCount == 1, nil
}

// ReleaseKYCRegistryClaim drops the claim only when tokenID holds it (the eviction of its deploy).
func (s *Store) ReleaseKYCRegistryClaim(ctx context.Context, tokenID string) error {
	_, err := s.kycRows().DeleteOne(ctx, bson.D{{Key: "_id", Value: kycMetaID}, {Key: "tokenId", Value: tokenID}})
	return err
}

// RetireKYCRegistry retires the registry when tokenID holds the claim (the eviction of its deploy):
// every identity row goes, since only the claimed chain ever folds one, and then the claim is
// released, so the membership gate reads no registry. Rows first, so a retry after a failed release
// converges. Another token's call (a non-registry deploy) changes nothing.
func (s *Store) RetireKYCRegistry(ctx context.Context, tokenID string) error {
	claimed, ok, err := s.KYCRegistryTokenID(ctx)
	if err != nil || !ok || claimed != tokenID {
		return err
	}
	if _, err := s.kycRows().DeleteMany(ctx, kycIdentityRows); err != nil {
		return err
	}
	return s.ReleaseKYCRegistryClaim(ctx, tokenID)
}

// kycPrior is what one registry action replaced on an identity's row; the row keeps a stack of them
// (field "prior") so RevertKYCByTxid can undo an evicted action.
type kycPrior struct {
	Status      string `bson:"status"`
	Txid        string `bson:"txid"`
	OutputIndex uint32 `bson:"outputIndex"`
	AdmitSeq    int64  `bson:"admitSeq"`
}

// ApplyKYC folds one registry action into the identity's row, pushing what it replaces onto the
// row's prior stack in the same pipeline update, so the stack is built from the row the write
// changes. A new row carries prior: []; a row folded before the stack existed has no prior field and
// is marked priorUnknown on its next action (RevertKYCByTxid never deletes below that). A row that
// already carries this very outpoint is left as it is, so a replayed notification keeps its admitSeq.
func (s *Store) ApplyKYC(ctx context.Context, identityKey, status, txid string, vout uint32) error {
	var current kycPrior
	err := s.kycRows().FindOne(ctx, bson.D{{Key: "identityKey", Value: identityKey}},
		options.FindOne().SetProjection(bson.D{{Key: "txid", Value: 1}, {Key: "outputIndex", Value: 1}})).Decode(&current)
	switch {
	case err == nil:
		if current.Txid == txid && current.OutputIndex == vout {
			return nil
		}
	case !errors.Is(err, mongo.ErrNoDocuments):
		return err
	}
	// Task 9's counter: monotonic and persisted, so rows folded after a restart sort above older ones.
	seq, err := s.nextSeq(ctx, kycAdmitSeqID)
	if err != nil {
		return err
	}
	cond := func(ifExpr, then, otherwise any) bson.D {
		return bson.D{{Key: "$cond", Value: bson.A{ifExpr, then, otherwise}}}
	}
	lit := func(v any) bson.D { return bson.D{{Key: "$literal", Value: v}} }
	same := bson.D{{Key: "$and", Value: bson.A{ // a concurrent replay of this outpoint won the race
		bson.D{{Key: "$eq", Value: bson.A{"$txid", lit(txid)}}},
		bson.D{{Key: "$eq", Value: bson.A{"$outputIndex", lit(vout)}}},
	}}}
	exists := bson.D{{Key: "$ne", Value: bson.A{bson.D{{Key: "$type", Value: "$txid"}}, "missing"}}}
	noStack := bson.D{{Key: "$not", Value: bson.A{bson.D{{Key: "$isArray", Value: "$prior"}}}}}
	entry := bson.D{{Key: "status", Value: "$status"}, {Key: "txid", Value: "$txid"}, {Key: "outputIndex", Value: "$outputIndex"}, {Key: "admitSeq", Value: "$admitSeq"}}
	pushed := bson.D{{Key: "$concatArrays", Value: bson.A{bson.D{{Key: "$ifNull", Value: bson.A{"$prior", bson.A{}}}}, bson.A{entry}}}}
	update := mongo.Pipeline{{{Key: "$set", Value: bson.D{
		{Key: "status", Value: cond(same, "$status", lit(status))},
		{Key: "txid", Value: cond(same, "$txid", lit(txid))},
		{Key: "outputIndex", Value: cond(same, "$outputIndex", lit(vout))},
		{Key: "admitSeq", Value: cond(same, "$admitSeq", lit(seq))},
		{Key: "createdAt", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$createdAt", lit(time.Now().UTC())}}}},
		{Key: "prior", Value: cond(same, "$prior", cond(exists, pushed, bson.A{}))},
		{Key: "priorUnknown", Value: cond(bson.D{{Key: "$and", Value: bson.A{bson.D{{Key: "$not", Value: bson.A{same}}}, exists, noStack}}}, true, "$priorUnknown")},
	}}}}
	filter := bson.D{{Key: "identityKey", Value: identityKey}}
	_, err = s.kycRows().UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		// a concurrent first action for this identity inserted the row: the same pipeline now stacks it
		_, err = s.kycRows().UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(true))
	}
	return err
}

// RevertKYCByTxid undoes the registry actions of an evicted txid: a row that action wrote last goes
// back to the top of its prior stack, or is deleted when the action created it (an empty stack with
// no priorUnknown mark). A row whose history predates the stack (no prior field, or priorUnknown with
// nothing left to pop) is left as it is with a warning: what it replaced is not recorded, so an
// operator repairs it. The txid is also dropped from every row's deeper prior entries, so no later
// revert restores it. Both queries are indexed (txid, prior.txid); idempotent.
func (s *Store) RevertKYCByTxid(ctx context.Context, txid string) error {
	cur, err := s.kycRows().Find(ctx, bson.D{{Key: "txid", Value: txid}, {Key: "identityKey", Value: bson.D{{Key: "$exists", Value: true}}}},
		options.Find().SetProjection(bson.D{{Key: "identityKey", Value: 1}, {Key: "prior", Value: 1}, {Key: "priorUnknown", Value: 1}}))
	if err != nil {
		return err
	}
	var rows []struct {
		IdentityKey  string        `bson:"identityKey"`
		Prior        bson.RawValue `bson:"prior"`
		PriorUnknown bool          `bson:"priorUnknown"`
	}
	if err := cur.All(ctx, &rows); err != nil {
		return err
	}
	for _, r := range rows {
		var stack []kycPrior
		unknownBelow := r.PriorUnknown || r.Prior.Type == 0 // 0: no prior field (pre-upgrade row)
		if r.Prior.Type != 0 {
			if err := r.Prior.Unmarshal(&stack); err != nil {
				return err
			}
		}
		prior := make([]kycPrior, 0, len(stack))
		for _, p := range stack {
			if p.Txid != txid {
				prior = append(prior, p)
			}
		}
		filter := bson.D{{Key: "identityKey", Value: r.IdentityKey}, {Key: "txid", Value: txid}}
		if len(prior) == 0 {
			if unknownBelow {
				log.Printf("mandala: registry action %s was evicted, but the row of %s it wrote predates the revert stack; "+
					"left as is, repair it by hand", txid, r.IdentityKey)
				continue
			}
			if _, err := s.kycRows().DeleteOne(ctx, filter); err != nil {
				return err
			}
			continue
		}
		top := prior[len(prior)-1]
		if _, err := s.kycRows().UpdateOne(ctx, filter, bson.D{{Key: "$set", Value: bson.D{
			{Key: "status", Value: top.Status}, {Key: "txid", Value: top.Txid}, {Key: "outputIndex", Value: top.OutputIndex},
			{Key: "admitSeq", Value: top.AdmitSeq}, {Key: "prior", Value: prior[:len(prior)-1]},
		}}}); err != nil {
			return err
		}
	}
	_, err = s.kycRows().UpdateMany(ctx, bson.D{{Key: "prior.txid", Value: txid}},
		bson.D{{Key: "$pull", Value: bson.D{{Key: "prior", Value: bson.D{{Key: "txid", Value: txid}}}}}})
	return err
}

// KYCActive: whether the registry has any identity row (the membership gate is off until it does).
func (s *Store) KYCActive(ctx context.Context) (bool, error) {
	err := s.kycRows().FindOne(ctx, kycIdentityRows, options.FindOne().SetProjection(bson.D{{Key: "_id", Value: 1}})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) KYCAdmitted(ctx context.Context, identityKey string) (bool, error) {
	err := s.kycRows().FindOne(ctx, bson.D{{Key: "identityKey", Value: identityKey}, {Key: "status", Value: "admitted"}},
		options.FindOne().SetProjection(bson.D{{Key: "_id", Value: 1}})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	return err == nil, err
}

// ListKYC: every identity row, newest action first, the five TS list() fields.
func (s *Store) ListKYC(ctx context.Context) ([]KYCRow, error) {
	cur, err := s.kycRows().Find(ctx, kycIdentityRows, options.Find().
		SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "identityKey", Value: 1}, {Key: "status", Value: 1},
			{Key: "txid", Value: 1}, {Key: "outputIndex", Value: 1}, {Key: "admitSeq", Value: 1}}).
		SetSort(bson.D{{Key: "admitSeq", Value: -1}}))
	if err != nil {
		return nil, err
	}
	rows := []KYCRow{}
	if err := cur.All(ctx, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// KYCMembership is the slice of the registry the token topics' layer D reads.
type KYCMembership struct{ Store *Store }

var _ MembershipProvider = KYCMembership{}

func (m KYCMembership) IsActive(ctx context.Context) (bool, error) { return m.Store.KYCActive(ctx) }

func (m KYCMembership) IsAdmitted(ctx context.Context, identityKey string) (bool, error) {
	return m.Store.KYCAdmitted(ctx, identityKey)
}
