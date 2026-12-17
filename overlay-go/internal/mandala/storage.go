package mandala

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/sirdeggen/mandala/overlay-go/internal/amount"
	"github.com/sirdeggen/mandala/overlay-go/internal/brc162"
)

// Collection names (D §6.6, F/ts-storage §1, F/gaps §2.6), one lookup database per node.
const (
	OwnersCollection           = "mandalaOwners"
	TokensCollection           = "mandalaTokens"
	AuthoritiesCollection      = "mandalaAuthorities"
	LinkageCollection          = "mandalaLinkageRecords"
	BalancesCollection         = "mandalaBalances" // derived from mandalaTokens; RebuildBalances heals a missed credit or debit
	MetadataCollection         = "mandalaMetadata"
	AssetStatesCollection      = "mandalaAssetStates"
	AdminHistoryCollection     = "mandalaAdminHistory"
	CountersCollection         = "mandalaCounters"
	TokenRegistryCollection    = "mandalaTokenRegistry"
	KYCRegistryCollection      = "mandalaRegistry"
	AdmissionsCollection       = "mandalaAdmissions"
	PendingEvictionsCollection = "mandalaPendingEvictions"
)

// Store is the Go port of TS MandalaStorageManager plus the token registry records and the host's
// admission records (F/ts-storage §3). admissions.go and kyc_store.go add methods over these fields
// (kyc + counters hold the KYC identity rows and the registryAdmitSeq counter).
type Store struct {
	owners        *mongo.Collection // mandalaOwners
	tokens        *mongo.Collection // mandalaTokens
	authorities   *mongo.Collection // mandalaAuthorities
	linkage       *mongo.Collection // mandalaLinkageRecords
	balances      *mongo.Collection // mandalaBalances
	metadata      *mongo.Collection // mandalaMetadata
	states        *mongo.Collection // mandalaAssetStates (scalars)
	stateEntries  *mongo.Collection // mandalaAssetStateEntries (the lists, assetstate_store.go)
	history       *mongo.Collection // mandalaAdminHistory
	counters      *mongo.Collection // mandalaCounters
	tokenRegistry *mongo.Collection // mandalaTokenRegistry
	kyc           *mongo.Collection // mandalaRegistry
	admissions    *mongo.Collection // mandalaAdmissions

	fresh   *freshJournals    // owner batches RecordOwners inserted whole, for the token lookups (lookup_batch.go)
	pending *mongo.Collection // mandalaPendingEvictions
	supply  *mongo.Collection // mandalaSupply (supply.go)
}

var (
	_ StateStore      = (*Store)(nil)
	_ RepairUndoStore = (*Store)(nil)
)

type storeIndexSpec struct {
	coll  *mongo.Collection
	name  string
	model mongo.IndexModel
}

func storeAsc(fields ...string) bson.D {
	d := bson.D{}
	for _, f := range fields {
		d = append(d, bson.E{Key: f, Value: 1})
	}
	return d
}

// NewStore builds the store and creates every index eagerly. Unlike TS CollectionIndexes (which
// logs and continues, F/ts-storage §2.4) any failure aborts boot: the unique indexes are what make
// the journal, the value index, the admin history, the linkage records and the admission record
// single-valued under concurrency.
func NewStore(db *mongo.Database) (*Store, error) {
	s := &Store{
		owners:        db.Collection(OwnersCollection),
		tokens:        db.Collection(TokensCollection),
		authorities:   db.Collection(AuthoritiesCollection),
		linkage:       db.Collection(LinkageCollection),
		balances:      db.Collection(BalancesCollection),
		metadata:      db.Collection(MetadataCollection),
		states:        db.Collection(AssetStatesCollection),
		stateEntries:  db.Collection(AssetStateEntriesCollection),
		history:       db.Collection(AdminHistoryCollection),
		counters:      db.Collection(CountersCollection),
		tokenRegistry: db.Collection(TokenRegistryCollection),
		kyc:           db.Collection(KYCRegistryCollection),
		admissions:    db.Collection(AdmissionsCollection),
		fresh:         newFreshJournals(freshJournalsSize),
		pending:       db.Collection(PendingEvictionsCollection),
		supply:        db.Collection(SupplyCollection),
	}
	// A fresh options builder per unique index: IndexView.CreateMany calls SetName on the builder it
	// is given, so one shared builder would hand its first index name to every later index.
	uniq := func() *options.IndexOptionsBuilder { return options.Index().SetUnique(true) }
	indexes := []storeIndexSpec{
		{s.owners, OwnersCollection, mongo.IndexModel{Keys: storeAsc("txid", "outputIndex", "topic"), Options: uniq()}},
		// DistinctOwnerTopics (the boot union and every replica's topic poll) reads the topic alone: without an index
		// leading with it, each poll is a collection scan.
		{s.owners, OwnersCollection, mongo.IndexModel{Keys: storeAsc("topic")}},
		{s.tokens, TokensCollection, mongo.IndexModel{Keys: storeAsc("txid", "outputIndex"), Options: uniq()}},
		// Every token-row page and every {tokenId} read (its prefix). It replaces the {tokenId} index older stores also
		// carry, which is left in place there: a redundant index costs writes, not answers.
		{s.tokens, TokensCollection, mongo.IndexModel{Keys: storeAsc("tokenId", "txid", "outputIndex")}},
		{s.tokens, TokensCollection, mongo.IndexModel{Keys: storeAsc("identityKey")}},
		{s.authorities, AuthoritiesCollection, mongo.IndexModel{Keys: storeAsc("txid", "outputIndex"), Options: uniq()}},
		{s.authorities, AuthoritiesCollection, mongo.IndexModel{Keys: storeAsc("topic", "tokenId")}},
		{s.linkage, LinkageCollection, mongo.IndexModel{Keys: storeAsc("txid", "outputIndex"), Options: uniq()}},
		{s.linkage, LinkageCollection, mongo.IndexModel{Keys: storeAsc("identityKey")}},
		{s.linkage, LinkageCollection, mongo.IndexModel{Keys: bson.D{{Key: "createdAt", Value: -1}}}}, // activity paging; NO TTL
		{s.balances, BalancesCollection, mongo.IndexModel{Keys: storeAsc("identityKey"), Options: uniq()}},
		{s.metadata, MetadataCollection, mongo.IndexModel{Keys: storeAsc("tokenId"), Options: uniq()}},
		{s.states, AssetStatesCollection, mongo.IndexModel{Keys: storeAsc("tokenId"), Options: uniq()}},
		{s.stateEntries, AssetStateEntriesCollection, mongo.IndexModel{Keys: storeAsc("tokenId", "kind", "key"), Options: uniq()}},
		{s.history, AdminHistoryCollection, mongo.IndexModel{Keys: storeAsc("tokenId", "height", "offset", "admitSeq")}},
		{s.history, AdminHistoryCollection, mongo.IndexModel{Keys: storeAsc("tokenId", "txid", "outputIndex"), Options: uniq()}},
		{s.history, AdminHistoryCollection, mongo.IndexModel{Keys: storeAsc("txid")}},
		{s.history, AdminHistoryCollection, mongo.IndexModel{Keys: bson.D{{Key: "tokenId", Value: 1}, {Key: "admitSeq", Value: -1}}}},
		{s.tokenRegistry, TokenRegistryCollection, mongo.IndexModel{Keys: storeAsc("tokenId"), Options: uniq()}},
		{s.tokenRegistry, TokenRegistryCollection, mongo.IndexModel{Keys: storeAsc("createdAt")}},
		{s.kyc, KYCRegistryCollection, mongo.IndexModel{Keys: storeAsc("identityKey"), Options: uniq()}},
		{s.kyc, KYCRegistryCollection, mongo.IndexModel{Keys: storeAsc("status")}},
		{s.kyc, KYCRegistryCollection, mongo.IndexModel{Keys: storeAsc("txid")}},       // RevertKYCByTxid, per eviction
		{s.kyc, KYCRegistryCollection, mongo.IndexModel{Keys: storeAsc("prior.txid")}}, // RevertKYCByTxid, per eviction
		{s.admissions, AdmissionsCollection, mongo.IndexModel{Keys: storeAsc("txid"), Options: uniq()}},
		// SpendersByRestore: an anchored prefix match on the multikey snapshot (eviction's descendant walk)
		{s.admissions, AdmissionsCollection, mongo.IndexModel{Keys: storeAsc("restore.spentOutpoints")}},
		{s.pending, PendingEvictionsCollection, mongo.IndexModel{Keys: storeAsc("txid"), Options: uniq()}},
		{s.pending, PendingEvictionsCollection, mongo.IndexModel{Keys: storeAsc("nextCheckAt")}},
		{s.supply, SupplyCollection, mongo.IndexModel{Keys: storeAsc("tokenId", "shard"), Options: uniq()}},
	}
	ctx := context.Background()
	for _, ix := range indexes {
		if _, err := ix.coll.Indexes().CreateOne(ctx, ix.model); err != nil {
			return nil, fmt.Errorf("mandala store: index creation failed on %s: %w", ix.name, err)
		}
	}
	if err := s.migrateAssetStateLists(ctx); err != nil {
		return nil, fmt.Errorf("mandala store: moving the asset-state lists into %s: %w", AssetStateEntriesCollection, err)
	}
	return s, nil
}

