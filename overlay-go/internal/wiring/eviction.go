package wiring

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"

	"github.com/sirdeggen/mandala/overlay-go/internal/enginestore"
	"github.com/sirdeggen/mandala/overlay-go/internal/maintenance"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
)

// evictDeps are the stores eviction mutates, the locks that keep it off every live fold and reconcile of the topics it
// writes (nil: no locking, the caller excludes), and the chain tracker a stored merkle proof is re-checked against
// (nil: every stored proof counts). beforeLock and locked are test hooks: between computing an attempt's keys and
// locking them, and once they are held and confirmed.
type evictDeps struct {
	es         *enginestore.Store
	store      *mandala.Store
	locks      *maintenance.Locks
	tracker    chaintracker.ChainTracker
	beforeLock func(keys []string)
	locked     func(keys []string)
}

// evictError's Error() is the retry text of overlay/src/eviction.ts (the eviction worker records it as the entry's
// lastError and logs it); Unwrap() is the dependency fault behind it.
type evictError struct {
	msg   string
	cause error
}

func (e *evictError) Error() string { return e.msg }
func (e *evictError) Unwrap() error { return e.cause }

// errOnChainEvidence: a transaction in the closure carries a stored merkle proof the chain tracker still accepts, so
// the eviction is refused (whole, when found before the first evictOnce).
var errOnChainEvidence = errors.New("on-chain evidence")

// evictPlan sees the closure (children first, the root last) under the locks, before anything is evicted. An error
// stops the run with nothing changed; the eviction worker uses it to refuse a closure it has not checked and to record
// its decision durably before the first evictOnce.
type evictPlan func(ctx context.Context, closure []string) error

// evictLockAttempts is how many times evictTx computes its keys, locks them and finds the closure grown past them.
const evictLockAttempts = 3

// evictTx is the terminal-status eviction (TT §6.5): the exact inverse of admission for inputs, per topic, over root
// and every admitted transaction standing on its outputs. It is the only place eviction takes the locks, and it holds,
// exclusively, every topic the closure can write (evictionKeys) and nothing else (finding P1: a submit on another
// token neither waits for it nor holds it up). The closure and its keys are computed with no lock, the keys taken in
// canonical order, and both computed again under the locks: a submit admitted in between on a topic not taken can have
// grown the closure, so the run releases and starts over with the larger set (at most evictLockAttempts times, then a
// retryable error). A submit on a held topic waits; one that could grow the closure must name a held topic (it spends
// an output of a closure member, which exists only on topics that member was admitted to), so the confirmed set stays
// complete while it is held. A closure whose keys cannot be listed (evictionKeys' quiesce) runs inside the overlay-wide
// quiesce instead. The locks are held across the confirmed closure, the plan and the evictions, so no
// submit can add a descendant in between. Before the plan, a closure holding a transaction with a stored merkle proof
// is refused (errOnChainEvidence). recorded is a closure decided earlier (nil for a first run); see evictionClosure.
// evictClosure checks each member again right before evicting it, since proof ingest does not take these locks.
//
// Per transaction, children first (evictOnce):
//  1. read the admission record (fails closed: an unreadable record means we do not know what to restore);
//  2. unless already evicted, unmark every engine-side spend by this txid (all topics) and restore the owner rows of
//     its inputs from the owner journal, per journal row and only where the engine shows the coin live again on that
//     row's topic (D-7);
//  3. stamp evictedAt — only now, so a failed restore never publishes "its inputs are spendable again" over coins that
//     are still marked spent;
//  4. retire the evicted tx's own index rows (D-10: value rows debit their owner, authority rows go, and at vout 0 the
//     deploy metadata and registry record), which also covers tokens this overlay no longer hosts;
//  5. delete its engine outputs on every topic;
//  6. delete its applied records on every topic;
//  7. purge its history rows and refold every token they touched.
//
// Steps 3–7 run on a repeat too (all idempotent), so re-running a recorded closure after any failure converges.
//
// Why cascade rather than refuse: a transaction finally rejected (as the worker establishes before calling this) can
// never be mined, and neither can anything spending its outputs. Leaving such a descendant admitted keeps its outputs
// live on top of outputs that no longer exist while root's inputs are handed back, so the same value is live twice
// (the descendant's outputs, and whatever spends the restored inputs next). Refusing instead would keep root's outputs
// live forever, an overlay state no chain can match.
func evictTx(d evictDeps) func(ctx context.Context, root string, recorded []string, plan evictPlan) (mandala.EvictionOutcome, error) {
	return func(ctx context.Context, root string, recorded []string, plan evictPlan) (mandala.EvictionOutcome, error) {
		if d.locks == nil {
			closure, err := evictionClosure(ctx, d, root, recorded)
			if err != nil {
				return mandala.EvictionOutcome{}, closureError(root, err)
			}
			return evictPlanned(ctx, d, closure, plan)
		}
		for range evictLockAttempts {
			closure, err := evictionClosure(ctx, d, root, recorded)
			if err != nil {
				return mandala.EvictionOutcome{}, closureError(root, err)
			}
			keys, whole, err := evictionKeys(ctx, d, closure)
			if err != nil {
				return mandala.EvictionOutcome{}, keysError(root, err)
			}
			if d.beforeLock != nil {
				d.beforeLock(keys)
			}
			var release func()
			if whole {
				release, err = d.locks.Quiesce(ctx)
			} else {
				release, err = d.locks.Exclusive(ctx, keys)
			}
			var busy *maintenance.BusyError
			var wait *maintenance.WaitError
			if errors.As(err, &busy) || errors.As(err, &wait) {
				return mandala.EvictionOutcome{}, &evictError{msg: fmt.Sprintf("the overlay is busy with maintenance, so %s could not be evicted; retry", root), cause: err}
			}
			if err != nil {
				return mandala.EvictionOutcome{}, err
			}
			out, done, err := func() (mandala.EvictionOutcome, bool, error) {
				defer release()
				sctx, cancel := context.WithTimeout(ctx, maintenance.SectionTimeout)
				defer cancel()
				closure, err := evictionClosure(sctx, d, root, recorded)
				if err != nil {
					return mandala.EvictionOutcome{}, true, closureError(root, err)
				}
				now, nowWhole, err := evictionKeys(sctx, d, closure)
				if err != nil {
					return mandala.EvictionOutcome{}, true, keysError(root, err)
				}
				if !whole && (nowWhole || !subset(now, keys)) {
					return mandala.EvictionOutcome{}, false, nil
				}
				if d.locked != nil {
					d.locked(keys)
				}
				out, err := evictPlanned(sctx, d, closure, plan)
				return out, true, err
			}()
			if done {
				return out, err
			}
		}
		return mandala.EvictionOutcome{}, &evictError{msg: fmt.Sprintf("the transactions spending the outputs of %s kept changing, so it could not be evicted; retry", root)}
	}
}

