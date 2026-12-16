package wiring

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sirdeggen/mandala/overlay-go/internal/maintenance"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
)

const (
	// OwnerIndexInterval is the period of the refold + reconcile run (overlay/src/ownerIndex.ts OWNER_INDEX_INTERVAL_MS).
	OwnerIndexInterval = 30 * time.Minute
	// OwnerIndexRetryBase is the first retry after a failed run; it doubles per consecutive failure, capped at the interval.
	OwnerIndexRetryBase = 10 * time.Second
	maxErrorClasses     = 5
)

// OwnerIndexStatus is the last run's outcome. LastError is the public summary (counts and error classes only).
type OwnerIndexStatus struct {
	Ran          bool
	LastRunAt    time.Time
	LastError    string
	Unrepairable []string
}

// OwnerIndexDeps are the run's collaborators. Each step gets the lock section it may write in (finding P1): a token's
// exclusive section, a topic's shared section, or the overlay-wide quiesce, all built from Locks by the run.
type OwnerIndexDeps struct {
	Locks               *maintenance.Locks
	TokenIDsWithHistory func(ctx context.Context) ([]string, error)
	// RefoldToken refolds one token (mandala.RefoldToken) inside exclusive, the token's exclusive section; since is the
	// stamp its last refold returned ("" = none), and an unchanged token is not refolded.
	RefoldToken func(ctx context.Context, tokenID, since string, exclusive mandala.Section) (stamp string, err error)
	// Reconcile reconciles one topic (mandala.ReconcileOwnerIndex), each page inside shared, the topic's shared section.
	Reconcile func(ctx context.Context, topic string, shared mandala.Section) (mandala.ReconcileResult, error)
	Topics    func() []string // registered tm_color_<id> (sorted) + mandala.KYCTopic; never tm_mandala
	Logf      func(format string, args ...any)
	// SweepOwnerIndex takes back the index rows of one registered token whose coin is not unspent admitted and returns
	// how many it took (ruling V-13, mandala.SweepOwnerIndex), each batch of takes inside exclusive. Required.
	SweepOwnerIndex func(ctx context.Context, tokenID string, exclusive mandala.Section) (int, error)
	// RebuildBalances heals mandalaBalances from mandalaTokens (ruling V-11, (*mandala.Store).RebuildBalances),
	// rewriting a drifted balance only inside quiesce. Required.
	RebuildBalances func(ctx context.Context, quiesce mandala.Section) (mandala.BalanceRebuild, error)
	// RebuildSupply heals the mandalaSupply counters from mandalaTokens ((*mandala.Store).RebuildSupplyIn), a counter
	// left behind by a crash or fault between a row write and its counter write. It scans without a lock and rewrites
	// a drifted token's counter only inside exclusive(tokenID), that token's exclusive section, so no submit moves the
	// counter while it is rewritten. Required.
	RebuildSupply func(ctx context.Context, exclusive func(tokenID string) mandala.Section) (mandala.SupplyRebuild, error)
}

// OwnerIndexMaintenance is D §4.2a rule 5 on the host: right after boot and on the interval it (1) refolds every token
// with admin history whose stamp moved since its last refold, (2) sweeps the phantom index rows of every registered
// token (V-13), (3) heals the balances (V-11) and the supply counters, then (4) reconciles each topic. No step stops the overlay (finding P1):
// a refold, a sweep batch or a reconcile page holds only its own token's topic, and only for a bounded piece of work,
// so submits on every other token run on; only a balance rewrite quiesces, and only for identities whose drift
// survived two re-reads. A token whose topic cannot be taken in time (a hung submit on it) faults that token's step
// alone. A run never fails the caller: faults are recorded, readiness degrades, and the next run comes sooner (10 s,
// doubling, capped at the interval).
//
// The first run starts at once in the background (finding P2: the listener does not wait for it), and readiness
// reads "not yet reconciled" until it ends. Until a token's first refold since boot has run, Pending reports its topic,
// so /submit answers a retryable 503 for it rather than fold onto a state a crash may have left stale.
type OwnerIndexMaintenance struct {
	d          OwnerIndexDeps
	mu         sync.Mutex
	status     OwnerIndexStatus
	running    bool
	timer      *time.Timer
	generation int
	interval   time.Duration
	failures   int
	stamps     map[string]string // token id -> the stamp of its last refold
	pending    map[string]bool   // token topics whose first refold since boot has not run
	firstRun   chan struct{}     // closed when the first run ends
	firstOnce  sync.Once
	runCtx     context.Context // the scheduled runs' ctx; Close cancels it
	cancel     context.CancelFunc
	inflight   sync.WaitGroup // scheduled runs in flight
}