func storeOutpoint(txid string, vout uint32) bson.D {
	return bson.D{{Key: "txid", Value: txid}, {Key: "outputIndex", Value: vout}}
}

// storeFindOne decodes one document into out; found=false when there is none.
func storeFindOne(ctx context.Context, c *mongo.Collection, filter bson.D, out any) (bool, error) {
	err := c.FindOne(ctx, filter, options.FindOne().SetProjection(bson.D{{Key: "_id", Value: 0}})).Decode(out)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	return err == nil, err
}

// storeAll decodes every document of a cursor into a non-nil slice (JSON [], never null).
func storeAll[T any](ctx context.Context, cur *mongo.Cursor, err error) ([]T, error) {
	if err != nil {
		return nil, err
	}
	rows := []T{}
	if err := cur.All(ctx, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// storeDistinct is a sorted, non-nil distinct.
func storeDistinct(ctx context.Context, c *mongo.Collection, field string, filter bson.D) ([]string, error) {
	res := c.Distinct(ctx, field, filter)
	if err := res.Err(); err != nil {
		return nil, err
	}
	out := []string{}
	if err := res.Decode(&out); err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}

// storeInsertIfAbsent is the TS first-write-wins idiom: updateOne(filter, {$setOnInsert: doc}, upsert),
// true iff this call inserted. A duplicate-key race with a concurrent insert of the same key is a
// lost race, not a fault.
func storeInsertIfAbsent(ctx context.Context, c *mongo.Collection, filter bson.D, doc any) (bool, error) {
	res, err := c.UpdateOne(ctx, filter, bson.D{{Key: "$setOnInsert", Value: doc}}, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return res.UpsertedCount == 1, nil
}

// storeUpsertSet is the TS last-write idiom: updateOne(filter, {$set: doc}, upsert).
func storeUpsertSet(ctx context.Context, c *mongo.Collection, filter bson.D, doc any) error {
	_, err := c.UpdateOne(ctx, filter, bson.D{{Key: "$set", Value: doc}}, options.UpdateOne().SetUpsert(true))
	return err
}

// ---- owner journal (append-only, never deleted) ----

// RecordOwners writes the journal rows as one unordered bulk of {$setOnInsert: row} upserts keyed
// (txid, outputIndex, topic): the first write of a row wins and a partly-duplicate batch still
// inserts the rest. An empty batch is a no-op. Any real failure is returned.
func (s *Store) RecordOwners(ctx context.Context, rows []OwnerRecord) error {
	if len(rows) == 0 {
		return nil
	}
	models := make([]mongo.WriteModel, 0, len(rows))
	for _, r := range rows {
		models = append(models, mongo.NewUpdateOneModel().
			SetFilter(bson.D{{Key: "txid", Value: r.Txid}, {Key: "outputIndex", Value: r.OutputIndex}, {Key: "topic", Value: r.Topic}}).
			SetUpdate(bson.D{{Key: "$setOnInsert", Value: r}}).
			SetUpsert(true))
	}
	res, err := s.owners.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
	var upserted int64
	if res != nil && err == nil {
		upserted = res.UpsertedCount
	}
	s.fresh.handOver(rows, upserted)
	if err != nil && storeOnlyDuplicateKeys(err) {
		return nil // a concurrent writer inserted the same rows first: first write wins
	}
	return err
}

// storeOnlyDuplicateKeys reports whether every write error of a bulk is a duplicate key.
func storeOnlyDuplicateKeys(err error) bool {
	var bwe mongo.BulkWriteException
	if !errors.As(err, &bwe) || bwe.WriteConcernError != nil || len(bwe.WriteErrors) == 0 {
		return false
	}
	for _, we := range bwe.WriteErrors {
		if we.Code != 11000 {
			return false
		}
	}
	return true
}

// GetOwnerJournal reads the journal row of (txid, vout) on topic, or nil.
func (s *Store) GetOwnerJournal(ctx context.Context, txid string, vout uint32, topic string) (*OwnerRecord, error) {
	var r OwnerRecord
	found, err := storeFindOne(ctx, s.owners, bson.D{{Key: "txid", Value: txid}, {Key: "outputIndex", Value: vout}, {Key: "topic", Value: topic}}, &r)
	if !found {
		return nil, err
	}
	return &r, nil
}

// OwnerJournalByOutpoint lists the journal rows of (txid, vout) on every topic, sorted by topic
// (the eviction and compensation restore, plan D-7).
func (s *Store) OwnerJournalByOutpoint(ctx context.Context, txid string, vout uint32) ([]OwnerRecord, error) {
	cur, err := s.owners.Find(ctx, storeOutpoint(txid, vout), options.Find().
		SetSort(bson.D{{Key: "topic", Value: 1}}).SetProjection(bson.D{{Key: "_id", Value: 0}}))
	return storeAll[OwnerRecord](ctx, cur, err)
}

// OwnerJournalTopics lists, sorted, the topics of the outpoint's journal rows (reading the topic alone, so a row whose
// amount no longer decodes still names its topic).
func (s *Store) OwnerJournalTopics(ctx context.Context, txid string, vout uint32) ([]string, error) {
	return storeDistinct(ctx, s.owners, "topic", storeOutpoint(txid, vout))
}

// DistinctOwnerTopics lists, sorted, every topic with a journal row (the boot union's second source).
func (s *Store) DistinctOwnerTopics(ctx context.Context) ([]string, error) {
	return storeDistinct(ctx, s.owners, "topic", bson.D{})
}

// ---- value index (mandalaTokens) ----

// GetTokenRow reads the value row of (txid, vout), or nil.
func (s *Store) GetTokenRow(ctx context.Context, txid string, vout uint32) (*TokenRecord, error) {
	var r TokenRecord
	found, err := storeFindOne(ctx, s.tokens, storeOutpoint(txid, vout), &r)
	if !found {
		return nil, err
	}
	return &r, nil
}

// StoreTokenIfAbsent stores the value row unless one exists: true iff this call inserted. The inserting call adds
// the amount to the token's supply counter (supply.go).
func (s *Store) StoreTokenIfAbsent(ctx context.Context, r TokenRecord) (bool, error) {
	inserted, err := storeInsertIfAbsent(ctx, s.tokens, storeOutpoint(r.Txid, r.OutputIndex), r)
	if err != nil || !inserted {
		return inserted, err
	}
	return true, s.adjustSupply(ctx, r.TokenID, r.Txid, r.Amount)
}

// TakeToken removes and returns the value row of (txid, vout), or nil: exactly one caller gets it, and that call
// takes the amount off the token's supply counter. A counter fault is returned with the row: the row is gone, so the
// caller still debits the owner. StoreTokenIfAbsent likewise returns inserted=true with a counter fault.
func (s *Store) TakeToken(ctx context.Context, txid string, vout uint32) (*TokenRecord, error) {
	var r TokenRecord
	err := s.tokens.FindOneAndDelete(ctx, storeOutpoint(txid, vout),
		options.FindOneAndDelete().SetProjection(bson.D{{Key: "_id", Value: 0}})).Decode(&r)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, s.adjustSupply(ctx, r.TokenID, r.Txid, r.Amount.Neg())
}

// storeOutpointText is TS MandalaStorageManager OUTPOINT: case-insensitive txid, vout of 1-10 digits.
var storeOutpointText = regexp.MustCompile(`^([0-9a-fA-F]{64})\.(0|[1-9]\d{0,9})$`)

// liveTokenFilter is TS liveTokenFilter: the token's rows minus its evicted outpoints (txid
// lowercased; malformed entries ignored).
func (s *Store) liveTokenFilter(ctx context.Context, tokenID string) (bson.D, error) {
	evicted, err := s.evictedOutpoints(ctx, tokenID)
	if err != nil {
		return nil, err
	}
	filter := bson.D{{Key: "tokenId", Value: tokenID}}
	nor := bson.A{}
	for _, op := range evicted {
		m := storeOutpointText.FindStringSubmatch(op)
		if m == nil {
			continue
		}
		vout, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil {
			continue
		}
		nor = append(nor, bson.D{{Key: "txid", Value: strings.ToLower(m[1])}, {Key: "outputIndex", Value: vout}})
	}
	if len(nor) > 0 {
		filter = append(filter, bson.E{Key: "$nor", Value: nor})
	}
	return filter, nil
}

// tokenRowsSort is the order of every page over a token's value rows. Under the tokenId equality it is the order of
// the {tokenId, txid, outputIndex} index, which serves it: a page never sorts the token's rows in memory.
var tokenRowsSort = storeAsc("txid", "outputIndex")

// tokenRowsAfter narrows filter to the rows strictly after the keyset cursor in tokenRowsSort order (nil = from the
// start). The bound is one index range, txid >= after.txid, plus a residual that drops the cursor's own tx up to and
// including its vout: those are at most one transaction's outputs.
func tokenRowsAfter(filter bson.D, after *Outpoint) bson.D {
	if after == nil {
		return filter
	}
	return append(slices.Clone(filter),
		bson.E{Key: "txid", Value: bson.D{{Key: "$gte", Value: after.Txid}}},
		bson.E{Key: "$nor", Value: bson.A{bson.D{{Key: "txid", Value: after.Txid}, {Key: "outputIndex", Value: bson.D{{Key: "$lte", Value: after.OutputIndex}}}}}},
	)
}

// FindTokensByTokenID pages the token's live value rows in (txid, outputIndex) order; limit 0 = all. It backs the
// /lookup tokenId query, whose wire takes a skip (0-100000): the {tokenId, txid, outputIndex} index serves the
// order, so the skip walks index keys and nothing is sorted in memory.
func (s *Store) FindTokensByTokenID(ctx context.Context, tokenID string, limit, skip int64) ([]TokenRecord, error) {
	filter, err := s.liveTokenFilter(ctx, tokenID)
	if err != nil {
		return nil, err
	}
	opts := options.Find().SetSort(tokenRowsSort).SetSkip(skip).SetProjection(bson.D{{Key: "_id", Value: 0}})
	if limit > 0 {
		opts = opts.SetLimit(limit)
	}
	cur, err := s.tokens.Find(ctx, filter, opts)
	return storeAll[TokenRecord](ctx, cur, err)
}

// ListTokenRowsByTokenID pages every value row of the token in (txid, outputIndex) order, strictly after the keyset
// cursor (nil = from the start), evicted outpoints included (a plain {tokenId} filter, unlike FindTokensByTokenID);
// limit 0 = all. The V-13 sweep reads it, so a dead row is seen whatever the asset state lists. Each page is one
// index range of {tokenId, txid, outputIndex}: its cost is the page, not the rows before it.
func (s *Store) ListTokenRowsByTokenID(ctx context.Context, tokenID string, limit int64, after *Outpoint) ([]TokenRecord, error) {
	opts := options.Find().SetSort(tokenRowsSort).SetProjection(bson.D{{Key: "_id", Value: 0}})
	if limit > 0 {
		opts = opts.SetLimit(limit)
	}
	cur, err := s.tokens.Find(ctx, tokenRowsAfter(bson.D{{Key: "tokenId", Value: tokenID}}, after), opts)
	return storeAll[TokenRecord](ctx, cur, err)
}

// IndexedVoutsByTxid lists, ascending and unique, the vouts of txid that hold a value or an
// authority row (the eviction retire set, TS host mongoIndexedVouts).
func (s *Store) IndexedVoutsByTxid(ctx context.Context, txid string) ([]uint32, error) {
	seen := map[uint32]bool{}
	for _, c := range []*mongo.Collection{s.tokens, s.authorities} {
		cur, err := c.Find(ctx, bson.D{{Key: "txid", Value: txid}},
			options.Find().SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "outputIndex", Value: 1}}))
		rows, err := storeAll[Outpoint](ctx, cur, err)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			seen[r.OutputIndex] = true
		}
	}
	out := make([]uint32, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	slices.Sort(out)
	return out, nil
}