func closureError(root string, err error) error {
	return &evictError{msg: fmt.Sprintf("could not find the transactions spending the outputs of %s; retry", root), cause: err}
}

func keysError(root string, err error) error {
	return &evictError{msg: fmt.Sprintf("could not find the topics the eviction of %s writes; retry", root), cause: err}
}

// evictPlanned refuses a closure holding on-chain evidence, runs the plan, then evicts the closure.
func evictPlanned(ctx context.Context, d evictDeps, closure []string, plan evictPlan) (mandala.EvictionOutcome, error) {
	if err := refuseOnChain(ctx, d, closure); err != nil {
		return mandala.EvictionOutcome{}, err
	}
	if plan != nil {
		if err := plan(ctx, closure); err != nil {
			return mandala.EvictionOutcome{}, err
		}
	}
	return evictClosure(ctx, d, closure)
}

// evictionKeys lists, sorted, every topic the eviction of closure can write, per member: the topics holding its
// outputs (deleted, and their spend marks read) or its applied records (deleted); the topics its admission record
// names, which are the topics it marked inputs spent on (unmarked) — a transaction without a record named only topics
// with no admission scheme, so KYC; the topics of the journal rows of the inputs it spent (rows restored there); the
// token topics its history touched (refolded); and its own tm_color_<txid>_0 (at vout 0 a deploy's metadata and
// registry record go).
//
// A member with no restore snapshot (no record, or a legacy one) is covered differently (finding F6): a resubmit of
// it naming a topic it was not admitted on could mark its inputs spent there beside the eviction, so its keys also
// hold every topic holding an output it spends (inputTopics). When its transaction cannot be read (no stored output
// carries it), quiesce is true: the caller takes the overlay-wide quiesce instead of the keys.
func evictionKeys(ctx context.Context, d evictDeps, closure []string) (keys []string, quiesce bool, err error) {
	set := map[string]bool{}
	for _, tx := range closure {
		outputs, err := d.es.OutputTopics(ctx, tx)
		if err != nil {
			return nil, false, err
		}
		applied, err := d.es.AppliedTopics(ctx, tx)
		if err != nil {
			return nil, false, err
		}
		for _, topic := range append(outputs, applied...) {
			set[topic] = true
		}
		rec, err := d.store.GetAdmission(ctx, tx)
		if err != nil {
			return nil, false, err
		}
		if rec == nil {
			set[mandala.KYCTopic] = true
		} else {
			for _, topic := range rec.Topics {
				set[topic] = true
			}
		}
		if rec == nil || rec.Restore == nil {
			topics, known, err := inputTopics(ctx, d.es, tx)
			if err != nil {
				return nil, false, err
			}
			if !known {
				quiesce = true
			}
			for _, topic := range topics {
				set[topic] = true
			}
		} else {
			for _, op := range rec.Restore.SpentOutpoints {
				in, vout, ok := parseOutpoint(op)
				if !ok {
					continue
				}
				topics, err := d.store.OwnerJournalTopics(ctx, in, vout)
				if err != nil {
					return nil, false, err
				}
				for _, topic := range topics {
					set[topic] = true
				}
			}
		}
		tokens, err := d.store.TokensTouchedBy(ctx, tx)
		if err != nil {
			return nil, false, err
		}
		for _, id := range tokens {
			if topic, err := mandala.TokenTopic(id); err == nil {
				set[topic] = true
			}
		}
		if own := mandala.TokenTopicOfTxid(tx); own != "" {
			set[own] = true
		}
	}
	return slices.Sorted(maps.Keys(set)), quiesce, nil
}

