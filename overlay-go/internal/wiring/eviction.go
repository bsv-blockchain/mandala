package wiring

import (
	"context"
	"errors"
	"fmt"
	"log"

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

// evictTx is the /arc-ingest terminal-status eviction (TT §6.5): the exact inverse of admission for inputs, per topic,
// taking the transaction's admitted descendants with it (evictWithDescendants). The whole run holds the reconcile lock
// and then the submit gate exclusively; this is the only place eviction takes them. Per transaction (evictOnce):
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
// Steps 3–7 run on a repeat callback too (all idempotent), so a retry after any failure converges.
func evictTx(d evictDeps) func(ctx context.Context, txid string) (mandala.EvictionOutcome, error) {
	return func(ctx context.Context, txid string) (mandala.EvictionOutcome, error) {
		var out mandala.EvictionOutcome
		run := func(ctx context.Context) error {
			o, err := evictWithDescendants(ctx, d, txid)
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
			return mandala.EvictionOutcome{}, &evictError{msg: fmt.Sprintf("the overlay is busy with maintenance, so %s could not be evicted; retry", txid), cause: err}
		}
		return out, err
	}
}

// evictWithDescendants evicts every transaction that stands on txid's outputs, children before parents, and then txid
// itself; the outcome is txid's own.
//
// Why cascade rather than refuse: eviction runs only for a final rejection Arcade has confirmed, so txid can never be
// mined, and neither can anything spending its outputs. Leaving such a descendant admitted keeps its outputs live on
// top of outputs that no longer exist while txid's inputs are handed back, so the same value is live twice (the
// descendant's outputs, and whatever spends the restored inputs next). Refusing the eviction instead would keep txid's
// outputs live forever, an overlay state no chain can match. Evicting the descendants the same way (inputs restored,
// stamped, rows retired, outputs and applied records deleted, history purged) leaves the live set equal to what can be
// on chain. Descendants are not confirmed with Arcade one by one: none can be mined while txid is finally rejected.
//
// Order is what makes a retry converge: txid's outputs are deleted only after every descendant is fully evicted, and
// as long as they exist their spend marks and consumedBy name the descendants (enginestore.SpendersOf), even one whose
// eviction failed after releasing its own marks. A descendant that fails stops the run before txid is touched, and the
// 503 brings the callback back.
func evictWithDescendants(ctx context.Context, d evictDeps, txid string) (mandala.EvictionOutcome, error) {
	descendants, err := descendantsChildrenFirst(ctx, d, txid)
	if err != nil {
		return mandala.EvictionOutcome{}, &evictError{msg: fmt.Sprintf("could not find the transactions spending the outputs of %s; retry", txid), cause: err}
	}
	for _, desc := range descendants {
		o, err := evictOnce(ctx, d, desc)
		if err != nil {
			return mandala.EvictionOutcome{}, &evictError{msg: fmt.Sprintf("could not evict %s, which descends from %s: %v", desc, txid, err), cause: err}
		}
		if !o.AlreadyEvicted {
			log.Printf("wiring: evicted %s with %s, whose outputs it spends (outpoints=%d tokenRows=%d)", desc, txid, o.RestoredOutpoints, o.RestoredTokenRows)
		}
	}
	return evictOnce(ctx, d, txid)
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
	rootSpenders, err := d.es.SpendersOf(ctx, root)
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
		spenders, err := d.es.SpendersOf(ctx, child)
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
