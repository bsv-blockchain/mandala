package mandala

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/sirdeggen/mandala/overlay-go/internal/amount"
	"github.com/sirdeggen/mandala/overlay-go/internal/brc162"
)

// A token topic's identify proves every admitted output's owner and journals them in one bulk before the engine
// commits; the engine then notifies the lookup once per output, and the per-output path reads each journal row
// back and writes its linkage, value row and credit one at a time. When RecordOwners inserted a transaction's
// whole batch, it hands the rows over in-process (freshJournals), and the lookup indexes every output of that
// transaction at its first notification: one bulk each for linkage, value rows and credits, and no read-backs.
// Anything else keeps the per-output path: no batch (a replay, another node's history, a repair, the KYC topic), an
// authority or deploy output (admin actions ride on authority outputs), or a journal row that does not describe the
// output.

// journalBatch is one (topic, txid) batch RecordOwners inserted whole.
type journalBatch struct {
	mu       sync.Mutex
	rows     []OwnerRecord
	pending  map[uint32]bool // outputs whose notification has not run yet
	flushed  bool            // every row is indexed
	fallback bool            // the per-output path indexes this transaction
}

// freshJournalsSize bounds the hand-over: a batch whose submit never commits (refused later, broadcast failure)
// is evicted oldest first, and the per-output path covers it if it ever commits.
const freshJournalsSize = 4096

type freshJournals struct {
	mu  sync.Mutex
	max int
	ll  *list.List
	m   map[string]*list.Element
}

type freshEntry struct {
	key   string
	batch *journalBatch
}

func newFreshJournals(max int) *freshJournals {
	return &freshJournals{max: max, ll: list.New(), m: map[string]*list.Element{}}
}

func freshKey(topic, txid string) string { return topic + "\x00" + txid }

func (c *freshJournals) put(topic, txid string, b *journalBatch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := freshKey(topic, txid)
	if e, ok := c.m[k]; ok {
		c.ll.Remove(e)
	}
	c.m[k] = c.ll.PushFront(&freshEntry{key: k, batch: b})
	if c.ll.Len() > c.max {
		old := c.ll.Back()
		c.ll.Remove(old)
		delete(c.m, old.Value.(*freshEntry).key)
	}
}

func (c *freshJournals) get(topic, txid string) *journalBatch {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[freshKey(topic, txid)]; ok {
		return e.Value.(*freshEntry).batch
	}
	return nil
}

// take removes and returns the batch, or nil.
func (c *freshJournals) take(topic, txid string) *journalBatch {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := freshKey(topic, txid)
	e, ok := c.m[k]
	if !ok {
		return nil
	}
	c.ll.Remove(e)
	delete(c.m, k)
	return e.Value.(*freshEntry).batch
}

// handOver records rows as a fresh batch when they are one transaction's rows on one topic, all inserted now.
// A write of one transaction's rows on one topic that inserted only some of them drops that transaction's earlier
// batch: only rows this insert wrote are handed over. KYC rows are never handed over: no token lookup serves that topic.
func (c *freshJournals) handOver(rows []OwnerRecord, inserted int64) {
	if c == nil || len(rows) == 0 || rows[0].Topic == KYCTopic {
		return
	}
	topic, txid := rows[0].Topic, rows[0].Txid
	b := &journalBatch{rows: append([]OwnerRecord(nil), rows...), pending: make(map[uint32]bool, len(rows))}
	for _, r := range rows {
		if r.Topic != topic || r.Txid != txid || b.pending[r.OutputIndex] {
			return
		}
		b.pending[r.OutputIndex] = true
	}
	if inserted != int64(len(rows)) {
		c.take(topic, txid)
		return
	}
	c.put(topic, txid, b)
}