// inputTopics lists every topic holding an output of a transaction txid spends (a superset of the topics a resubmit
// of txid could mark its inputs spent on), read from txid's own transaction in the engine. known is false when no
// stored output of txid carries it.
func inputTopics(ctx context.Context, es *enginestore.Store, txid string) (topics []string, known bool, err error) {
	raw, found, err := es.RawTxHexByTxid(ctx, txid)
	if err != nil || !found {
		return nil, false, err
	}
	tx, err := transaction.NewTransactionFromHex(raw)
	if err != nil {
		return nil, false, err
	}
	seen := map[string]bool{}
	for _, in := range tx.Inputs {
		if in.SourceTXID == nil || seen[in.SourceTXID.String()] {
			continue
		}
		seen[in.SourceTXID.String()] = true
		got, err := es.OutputTopics(ctx, in.SourceTXID.String())
		if err != nil {
			return nil, false, err
		}
		topics = append(topics, got...)
	}
	return topics, true, nil
}

// subset reports whether every key of a is in b (b sorted).
func subset(a, b []string) bool {
	for _, k := range a {
		if _, found := slices.BinarySearch(b, k); !found {
			return false
		}
	}
	return true
}

// refuseOnChain fails with errOnChainEvidence when any transaction in closure has on-chain evidence (onChain).
func refuseOnChain(ctx context.Context, d evictDeps, closure []string) error {
	for _, txid := range closure {
		has, err := onChain(ctx, d, txid)
		if err != nil {
			return err
		}
		if has {
			return fmt.Errorf("%w: %s has a stored merkle proof, so the closure of %s is not evicted", errOnChainEvidence, txid, closure[len(closure)-1])
		}
	}
	return nil
}

// onChain reports whether txid has a stored validated (or immutable) merkle proof whose root the chain tracker still
// accepts at its height: the engine's own evidence that it is in a block, which no Arcade answer overrides. A proof a
// reorg disowned stays stored (nothing here reconciles roots), so it is re-checked rather than trusted; one stored
// without a root, or with no tracker to ask, counts. A tracker that cannot answer fails the check (retry).
func onChain(ctx context.Context, d evictDeps, txid string) (bool, error) {
	proofs, err := d.es.MerkleProofs(ctx, txid)
	if err != nil {
		return false, &evictError{msg: fmt.Sprintf("could not read the merkle proof state of %s; retry", txid), cause: err}
	}
	for _, p := range proofs {
		if d.tracker == nil || p.MerkleRoot == "" {
			return true, nil
		}
		root, err := chainhash.NewHashFromHex(p.MerkleRoot)
		if err != nil {
			return true, nil
		}
		ok, err := d.tracker.IsValidRootForHeight(ctx, root, p.BlockHeight)
		if err != nil {
			return false, &evictError{msg: fmt.Sprintf("could not check the stored merkle root of %s with the chain tracker; retry", txid), cause: err}
		}
		if ok {
			return true, nil
		}
		log.Printf("wiring: the stored merkle proof of %s (root %s at height %d) is not on the chain tracker's chain; not counted as on-chain evidence", txid, p.MerkleRoot, p.BlockHeight)
	}
	return false, nil
}

