package wiring

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/sirdeggen/mandala/overlay-go/internal/arcade"
	"github.com/sirdeggen/mandala/overlay-go/internal/enginestore"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
)

// EvictionCheckInterval is the period of the eviction worker's pass over due entries.
const EvictionCheckInterval = time.Minute

// EvictionWorkerConfig tunes the eviction worker. Zero fields take DefaultEvictionWorkerConfig's values.
type EvictionWorkerConfig struct {
	// SettleDelay is the least time between the two Rejected reads an eviction needs.
	SettleDelay time.Duration
	// MaxAge bounds how long an entry Arcade answers undecided or SEEN is re-checked; past it the entry gives up with
	// an alert. Faults (a failed query, a busy gate, a store error) and a settled rejection never give up.
	MaxAge time.Duration
	// MinBackoff and MaxBackoff bound the delay before re-checking an undecided entry or retrying a failure
	// (doubling per attempt).
	MinBackoff, MaxBackoff time.Duration
	// MaxClosure caps the descendants one eviction may take; a larger closure is abandoned with an alert, since it
	// would hold the submit gate for the whole cascade.
	MaxClosure int
	// Batch is the most entries one pass handles.
	Batch int
}

// DefaultEvictionWorkerConfig is the production tuning.
func DefaultEvictionWorkerConfig() EvictionWorkerConfig {
	return EvictionWorkerConfig{
		SettleDelay: 10 * time.Minute,
		MaxAge:      48 * time.Hour,
		MinBackoff:  time.Minute,
		MaxBackoff:  30 * time.Minute,
		MaxClosure:  100,
		Batch:       20,
	}
}

func (c EvictionWorkerConfig) withDefaults() EvictionWorkerConfig {
	d := DefaultEvictionWorkerConfig()
	if c.SettleDelay <= 0 {
		c.SettleDelay = d.SettleDelay
	}
	if c.MaxAge <= 0 {
		c.MaxAge = d.MaxAge
	}
	if c.MinBackoff <= 0 {
		c.MinBackoff = d.MinBackoff
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = d.MaxBackoff
	}
	if c.MaxClosure <= 0 {
		c.MaxClosure = d.MaxClosure
	}
	if c.Batch <= 0 {
		c.Batch = d.Batch
	}
	return c
}

// errClosureChanged: under the locks the closure holds a transaction the worker did not check with Arcade.
var errClosureChanged = errors.New("the closure changed since it was checked")

// EvictionWorker turns Arcade's reports into evictions, deliberately and durably. /arc-ingest and the synchronous
// broadcast only queue a transaction (Enqueue, mandalaPendingEvictions); the worker, on its own timer, re-reads
// Arcade's record of each due entry (GET /tx/{txid}):
//   - Mined (a block hash or merkle path, MINED, IMMUTABLE): the entry is dropped and the transaction kept;
//   - Seen (SEEN_*, ACCEPTED_BY_NETWORK) or Undecided (in flight, double-spend attempt, orphan, stale block, unknown
//     to Arcade): the settle clock restarts and the entry is re-checked with backoff; past MaxAge it gives up with an
//     alert. A failed query restarts the clock too, but never gives up;
//   - Rejected: the first read starts the settle clock; a second Rejected read at least SettleDelay later (with no
//     other read in between) decides. One REJECTED read is not proof: peers disagree, and Arcade's record can move
//     from REJECTED back to SEEN and MINED.
//
// Deciding computes the closure (the transaction and every admitted descendant), refuses it whole (alert, entry
// abandoned) when any member has a stored merkle proof the chain tracker still accepts, when Arcade reports block
// evidence for a descendant, or when it exceeds MaxClosure; a descendant Arcade reports SEEN backs off. Otherwise it
// evicts through evictTx. Under the locks the plan refuses a closure grown since the check, and records the decision
// and closure before the first evictOnce. A recorded decision is final: later passes finish it (children first,
// idempotently) without asking Arcade again, so a partial failure always converges. Every write is guarded on the
// version the pass read, so a report landing mid-pass is never overwritten; a settle-clock reset that did not land is
// remembered in memory (unsettled) and restarts the clock on the next Rejected read.
type EvictionWorker struct {
	store  *mandala.Store
	es     *enginestore.Store
	d      evictDeps
	evict  func(ctx context.Context, root string, recorded []string, plan evictPlan) (mandala.EvictionOutcome, error)
	status func(ctx context.Context, txid string) (arcade.TxStatus, error)
	cfg    EvictionWorkerConfig
	now    func() time.Time
	logf   func(string, ...any)

	mu         sync.Mutex
	runMu      sync.Mutex
	unsettled  map[string]bool // txids whose settle-clock reset did not land; guarded by runMu
	timer      *time.Timer
	generation int
	cancel     context.CancelFunc // cancels the passes of the current chain (Halt)
}

