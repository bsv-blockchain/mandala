// Package wiring assembles the Mandala overlay on BRC-162 with token topics on one overlay: Mongo, the v3 mandala
// store and verifier, the static registry (tm_mandala / ls_mandala) and KYC (tm_mandala_kyc / ls_mandala_kyc) topics,
// the TokenTopics registrar that alone creates tm_color_<id> / ls_color_<id>, the in-repo engine.Storage (enginestore), the
// per-topic maintenance locks and the host seams /submit and /arc-ingest use. The overlay neither syncs with peers nor
// advertises (token-topics design §14 A1.1).
package wiring

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/sirdeggen/mandala/overlay-go/internal/arcade"
	"github.com/sirdeggen/mandala/overlay-go/internal/enginestore"
	"github.com/sirdeggen/mandala/overlay-go/internal/lease"
	"github.com/sirdeggen/mandala/overlay-go/internal/maintenance"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
)

// defaultChaintracksPrefix mirrors overlay/src/index.ts's `process.env.CHAINTRACKS_API_PREFIX ?? '/v2'`.
const defaultChaintracksPrefix = "/v2"

// Config is the node configuration. cmd/overlay's loadConfig fills it from the environment; IssuerKeys come from
// ParseIssuerKeys, TokenAllowlist/TokenAllowlistSet from ParseTokenAllowlist, AdminCORSOrigins from
// httpapi.ParseAdminCORSOrigins (resolved there so this package never imports httpapi).
type Config struct {
	NodeName            string
	ServerPrivKeyHex    string
	HostingURL          string
	MongoURL            string
	Network             string
	ArcadeURL           string
	ArcadeAPIKey        string
	ArcadeCallbackURL   string
	ArcadeCallbackToken string
	ChaintracksURL      string
	ChaintracksPrefix   string
	AdminAPIToken       string
	AdminCORSOrigins    []string
	IssuerKeys          []string // parsed MANDALA_ISSUER_KEYS; Build fails on an empty set (manager constructor error)
	TokenAllowlist      []string // deploy txids; meaningful only when TokenAllowlistSet
	TokenAllowlistSet   bool
	// SanctionsListFile is the SANCTIONS_LIST_FILE path the screen reads (SanctionsList); empty screens nobody
	// (cmd/overlay's loadConfig allows that on main only with SANCTIONS_DISABLED=true).
	SanctionsListFile string
	// EvictionSettleDelay is the least time between the two REJECTED reads of Arcade an eviction needs
	// (EVICTION_SETTLE_DELAY; 0 means DefaultEvictionWorkerConfig's 10 minutes).
	EvictionSettleDelay time.Duration
	// InstanceID names this replica in the writer lease (OVERLAY_INSTANCE_ID; "" means DefaultInstanceID()).
	InstanceID string
	// LeaseTTL and LeaseRenewInterval time the writer lease (OVERLAY_LEASE_TTL, OVERLAY_LEASE_RENEW_INTERVAL; 0 means
	// DefaultLeaseTTL and DefaultLeaseRenewInterval). The TTL must be at least three renewal intervals.
	LeaseTTL           time.Duration
	LeaseRenewInterval time.Duration
	// TopicPollInterval is how often a replica re-reads the token topics from Mongo (0 means DefaultTopicPollInterval).
	TopicPollInterval time.Duration
	RetentionDepth    uint32 // ENGINE_RETENTION_DEPTH (ParseRetentionDepth); 0 = retention off
}