// admitBatched indexes p's output through its transaction's fresh batch. handled=false sends the output down
// the per-output path.
func (l *TokenLookupService) admitBatched(ctx context.Context, p *engine.OutputAdmittedByTopic, a *lookupAdmitted, env *Envelope) (handled bool, err error) {
	b := l.store.fresh.get(l.topic, a.txid)
	if b == nil {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.pending[a.output.Index] {
		return false, nil
	}
	delete(b.pending, a.output.Index)
	if len(b.pending) == 0 {
		l.store.fresh.take(l.topic, a.txid)
	}
	if b.fallback {
		return false, nil
	}
	if b.flushed {
		return true, nil
	}
	outs, ok := batchOutputs(p, b.rows)
	if !ok {
		b.fallback = true
		return false, nil
	}
	if err := l.indexOwners(ctx, outs, b.rows, env); err != nil {
		// Like a per-output fault: the reconciler rebuilds missing rows from the journal, and the maintenance balance
		// rebuild restores a credit a failed credit bulk lost.
		l.store.fresh.take(l.topic, a.txid)
		b.fallback = true
		return true, err
	}
	b.flushed = true
	return true, nil
}

// batchOutputs parses every row's output; ok=false when any is not a value output whose journal row describes it
// (what ownerOf would accept).
func batchOutputs(p *engine.OutputAdmittedByTopic, rows []OwnerRecord) ([]*lookupAdmitted, bool) {
	outs := make([]*lookupAdmitted, 0, len(rows))
	for i := range rows {
		a, err := admittedOutputOf(p.AtomicBEEF, rows[i].OutputIndex)
		if err != nil || a == nil || a.output.Role != brc162.RoleValue ||
			!journalAgrees(&rows[i], a.output.TokenID, a.output.Role, a.output.Amount) {
			return nil, false
		}
		outs = append(outs, a)
	}
	return outs, true
}

// indexOwners is indexOwner for every output at once: linkage records, value rows, and a credit for each row
// this call inserted (a replay never credits twice).
func (l *TokenLookupService) indexOwners(ctx context.Context, outs []*lookupAdmitted, rows []OwnerRecord, env *Envelope) error {
	createdAt := time.Now().UTC()
	links := make([]LinkageRecord, 0, len(outs))
	tokens := make([]TokenRecord, 0, len(outs))
	for i, a := range outs {
		identityKey := rows[i].IdentityKey
		if raw, ok := env.OutputLinkage(a.output.Index); ok {
			if linkage, err := ParseLinkage(raw); err == nil { // D-13: an untyped linkage is not storable
				links = append(links, LinkageRecord{Txid: a.txid, OutputIndex: a.output.Index, IdentityKey: identityKey,
					Linkage: *linkage, CreatedAt: createdAt})
			}
		}
		tokens = append(tokens, TokenRecord{Txid: a.txid, OutputIndex: a.output.Index, TokenID: a.output.TokenID,
			Amount: amount.FromUint64(a.output.Amount), IdentityKey: identityKey, CreatedAt: createdAt})
	}
	return lookupEveryStep(
		func() error { return l.store.StoreLinkages(ctx, links) },
		func() error {
			// rows inserted before a fault are credited too: no later notification would credit them
			inserted, storeErr := l.store.StoreTokensIfAbsent(ctx, tokens)
			credits := make([]TokenRecord, 0, len(inserted))
			for i, ok := range inserted {
				if ok {
					credits = append(credits, tokens[i])
				}
			}
			return errors.Join(storeErr, l.store.CreditBalances(ctx, credits))
		},
	)
}

// StoreLinkages is StoreLinkage for many records in one unordered bulk; a record that loses an insert race
// (E11000) is stored again on its own, as StoreLinkage does.
func (s *Store) StoreLinkages(ctx context.Context, rs []LinkageRecord) error {
	if len(rs) == 0 {
		return nil
	}
	models := make([]mongo.WriteModel, 0, len(rs))
	for _, r := range rs {
		models = append(models, mongo.NewUpdateOneModel().SetFilter(storeOutpoint(r.Txid, r.OutputIndex)).
			SetUpdate(bson.D{{Key: "$set", Value: r}}).SetUpsert(true))
	}
	_, err := s.linkage.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
	if err == nil || !storeOnlyDuplicateKeys(err) {
		return err
	}
	var bwe mongo.BulkWriteException
	errors.As(err, &bwe)
	for _, we := range bwe.WriteErrors {
		if err := s.StoreLinkage(ctx, rs[we.Index]); err != nil {
			return err
		}
	}
	return nil
}

// StoreTokensIfAbsent is StoreTokenIfAbsent for many rows in one unordered bulk: inserted[i] reports whether
// this call inserted rows[i], also alongside an error. A duplicate-key race is a lost race, not a fault. Like
// StoreTokenIfAbsent, the inserting call adds each inserted row's amount to its token's supply counter (supply.go);
// a counter fault is returned with inserted, so the caller still credits the owners.
func (s *Store) StoreTokensIfAbsent(ctx context.Context, rows []TokenRecord) ([]bool, error) {
	inserted := make([]bool, len(rows))
	if len(rows) == 0 {
		return inserted, nil
	}
	models := make([]mongo.WriteModel, 0, len(rows))
	for _, r := range rows {
		models = append(models, mongo.NewUpdateOneModel().SetFilter(storeOutpoint(r.Txid, r.OutputIndex)).
			SetUpdate(bson.D{{Key: "$setOnInsert", Value: r}}).SetUpsert(true))
	}
	res, err := s.tokens.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
	if err != nil && storeOnlyDuplicateKeys(err) {
		err = nil
	}
	if res != nil {
		for i := range res.UpsertedIDs {
			if i >= 0 && int(i) < len(inserted) {
				inserted[i] = true
			}
		}
	}
	return inserted, errors.Join(err, s.creditSupply(ctx, rows, inserted))
}

// creditSupply is adjustSupply(+amount) for every inserted row in one unordered bulk.
func (s *Store) creditSupply(ctx context.Context, rows []TokenRecord, inserted []bool) error {
	models := make([]mongo.WriteModel, 0, len(rows))
	for i, r := range rows {
		if !inserted[i] {
			continue
		}
		models = append(models, mongo.NewUpdateOneModel().
			SetFilter(bson.D{{Key: "tokenId", Value: r.TokenID}, {Key: "shard", Value: supplyShard(r.Txid)}}).
			SetUpdate(bson.D{{Key: "$inc", Value: bson.D{{Key: "supply", Value: r.Amount}}}}).SetUpsert(true))
	}
	if len(models) == 0 {
		return nil
	}
	_, err := s.supply.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
	return err
}

// CreditBalances is AdjustBalance(+amount) for every row's owner in one unordered bulk.
func (s *Store) CreditBalances(ctx context.Context, rows []TokenRecord) error {
	if len(rows) == 0 {
		return nil
	}
	models := make([]mongo.WriteModel, 0, len(rows))
	for _, r := range rows {
		models = append(models, mongo.NewUpdateOneModel().SetFilter(bson.D{{Key: "identityKey", Value: r.IdentityKey}}).
			SetUpdate(bson.D{{Key: "$inc", Value: bson.D{{Key: "balance", Value: r.Amount}}}}).SetUpsert(true))
	}
	_, err := s.balances.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
	return err
}