// NewOwnerIndexMaintenance builds the maintenance; nothing runs until RunOnce or Start. A nil SweepOwnerIndex,
// RebuildBalances or RebuildSupply is a wiring bug and panics: a run without them would leave phantom rows, drifted
// balances and drifted supply counters.
func NewOwnerIndexMaintenance(d OwnerIndexDeps) *OwnerIndexMaintenance {
	if d.SweepOwnerIndex == nil || d.RebuildBalances == nil || d.RebuildSupply == nil {
		panic("wiring: OwnerIndexDeps.SweepOwnerIndex, RebuildBalances and RebuildSupply are required")
	}
	if d.Logf == nil {
		d.Logf = func(string, ...any) {}
	}
	runCtx, cancel := context.WithCancel(context.Background())
	return &OwnerIndexMaintenance{d: d, interval: OwnerIndexInterval, stamps: map[string]string{}, pending: map[string]bool{},
		firstRun: make(chan struct{}), runCtx: runCtx, cancel: cancel}
}

// MarkPending holds submits on the topics of tokenIDs back until each token's first refold has run (App.Start, before
// the listener). An id that is not a canonical token id is skipped.
func (m *OwnerIndexMaintenance) MarkPending(tokenIDs []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range tokenIDs {
		if topic, err := mandala.TokenTopic(id); err == nil {
			m.pending[topic] = true
		}
	}
}

// Begin readies a new writer tenure (Replica): the stamps and the last status are forgotten, so every token with
// history refolds as after a restart, and the topics of tokenIDs are pending again. The maintenance must not be running
// (a new tenure starts after Halt, or before the first Start).
func (m *OwnerIndexMaintenance) Begin(tokenIDs []string) {
	m.mu.Lock()
	m.stamps, m.pending, m.status, m.failures = map[string]string{}, map[string]bool{}, OwnerIndexStatus{}, 0
	m.mu.Unlock()
	m.MarkPending(tokenIDs)
}

// PendingTopics lists the pending topics, sorted (never nil): what the writer publishes for the readers.
func (m *OwnerIndexMaintenance) PendingTopics() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return sortedKeys(m.pending)
}

// Pending reports whether topic's token still waits for its first refold since boot.
func (m *OwnerIndexMaintenance) Pending(topic string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pending[topic]
}

// FirstRun is closed when the first run (RunOnce or the first Start run) has ended.
func (m *OwnerIndexMaintenance) FirstRun() <-chan struct{} { return m.firstRun }

// ownerIndexTopics is the production Topics: every registered token topic, then KYC. tm_mandala is never in it: the
// registry never journals, so there is nothing to reconcile there (C10).
func ownerIndexTopics(tokens *TokenTopics) func() []string {
	return func() []string {
		ids := tokens.Registered()
		topics := make([]string, 0, len(ids)+1)
		for _, id := range ids {
			if topic, err := mandala.TokenTopic(id); err == nil {
				topics = append(topics, topic)
			}
		}
		return append(topics, mandala.KYCTopic)
	}
}

var errorClassName = regexp.MustCompile(`^[A-Za-z_$][\w$]{0,63}$`)

// errorClass is the error's Go type name without pointer or package, the only part readiness publishes (TS F2: a
// driver's message can carry hosts and credentials). A name that is not a plain identifier reads "Error".
func errorClass(err error) string {
	name := strings.TrimLeft(fmt.Sprintf("%T", err), "*")
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	if !errorClassName.MatchString(name) {
		return "Error"
	}
	return name
}