// ---- authority index (mandalaAuthorities) ----

// GetAuthorityRow reads the authority row of (txid, vout) on any topic, or nil.
func (s *Store) GetAuthorityRow(ctx context.Context, txid string, vout uint32) (*AuthorityRecord, error) {
	var r AuthorityRecord
	found, err := storeFindOne(ctx, s.authorities, storeOutpoint(txid, vout), &r)
	if !found {
		return nil, err
	}
	return &r, nil
}

// StoreAuthorityIfAbsent stores the authority row unless one exists: true iff this call inserted.
func (s *Store) StoreAuthorityIfAbsent(ctx context.Context, r AuthorityRecord) (bool, error) {
	return storeInsertIfAbsent(ctx, s.authorities, storeOutpoint(r.Txid, r.OutputIndex), r)
}

// TakeAuthority removes and returns the authority row of (txid, vout) (any topic), or nil.
func (s *Store) TakeAuthority(ctx context.Context, txid string, vout uint32) (*AuthorityRecord, error) {
	var r AuthorityRecord
	err := s.authorities.FindOneAndDelete(ctx, storeOutpoint(txid, vout),
		options.FindOneAndDelete().SetProjection(bson.D{{Key: "_id", Value: 0}})).Decode(&r)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ListAuthorities lists the token's authority rows on topic in (txid, outputIndex) order.
func (s *Store) ListAuthorities(ctx context.Context, topic, tokenID string) ([]AuthorityRecord, error) {
	cur, err := s.authorities.Find(ctx, bson.D{{Key: "topic", Value: topic}, {Key: "tokenId", Value: tokenID}},
		options.Find().SetSort(storeAsc("txid", "outputIndex")).SetProjection(bson.D{{Key: "_id", Value: 0}}))
	return storeAll[AuthorityRecord](ctx, cur, err)
}

// ---- §4.2a repair ----

// RepairOwnerRow rebuilds the owner row of a journal entry (D §4.2a rule 3, TS repairOwnerRow): a
// value journal upserts mandalaTokens {$set {tokenId, amount, identityKey}, $setOnInsert
// {createdAt}} and credits the owner's balance only when this call inserted; a deploy or authority
// journal upserts mandalaAuthorities {$set {topic, tokenId, identityKey}, $setOnInsert {createdAt}}
// and never credits. It never writes the journal. Concurrent repairs of one outpoint credit once:
// only the upsert that inserted sees no prior document. The row and the credit are two writes: a
// credit that fails (or a crash between them) is not retried, since a retry finds the row and
// corrects it without crediting. RebuildBalances heals that missed credit at the next maintenance
// run.
func (s *Store) RepairOwnerRow(ctx context.Context, journal OwnerRecord) (bool, error) {
	coll, set := s.authorities, bson.D{
		{Key: "topic", Value: journal.Topic},
		{Key: "tokenId", Value: journal.TokenID},
		{Key: "identityKey", Value: journal.IdentityKey},
	}
	if journal.Role == brc162.RoleValue {
		coll, set = s.tokens, bson.D{
			{Key: "tokenId", Value: journal.TokenID},
			{Key: "amount", Value: journal.Amount},
			{Key: "identityKey", Value: journal.IdentityKey},
		}
	}
	update := bson.D{
		{Key: "$set", Value: set},
		{Key: "$setOnInsert", Value: bson.D{{Key: "createdAt", Value: journal.CreatedAt}}},
	}
	opts := options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.Before).SetProjection(bson.D{{Key: "_id", Value: 1}})
	var before bson.Raw
	err := coll.FindOneAndUpdate(ctx, storeOutpoint(journal.Txid, journal.OutputIndex), update, opts).Decode(&before)
	if mongo.IsDuplicateKeyError(err) {
		// Lost an insert race to a concurrent repair: the row exists now, so this call corrects it.
		err = coll.FindOneAndUpdate(ctx, storeOutpoint(journal.Txid, journal.OutputIndex), update, opts).Decode(&before)
	}
	if err == nil {
		return false, nil // corrected an existing row: no credit
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return false, err
	}
	if journal.Role == brc162.RoleValue {
		// Both derived writes run whatever the other's outcome: the row is in, and a retry would not credit it.
		return true, errors.Join(s.adjustSupply(ctx, journal.TokenID, journal.Txid, journal.Amount),
			s.AdjustBalance(ctx, journal.IdentityKey, journal.Amount))
	}
	return true, nil
}