func newEvictionWorker(store *mandala.Store, es *enginestore.Store, d evictDeps, status func(ctx context.Context, txid string) (arcade.TxStatus, error),
	cfg EvictionWorkerConfig, now func() time.Time, logf func(string, ...any)) *EvictionWorker {
	return &EvictionWorker{store: store, es: es, d: d, evict: evictTx(d), status: status, cfg: cfg.withDefaults(), now: now, logf: logf,
		unsettled: map[string]bool{}}
}

// Enqueue queues txid, reported by an /arc-ingest callback with txStatus, for a re-check. For a transaction already
// evicted it queues the repair instead: its eviction steps (all idempotent) run again on the next pass, without asking
// Arcade (mandala.Store.RequeueEvictedPendingEviction).
func (w *EvictionWorker) Enqueue(ctx context.Context, txid, txStatus string) error {
	return w.enqueue(ctx, txid, txStatus, "callback")
}

// EnqueueBroadcast queues txid after the synchronous broadcast answered a doubtful status. The broadcast has already
// succeeded, so a failure here can only be reported (alert): the transaction then relies on Arcade's own callback.
func (w *EvictionWorker) EnqueueBroadcast(ctx context.Context, txid, txStatus string) {
	if err := w.enqueue(ctx, txid, txStatus, "broadcast"); err != nil {
		w.logf("ALERT eviction: could not queue %s (broadcast answered %s) for a re-check: %v", txid, txStatus, err)
	}
}

func (w *EvictionWorker) enqueue(ctx context.Context, txid, txStatus, source string) error {
	if evicted, err := w.Evicted(ctx, txid); err != nil {
		return err
	} else if evicted {
		w.logf("eviction: %s is already evicted (reported %s by %s); its eviction steps are queued to run again", txid, txStatus, source)
		return w.store.RequeueEvictedPendingEviction(ctx, txid, txStatus, source, w.now())
	}
	return w.store.EnqueuePendingEviction(ctx, txid, txStatus, source, w.now())
}

// Evicted reports whether txid carries an eviction stamp.
func (w *EvictionWorker) Evicted(ctx context.Context, txid string) (bool, error) {
	rec, err := w.store.GetAdmission(ctx, txid)
	if err != nil {
		return false, err
	}
	return rec != nil && rec.EvictedAt != "", nil
}

// RunOnce handles the due entries (at most Batch) and returns how many it looked at. Passes never overlap; a cancelled
// ctx (Halt) ends the pass before its next entry.
func (w *EvictionWorker) RunOnce(ctx context.Context) int {
	w.runMu.Lock()
	defer w.runMu.Unlock()
	due, err := w.store.DuePendingEvictions(ctx, w.now(), w.cfg.Batch)
	if err != nil {
		w.logf("eviction: reading the queue failed: %v", err)
		return 0
	}
	for i := range due {
		if ctx.Err() != nil { // halted: the rest waits for the next writer's pass
			return i
		}
		w.process(ctx, &due[i])
	}
	return len(due)
}

// Start arms a timer chain: each pass is scheduled only after the previous one finished.
func (w *EvictionWorker) Start(interval time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopLocked()
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.armLocked(ctx, w.generation, interval)
}

func (w *EvictionWorker) armLocked(ctx context.Context, generation int, interval time.Duration) {
	if generation != w.generation {
		return
	}
	w.timer = time.AfterFunc(interval, func() {
		w.RunOnce(ctx)
		w.mu.Lock()
		defer w.mu.Unlock()
		w.armLocked(ctx, generation, interval)
	})
}

// Halt stops the chain, cancels a pass in flight and waits for it to return (a writer that lost its tenure must not
// evict). Start arms it again. Idempotent.
func (w *EvictionWorker) Halt() {
	w.mu.Lock()
	w.stopLocked()
	cancel := w.cancel
	w.cancel = nil
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	w.runMu.Lock()
	defer w.runMu.Unlock()
}

// armed reports whether a pass is scheduled (tests; a halted worker has none).
func (w *EvictionWorker) armed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.timer != nil
}

func (w *EvictionWorker) stopLocked() {
	w.generation++
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
}