// App is the wired application: the engine, the Mandala stores, the registrar, the locks and the host seams httpapi
// serves from.
type App struct {
	Engine      *engine.Engine
	Store       *mandala.Store
	EngineStore *enginestore.Store
	Verifier    *mandala.Verifier
	Mongo       *mongo.Database
	Tokens      *TokenTopics
	Registry    *mandala.TokenRegistryTopicManager
	// Locks are the per-topic shared/exclusive locks: submits take their topics shared, evictions and the owner-index
	// steps take one token's topic exclusively (finding P1).
	Locks *maintenance.Locks
	// SubmitGate is what /submit holds for the whole request: its topics' shared slots, refused (retryable) while a
	// named token still waits for its first refold since boot.
	SubmitGate *SubmitGate
	// OwnerIndex runs the boot and interval refold, sweep, balance rebuild and reconcile and answers the readiness check.
	OwnerIndex *OwnerIndexMaintenance
	// Sanctions is the SANCTIONS_LIST_FILE screen (nil when none is configured); it answers a readiness check.
	Sanctions *SanctionsList
	// Retention prunes settled spent engine outputs on an interval; nil when ENGINE_RETENTION_DEPTH is off.
	Retention *Retention

	ArcadeEnabled       bool
	ArcadeCallbackToken string
	// Evictions queues the transactions Arcade reports final-rejected or doubtful and decides, on its own timer,
	// which to evict (EvictionWorker). Set only with Arcade; Start arms it.
	Evictions *EvictionWorker
	// Replica holds or follows the writer lease: only its writer admits /submit and /arc-ingest and runs the owner-index
	// maintenance and the eviction worker. Start starts it.
	Replica *Replica

	// PrepareSubmitCompensation snapshots a submit's inputs before Engine.Submit and returns the broadcast-failure
	// compensation (prepareSubmitCompensation). Always set: the snapshot is also what the admission record keeps for
	// a later eviction.
	PrepareSubmitCompensation func(ctx context.Context, beef []byte, topics []string) (compensate func(ctx context.Context, fence func() bool) error, restore *mandala.RestoreSnapshot, err error)
	// EvictTx evicts txid and its admitted descendants now (evictTx with no recorded closure and no plan), refusing a
	// closure that holds a stored merkle proof. It asks Arcade nothing: production evictions go through Evictions,
	// which decides first. Always set.
	EvictTx func(ctx context.Context, txid string) (mandala.EvictionOutcome, error)
	// AppliedAdmissionProof maps every topic with an engine applied record for txid to its admitted vouts.
	AppliedAdmissionProof func(ctx context.Context, txid string) (map[string][]uint32, error)
	// FindRawTxs resolves raw tx hex by txid (activity, Task 24).
	FindRawTxs func(ctx context.Context, txids []string) (map[string]string, error)
	// OutputBeefWhere serves the stored BEEF of one output from the first topic accept() approves (recovery routes).
	OutputBeefWhere func(ctx context.Context, txid string, vout uint32, accept func(topic string) bool) (beef []byte, topic string, found bool, err error)

	ServerPrivKeyHex string
	AdminAPIToken    string
	AdminCORSOrigins []string
	// HostingURL (the origin signatures are bound to), IssuerKeys (MANDALA_ISSUER_KEYS) and AdminNonces back the
	// console's wallet-signed admin requests (S4).
	HostingURL  string
	IssuerKeys  []string
	AdminNonces *AdminNonceStore
}

// buildOptions carries the injection seams.
type buildOptions struct {
	broadcaster transaction.Broadcaster
	tracker     chaintracker.ChainTracker
}

// Option customizes Build without changing its signature.
type Option func(*buildOptions)

// WithBroadcaster injects a transaction broadcaster.
func WithBroadcaster(b transaction.Broadcaster) Option {
	return func(o *buildOptions) { o.broadcaster = b }
}

// WithChainTracker injects a chain tracker.
func WithChainTracker(ct chaintracker.ChainTracker) Option {
	return func(o *buildOptions) { o.tracker = ct }
}

// scriptsOnlyTracker is the permissive ChainTracker used when no Arcade is configured — the Go mirror of the TS
// engine's 'scripts only' mode: every merkle root is accepted, so SPV degrades to script checks.
type scriptsOnlyTracker struct{}