// ---- balances ----

// AdjustBalance adds delta to the identity's balance ($inc of a Decimal128, upsert). Balances are a
// derived index of mandalaTokens, written apart from the row they follow: a credit or debit missed
// between the row write and this $inc is healed by RebuildBalances at the next maintenance run.
// Mongo rounds a Decimal128 $inc whose result passes 34 digits; such a balance reads back as out of
// range (GetBalance errors, RebuildBalances reports it Unsafe), never as a wrong exact value.
func (s *Store) AdjustBalance(ctx context.Context, identityKey string, delta Amount) error {
	_, err := s.balances.UpdateOne(ctx, bson.D{{Key: "identityKey", Value: identityKey}},
		bson.D{{Key: "$inc", Value: bson.D{{Key: "balance", Value: delta}}}}, options.UpdateOne().SetUpsert(true))
	return err
}

// GetBalance reads the identity's balance exactly, 0 when it has none. A balance that is not a
// Decimal128 within the storage range (old-format store, or a rounded $inc) is an error.
func (s *Store) GetBalance(ctx context.Context, identityKey string) (Amount, error) {
	var rec struct {
		Balance Amount `bson:"balance"`
	}
	found, err := storeFindOne(ctx, s.balances, bson.D{{Key: "identityKey", Value: identityKey}}, &rec)
	if err != nil {
		return zeroAmount(), err
	}
	if !found {
		return zeroAmount(), nil
	}
	return rec.Balance, nil
}