// evictClosure evicts closure in order (children first) and returns the root's (last) outcome. A descendant that
// fails stops the run before its parents are touched. Each member is checked for on-chain evidence right before it is
// evicted (a proof can land after refuseOnChain: proof ingest does not take the eviction's locks); one with evidence
// stops the run there, so it and everything it descends from stay admitted, and if a member was already evicted the
// stop is an alert. Residual: a proof stored between this check and the member's own evictOnce is not seen (the
// window is one evictOnce); the MINED alert in /arc-ingest reports that case.
func evictClosure(ctx context.Context, d evictDeps, closure []string) (mandala.EvictionOutcome, error) {
	root := closure[len(closure)-1]
	for i, txid := range closure {
		has, err := onChain(ctx, d, txid)
		if err != nil {
			return mandala.EvictionOutcome{}, err
		}
		if has {
			if i > 0 {
				log.Printf("ALERT wiring: %s gained a merkle proof during the eviction of %s; stopped after evicting %v, %s and %v stay admitted. Operator repair needed",
					txid, root, closure[:i], txid, closure[i+1:])
			}
			return mandala.EvictionOutcome{}, fmt.Errorf("%w: %s has a stored merkle proof, so the eviction of %s stopped before it", errOnChainEvidence, txid, root)
		}
		if txid == root {
			break
		}
		o, err := evictOnce(ctx, d, txid)
		if err != nil {
			return mandala.EvictionOutcome{}, &evictError{msg: fmt.Sprintf("could not evict %s, which descends from %s: %v", txid, root, err), cause: err}
		}
		if !o.AlreadyEvicted {
			log.Printf("wiring: evicted %s with %s, from whose outputs it descends (outpoints=%d tokenRows=%d)", txid, root, o.RestoredOutpoints, o.RestoredTokenRows)
		}
	}
	return evictOnce(ctx, d, root)
}

// evictionClosure lists root's admitted descendants children first, then root. It takes no lock (the eviction worker
// computes it before deciding, to check each member with Arcade) and evictTx recomputes it under the locks.
//
// With recorded (a closure decided and persisted earlier) the result is every descendant found now that recorded does
// not hold, in walk order, followed by recorded as it stands. A retry therefore never depends on what the failed run
// already cleared: recorded keeps every member it decided on, in its children-first order. Anything found now and not
// recorded was admitted after the decision, so it can only be a child, never a parent, of a recorded member, and goes
// first.
func evictionClosure(ctx context.Context, d evictDeps, root string, recorded []string) ([]string, error) {
	found, err := descendantsChildrenFirst(ctx, d, root)
	if err != nil {
		return nil, err
	}
	if len(recorded) == 0 {
		return append(found, root), nil
	}
	known := make(map[string]bool, len(recorded))
	for _, txid := range recorded {
		known[txid] = true
	}
	out := make([]string, 0, len(found)+len(recorded))
	for _, txid := range found {
		if !known[txid] {
			out = append(out, txid)
		}
	}
	return append(out, recorded...), nil
}