// errorClasses lists the distinct classes sorted, at most five, then ", +N more".
func errorClasses(errs []error) string {
	set := map[string]bool{}
	for _, err := range errs {
		set[errorClass(err)] = true
	}
	all := make([]string, 0, len(set))
	for name := range set {
		all = append(all, name)
	}
	sort.Strings(all)
	if len(all) <= maxErrorClasses {
		return strings.Join(all, ", ")
	}
	return strings.Join(all[:maxErrorClasses], ", ") + fmt.Sprintf(", +%d more", len(all)-maxErrorClasses)
}

type topicError struct {
	topic string
	err   error
}

// summarizeOwnerIndex joins the run's faults in run order: the refold, the sweep (V-13), the balance rebuild (V-11),
// then each topic's reconcile.
func summarizeOwnerIndex(refold, sweep []error, rebuild, supply error, reconcile []topicError) string {
	var parts []string
	if len(refold) > 0 {
		parts = append(parts, fmt.Sprintf("refold failed for %d token(s) (%s)", len(refold), errorClasses(refold)))
	}
	if len(sweep) > 0 {
		parts = append(parts, fmt.Sprintf("sweep failed for %d token(s) (%s)", len(sweep), errorClasses(sweep)))
	}
	if rebuild != nil {
		parts = append(parts, fmt.Sprintf("balance rebuild failed (%s)", errorClass(rebuild)))
	}
	if supply != nil {
		parts = append(parts, fmt.Sprintf("supply rebuild failed (%s)", errorClass(supply)))
	}
	for _, r := range reconcile {
		parts = append(parts, fmt.Sprintf("reconcile %s failed (%s)", r.topic, errorClass(r.err)))
	}
	return strings.Join(parts, "; ")
}

// RunOnce runs one pass. It never fails the caller, and a call while a run is in flight returns at once without
// starting another.
func (m *OwnerIndexMaintenance) RunOnce(ctx context.Context) {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return
	}
	m.running = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.running = false
		m.mu.Unlock()
		m.firstOnce.Do(func() { close(m.firstRun) })
	}()
	m.run(ctx)
}

// exclusive is topic's exclusive section; shared its shared section.
func (m *OwnerIndexMaintenance) exclusive(topic string) mandala.Section {
	return func(ctx context.Context, fn func(context.Context) error) error {
		return m.d.Locks.WithExclusive(ctx, []string{topic}, fn)
	}
}

// tokenExclusive is the exclusive section of tokenID's topic. A token id with no topic (never a stored row's, but the
// supply rebuild reads ids from the store) falls back to the overlay-wide quiesce.
func (m *OwnerIndexMaintenance) tokenExclusive(tokenID string) mandala.Section {
	if topic, err := mandala.TokenTopic(tokenID); err == nil {
		return m.exclusive(topic)
	}
	return func(ctx context.Context, fn func(context.Context) error) error {
		return m.d.Locks.WithQuiesce(ctx, fn)
	}
}

func (m *OwnerIndexMaintenance) shared(topic string) mandala.Section {
	return func(ctx context.Context, fn func(context.Context) error) error {
		return m.d.Locks.WithShared(ctx, []string{topic}, fn)
	}
}