var _ chaintracker.ChainTracker = scriptsOnlyTracker{}

// IsValidRootForHeight always accepts.
func (scriptsOnlyTracker) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return true, nil
}

// CurrentHeight reports 0 — nothing in the engine consults it.
func (scriptsOnlyTracker) CurrentHeight(context.Context) (uint32, error) {
	return 0, nil
}

// Build connects Mongo (db <NodeName>_lookup_services, shared by the Mandala store and the engine storage), wires the
// static topics and the token-topic registrar, and returns the App. Token topics are not registered here: Start runs
// the boot union, and /submit's deploy hook (Task 23) registers new deploys. With an empty ArcadeURL the chain tracker
// is scripts-only and the broadcaster nil; with one, Build defaults both to Arcade unless opts injected them.
func Build(ctx context.Context, cfg Config, opts ...Option) (*App, error) {
	var o buildOptions
	for _, opt := range opts {
		opt(&o)
	}

	var txStatus func(ctx context.Context, txid string) (arcade.TxStatus, error)
	if cfg.ArcadeURL != "" {
		txStatus = arcade.NewStatusClient(cfg.ArcadeURL, cfg.ArcadeAPIKey, nil).Status
		if o.broadcaster == nil {
			callbackURL := cfg.ArcadeCallbackURL
			if callbackURL == "" && cfg.HostingURL != "" {
				callbackURL = strings.TrimRight(cfg.HostingURL, "/") + "/arc-ingest"
			}
			o.broadcaster = arcade.NewBroadcaster(cfg.ArcadeURL, cfg.ArcadeAPIKey, callbackURL, cfg.ArcadeCallbackToken, nil)
		}
		if o.tracker == nil {
			chaintracksURL := cfg.ChaintracksURL
			if chaintracksURL == "" {
				chaintracksURL = strings.TrimRight(cfg.ArcadeURL, "/") + "/chaintracks"
			}
			prefix := cfg.ChaintracksPrefix
			if prefix == "" {
				prefix = defaultChaintracksPrefix
			}
			o.tracker = arcade.NewChaintracks(chaintracksURL, prefix, nil)
		}
	}

	leaseTTL, leaseRenew, topicPoll := cfg.LeaseTTL, cfg.LeaseRenewInterval, cfg.TopicPollInterval
	if leaseTTL <= 0 {
		leaseTTL = DefaultLeaseTTL
	}
	if leaseRenew <= 0 {
		leaseRenew = DefaultLeaseRenewInterval
	}
	if topicPoll <= 0 {
		topicPoll = DefaultTopicPollInterval
	}
	if leaseTTL < 3*leaseRenew {
		return nil, fmt.Errorf("wiring: the lease TTL (%s) must be at least three renewal intervals (%s)", leaseTTL, leaseRenew)
	}
	instanceID := cfg.InstanceID
	if instanceID == "" {
		instanceID = DefaultInstanceID()
	}
	if !ValidInstanceID(instanceID) {
		return nil, fmt.Errorf("wiring: instance id %q is not 1-128 letters, digits, '.', '_', ':' or '-' starting with a letter or digit", instanceID)
	}

	// The sanctions list is read before Mongo, so a bad file stops the boot naming the variable.
	var screening mandala.ScreeningProvider = mandala.NoSanctions{}
	var sanctions *SanctionsList
	if cfg.SanctionsListFile != "" {
		list, err := NewSanctionsList(cfg.SanctionsListFile)
		if err != nil {
			return nil, fmt.Errorf("wiring: %w", err)
		}
		screening, sanctions = list, list
	}

	client, err := mongo.Connect(mongoClientOptions(cfg.MongoURL))
	if err != nil {
		return nil, fmt.Errorf("wiring: mongo connect: %w", err)
	}
	if err := client.Ping(ctx, nil); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, fmt.Errorf("wiring: mongo ping: %w", err)
	}
	fail := func(err error) (*App, error) {
		_ = client.Disconnect(context.Background())
		return nil, err
	}
	db := client.Database(cfg.NodeName + "_lookup_services")

	// Index creation failures abort startup (mandala.NewStore and enginestore.New both create eagerly).
	store, err := mandala.NewStore(db)
	if err != nil {
		return fail(err)
	}
	verifier, err := mandala.NewVerifier(cfg.ServerPrivKeyHex)
	if err != nil {
		return fail(fmt.Errorf("wiring: verifier: %w", err))
	}
	overlayPriv, err := ec.PrivateKeyFromHex(cfg.ServerPrivKeyHex)
	if err != nil {
		return fail(fmt.Errorf("wiring: overlay identity: %w", err))
	}
	es, err := enginestore.New(db)
	if err != nil {
		return fail(err)
	}
	adminNonces, err := NewAdminNonceStore(ctx, db)
	if err != nil {
		return fail(err)
	}

	spends := spendChecker(es, store)
	deps := mandala.TokenTopicDeps{
		Verifier:       verifier,
		TrustedIssuers: cfg.IssuerKeys,
		// No MembershipExempt: the trusted issuers are already exempt from access mode and membership, and no flow
		// makes the overlay identity a token owner or input (it only verifies linkage and signs admissions). Exempting
		// it would let whoever holds the overlay key receive and move tokens past an active KYC registry, an
		// issuer-grade privilege the overlay key must not have.
		Store:      store,
		Engine:     es,
		Screening:  screening,
		Membership: mandala.KYCMembership{Store: store},
		Spends:     spends,
		// the K every deploy's req must name (contract §4): this overlay's SERVER_PRIVATE_KEY pub
		OverlayIdentityKey: overlayPriv.PubKey().ToDERHex(),
	}
	registry, err := mandala.NewTokenRegistryTopicManager(deps)
	if err != nil {
		return fail(fmt.Errorf("wiring: %s: %w", mandala.MandalaTopic, err))
	}
	kyc, err := mandala.NewKYCTopicManager(mandala.KYCTopicDeps{
		Verifier:       verifier,
		TrustedIssuers: cfg.IssuerKeys,
		Store:          store,
		Engine:         es,
		Claims:         store,
		Spends:         spends, // V-17: the token topics' conflicting-spend guard
	})
	if err != nil {
		return fail(fmt.Errorf("wiring: %s: %w", mandala.KYCTopic, err))
	}

	tracker := o.tracker
	if tracker == nil {
		tracker = scriptsOnlyTracker{}
	}
	eng := engine.NewEngine(&engine.Config{
		Managers: map[string]engine.TopicManager{
			mandala.MandalaTopic: registry,
			mandala.KYCTopic:     kyc,
		},
		LookupServices: map[string]engine.LookupService{
			mandala.MandalaLookup: mandala.NewTokenRegistryLookupService(verifier, store),
			mandala.KYCLookup:     mandala.NewKYCLookupService(store),
		},
		Storage:      es,
		ChainTracker: tracker,
		Broadcaster:  o.broadcaster,
		HostingURL:   cfg.HostingURL,
	})

	locks := maintenance.NewLocks(maintenance.DefaultDrainTimeout)
	tokens := NewTokenTopics(eng, cfg.TokenAllowlist, cfg.TokenAllowlistSet, tokenTopicFactory(deps, verifier, store, es))
	tokens.known = func(ctx context.Context, tokenID string) (bool, error) {
		rec, err := store.FindRegistryRecord(ctx, tokenID)
		return rec != nil, err
	}
	leaseStore, err := lease.New(db, leaseTTL, leaseTTL-leaseRenew)
	if err != nil {
		return fail(fmt.Errorf("wiring: %w", err))
	}
	ownerIndex := NewOwnerIndexMaintenance(OwnerIndexDeps{
		Locks:               locks,
		TokenIDsWithHistory: store.TokenIDsWithHistory,
		RefoldToken: func(ctx context.Context, tokenID, since string, exclusive mandala.Section) (string, error) {
			stamp, _, err := mandala.RefoldToken(ctx, store, tokenID, since, exclusive)
			return stamp, err
		},
		Reconcile: func(ctx context.Context, topic string, shared mandala.Section) (mandala.ReconcileResult, error) {
			return mandala.ReconcileOwnerIndex(ctx, mandala.ReconcileDeps{Store: store, Engine: es, Topic: topic, Shared: shared})
		},
		Topics: ownerIndexTopics(tokens),
		Logf:   log.Printf,
		SweepOwnerIndex: func(ctx context.Context, tokenID string, exclusive mandala.Section) (int, error) {
			return mandala.SweepOwnerIndex(ctx, mandala.SweepDeps{Store: store, Engine: es, Spends: spends, Applied: es, TokenIDs: []string{tokenID},
				Exclusive: func(ctx context.Context, _ string, fn func(context.Context) error) error { return exclusive(ctx, fn) }})
		},
		RebuildBalances: store.RebuildBalances,
		RebuildSupply:   store.RebuildSupplyIn,
	})
	evictD := evictDeps{es: es, store: store, locks: locks, tracker: tracker}
	evict := evictTx(evictD)
	var evictions *EvictionWorker
	if txStatus != nil {
		evictions = newEvictionWorker(store, es, evictD, txStatus, EvictionWorkerConfig{SettleDelay: cfg.EvictionSettleDelay}, time.Now, log.Printf)
		if b, ok := o.broadcaster.(*arcade.Broadcaster); ok {
			b.OnNonFinal(evictions.EnqueueBroadcast)
		}
	}
	app := &App{
		Engine:                    eng,
		Store:                     store,
		EngineStore:               es,
		Verifier:                  verifier,
		Mongo:                     db,
		Tokens:                    tokens,
		Registry:                  registry,
		Locks:                     locks,
		SubmitGate:                &SubmitGate{locks: locks, pending: ownerIndex.Pending},
		OwnerIndex:                ownerIndex,
		Sanctions:                 sanctions,
		ArcadeEnabled:             cfg.ArcadeURL != "",
		ArcadeCallbackToken:       cfg.ArcadeCallbackToken,
		PrepareSubmitCompensation: prepareSubmitCompensation(es, store, db.Collection(OwedCompensationsCollection)),
		EvictTx:                   directEvict(evict),
		Evictions:                 evictions,
		AppliedAdmissionProof:     appliedAdmissionProof(es),
		FindRawTxs:                findRawTxs(es),
		OutputBeefWhere:           es.OutputBeefWhere,
		ServerPrivKeyHex:          cfg.ServerPrivKeyHex,
		AdminAPIToken:             cfg.AdminAPIToken,
		AdminCORSOrigins:          cfg.AdminCORSOrigins,
		HostingURL:                cfg.HostingURL,
		IssuerKeys:                cfg.IssuerKeys,
		AdminNonces:               adminNonces,
	}
	if cfg.RetentionDepth > 0 {
		if err := es.EnsureRetentionIndex(ctx); err != nil {
			return fail(err)
		}
		app.Retention = NewRetention(cfg.RetentionDepth, tracker.CurrentHeight, func(ctx context.Context, horizon uint32) (int, error) {
			return es.PruneSettled(ctx, horizon, tracker.IsValidRootForHeight)
		}, log.Printf)
	}
	app.Replica = newReplica(leaseStore, instanceID, leaseTTL, leaseRenew, topicPoll, replicaHooks{
		acquired:   app.acquired,
		begin:      app.beginWriter,
		end:        app.endWriter,
		pending:    ownerIndex.PendingTopics,
		syncTopics: app.syncTopics,
	}, log.Printf)
	return app, nil
}