// BalanceRebuild is what one RebuildBalances run did.
type BalanceRebuild struct {
	Changed int      // balance documents written: created, corrected or set to 0
	Unsafe  []string // sorted identity keys whose sum exceeds amount.MaxStorable (10^34-1); their documents are left as they are
}

// RebuildBalances recomputes mandalaBalances from mandalaTokens. Balances are a derived index of
// mandalaTokens: storing a value row credits its owner once, and every debit (TakeBackRepair, and
// takeRow on a spend, an eviction or RetireOutputs) follows a TakeToken that deleted the row. Rows
// are deleted, never flagged, so an identity's balance is the sum of amount over every
// mandalaTokens row it owns, across tokens. A reissue does not delete the target row, so a
// reissued outpoint (asset state evictedOutpoints) still counts here while that row is present,
// although CirculatingSupply leaves it out. SweepOwnerIndex takes the row back only once the
// output is no longer an unspent admitted coin.
//
// An identity with a balance document but no rows is set to 0 and keeps its document; one with
// rows but no document gets one; a document whose stored Decimal128 balance already equals the sum
// is not rewritten, and one that does not decode as an Amount (an old-format double/int balance, a
// rounded $inc) is. A balance is written as a Decimal128 through Amount (contract §6, D13). A sum
// beyond the storage range 10^34-1 is not written, because Decimal128 cannot hold it exactly, and it
// never fails the run: its identity key is returned in Unsafe for the caller to log. A row whose
// amount does not decode (old-format store) fails the run, as it fails CirculatingSupply.
//
// Exclusion (finding P1). Every writer of a row writes the row and then $incs the balance, so an
// identity's balance only equals its rows' sum while none of its writers is between the two; and
// any token's writer can credit any identity. So the scan of every row and document runs with no
// lock and only nominates suspects; each suspect is re-read twice on its own (balance, its rows,
// balance again), which a writer that was merely in flight has settled by then; and only the
// identities still wrong are rewritten, from a fresh sum, inside quiesce (maintenance.Locks.Quiesce:
// no submit, eviction or maintenance step anywhere), in batches of balanceRepairBatch. A run with
// no real drift never quiesces. A nil quiesce runs the rewrite inline: the caller has quiesced.
func (s *Store) RebuildBalances(ctx context.Context, quiesce Section) (BalanceRebuild, error) {
	return s.rebuildBalances(ctx, quiesce, nil)
}

// balanceRepairBatch is how many identities one quiesce rewrites at most.
const balanceRepairBatch = 100

// rebuildBalances is RebuildBalances with a test hook run between the scan and the re-reads.
func (s *Store) rebuildBalances(ctx context.Context, quiesce Section, afterScan func()) (BalanceRebuild, error) {
	res := BalanceRebuild{Unsafe: []string{}}
	if quiesce == nil {
		quiesce = func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }
	}
	sums := map[string]*big.Int{}
	cur, err := s.tokens.Find(ctx, bson.D{}, options.Find().
		SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "identityKey", Value: 1}, {Key: "amount", Value: 1}}))
	if err != nil {
		return res, err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var row struct {
			IdentityKey string `bson:"identityKey"`
			Amount      Amount `bson:"amount"`
		}
		if err := cur.Decode(&row); err != nil {
			return res, err
		}
		sum, ok := sums[row.IdentityKey]
		if !ok {
			sum = new(big.Int)
			sums[row.IdentityKey] = sum
		}
		sum.Add(sum, row.Amount.Big())
	}
	if err := cur.Err(); err != nil {
		return res, err
	}

	bcur, err := s.balances.Find(ctx, bson.D{}, options.Find().
		SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "identityKey", Value: 1}, {Key: "balance", Value: 1}}))
	docs, err := storeAll[storedBalance](ctx, bcur, err)
	if err != nil {
		return res, err
	}
	stored := make(map[string]bson.RawValue, len(docs))
	for _, d := range docs {
		stored[d.IdentityKey] = d.Balance
		if _, ok := sums[d.IdentityKey]; !ok {
			sums[d.IdentityKey] = new(big.Int) // a document with no rows left: its balance is 0
		}
	}

	keys := make([]string, 0, len(sums))
	for k := range sums {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var suspects []string
	for _, key := range keys {
		raw, ok := stored[key]
		if balanceAgrees(raw, ok, sums[key]) {
			continue
		}
		suspects = append(suspects, key)
	}
	if afterScan != nil {
		afterScan()
	}

	var drifted []string
	for _, key := range suspects {
		verdict := balanceOK
		for range 2 {
			if verdict, err = s.recheckBalance(ctx, key); err != nil {
				return res, err
			}
			if verdict != balanceDrifted {
				break
			}
		}
		switch verdict {
		case balanceUnsafe:
			res.Unsafe = append(res.Unsafe, key)
		case balanceDrifted:
			drifted = append(drifted, key)
		}
	}

	for len(drifted) > 0 {
		batch := drifted[:min(balanceRepairBatch, len(drifted))]
		drifted = drifted[len(batch):]
		err := quiesce(ctx, func(ctx context.Context) error {
			for _, key := range batch {
				sum, err := s.identitySum(ctx, key)
				if err != nil {
					return err
				}
				want, err := amount.FromBig(sum)
				if err != nil { // beyond 10^34-1: not storable exactly
					res.Unsafe = append(res.Unsafe, key)
					continue
				}
				raw, ok, err := s.storedBalance(ctx, key)
				if err != nil {
					return err
				}
				if balanceAgrees(raw, ok, sum) {
					continue
				}
				if err := storeUpsertSet(ctx, s.balances, bson.D{{Key: "identityKey", Value: key}},
					bson.D{{Key: "balance", Value: want}}); err != nil {
					return err
				}
				res.Changed++
			}
			return nil
		})
		if err != nil {
			return res, err
		}
	}
	slices.Sort(res.Unsafe)
	return res, nil
}