// spendersOf is the union of what the engine knows (spend marks and consumedBy on txid's outputs,
// enginestore.SpendersOf) and what the admission records know (restore snapshots naming an outpoint of txid,
// mandala.Store.SpendersByRestore). The records cover what the engine cannot: a spender whose marks an eviction
// released, one that admitted no outputs (no consumedBy), and one spending an output of txid no topic admitted. A
// record-only spender counts only with an engine footprint (an applied record or a spend mark,
// enginestore.HasEngineFootprint): /submit writes the provisional record before the engine verifies anything, so a
// submit that failed (or a refused competing spend) leaves a record that is no descendant.
func spendersOf(ctx context.Context, d evictDeps, txid string) ([]string, error) {
	engine, err := d.es.SpendersOf(ctx, txid)
	if err != nil {
		return nil, err
	}
	records, err := d.store.SpendersByRestore(ctx, txid)
	if err != nil {
		return nil, err
	}
	out := engine
	for _, t := range records {
		if slices.Contains(out, t) {
			continue
		}
		took, err := d.es.HasEngineFootprint(ctx, t)
		if err != nil {
			return nil, err
		}
		if took {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out, nil
}

// descendantsChildrenFirst walks the spenders of root's outputs, and of theirs, depth first, and lists them in post
// order (each transaction after every transaction spending its outputs); root itself is not listed. Transactions form
// a DAG, so a spender reached twice (a diamond) is listed once, after all of its own spenders.
func descendantsChildrenFirst(ctx context.Context, d evictDeps, root string) ([]string, error) {
	type frame struct {
		txid     string
		spenders []string
		next     int
	}
	rootSpenders, err := spendersOf(ctx, d, root)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{root: true}
	stack := []frame{{txid: root, spenders: rootSpenders}}
	var order []string
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.next == len(top.spenders) {
			if top.txid != root {
				order = append(order, top.txid)
			}
			stack = stack[:len(stack)-1]
			continue
		}
		child := top.spenders[top.next]
		top.next++
		if seen[child] {
			continue
		}
		seen[child] = true
		spenders, err := spendersOf(ctx, d, child)
		if err != nil {
			return nil, err
		}
		stack = append(stack, frame{txid: child, spenders: spenders})
	}
	return order, nil
}

func evictOnce(ctx context.Context, d evictDeps, txid string) (mandala.EvictionOutcome, error) {
	var out mandala.EvictionOutcome
	rec, err := d.store.GetAdmission(ctx, txid)
	if err != nil {
		return out, &evictError{msg: fmt.Sprintf("the admission record for %s could not be read, so its inputs cannot be restored; retry", txid), cause: err}
	}
	out.AlreadyEvicted = rec != nil && rec.EvictedAt != ""

	if !out.AlreadyEvicted {
		unmarked, err := d.es.UnmarkSpentBySpendTxid(ctx, txid)
		if err != nil {
			return out, &evictError{msg: fmt.Sprintf("could not restore the spent inputs of %s; retry", txid), cause: err}
		}
		out.RestoredOutpoints = int(unmarked)
		var spent []string
		if rec != nil && rec.Restore != nil {
			spent = rec.Restore.SpentOutpoints
		} else {
			log.Printf("wiring: evicting %s with no restore snapshot on record: spends unmarked, no owner row to restore", txid)
		}
		restored, err := restoreLiveInputs(ctx, d.es, d.store, spent)
		if err != nil {
			op := txid
			var ie *inputRestoreError
			if errors.As(err, &ie) {
				op = ie.Outpoint
			}
			return out, &evictError{msg: fmt.Sprintf("could not restore the owner row for %s; retry", op), cause: err}
		}
		out.RestoredTokenRows = restored
	}

	if err := d.store.MarkEvicted(ctx, txid); err != nil {
		return out, &evictError{msg: fmt.Sprintf("the eviction of %s could not be recorded; retry", txid), cause: err}
	}
	if _, err := mandala.RetireOutputs(ctx, d.store, txid); err != nil {
		return out, &evictError{msg: fmt.Sprintf("could not retire the index rows of %s; retry", txid), cause: err}
	}
	if err := d.es.DeleteOutputsByTxid(ctx, txid); err != nil {
		return out, &evictError{msg: fmt.Sprintf("could not delete the engine records of %s; retry", txid), cause: err}
	}
	if err := d.es.DeleteAppliedTransactionsByTxid(ctx, txid); err != nil {
		return out, &evictError{msg: fmt.Sprintf("could not delete the engine records of %s; retry", txid), cause: err}
	}
	if _, err := mandala.PurgeAndRefold(ctx, d.store, txid); err != nil {
		return out, &evictError{msg: fmt.Sprintf("could not refold the tokens touched by %s; retry", txid), cause: err}
	}
	return out, nil
}

// directEvict is App.EvictTx: evictTx with no recorded closure and no plan.
func directEvict(evict func(ctx context.Context, root string, recorded []string, plan evictPlan) (mandala.EvictionOutcome, error)) func(ctx context.Context, txid string) (mandala.EvictionOutcome, error) {
	return func(ctx context.Context, txid string) (mandala.EvictionOutcome, error) {
		return evict(ctx, txid, nil, nil)
	}
}