// Start runs the boot union (TT §6.2.1) so a known token never answers unknown-topic (Review Focus 4), then starts the
// replica (Replica.Start): it takes the writer lease if it is free, and alone on the database it always is, so a single
// replica is the writer when Start returns, as before the lease existed. Becoming the writer (beginWriter) runs the
// registry's boot repair (D-21), the handed-off compensations and the supply-counter build (for a store that has none,
// mandala.Store.EnsureSupplyCounters), marks every token with admin history pending and starts the owner-index
// maintenance in the background: its first run (refold, sweep, balances, supply, reconcile; O(history) and O(outputs))
// begins at once, and the 30-minute interval follows; with Arcade, the eviction worker starts too, and with
// ENGINE_RETENTION_DEPTH the retention interval. Start returns without waiting for that run
// (finding P2): the caller listens at once, readiness reads degraded until the run ends, and a submit naming a pending
// token, or a read of it (httpapi.WithTokenPending), gets a retryable 503 until that token's refold has run. A fault in
// the boot union, the history read or the repair fails boot; an owner-index fault only degrades readiness. A replica
// that finds the lease held is a reader: it serves reads and polls the token topics, and the renewal loop makes it the
// writer when the lease frees up.
func (a *App) Start(ctx context.Context) error {
	if _, err := a.Tokens.Boot(ctx, a.topicSources()...); err != nil {
		return fmt.Errorf("wiring: start: %w", err)
	}
	if err := a.Replica.Start(ctx); err != nil {
		return fmt.Errorf("wiring: start: %w", err)
	}
	return nil
}

