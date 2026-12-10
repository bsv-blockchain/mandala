package wiring

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"

	"github.com/sirdeggen/mandala/overlay-go/internal/enginestore"
	"github.com/sirdeggen/mandala/overlay-go/internal/maintenance"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
)

// evictDeps are the stores eviction mutates and the quiesce that keeps it off every live fold and reconcile.
type evictDeps struct {
	es      *enginestore.Store
	store   *mandala.Store
	quiesce func(ctx context.Context, fn func(context.Context) error) error
}

// evictError's Error() is the retry text of overlay/src/eviction.ts exactly (the /arc-ingest 503 carries it); Unwrap()
// is the dependency fault behind it.
type evictError struct {
	msg   string
	cause error
}

func (e *evictError) Error() string { return e.msg }
func (e *evictError) Unwrap() error { return e.cause }

// errOnChainEvidence: a transaction in the closure carries a stored merkle proof, so the eviction is refused whole.
var errOnChainEvidence = errors.New("on-chain evidence")

// evictPlan sees the closure (children first, the root last) under the locks, before anything is evicted. An error
// stops the run with nothing changed; the eviction worker uses it to refuse a closure it has not checked and to record
// its decision durably before the first evictOnce.
type evictPlan func(ctx context.Context, closure []string) error

// evictTx is the terminal-status eviction (TT §6.5): the exact inverse of admission for inputs, per topic, over root
// and every admitted transaction standing on its outputs. It is the only place eviction takes the locks (the reconcile
// lock, then the submit gate, exclusively), held across the closure computation, the plan and the evictions, so no
// submit can add a descendant in between. Before the plan, a closure holding a transaction with a stored merkle proof
// is refused (errOnChainEvidence). recorded is a closure decided earlier (nil for a first run); see evictionClosure.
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
		var out mandala.EvictionOutcome
		run := func(ctx context.Context) error {
			closure, err := evictionClosure(ctx, d, root, recorded)
			if err != nil {
				return &evictError{msg: fmt.Sprintf("could not find the transactions spending the outputs of %s; retry", root), cause: err}
			}
			if err := refuseOnChain(ctx, d.es, closure); err != nil {
				return err
			}
			if plan != nil {
				if err := plan(ctx, closure); err != nil {
					return err
				}
			}
			o, err := evictClosure(ctx, d, closure)
			out = o
			return err
		}
		if d.quiesce == nil {
			err := run(ctx)
			return out, err
		}
		err := d.quiesce(ctx, run)
		var busy *maintenance.BusyError
		if errors.As(err, &busy) {
			return mandala.EvictionOutcome{}, &evictError{msg: fmt.Sprintf("the overlay is busy with maintenance, so %s could not be evicted; retry", root), cause: err}
		}
		return out, err
	}
}

// refuseOnChain fails with errOnChainEvidence when any transaction in closure has a stored validated (or immutable)
// merkle proof: the engine's own evidence that it is in a block, which no Arcade answer overrides.
func refuseOnChain(ctx context.Context, es *enginestore.Store, closure []string) error {
	for _, txid := range closure {
		has, err := es.HasMerkleProof(ctx, txid)
		if err != nil {
			return &evictError{msg: fmt.Sprintf("could not read the merkle proof state of %s; retry", txid), cause: err}
		}
		if has {
			return fmt.Errorf("%w: %s has a stored merkle proof, so the closure of %s is not evicted", errOnChainEvidence, txid, closure[len(closure)-1])
		}
	}
	return nil
}

// evictClosure evicts closure in order (children first) and returns the root's (last) outcome. A descendant that
// fails stops the run before its parents are touched.
func evictClosure(ctx context.Context, d evictDeps, closure []string) (mandala.EvictionOutcome, error) {
	root := closure[len(closure)-1]
	for _, desc := range closure[:len(closure)-1] {
		o, err := evictOnce(ctx, d, desc)
		if err != nil {
			return mandala.EvictionOutcome{}, &evictError{msg: fmt.Sprintf("could not evict %s, which descends from %s: %v", desc, root, err), cause: err}
		}
		if !o.AlreadyEvicted {
			log.Printf("wiring: evicted %s with %s, from whose outputs it descends (outpoints=%d tokenRows=%d)", desc, root, o.RestoredOutpoints, o.RestoredTokenRows)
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
// released, one that admitted no outputs (no consumedBy), and one spending an output of txid no topic admitted.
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
		if !slices.Contains(out, t) {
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