func (w *EvictionWorker) process(ctx context.Context, e *mandala.PendingEviction) {
	now := w.now()
	if e.Decided() {
		w.finish(ctx, e, now)
		return
	}
	st, err := w.status(ctx, e.Txid)
	verdict := arcade.Undecided
	switch {
	case errors.Is(err, arcade.ErrNotFound):
		e.LastStatus = "NOT_FOUND"
	case err != nil:
		w.resetSettle(e)
		w.fault(ctx, e, now, "status query: "+err.Error())
		return
	default:
		e.LastStatus = st.TxStatus
		verdict = st.Verdict()
	}
	switch verdict {
	case arcade.Mined:
		w.logf("eviction: %s kept: Arcade reports %s (blockHash=%q merklePath=%t); queued as %s by %s", e.Txid, st.TxStatus, st.BlockHash, st.MerklePath != "", e.FirstStatus, e.Source)
		w.drop(ctx, e)
	case arcade.Seen, arcade.Undecided:
		w.resetSettle(e)
		w.retry(ctx, e, now, "")
	case arcade.Rejected:
		if e.RejectedSince.IsZero() || w.unsettled[e.Txid] {
			e.RejectedSince = now
			e.NextCheckAt = now.Add(w.cfg.SettleDelay)
			e.LastError = ""
			w.save(ctx, e)
			return
		}
		if now.Sub(e.RejectedSince) < w.cfg.SettleDelay {
			e.NextCheckAt = e.RejectedSince.Add(w.cfg.SettleDelay)
			w.save(ctx, e)
			return
		}
		w.decide(ctx, e, now)
	}
}

// resetSettle restarts the settle clock. Until a write of e lands, the reset is also held in memory: a Rejected read
// after a lost reset starts the clock again instead of deciding.
func (w *EvictionWorker) resetSettle(e *mandala.PendingEviction) {
	if !e.RejectedSince.IsZero() {
		w.unsettled[e.Txid] = true
	}
	e.RejectedSince = time.Time{}
}

// decide checks the closure of a settled rejection and evicts it, recording the decision under the locks first.
func (w *EvictionWorker) decide(ctx context.Context, e *mandala.PendingEviction, now time.Time) {
	closure, err := evictionClosure(ctx, w.d, e.Txid, nil)
	if err != nil {
		w.fault(ctx, e, now, "closure: "+err.Error())
		return
	}
	if n := len(closure) - 1; n > w.cfg.MaxClosure {
		w.abandon(ctx, e, fmt.Sprintf("%d descendants exceed the cap of %d", n, w.cfg.MaxClosure))
		return
	}
	if err := refuseOnChain(ctx, w.d, closure); err != nil {
		w.refused(ctx, e, now, err)
		return
	}
	for _, desc := range closure[:len(closure)-1] {
		st, err := w.status(ctx, desc)
		if errors.Is(err, arcade.ErrNotFound) {
			continue
		}
		if err != nil {
			w.fault(ctx, e, now, fmt.Sprintf("status query of descendant %s: %v", desc, err))
			return
		}
		switch st.Verdict() {
		case arcade.Mined:
			w.abandon(ctx, e, fmt.Sprintf("descendant %s is %s in Arcade", desc, st.TxStatus))
			return
		case arcade.Seen:
			// The network still holds it; Arcade may yet reject it (or mine it). Ask again later; RejectedSince is set,
			// so this never gives up on its own.
			w.retry(ctx, e, now, fmt.Sprintf("descendant %s is %s in Arcade", desc, st.TxStatus))
			return
		}
	}

	checked := closure
	plan := func(ctx context.Context, final []string) error {
		for _, txid := range final {
			if !slices.Contains(checked, txid) {
				return fmt.Errorf("%w: %s", errClosureChanged, txid)
			}
		}
		prev := *e
		e.Closure, e.DecidedAt, e.LastError, e.Attempts = final, now, "", 0
		if err := w.store.SavePendingEviction(ctx, e); err != nil {
			*e = prev
			return fmt.Errorf("recording the decision: %w", err)
		}
		w.logf("eviction: %s decided: Arcade reported %s twice, %s apart; evicting %d transaction(s) %v", e.Txid, e.LastStatus, now.Sub(e.RejectedSince), len(final), final)
		return nil
	}
	_, err = w.evict(ctx, e.Txid, nil, plan)
	switch {
	case err == nil:
		w.done(ctx, e)
	case e.Decided() && errors.Is(err, errOnChainEvidence):
		w.abandon(ctx, e, "a DECIDED eviction stopped part-way, operator repair needed: "+err.Error())
	case e.Decided():
		w.failed(ctx, e, now, err)
	default:
		// Nothing changed (on-chain evidence, closure grew, lock busy, decision not recorded): refused, or decided
		// again on the next pass.
		w.refused(ctx, e, now, err)
	}
}

// finish completes a recorded decision. New descendants found under the locks are added to the record (they stand
// on a decided closure and cannot be mined either); a stored merkle proof on any member stops it with an alert.
func (w *EvictionWorker) finish(ctx context.Context, e *mandala.PendingEviction, now time.Time) {
	plan := func(ctx context.Context, final []string) error {
		if slices.Equal(final, e.Closure) {
			return nil
		}
		e.Closure = final
		return w.store.SavePendingEviction(ctx, e)
	}
	_, err := w.evict(ctx, e.Txid, e.Closure, plan)
	switch {
	case err == nil:
		w.done(ctx, e)
	case errors.Is(err, errOnChainEvidence):
		w.abandon(ctx, e, "a DECIDED eviction stopped part-way, operator repair needed: "+err.Error())
	default:
		w.failed(ctx, e, now, err)
	}
}