type storedBalance struct {
	IdentityKey string        `bson:"identityKey"`
	Balance     bson.RawValue `bson:"balance"`
}

// balanceAgrees reports a stored document (present) whose balance decodes as an Amount equal to sum.
func balanceAgrees(raw bson.RawValue, present bool, sum *big.Int) bool {
	if !present {
		return false
	}
	want, err := amount.FromBig(sum)
	if err != nil {
		return false
	}
	var have Amount
	return have.UnmarshalBSONValue(byte(raw.Type), raw.Value) == nil && have.Cmp(want) == 0
}

type balanceVerdict int

const (
	balanceOK balanceVerdict = iota
	balanceDrifted
	balanceUnsafe
)

// recheckBalance reads key's balance, the sum of its rows, then its balance again, with no lock: ok when both reads
// agree with the sum, unsafe when the sum is not storable, else drifted (or a writer was in flight).
func (s *Store) recheckBalance(ctx context.Context, key string) (balanceVerdict, error) {
	before, hadBefore, err := s.storedBalance(ctx, key)
	if err != nil {
		return balanceOK, err
	}
	sum, err := s.identitySum(ctx, key)
	if err != nil {
		return balanceOK, err
	}
	if _, err := amount.FromBig(sum); err != nil {
		return balanceUnsafe, nil
	}
	after, hadAfter, err := s.storedBalance(ctx, key)
	if err != nil {
		return balanceOK, err
	}
	if balanceAgrees(before, hadBefore, sum) && balanceAgrees(after, hadAfter, sum) {
		return balanceOK, nil
	}
	return balanceDrifted, nil
}

// storedBalance is key's raw stored balance; present is false without a document.
func (s *Store) storedBalance(ctx context.Context, key string) (bson.RawValue, bool, error) {
	var doc storedBalance
	found, err := storeFindOne(ctx, s.balances, bson.D{{Key: "identityKey", Value: key}}, &doc)
	return doc.Balance, found, err
}