// lockFault reports an error that means the step did not run to its end: it never got its section (it timed out
// waiting) or its ctx ended (the run was cancelled, or the section's deadline passed).
func lockFault(err error) bool {
	var busy *maintenance.BusyError
	var wait *maintenance.WaitError
	return errors.As(err, &busy) || errors.As(err, &wait) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (m *OwnerIndexMaintenance) run(ctx context.Context) {
	ids, err := m.d.TokenIDsWithHistory(ctx)
	if err != nil {
		m.d.Logf("[mandala] owner index run failed: %v", err)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.status.LastError = fmt.Sprintf("owner index run failed (%s)", errorClass(err))
		m.failures++
		return
	}

	// 1. Refold, one token's exclusive section at a time.
	var refoldErrs []error
	started, refolded := time.Now(), 0
	// A token stops being pending as soon as its own refold has returned (finding F4), unless it never ran to its end;
	// one whose fold faulted goes on as before (its submits are not refused for a fault that maintenance reports).
	withHistory := map[string]bool{}
	for _, id := range ids {
		topic, err := mandala.TokenTopic(id)
		if err == nil {
			m.mu.Lock()
			since := m.stamps[id]
			m.mu.Unlock()
			var stamp string
			if stamp, err = m.d.RefoldToken(ctx, id, since, m.exclusive(topic)); err == nil {
				if stamp != since {
					refolded++
				}
				m.mu.Lock()
				m.stamps[id] = stamp
				m.mu.Unlock()
			}
		}
		if topic != "" {
			withHistory[topic] = true
			if err == nil || !lockFault(err) {
				m.mu.Lock()
				delete(m.pending, topic)
				m.mu.Unlock()
			}
		}
		if err != nil {
			refoldErrs = append(refoldErrs, err)
			m.d.Logf("[mandala] owner index error: refold %s: %s: %v", id, errorClass(err), err)
		}
	}
	m.d.Logf("[mandala] owner index refold: %d token(s), %d refolded, in %dms", len(ids), refolded, time.Since(started).Milliseconds())
	// A pending token with no history left needs no refold.
	m.mu.Lock()
	for topic := range m.pending {
		if !withHistory[topic] {
			delete(m.pending, topic)
		}
	}
	m.mu.Unlock()

	// 2. Sweep (V-13), then 3. balances (V-11). The sweep's debits come first, so the rebuild sums the rows that remain.
	// A fault in either is recorded like a refold fault (readiness degrades, the next run comes sooner) and the
	// reconcile still runs: the sweep takes rows of coins that are not unspent admitted, the reconcile repairs rows of
	// coins that are, so one never undoes the other. A sweep fault skips the rebuild, which would sum a half-swept
	// index.
	topics := m.d.Topics()
	var sweepErrs []error
	swept := 0
	for _, topic := range topics {
		id, ok := mandala.TokenIDOfTopic(topic)
		if !ok {
			continue
		}
		n, err := m.d.SweepOwnerIndex(ctx, id, m.exclusive(topic))
		swept += n // also on a fault: those takes stand
		if err != nil {
			sweepErrs = append(sweepErrs, err)
			m.d.Logf("[mandala] owner index error: sweep %s: %s: %v", id, errorClass(err), err)
		}
	}
	m.d.Logf("[mandala] owner index sweep: %d row(s) taken back", swept)
	var rebuildErr, supplyErr error
	if len(sweepErrs) == 0 {
		rebuilt, err := m.d.RebuildBalances(ctx, func(ctx context.Context, fn func(context.Context) error) error {
			return m.d.Locks.WithQuiesce(ctx, fn)
		})
		if err != nil {
			rebuildErr = err
			m.d.Logf("[mandala] owner index error: balance rebuild: %s: %v", errorClass(err), err)
		} else {
			m.d.Logf("[mandala] owner index balances: %d rebuilt", rebuilt.Changed)
			for _, key := range rebuilt.Unsafe {
				m.d.Logf("[mandala] owner index balance of %s exceeds the safe amount and was left as it is", key)
			}
		}
		// The supply rebuild runs whatever the balance rebuild's outcome (both read the rows, neither the other's
		// output). Each drifted token is rewritten in its own topic's exclusive section.
		if rebuilt, err := m.d.RebuildSupply(ctx, m.tokenExclusive); err != nil {
			supplyErr = err
			m.d.Logf("[mandala] owner index error: supply rebuild: %s: %v", errorClass(err), err)
		} else {
			m.d.Logf("[mandala] owner index supply counters: %d rebuilt", rebuilt.Changed)
			for _, id := range rebuilt.Unsafe {
				m.d.Logf("[mandala] owner index supply of %s exceeds the safe amount: its mints fail until it is back in range", id)
			}
		}
	}

	// 4. Reconcile, each page in its topic's shared section.
	var reconcileErrs []topicError
	unrepairable := []string{}
	for _, topic := range topics {
		r, err := m.d.Reconcile(ctx, topic, m.shared(topic))
		if err != nil {
			reconcileErrs = append(reconcileErrs, topicError{topic: topic, err: err})
			m.d.Logf("[mandala] owner index error: reconcile %s: %s: %v", topic, errorClass(err), err)
			continue
		}
		unrepairable = append(unrepairable, r.Unrepairable...)
		m.d.Logf("[mandala] owner index %s: scanned %d, repaired %d, unrepairable %d", topic, r.Scanned, r.Repaired, len(r.Unrepairable))
	}
	for _, op := range unrepairable {
		m.d.Logf("[mandala] owner index UNREPAIRABLE outpoint %s", op)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status = OwnerIndexStatus{Ran: true, LastRunAt: time.Now(), LastError: summarizeOwnerIndex(refoldErrs, sweepErrs, rebuildErr, supplyErr, reconcileErrs), Unrepairable: unrepairable}
	if m.status.LastError == "" {
		m.failures = 0
	} else {
		m.failures++
	}
}

// nextDelay is the wait before the next scheduled run: the interval after a success, else 10 s doubling per
// consecutive failure (exponent capped at 30), never above the interval. The caller holds m.mu.
func (m *OwnerIndexMaintenance) nextDelay() time.Duration {
	if m.failures == 0 {
		return m.interval
	}
	backoff := OwnerIndexRetryBase
	for i := 0; i < m.failures-1 && i < 30 && backoff < m.interval; i++ {
		backoff *= 2
	}
	if backoff > m.interval {
		return m.interval
	}
	return backoff
}

// Start arms a timer chain whose first run starts at once: each run is scheduled only after the previous one
// finished, so runs never overlap.
func (m *OwnerIndexMaintenance) Start(interval time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
	m.interval = interval
	m.armLocked(m.generation, 0)
}

func (m *OwnerIndexMaintenance) armLocked(generation int, delay time.Duration) {
	if generation != m.generation {
		return
	}
	m.inflight.Add(1)
	runCtx := m.runCtx
	m.timer = time.AfterFunc(delay, func() {
		defer m.inflight.Done()
		m.RunOnce(runCtx)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.armLocked(generation, m.nextDelay())
	})
}

// Stop ends the chain; a run already in flight finishes and does not re-arm. Idempotent.
func (m *OwnerIndexMaintenance) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
}

func (m *OwnerIndexMaintenance) stopLocked() {
	m.generation++
	if m.timer != nil {
		if m.timer.Stop() {
			m.inflight.Done() // never fired
		}
		m.timer = nil
	}
}

// Close stops the chain, cancels a scheduled run in flight (its lock waits and store calls end with ctx) and waits for
// it to return. Idempotent.
func (m *OwnerIndexMaintenance) Close() {
	m.mu.Lock()
	m.stopLocked()
	cancel := m.cancel
	m.mu.Unlock()
	cancel()
	m.inflight.Wait()
}

// Halt is Close for a writer that lost its tenure (Replica): the chain stops, a run in flight is cancelled and waited
// for, and a later Start (the next tenure) arms it again with a fresh ctx.
func (m *OwnerIndexMaintenance) Halt() {
	m.Close()
	m.mu.Lock()
	m.runCtx, m.cancel = context.WithCancel(context.Background())
	m.mu.Unlock()
}

func (m *OwnerIndexMaintenance) armed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.timer != nil
}

// Status is a copy of the last outcome.
func (m *OwnerIndexMaintenance) Status() OwnerIndexStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.status
	s.Unrepairable = slices.Clone(m.status.Unrepairable) // keeps [] as [] (a nil slice only before the first full run)
	return s
}

// Readiness is the mandala-owner-index check (critical: false, so it degrades readiness but never fails it).
func (m *OwnerIndexMaintenance) Readiness() (string, string) {
	s := m.Status()
	switch {
	case !s.Ran && s.LastError == "":
		return "degraded", "owner index not yet reconciled"
	case s.LastError != "":
		return "degraded", s.LastError
	case len(s.Unrepairable) > 0:
		return "degraded", fmt.Sprintf("%d owner index rows unrepairable", len(s.Unrepairable))
	default:
		return "ok", ""
	}
}