// topicSources are the persisted token-topic sources: the registry records and the owner journal's topics.
func (a *App) topicSources() []TokenIDSource {
	return []TokenIDSource{a.Store.AllRegistryTokenIDs, journalTokenIDs(a.Store)}
}

// syncTopics is the replica's topic poll: the boot union again (Ensure skips what is hosted).
func (a *App) syncTopics(ctx context.Context) error {
	_, err := a.Tokens.Boot(ctx, a.topicSources()...)
	return err
}

// acquired readies a new lease epoch: every token with admin history is pending again (as at a restart) until its
// refold under this tenure has run, and the replica publishes that set for the readers.
func (a *App) acquired(ctx context.Context) error {
	withHistory, err := a.Store.TokenIDsWithHistory(ctx)
	if err != nil {
		return fmt.Errorf("tokens with admin history: %w", err)
	}
	a.OwnerIndex.Begin(withHistory)
	return nil
}

// beginWriter is the start of a tenure: the token topics are synced (a deploy the previous writer admitted after this
// replica's last poll), the registry's lost records restored (D-21; writer only, so it never races an eviction's
// delete), the compensations an earlier writer handed off run (repairOwedCompensations), and the maintenance started.
func (a *App) beginWriter(ctx context.Context) error {
	if err := a.syncTopics(ctx); err != nil {
		return err
	}
	restored, err := mandala.NewTokenRegistryLookupService(a.Verifier, a.Store).RestoreMissingRecords(ctx)
	if err != nil {
		return fmt.Errorf("restore registry records: %w", err)
	}
	if len(restored) > 0 {
		log.Printf("wiring: restored %d lost token registry record(s): %v", len(restored), restored)
	}
	if err := repairOwedCompensations(ctx, a.EngineStore, a.Store, a.Mongo.Collection(OwedCompensationsCollection), log.Printf); err != nil {
		return err
	}
	// A store written before the supply counter gets it built from the rows, here, before the new writer admits: no
	// submit can run on this tenure yet.
	if built, err := a.Store.EnsureSupplyCounters(ctx); err != nil {
		return fmt.Errorf("build the supply counters: %w", err)
	} else if built {
		log.Printf("wiring: built the token supply counters from the value rows")
	}
	a.OwnerIndex.Start(OwnerIndexInterval)
	if a.Evictions != nil {
		a.Evictions.Start(EvictionCheckInterval)
	}
	if a.Retention != nil {
		a.Retention.Start(RetentionInterval)
	}
	return nil
}