// identitySum sums the amounts of key's rows (the identityKey index serves it).
func (s *Store) identitySum(ctx context.Context, key string) (*big.Int, error) {
	cur, err := s.tokens.Find(ctx, bson.D{{Key: "identityKey", Value: key}}, options.Find().
		SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "amount", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	sum := new(big.Int)
	for cur.Next(ctx) {
		var row struct {
			Amount Amount `bson:"amount"`
		}
		if err := cur.Decode(&row); err != nil {
			return nil, err
		}
		sum.Add(sum, row.Amount.Big())
	}
	return sum, cur.Err()
}

// ---- linkage records (last write wins; read by activity) ----

// StoreLinkage upserts the linkage record of an outpoint ($set: the last write wins). The key is
// unique (unlike TS, R8): an exact-equality upsert on a unique key is idempotent, so concurrent
// stores of one outpoint keep one record. A store that still loses the insert race with E11000
// re-runs once as an update of the record that won.
func (s *Store) StoreLinkage(ctx context.Context, r LinkageRecord) error {
	err := storeUpsertSet(ctx, s.linkage, storeOutpoint(r.Txid, r.OutputIndex), r)
	if mongo.IsDuplicateKeyError(err) {
		err = storeUpsertSet(ctx, s.linkage, storeOutpoint(r.Txid, r.OutputIndex), r)
	}
	return err
}

// ListLinkage lists linkage records newest first, at most limit, created at or before `before`.
func (s *Store) ListLinkage(ctx context.Context, limit int64, before *time.Time) ([]LinkageRecord, error) {
	filter := bson.D{}
	if before != nil {
		filter = bson.D{{Key: "createdAt", Value: bson.D{{Key: "$lte", Value: *before}}}}
	}
	cur, err := s.linkage.Find(ctx, filter, options.Find().
		SetSort(bson.D{{Key: "createdAt", Value: -1}}).SetLimit(limit).SetProjection(bson.D{{Key: "_id", Value: 0}}))
	return storeAll[LinkageRecord](ctx, cur, err)
}

// FindLinkageByOutpoints reads the linkage records of the given outpoints (any order).
func (s *Store) FindLinkageByOutpoints(ctx context.Context, ops []Outpoint) ([]LinkageRecord, error) {
	if len(ops) == 0 {
		return []LinkageRecord{}, nil // $or with an empty array is a Mongo error
	}
	or := make(bson.A, 0, len(ops))
	for _, op := range ops {
		or = append(or, storeOutpoint(op.Txid, op.OutputIndex))
	}
	cur, err := s.linkage.Find(ctx, bson.D{{Key: "$or", Value: or}}, options.Find().SetProjection(bson.D{{Key: "_id", Value: 0}}))
	return storeAll[LinkageRecord](ctx, cur, err)
}

// ---- metadata ----

// StoreMetadata upserts the token's metadata ($set by tokenId).
func (s *Store) StoreMetadata(ctx context.Context, m MetadataRecord) error {
	return storeUpsertSet(ctx, s.metadata, bson.D{{Key: "tokenId", Value: m.TokenID}}, m)
}

// FindMetadata reads the token's metadata, or nil.
func (s *Store) FindMetadata(ctx context.Context, tokenID string) (*MetadataRecord, error) {
	var m MetadataRecord
	found, err := storeFindOne(ctx, s.metadata, bson.D{{Key: "tokenId", Value: tokenID}}, &m)
	if !found {
		return nil, err
	}
	return &m, nil
}

// DeleteMetadata deletes the token's metadata (no-op when absent).
func (s *Store) DeleteMetadata(ctx context.Context, tokenID string) error {
	_, err := s.metadata.DeleteOne(ctx, bson.D{{Key: "tokenId", Value: tokenID}})
	return err
}

// AllMetadata lists every token's deploy metadata by tokenId: the set the registry boot repair
// (TokenRegistryLookupService.RestoreMissingRecords, Task 16) reads. TS allMetadata (Q2 258180169).
func (s *Store) AllMetadata(ctx context.Context) ([]MetadataRecord, error) {
	cur, err := s.metadata.Find(ctx, bson.D{}, options.Find().SetSort(storeAsc("tokenId")).SetProjection(bson.D{{Key: "_id", Value: 0}}))
	return storeAll[MetadataRecord](ctx, cur, err)
}

// ---- asset state: assetstate_store.go ----

// ---- admin history ----

// AppendAdminHistory appends the entry unless (tokenId, txid, outputIndex) already has one: true
// iff this call inserted. The key index is unique, a deliberate divergence from TS (whose index is
// not): Go submits are not serialised (R8), so two same-txid submits can append one action at once,
// and the unique key is what keeps the append first-write-wins. The loser's E11000 reads as
// inserted=false, so Task 16 recordAction folds the action once.
func (s *Store) AppendAdminHistory(ctx context.Context, e AdminHistoryEntry) (bool, error) {
	return storeInsertIfAbsent(ctx, s.history, bson.D{
		{Key: "tokenId", Value: e.TokenID}, {Key: "txid", Value: e.Txid}, {Key: "outputIndex", Value: e.OutputIndex},
	}, e)
}

// adminFoldSort is the fold order, served by the {tokenId, height, offset, admitSeq} index.
var adminFoldSort = storeAsc("height", "offset", "admitSeq")

// FindAdminHistory lists the token's history in fold order (height, offset, admitSeq); limit 0 = all.
func (s *Store) FindAdminHistory(ctx context.Context, tokenID string, limit, skip int64) ([]AdminHistoryEntry, error) {
	opts := options.Find().SetSort(adminFoldSort).SetSkip(skip).SetProjection(bson.D{{Key: "_id", Value: 0}})
	if limit > 0 {
		opts = opts.SetLimit(limit)
	}
	cur, err := s.history.Find(ctx, bson.D{{Key: "tokenId", Value: tokenID}}, opts)
	return storeAll[AdminHistoryEntry](ctx, cur, err)
}

// EachAdminHistory calls fn with every history row of the token in fold order, read through a cursor so the whole
// history is never held decoded at once (the /admin/admin-history route encodes each row into its buffered body as it
// reads). An error from fn stops the walk and is returned.
func (s *Store) EachAdminHistory(ctx context.Context, tokenID string, fn func(AdminHistoryEntry) error) error {
	cur, err := s.history.Find(ctx, bson.D{{Key: "tokenId", Value: tokenID}}, options.Find().SetSort(adminFoldSort).SetProjection(bson.D{{Key: "_id", Value: 0}}))
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var e AdminHistoryEntry
		if err := cur.Decode(&e); err != nil {
			return err
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return cur.Err()
}

// AdminHistorySummary is the /admin/admin-summary body: the totals are exact decimal strings in JSON, actionCount a
// number (contract §0, §6).
type AdminHistorySummary struct {
	TotalIssued   Amount `json:"totalIssued"`
	TotalRedeemed Amount `json:"totalRedeemed"`
	ActionCount   int64  `json:"actionCount"`
}

func adminSummaryPipeline(tokenID string) mongo.Pipeline {
	zero := zeroAmount() // a Decimal128 0, so a sum of only zero deltas still reads as an Amount
	return mongo.Pipeline{
		{{Key: "$match", Value: bson.D{{Key: "tokenId", Value: tokenID}}}},
		{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: nil},
			{Key: "issued", Value: bson.D{{Key: "$sum", Value: bson.D{{Key: "$cond", Value: bson.A{bson.D{{Key: "$gt", Value: bson.A{"$delta", zero}}}, "$delta", zero}}}}}},
			{Key: "redeemed", Value: bson.D{{Key: "$sum", Value: bson.D{{Key: "$cond", Value: bson.A{bson.D{{Key: "$lt", Value: bson.A{"$delta", zero}}},
				bson.D{{Key: "$subtract", Value: bson.A{zero, "$delta"}}}, zero}}}}}},
			{Key: "count", Value: bson.D{{Key: "$sum", Value: 1}}},
			// $sum adds doubles and ints and skips strings: count the rows whose delta is not a Decimal128 (missing
			// included) so the summary fails on them as the per-row decode did.
			{Key: "nonDecimal", Value: bson.D{{Key: "$sum", Value: bson.D{{Key: "$cond", Value: bson.A{
				bson.D{{Key: "$ne", Value: bson.A{bson.D{{Key: "$type", Value: "$delta"}}, "decimal"}}}, 1, 0}}}}}},
		}}},
	}
}