func (w *EvictionWorker) backoff(attempts int) time.Duration {
	d := w.cfg.MinBackoff
	for i := 1; i < attempts && d < w.cfg.MaxBackoff; i++ {
		d *= 2
	}
	return min(d, w.cfg.MaxBackoff)
}

// retry re-schedules an entry Arcade answered without settling it, or gives it up past MaxAge. A settled rejection
// (RejectedSince set: a descendant still SEEN) never gives up here.
func (w *EvictionWorker) retry(ctx context.Context, e *mandala.PendingEviction, now time.Time, errText string) {
	e.Attempts++
	e.LastError = errText
	if e.RejectedSince.IsZero() && now.Sub(e.FirstSeenAt) > w.cfg.MaxAge {
		w.abandon(ctx, e, fmt.Sprintf("still undecided after %s (last status %q, last error %q)", now.Sub(e.FirstSeenAt), e.LastStatus, errText))
		return
	}
	e.NextCheckAt = now.Add(w.backoff(e.Attempts))
	w.save(ctx, e)
}

// fault re-schedules an entry whose check could not run (a failed query, a busy gate, a store error). A fault says
// nothing about the transaction, so it never gives the entry up; past MaxAge each one is an alert.
func (w *EvictionWorker) fault(ctx context.Context, e *mandala.PendingEviction, now time.Time, errText string) {
	e.Attempts++
	e.LastError = errText
	e.NextCheckAt = now.Add(w.backoff(e.Attempts))
	if age := now.Sub(e.FirstSeenAt); age > w.cfg.MaxAge {
		w.logf("ALERT eviction: %s still unchecked after %s, retry at %s: %s", e.Txid, age, e.NextCheckAt.Format(time.RFC3339), errText)
	}
	w.save(ctx, e)
}

// refused handles errOnChainEvidence (abandon) or another failure (fault) before a decision.
func (w *EvictionWorker) refused(ctx context.Context, e *mandala.PendingEviction, now time.Time, err error) {
	if errors.Is(err, errOnChainEvidence) {
		w.abandon(ctx, e, err.Error())
		return
	}
	w.fault(ctx, e, now, err.Error())
}

// failed re-schedules a recorded decision that did not complete. It never gives up: the overlay is inconsistent until
// it finishes, so every failure is an alert.
func (w *EvictionWorker) failed(ctx context.Context, e *mandala.PendingEviction, now time.Time, err error) {
	e.Attempts++
	e.LastError = err.Error()
	e.NextCheckAt = now.Add(w.backoff(e.Attempts))
	w.logf("ALERT eviction: decided eviction of %s (closure %v) failed, attempt %d, retry at %s: %v", e.Txid, e.Closure, e.Attempts, e.NextCheckAt.Format(time.RFC3339), err)
	w.save(ctx, e)
}

// abandon gives an entry up for good (never due again unless a new report revives an undecided one, or a re-POST
// requeues an evicted transaction) with an alert.
func (w *EvictionWorker) abandon(ctx context.Context, e *mandala.PendingEviction, reason string) {
	e.Exhausted = true
	e.LastError = reason
	w.logf("ALERT eviction: %s not evicted, entry abandoned: %s", e.Txid, reason)
	w.save(ctx, e)
}

func (w *EvictionWorker) done(ctx context.Context, e *mandala.PendingEviction) {
	w.logf("eviction: %s evicted with %d descendant(s)", e.Txid, len(e.Closure)-1)
	w.drop(ctx, e)
}

// drop deletes the entry, unless a report landed since it was read (then it is looked at again).
func (w *EvictionWorker) drop(ctx context.Context, e *mandala.PendingEviction) {
	if err := w.store.DeletePendingEviction(ctx, e); err != nil {
		w.logf("eviction: removing the entry of %s failed (it will be looked at again): %v", e.Txid, err)
		return
	}
	delete(w.unsettled, e.Txid)
}

// save writes the entry, unless a report landed since it was read (then it is looked at again). Once a write lands,
// the stored settle clock is the truth again.
func (w *EvictionWorker) save(ctx context.Context, e *mandala.PendingEviction) {
	if err := w.store.SavePendingEviction(ctx, e); err != nil {
		w.logf("eviction: saving the entry of %s failed (it will be looked at again): %v", e.Txid, err)
		return
	}
	delete(w.unsettled, e.Txid)
}