// endWriter is the end of a tenure: the maintenance, the eviction worker and the retention interval stop, their work
// in flight cancelled and waited for. Idempotent.
func (a *App) endWriter() {
	a.OwnerIndex.Halt()
	if a.Evictions != nil {
		a.Evictions.Halt()
	}
	if a.Retention != nil {
		a.Retention.Stop()
	}
}

// TokenPending reports whether reads and submits of topic's token are held back: the holder of the lease answers from
// its own pending set, a reader from the set the writer last published.
func (a *App) TokenPending(topic string) bool {
	if a.Replica != nil && a.Replica.Started() && !a.Replica.Holding() {
		return a.Replica.ReaderPending(topic)
	}
	return a.OwnerIndex.Pending(topic)
}

// SubmitGate is /submit's hold on its topics (httpapi.SubmitGate): a shared slot on every named topic, after refusing
// a topic whose token still waits for its first refold since boot.
type SubmitGate struct {
	locks   *maintenance.Locks
	pending func(topic string) bool
}

// errTokenPending is a named token whose first refold since boot has not run; the submit is retryable.
type errTokenPending struct{ topic string }

func (e *errTokenPending) Error() string {
	return fmt.Sprintf("%s is still being checked after a restart; retry", e.topic)
}

// Enter takes topics shared (maintenance.Locks.Shared) unless one is pending. release is idempotent.
func (g *SubmitGate) Enter(ctx context.Context, topics []string) (release func(), err error) {
	for _, topic := range topics {
		if g.pending != nil && g.pending(topic) {
			return nil, &errTokenPending{topic: topic}
		}
	}
	return g.locks.Shared(ctx, topics)
}