// SummarizeAdminHistory is TS summarizeHistory as one aggregate: Σ positive delta issued, Σ |negative delta|
// redeemed, one action per row. TS dedupes per (txid, outputIndex) because its re-admits append duplicates; here the
// unique (tokenId, txid, outputIndex) index means a token's rows are already one per outpoint. Decimal128 sums of
// integers are exact below 10^34; a total beyond the storage range comes back rounded, does not decode, and is an
// error, never a clamp. A row whose delta is not a Decimal128 (old-format data) is an error too.
func (s *Store) SummarizeAdminHistory(ctx context.Context, tokenID string) (AdminHistorySummary, error) {
	cur, err := s.history.Aggregate(ctx, adminSummaryPipeline(tokenID))
	rows, err := storeAll[struct {
		Issued     bson.RawValue `bson:"issued"`
		Redeemed   bson.RawValue `bson:"redeemed"`
		Count      int64         `bson:"count"`
		NonDecimal int64         `bson:"nonDecimal"`
	}](ctx, cur, err)
	if err != nil {
		return AdminHistorySummary{}, err
	}
	sum := AdminHistorySummary{TotalIssued: zeroAmount(), TotalRedeemed: zeroAmount()}
	if len(rows) == 0 {
		return sum, nil
	}
	if n := rows[0].NonDecimal; n > 0 {
		return AdminHistorySummary{}, fmt.Errorf("admin summary: %d row(s) with a delta not stored as decimal128 (old-format data: use a fresh NODE_NAME)", n)
	}
	if err := sum.TotalIssued.UnmarshalBSONValue(byte(rows[0].Issued.Type), rows[0].Issued.Value); err != nil {
		return AdminHistorySummary{}, fmt.Errorf("admin summary: total issued: %w", err)
	}
	if err := sum.TotalRedeemed.UnmarshalBSONValue(byte(rows[0].Redeemed.Type), rows[0].Redeemed.Value); err != nil {
		return AdminHistorySummary{}, fmt.Errorf("admin summary: total redeemed: %w", err)
	}
	sum.ActionCount = rows[0].Count
	return sum, nil
}

// PageAdminHistoryNewestFirst lists a page of the token's history by admitSeq descending. The
// caller clamps limit (>= 1) and offset (>= 0).
func (s *Store) PageAdminHistoryNewestFirst(ctx context.Context, tokenID string, limit, offset int64) ([]AdminHistoryEntry, error) {
	cur, err := s.history.Find(ctx, bson.D{{Key: "tokenId", Value: tokenID}}, options.Find().
		SetSort(bson.D{{Key: "admitSeq", Value: -1}}).SetSkip(offset).SetLimit(limit).SetProjection(bson.D{{Key: "_id", Value: 0}}))
	return storeAll[AdminHistoryEntry](ctx, cur, err)
}

// TokenIDsWithHistory lists, sorted, every token with an admin-history row (the refold set).
func (s *Store) TokenIDsWithHistory(ctx context.Context) ([]string, error) {
	return storeDistinct(ctx, s.history, "tokenId", bson.D{})
}

// TokensTouchedBy lists, sorted, the tokens with a history row from txid.
func (s *Store) TokensTouchedBy(ctx context.Context, txid string) ([]string, error) {
	return storeDistinct(ctx, s.history, "tokenId", bson.D{{Key: "txid", Value: txid}})
}

// DeleteAdminHistoryByTxid deletes every history row of txid.
func (s *Store) DeleteAdminHistoryByTxid(ctx context.Context, txid string) error {
	_, err := s.history.DeleteMany(ctx, bson.D{{Key: "txid", Value: txid}})
	return err
}

// nextSeq increments counter id and returns its new value (TS: findOneAndUpdate $inc, upsert,
// returnDocument after; a missing result reads 1).
func (s *Store) nextSeq(ctx context.Context, id string) (int64, error) { return s.addSeq(ctx, id, 1) }

// addSeq adds n (>= 1) to counter id and returns its new value: the caller owns the n values ending there. A
// duplicate-key race on the first upsert is retried: the document exists then, so the retry increments it.
func (s *Store) addSeq(ctx context.Context, id string, n int64) (int64, error) {
	for attempt := 0; ; attempt++ {
		var doc struct {
			Seq int64 `bson:"seq"`
		}
		err := s.counters.FindOneAndUpdate(ctx, bson.D{{Key: "_id", Value: id}},
			bson.D{{Key: "$inc", Value: bson.D{{Key: "seq", Value: n}}}},
			options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&doc)
		if mongo.IsDuplicateKeyError(err) && attempt < 3 {
			continue
		}
		if errors.Is(err, mongo.ErrNoDocuments) {
			return n, nil
		}
		if err != nil {
			return 0, err
		}
		return doc.Seq, nil
	}
}

// NextAdmitSeq is the shared "admitSeq" counter: 1, 2, 3, ... unique under concurrency.
func (s *Store) NextAdmitSeq(ctx context.Context) (int64, error) { return s.nextSeq(ctx, "admitSeq") }

// ---- token registry (tm_mandala records, permanent: kept on spend, deleted only on eviction) ----

// StoreRegistryRecord stores the token's registry record unless it has one (first write wins) and
// reports whether this call stored it (TS 2.1 storeRegistryRecord; the boot repair counts restores).
func (s *Store) StoreRegistryRecord(ctx context.Context, r TokenRegistryRecord) (bool, error) {
	return storeInsertIfAbsent(ctx, s.tokenRegistry, bson.D{{Key: "tokenId", Value: r.TokenID}}, r)
}

// FindRegistryRecord reads the token's registry record, or nil.
func (s *Store) FindRegistryRecord(ctx context.Context, tokenID string) (*TokenRegistryRecord, error) {
	var r TokenRegistryRecord
	found, err := storeFindOne(ctx, s.tokenRegistry, bson.D{{Key: "tokenId", Value: tokenID}}, &r)
	if !found {
		return nil, err
	}
	return &r, nil
}

// ListRegistryRecords pages the records in (createdAt, tokenId) order; limit 0 = all.
func (s *Store) ListRegistryRecords(ctx context.Context, limit, skip int64) ([]TokenRegistryRecord, error) {
	opts := options.Find().SetSort(storeAsc("createdAt", "tokenId")).SetSkip(skip).SetProjection(bson.D{{Key: "_id", Value: 0}})
	if limit > 0 {
		opts = opts.SetLimit(limit)
	}
	cur, err := s.tokenRegistry.Find(ctx, bson.D{}, opts)
	return storeAll[TokenRegistryRecord](ctx, cur, err)
}

// DeleteRegistryRecord deletes the token's registry record (eviction of its deploy only).
func (s *Store) DeleteRegistryRecord(ctx context.Context, tokenID string) error {
	_, err := s.tokenRegistry.DeleteOne(ctx, bson.D{{Key: "tokenId", Value: tokenID}})
	return err
}

// AllRegistryTokenIDs lists, sorted, every recorded token (the boot union's first source).
func (s *Store) AllRegistryTokenIDs(ctx context.Context) ([]string, error) {
	return storeDistinct(ctx, s.tokenRegistry, "tokenId", bson.D{})
}