// Close is Shutdown(true): every request this App admitted has ended.
func (a *App) Close() { a.Shutdown(true) }

// Shutdown ends the replica (its tenure, then the lease, freed for the next writer; released cleanly only when drained
// and no takeover delay was owed, Replica.Close), then stops the owner-index maintenance (cancelling a run in flight and
// waiting for it to end) and the eviction worker. drained false (the listener did not drain in time) makes the next
// writer wait the takeover delay. It never disconnects Mongo; the caller owns the client. Idempotent.
func (a *App) Shutdown(drained bool) {
	if a.Replica != nil {
		a.Replica.Close(drained)
	}
	if a.OwnerIndex != nil {
		a.OwnerIndex.Close()
	}
	if a.Evictions != nil {
		a.Evictions.Halt()
	}
	if a.Retention != nil {
		a.Retention.Stop()
	}
}

// tokenTopicFactory builds one token's manager and lookup on the shared store with the shared deps (one spend checker,
// one trusted set, one membership provider for every token topic); the lookup reads the engine's outputs for the
// color-* queries.
func tokenTopicFactory(deps mandala.TokenTopicDeps, v *mandala.Verifier, store *mandala.Store, es *enginestore.Store) TokenTopicFactory {
	return func(tokenID string) (engine.TopicManager, engine.LookupService, error) {
		tm, err := mandala.NewTokenTopicManager(tokenID, deps)
		if err != nil {
			return nil, nil, err
		}
		ls, err := mandala.NewTokenLookupService(tokenID, v, store, es)
		if err != nil {
			return nil, nil, err
		}
		return tm, ls, nil
	}
}

// findRawTxs is enginestore.Store.RawTxHexesByTxid: one single-document read per txid; missing txids are absent.
func findRawTxs(es *enginestore.Store) func(context.Context, []string) (map[string]string, error) {
	return func(ctx context.Context, txids []string) (map[string]string, error) {
		out, err := es.RawTxHexesByTxid(ctx, txids)
		if err != nil {
			return nil, fmt.Errorf("wiring: raw txs: %w", err)
		}
		return out, nil
	}
}
