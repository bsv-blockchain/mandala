# overlay-go

Go port of the Mandala BSV overlay service (replaces the TS `overlay/` service).
Module path: `github.com/sirdeggen/mandala/overlay-go`.

Status: final BRC-162 (1Color) outputs under the unchanged Mandala issuer policy, on one overlay (1Color).
`cmd/overlay/main.go` is the entrypoint (env config, `wiring.Build`, the boot via `App.Start`, graceful shutdown).
The pinned `go-overlay-services` engine runs three kinds of topic behind a hand-written Fiber HTTP layer that keeps
the TS overlay's wire shapes: `tm_mandala` (the token registry), one `tm_color_<assetId>` per token
(`<assetId>` = `<deploy txid>_0`), and `tm_mandala_kyc` (the identity registry). GASP, SHIP/SLAP advertising and
cross-operator sync are off (design A1.1); token topics are registered in memory by `wiring.TokenTopics` at boot and
by the `/submit` deploy hook.

This overlay is not a 1Color `color` service and does not advertise itself as one: it reads and writes BRC-162
outputs and answers the `color-*` lookups for interface compatibility, but admits only what the Mandala issuer
policy allows, and publishes no SHIP/SLAP record (design §3; BRC-207 lines 775-786).

## Topics, routes and environment

| Topic | Lookup | Admits |
|---|---|---|
| `tm_mandala` | `ls_mandala` | Deploys only: vout 0 of a deploy by a trusted issuer with a valid deploySig. The registry record is permanent. |
| `tm_color_<assetId>` | `ls_color_<assetId>` | One token's deploy, authority and value outputs under the codec and the Mandala policy, the owner journal and §4.2a repair. `<assetId>` is `<deploy txid>_0`. |
| `tm_mandala_kyc` | `ls_mandala_kyc` | The identity registry: one authority chain that admits and revokes identities. |

A deploy is one submit naming exactly `["tm_mandala", "tm_color_<own txid>_0"]`; any other submit naming `tm_mandala`
is refused (400 `ERR_SHAPE`). A token transaction names one `tm_color_<assetId>` per token it touches; a KYC action
names `["tm_mandala_kyc"]`. The first trusted registry deploy claims the registry atomically at admission (an action
never claims). Another deploy is refused `ERR_SHAPE` once the claimant's deploy is admitted; while it is not (a submit
in flight) the answer is a retryable `503 ERR_UNAVAILABLE`, and a claim whose deploy the engine still does not hold
after 10 minutes is taken over. A registry deploy whose broadcast fails releases its claim. Evicting a registry action
reverts the identity rows it wrote (an evicted `admitIdentity` no longer admits; a row folded before this revert stack
existed is left as is with a logged warning for manual repair), and evicting the registry deploy retires the registry:
every identity row goes and the claim is released, so the membership gate is off until a new registry admits someone.

Admission signatures. Each `tm_color_<assetId>` STEAK entry with admitted outputs carries the BRC-207 attested
admission signature: the statement `1color-admit:v1:tm_color_<assetId>:<txid>:<sorted outputs>`, hashed once with
SHA-256, signed by the overlay's BRC-42 child key `[2,"color admission attestation"]`, keyID `1`, counterparty
anyone (low-S on signing, RFC 6979; verifiers accept high-S and never normalize S). `admissionIdentityKey` is the
root overlay identity key. `tm_mandala` entries keep σI v3 (`mandala-admit:v3:`, digest binds the topic) signed with
the bare overlay key. `tm_mandala_kyc` entries are unsigned. A replayed submit returns the same signature bytes, and
`/admin/admission/:txid` serves them.

Mandala policy (unchanged issuer policy, read through the final codec). Token outputs carry 1 satoshi; a holder
transfer's token inputs equal its outputs; token ids are 32-byte (`<txid>_0`) only, and a 36-byte OneColor id is
refused (`ERR_SHAPE`); deploys need a trusted issuer and a valid deploySig, plus membership, sanctions,
freeze/pause/access and the admin chain as before. A token's authority stays with the identity that holds it, so with
its deployer: every authority input and output of a token is owned by one identity (another trusted issuer key cannot
take it over), and a transaction creates at most one authority output per token, so there is one live authority. A deploy's `req` must be exactly the one-member map
{Mandala issuer-v1 profile with `identityKey` K} (design §9 B7: no attested companion), where K is this overlay's
identity key; another key, an extra member (the attested profile included), or any `ext` is a final `ERR_SHAPE`
refusal, persisted and replayed by payload hash. A refusal that reads live state (conservation and the delta
rules, an authority output without an admitted authority input, the aggregate storage range, a reissue whose target is
not frozen or whose amount does not match, a freeze of a reissued outpoint) is answered but never persisted: a child
submitted before its parent is admitted is refused, and the same bytes are admitted once the parent is. The wire
answer keeps its code and `retryable: false` (lib treats these codes as final), so the submitter must resubmit the
child after the parent is admitted. A refusal persisted before this rule with a code a Live refusal can carry
(`ERR_CONSERVATION`, `ERR_AUTHORITY`, `ERR_SHAPE`) is re-evaluated instead of replayed; refusals persisted since carry
`refusedStateFree`. A non-deploy output carrying `req`
or `ext` is refused. A deploy payload is at most 65536 bytes and an admin details or authority payload at most 4096
bytes, each nested at most 64 deep (the codec itself is strict DAG-CBOR with templates-parity depth 1024).

Declared counterparties. An output's owner is the counterparty C its key linkage names; the overlay checks only that
the submitter knows L with C + L·G = the output key (the SDK reveals specific linkage with ProofType 0, so nothing
proves C). C is declared by the sender: one can declare C′ = K − L·G for a key K someone else controls. Sanctions,
access mode, membership and `/admin/activity` all see the declared C. A denylist (blocked identities or
`SANCTIONS_LIST_FILE`) is therefore advisory unless KYC membership is active or the token runs in allowlist mode;
both require every declared identity to be admitted, which is what an operator needs for enforceable controls.

Amounts. A token amount is `uint64` per output (`0..2^64-1`, 0 = authority). Sums, supply, deltas and balances are
exact (`math/big`) with no 2^53 cap. Mongo stores every amount and aggregate as Decimal128 with exponent 0; an
aggregate above `10^34-1` refuses the submit (`ERR_SHAPE`, `amount aggregate exceeds storage range`). Every JSON
amount is a canonical decimal string (`"18446744073709551615"`); `delta` may start with `-`. An old-format
database (BSON double/int amounts) fails closed: every such read is an error (`ERR_UNAVAILABLE` on submit), never a
silent 0 or a truncated value.

Derived state. The storage-range check reads a per-token supply counter (`mandalaSupply`, 16 shards per token, kept
by every value-row insert and delete) minus the rows of the token's reissued outpoints, never every holder's row.
Boot builds the counter from the rows once for a store that predates it, before the listener
(`Store.EnsureSupplyCounters`; this assumes one overlay process per database), and every owner-index maintenance run
recomputes it after the balances (`Store.RebuildSupplyIn`), healing drift left by a crash between a row write and its
counter write.
The asset state's four lists (blocked, allowed, frozen, evicted) are stored one entry per document in
`mandalaAssetStateEntries`, not as arrays in `mandalaAssetStates`, so no list is bounded by the 16 MB document limit and
a submit reads only the entries it tests; `NewStore` moves the arrays of an older store into entries once.
`/admin/asset-state` assembles the same wire shape as before.

| Route | Access | Notes |
|---|---|---|
| `POST /submit` | public | Rate limited per client. Holds a shared slot on each topic it names (see Maintenance below); pairing rule and deploy hook; typed verdicts; an unhosted topic (after one registry re-check for a token topic) answers 400 `unknown-topic: <name>`. A reader answers 503 `not the writer; retry`. A topic held by maintenance or an eviction past the wait bound, or a token whose first refold after a restart has not run yet, answers 503 `ERR_UNAVAILABLE` (retryable). |
| `POST /lookup` | public | Rate limited per client. Outputs only, each item with its `txid` (read from the AtomicBEEF header). `ls_color_<assetId>` takes the Mandala keys (`metadataTokenId`, `authoritiesTokenId`, `tokenId`, `txid` + `outputIndex`) and the `color-spendability` / `color-admission` queries (`version` 1, 1-1000 unique lowercase `<txid>.<vout>` outpoints). An invalid or unsupported query, or an unknown service (`unknown-topic`), answers 400 (final); any other lookup error, a store fault or an engine fault while hydrating the answer on any lookup service, answers 503 `ERR_UNAVAILABLE` (retryable). |
| `GET /admin/tokens?limit&skip` | public | The registry list with a `hosted` flag (`limit` 1–100, `skip` 0–100000). |
| `GET /admin/authorities/:tokenId`, `/admin/asset-state/:tokenId`, `/admin/admin-history/:tokenId`, `/admin/admin-history-page/:tokenId?limit&offset`, `/admin/admin-summary/:tokenId` | public | 400 `invalid tokenId`; 404 `token not hosted`. |
| `GET /admin/authorities/beef/:txid?vout=` | public | Served only from a `tm_color_<assetId>` copy. |
| `GET /admin/registry/beef/:txid?vout=` | public | KYC registry outputs. |
| `GET /admin/registry`, `/admin/activity?tokenId&limit&before`, `/admin/admission/:txid?payloadHash=` | issuer-signed request, or the `ADMIN_API_TOKEN` bearer when set | Fail closed: 401 `{"error":"unauthorized"}` otherwise, 503 if the nonce store is down. Headers `X-Mandala-Identity` (a `MANDALA_ISSUER_KEYS` key), `X-Mandala-Timestamp` (ms, within ±120 s), `X-Mandala-Nonce` (single use), `X-Mandala-Signature` (hex DER, BRC-100 `createSignature` over `mandala-admin-v1\n<origin>\n<METHOD>\n<path?query as sent>\n<timestamp>\n<nonce>`, where origin is `HOSTING_URL`'s scheme://host[:port], lower case, no default port; protocol `[2,'mandala admin request']`, keyID = nonce, counterparty = the overlay identity key). A timestamp outside the window answers 401 with `"code":"ERR_ADMIN_CLOCK_SKEW"`. The nonce claim has a 3 s deadline (503 after). Issuer membership and the window are checked before any EC work; the remaining per-request signature check is for the per-IP rate limiter in front of these routes to bound. Narrowed CORS (preflight `Access-Control-Max-Age: 600`), also on case and trailing-slash variants of the path. |
| `POST /arc-ingest` | Arcade callback token | Mounted only with Arcade and a non-empty token. Never evicts directly: `REJECTED`/`INVALID`/`MALFORMED` is queued (200) and `DOUBLE_SPEND_ATTEMPTED`/`MINED_IN_STALE_BLOCK`/`*ORPHAN*` queued for a re-check (202; an orphan `extraInfo` makes a callback doubtful only when it carries no merkle path); a failed queue write answers 503. The eviction worker evicts only after two `REJECTED` reads of `GET $ARCADE_URL/tx/{txid}` at least `EVICTION_SETTLE_DELAY` apart, with the admitted descendants, and never a closure holding a stored merkle proof the chain tracker still accepts or a descendant Arcade reports mined; a descendant Arcade reports `SEEN` defers it. A terminal status for an already-evicted txid re-runs its eviction steps (the repair). See runbook, "Go eviction". A `MINED` report for an evicted txid logs an `ALERT`; nothing un-evicts automatically. |
| `GET /health`, `/health/live`, `/health/ready` | public | Liveness is the process alone. Readiness reports the replica's `role` (`writer` or `reader`); on the writer it includes the `mandala-owner-index` check, degraded until the first maintenance run of its tenure ends. A reader runs no maintenance, skips that check and stays ready. |
| `GET /health/writer` | public | 200 on the writer, 503 on a reader: the probe for an ingress that routes writes to the writer (see Replicas below). |

### Maintenance and boot

Locks are per topic (`internal/maintenance.Locks`), not one gate for the whole overlay. A submit holds a shared slot
on every topic it names. An eviction (the eviction worker's included) holds exclusively the topics its closure can
write, computed before locking and checked again under the lock; a closure member with no restore snapshot whose
transaction is no longer stored runs inside the overlay-wide quiesce instead. The owner-index maintenance (at boot, then every 30 minutes) never stops the whole
overlay:

- the refold folds each token's history outside any lock and holds that token's topic only to check that the history
  did not move and write the state. A token whose history has not changed since its last refold is skipped;
- the sweep lists outside any lock and takes dead rows in batches, holding the token's topic per batch;
- the reconcile holds its topic shared, one page at a time;
- the balance rebuild scans without a lock and rewrites only identities whose drift survives two re-reads, inside a
  brief overlay-wide quiesce. Any token's submit can credit any identity, so only a quiesce can make that rewrite
  exact. A run with no real drift never quiesces;
- the supply rebuild scans without a lock and rewrites a token's counter only if it still differs from the token's rows
  when summed again inside that token's topic, held exclusively.

Every lock wait gives up after 60 s (then a retryable 503), and a held section is cut off after 5 minutes. A section
ending hands off to the submits queued behind it, so back-to-back batches do not starve them. What a hung submit (one
whose broadcast never returns) holds up:

- its own topics: maintenance and evictions of them wait up to 60 s and fail, to be retried;
- other topics, through a call that names one of its topics and waits there: an eviction or a submit takes its topics
  in order and keeps those it has while it waits for the next;
- every topic, briefly, when the balance rebuild needs its quiesce: each try holds new submits back for at most 1 s,
  then lets them in; after 3 tries 2 s apart the rebuild gives up until the next run.

Maintenance of one token otherwise never holds submits on another.

At boot `App.Start` registers the token topics (registry and journal reads) before the listener starts, so a known
token never answers `unknown-topic`, then takes the writer lease if it is free (Replicas below). The writer's first
maintenance run starts in the background. Until a token with admin
history has been refolded, a submit naming it, its `ls_color_<assetId>` lookups and its `:tokenId` reads answer a
retryable 503 (its stored state may be one a crash left stale).

### Replicas

Any number of replicas can share one database: one is the writer, the others read (`internal/lease`,
`wiring.Replica`). The writer holds a lease document in `mandalaWriterLease` (holder, epoch, expiry), renewed every
`OVERLAY_LEASE_RENEW_INTERVAL` by one conditional update; expiry is judged on Mongo's clock only. The write routes are
gated on the routes themselves, so every spelling Fiber routes to them (any case, a trailing slash) is gated. Alone on a database a
replica takes the lease at boot and behaves as before. Only the writer admits `POST /submit`, accepts `POST /arc-ingest`
and mutating `/admin` routes, and runs the owner-index maintenance (refold, sweep, balance and supply rebuilds, reconcile),
the eviction worker, the engine retention prune and the registry repair. A reader answers those writes 503 `ERR_UNAVAILABLE` `not the writer; retry`
(retryable, `Retry-After: 1`; Arcade re-delivers on a 503) and serves `/lookup` and every read route.

Fencing. The writer stops admitting, cancels what it admitted and halts its maintenance at its local deadline, TTL
minus one renewal interval after it sent the last renewal Mongo granted (measured on its monotonic clock), or at once
when a renewal is refused. Another replica can take the lease only after it expired on Mongo's clock, and then waits
one more TTL before it writes, unless the lease was released cleanly: a graceful shutdown drains the listener, stops
the maintenance and releases the lease, so the next replica takes over within a renewal interval. The release is clean
only when the drain finished within its 10 s and the replica owed no takeover delay itself; otherwise the lease is
freed marked not released and the next writer waits the delay. A writer's start (topic sync, repairs) runs while it
keeps renewing, and it admits nothing until that has finished. A submit and an `/arc-ingest` proof re-check the tenure
just before their engine call; a lost tenure answers a retryable 503. A broadcast-failure compensation that finds the
tenure ended leaves the inputs marked and hands itself to the next writer (`mandalaOwedCompensations`), which runs it
before it admits anything.

Instance ids. `OVERLAY_INSTANCE_ID` defaults to the hostname, which is stable across a restart of the same container
or pod. Each process also draws a random nonce, and only the process that took the lease renews it. A restarted
replica whose id holds the lease takes it back once the lease has gone unrenewed for TTL minus one renewal interval,
the point by which its predecessor has stopped on its own clock, and owes no takeover delay. Give every replica its own
id: two live processes with one id cannot renew each other's lease, but one takes over from the other without the
delay once the other stops renewing, so the stopped one's cut-off writes are not covered. Clock assumptions: Mongo's clock does not step forward by more than a renewal
interval within a TTL; each replica's monotonic clock runs within a third of Mongo's rate and keeps counting while the
process is paused. The window the lease cannot close: a writer paused for more than a TTL between that re-check and
one of its writes lands that write after the new writer started.

Token topics. Every replica re-reads the registry and journal every 5 s and registers new tokens; a lookup, submit or
`:tokenId` read of a token it does not host yet looks for its registry record once before it answers `unknown-topic`
or 404, so a deploy admitted through the writer is served everywhere at once. Each new tenure marks every token with
admin history pending, as a restart does; the writer publishes its pending set, stamped with its epoch, when it takes
the lease and with each renewal, and readers hold those tokens' reads back on it. While the lease is not live, or its
epoch has not published yet, a reader holds back every token's reads. A reader rereads the lease each renewal
interval, so its view is up to a renewal interval old. A reader cannot tell a crashed writer from a live one until the
lease expires: after a writer crash it goes on serving with the crashed writer's last pending set for up to a TTL
plus a renewal interval (default 20 s), then holds every token back until the next writer has published its own set.

Correctness never depends on the ingress; it is only cheaper to send writes (`/submit`, `/arc-ingest`, mutating
`/admin`) to the replica whose `/health/writer` answers 200, e.g. a separate writer Service using it as readiness.
fuelkeeper stays a single replica (runbook).

A 5xx answer carries a fixed description (for example `admission record lookup failed`, `lookup unavailable: <service>`, `{"error":"internal error"}` on the admin routes); the underlying Mongo or driver error goes to the server log only. A `/submit` 503 still names its class: `transaction broadcast rejected: <Arcade code>: <Arcade text>`, `transaction broadcast outcome unknown; retry the same transaction` (inputs stay marked spent; the resubmit or Arcade's callback settles it), `invalid BEEF: …`, `transaction failed SPV verification`, or go-sdk's script/merkle-path text. 4xx verdict descriptions are unchanged. A panic answers 500 `ERR_UNAVAILABLE` and logs its stack.

| Variable | Required | Meaning |
|---|---|---|
| `NODE_NAME` | yes | Database `<NODE_NAME>_lookup_services`. Use a fresh name (e.g. `mandala_1color`); never reuse `mandala`, `mandala162` or `mandala_q3`, and never drop an existing database. An old-format database fails closed on every amount read. |
| `SERVER_PRIVATE_KEY` | yes, or `SERVER_PRIVATE_KEY_FILE` | The overlay key: decrypts linkage, signs the attested (`tm_color_*`) and σI v3 (`tm_mandala`) admission signatures; its identity key is the K every deploy `req` must name. It must not be an issuer key: with `NETWORK=main` boot fails when its identity key is in `MANDALA_ISSUER_KEYS`; with `NETWORK=test` boot logs a warning and continues. |
| `SERVER_PRIVATE_KEY_FILE` | instead of `SERVER_PRIVATE_KEY` | Path to a file holding the hex overlay key (a mounted secret, so the key stays out of the environment). Surrounding whitespace is stripped. Setting both is a boot error. |
| `HOSTING_URL`, `MONGO_URL`, `NETWORK` | yes | `NETWORK` is `main` or `test`; `main` refuses to boot without `ARCADE_URL` and a 32-byte-or-longer `ARCADE_CALLBACK_TOKEN`. The `MONGO_URL` path is ignored. |
| `MONGO_INITDB_ROOT_*`, `MONGO_OVERLAY_*` | compose | `docker-compose.yml` requires all four: MongoDB runs with authentication and no host port; root is for administration, and `MONGO_URL` is built from the overlay user (readWrite on `<NODE_NAME>_lookup_services`). |
| `MANDALA_ISSUER_KEYS` | yes | JSON array of trusted issuer identity keys. The issuer keys belong to the issuer's wallets, never to this overlay. |
| `MANDALA_TOKEN_ALLOWLIST` | no | JSON array of deploy txids to host; unset follows every token, `[]` hosts none. |
| `SANCTIONS_LIST_FILE` | on `main` | Path to a JSON array of sanctioned compressed identity keys (`[]` lists nobody). See "Sanctions list" below. |
| `SANCTIONS_DISABLED` | no | `true` runs `NETWORK=main` without a list (loud startup warning); cannot be combined with `SANCTIONS_LIST_FILE`. On `test` the list is optional and its absence is one startup warning. |
| `PORT` | no | Listen port, default `8080`. |
| `OVERLAY_INSTANCE_ID` | no | This replica's name in the writer lease: unique per replica, stable across its restarts; 1-128 letters, digits, `.`, `_`, `:` or `-`, starting with a letter or digit. Default: the hostname. |
| `OVERLAY_LEASE_TTL`, `OVERLAY_LEASE_RENEW_INTERVAL` | no | Writer lease timing, Go durations, default `15s` and `5s`. The TTL must be at least three renewal intervals. |
| `ARCADE_*`, `CHAINTRACKS_*`, `ADMIN_API_TOKEN`, `ADMIN_CORS_ORIGINS` | no | See `.env.example`. |
| `ENGINE_RETENTION_DEPTH` | no | Off by default (blank or `0`). A block count of at least 100, and only with `ARCADE_URL` (the depth is counted from the Chaintracks tip): every 10 minutes the overlay deletes spent engine output documents whose own transaction and spender are both proven at least that deep. See "Engine storage". |
| `HTTP_BODY_LIMIT_BYTES`, `HTTP_MAX_CONNECTIONS`, `HTTP_MAX_CONNS_PER_IP`, `HTTP_REQUEST_TIMEOUT` | no | Body cap (4 MiB), connection cap (512, 64 per peer) and the deadline of `/lookup`, `/admin/*` and a submit's gate wait (30s). Read/write/idle timeouts are fixed at 30s/30s/60s. See `.env.example`. |
| `RATE_LIMIT_SUBMIT_PER_MINUTE`, `RATE_LIMIT_LOOKUP_PER_MINUTE`, `RATE_LIMIT_ADMIN_PER_MINUTE` | no | Per-client limits (120, 1200, 600; `0` disables); over them 429 `ERR_UNAVAILABLE`. |
| `TRUSTED_PROXY_HEADER`, `TRUSTED_PROXIES` | **behind a proxy** | Off by default: the client is the TCP peer. Behind an ingress or load balancer set both, or every client shares the proxy's rate-limit budget (boot and first-request WARNING). |

## Engine storage

`internal/enginestore` keeps engine outputs in `engineOutputs` and each transaction's BEEF once, in `engineBeefs`
keyed by txid (P5; before, every admitted output document carried the full submitted BEEF inline). The BEEF document
is reference-counted by its output documents and goes with the last one. A transaction's merkle facts come only from
the BUMP its own BEEF entry names (the one SPV checked), never from a loose BUMP that lists its txid. An insert stores
the BEEF exactly as submitted. When `/arc-ingest` lands a proof (`UpdateTransactionBEEF`, checked against the chain
tracker by the engine) that the txid's descendants were not yet compacted with, every stored BEEF carrying that
transaction switches it to the proof and drops what only that transaction's raw ancestry needed; the subject's
atomic ancestry (what `/lookup` serves) and every transaction outside it (ancillary transactions) are kept. Output
documents written before this layout keep their BEEF inline and are read, re-proved and deleted as before, so an
existing database needs no migration and no new `NODE_NAME`.

**Upgrading.** Stop the old build, then start this one; do not run both against one database. There is no rollback:
once this build has written, an older build cannot read the outputs it admitted (no inline BEEF) and a proof it lands
never reaches `engineBeefs`. Restore a pre-upgrade database backup instead.

Retention (`ENGINE_RETENTION_DEPTH`, opt-in) deletes only spent `engineOutputs` documents whose own transaction and
spender are both proven at least that many blocks below the tip, with each stored root confirmed by the chain tracker
at its height on every pass (a root the chain no longer has prunes nothing). Its index is built at boot only when
retention is on. It keeps the pruned transaction's raw tx and the pruned (topic, vout) in `engineRawTxs`, so
`/admin/activity` still resolves the transaction and the applied-admission proof that `/submit` and
`/admin/admission/:txid` fall back to without a `mandalaAdmissions` row still lists every admitted vout. Afterwards
`color-admission` reports such an outpoint absent instead of admitted and spent (it is not spendable either way). A
spent output whose spender admitted nothing (no document to read its height from) is kept. Never pruned:
`engineAppliedTransactions` (the dupe gate; without it a resubmitted old transaction would be admitted again), and
every Mandala collection: the owner journal (token-registry restore reads deploy rows), linkage (`/admin/activity`),
admissions (color lookups, `/submit` verdict replay) and admin history (asset-state refold).
`enginestore/retention.go` lists every reader.

### Sanctions list

`SANCTIONS_LIST_FILE` is a JSON array of compressed identity keys (02/03 + 64 hex). Keys are lowercased and repeats
collapse; any element that is not a valid compressed key fails the whole file. Every identity a token or registry
transaction touches (output owners and input owners, issuer and overlay keys included) is screened on `tm_color_*`
and `tm_mandala`; a hit is 409 `ERR_SANCTIONED`. `tm_mandala_kyc` submits are not screened: admitting or revoking an
identity moves no value.

- Updates: replace the file by atomic rename (write a temp file in the same directory, then rename it over the
  list). The overlay re-reads the file when its inode, size or mtime changes, when it was read less than 2 s after
  its mtime, and at least every 30 s, so a change applies on the next submit without a restart.
- Fails closed: a bad file stops the boot. At runtime a missing or malformed file makes every `tm_color_*` /
  `tm_mandala` submit that reaches the screen answer 503 `ERR_UNAVAILABLE` (retryable) until the file is fixed, never
  "not sanctioned". Earlier refusals (shape, linkage, conservation, pause, access) keep their own codes, a replay of
  an already-applied transaction still answers 200, and KYC submits are unaffected. Each load-state change is logged
  once (key count, or the cause), and `/health/ready` reports `mandala-sanctions-list` as degraded while the file
  fails (still 200, like the owner-index check: every replica reads the same file, so a 503 would drain them all).
- Containers: mount the **directory** holding the list, not the file. A single-file Docker bind mount pins the
  original inode, so a rename on the host is never seen. In Kubernetes use a ConfigMap or Secret volume **without
  `subPath`** (`subPath` mounts never update); the kubelet swaps the volume's symlink atomically, and the change
  lands after its sync delay (typically up to a minute or two), not on the next submit.

## Toolchain

- Built/verified with `go1.26.0 darwin/arm64` (local toolchain).
- `go-overlay-services@v1.3.7` and `go-sdk@v1.7.1` both declare `go 1.26.0`,
  so `go.mod` declares `go 1.26.0` and the Docker builder is `golang:1.26`.
  `GOTOOLCHAIN=auto` (default) will download a matching toolchain if the local
  one is older than what a dependency requires.

## Pinned dependencies

```
github.com/bsv-blockchain/go-overlay-services v1.3.7
github.com/bsv-blockchain/go-sdk              v1.7.1
go.mongodb.org/mongo-driver/v2                v2.9.1
github.com/gofiber/fiber/v2                   v2.52.15
```

`github.com/b-open-io/overlay` (pinned at v0.3.0 in Task 1) was **dropped in
Task 12**: no published tag implements go-overlay-services v1.3.2's
`engine.Storage`, which v1.3.7 leaves unchanged (see the compatibility verdict
below), so the spec fallback
governs and `internal/enginestore` is the in-repo Mongo implementation.

`go mod tidy` is safe to run: every pinned dependency, including fiber, is a
direct import of shipped code (`internal/httpapi` imports fiber directly).

## Pinned API notes

Reconciled via `go doc` against the exact pinned versions above. These are
the signatures later tasks should code against verbatim. `TopicManager`,
`LookupService`, `Config`, `Storage` and `Output` are identical in v1.3.2 and
v1.3.7.

`Engine.Submit` builds `previousCoins` with `Storage.FindOutputs(..., spent=nil)`, so a coin another transaction
already spent is still listed. The token and KYC topic managers' conflicting-spend guard inspects exactly those coins
(`internal/wiring/previous_coins_test.go` pins it). A token topic retains only the inputs it classifies as its
own token's; the engine deletes any other previous coin of that topic (pinned in
`internal/wiring/engine_contract_test.go`).

Script rules (go-sdk v1.7.1, wire contract §11.7). go-sdk's `spv.Verify`, which
`Engine.Submit` runs, verifies every tx version under after-Chronicle rules. TS's
`Transaction.verify` treats a version ≤ 1 tx as not after-Chronicle, but it
gates opcodes only on explicit flags, which it never passes. So the engines
agree on Chronicle-only opcodes at every version. The one v1 gap is a
SIGHASH_CHRONICLE (0x20) signature: TS refuses it and go-sdk accepts it.
`internal/wiring/script_rules.go`'s `CheckChronicleSighashRule` closes that gap
before `Engine.Submit` with the same `503 ERR_UNAVAILABLE` TS gives. It re-runs
each v1 input, in the tx and in its unproven ancestors, under the pre-Chronicle
flags and refuses only on `ErrInvalidSigHashType`. It skips any input whose
locking script contains an epoch-divergent opcode (OP_SUBSTR, OP_LEFT,
OP_RIGHT, OP_LSHIFTNUM, OP_RSHIFTNUM, OP_VER, OP_VERIF, OP_VERNOTIF,
OP_2MUL, OP_2DIV) or fails to parse. A pre-Chronicle run of such a script can
take a different path and falsely refuse a tx both stacks accept. The cost of
skipping is the documented gap: Go admits a v1 SIGHASH_CHRONICLE signature in
such an input. The cells live in `testdata/chronicle_sighash_vectors.json`,
which the TS overlay's `chronicleSighashParity.test.ts` reads too. Re-check
both when bumping go-sdk.

### `engine.TopicManager` (go-overlay-services v1.3.7)

```
type TopicManager interface {
	IdentifyAdmissibleOutputs(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash, previousCoins []uint32) (overlay.AdmittanceInstructions, error)
	IdentifyNeededInputs(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash) ([]*transaction.Outpoint, error)
	GetDocumentation() string
	GetMetaData() *overlay.MetaData
}
```

### `engine.LookupService` (go-overlay-services v1.3.7)

```
type LookupService interface {
	OutputAdmittedByTopic(ctx context.Context, payload *OutputAdmittedByTopic) error
	OutputSpent(ctx context.Context, payload *OutputSpent) error
	OutputNoLongerRetainedInHistory(ctx context.Context, outpoint *transaction.Outpoint, topic string) error
	OutputEvicted(ctx context.Context, outpoint *transaction.Outpoint) error
	OutputBlockHeightUpdated(ctx context.Context, txid *chainhash.Hash, blockHeight uint32, blockIndex uint64) error
	Lookup(ctx context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error)
	GetDocumentation() string
	GetMetaData() *overlay.MetaData
}
```

### `engine.Config` (go-overlay-services v1.3.7)

```
type Config struct {
	Managers                map[string]TopicManager
	LookupServices          map[string]LookupService
	Storage                 Storage
	ChainTracker            chaintracker.ChainTracker
	HostingURL              string
	SHIPTrackers            []string
	SLAPTrackers            []string
	Broadcaster             transaction.Broadcaster
	Advertiser              advertiser.Advertiser
	SyncConfiguration       map[string]SyncConfiguration
	LogTime                 bool
	LogPrefix               string
	ErrorOnBroadcastFailure bool
	BroadcastFacilitator    topic.Facilitator
	LookupResolver          LookupResolverProvider
}
```

Use `NewEngine(Config)` to construct an `*Engine`.

### `Engine.Submit` (go-overlay-services v1.3.7)

```
func (e *Engine) Submit(ctx context.Context, taggedBEEF overlay.TaggedBEEF, mode SumbitMode, onSteakReady OnSteakReady) (overlay.Steak, error)
```

Note the upstream typo: `SumbitMode`, not `SubmitMode` (the type name — values
like `SubmitModeHistorical` are spelled normally).

### `overlay.TaggedBEEF` (go-sdk)

```
type TaggedBEEF struct {
	Beef           []byte
	Topics         []string
	OffChainValues []byte
}
```

### `overlay.AdmittanceInstructions` (go-sdk)

```
type AdmittanceInstructions struct {
	OutputsToAdmit []uint32
	CoinsToRetain  []uint32
	CoinsRemoved   []uint32
	AncillaryTxids []*chainhash.Hash
}
```

### `wallet.NewProtoWallet` (go-sdk)

```
func NewProtoWallet(rootKeyOrKeyDeriver ProtoWalletArgs) (*ProtoWallet, error)
```

### BRC-2 linkage decryption (go-sdk `ProtoWallet.Decrypt`, reimplemented)

`internal/mandala` decrypts a revealed linkage itself (`decryptLinkage`), with the shared secret cached per
prover, and copies go-sdk's unexported `KeyDeriver.computeInvoiceNumber` rules (v1.7.1). On a go-sdk bump,
re-check those rules: `TestDecryptLinkageMatchesProtoWallet` compares the result with `ProtoWallet.Decrypt`.

### `engine.Storage` (go-overlay-services v1.3.7) — the interface a Mongo/BEEF store must satisfy

```
type Storage interface {
	InsertOutputs(ctx context.Context, topic string, txid *chainhash.Hash, outputs []uint32, outpointsConsumed []*transaction.Outpoint, beef *transaction.Beef, ancillaryTxids []*chainhash.Hash) error
	FindOutput(ctx context.Context, outpoint *transaction.Outpoint, topic *string, spent *bool, includeBEEF bool) (*Output, error)
	FindOutputs(ctx context.Context, outpoints []*transaction.Outpoint, topic string, spent *bool, includeBEEF bool) ([]*Output, error)
	FindOutputsForTransaction(ctx context.Context, txid *chainhash.Hash, includeBEEF bool) ([]*Output, error)
	FindUTXOsForTopic(ctx context.Context, topic string, since float64, limit uint32, includeBEEF bool) ([]*Output, error)
	DeleteOutput(ctx context.Context, outpoint *transaction.Outpoint, topic string) error
	MarkUTXOsAsSpent(ctx context.Context, outpoints []*transaction.Outpoint, topic string, spendTxid *chainhash.Hash) error
	UpdateConsumedBy(ctx context.Context, outpoint *transaction.Outpoint, topic string, consumedBy []*transaction.Outpoint) error
	UpdateTransactionBEEF(ctx context.Context, txid *chainhash.Hash, beef *transaction.Beef) error
	UpdateOutputBlockHeight(ctx context.Context, outpoint *transaction.Outpoint, topic string, blockHeight uint32, blockIndex uint64) error
	InsertAppliedTransaction(ctx context.Context, tx *overlay.AppliedTransaction) error
	DoesAppliedTransactionExist(ctx context.Context, tx *overlay.AppliedTransaction) (bool, error)
	UpdateLastInteraction(ctx context.Context, host, topic string, since float64) error
	GetLastInteraction(ctx context.Context, host, topic string) (float64, error)
	FindOutpointsByMerkleState(ctx context.Context, topic string, state MerkleState, limit uint32) ([]*transaction.Outpoint, error)
	ReconcileMerkleRoot(ctx context.Context, topic string, blockHeight uint32, merkleRoot *chainhash.Hash) error
	LoadAncillaryBeef(ctx context.Context, output *Output) error
}
```

`engine.Output.Beef` (the field a `Storage`/BEEF layer must round-trip) is
typed `*transaction.Beef`, not `[]byte`. This matters for the compatibility
verdict below.

## b-open-io/overlay compatibility verdict (historical record): **NOT COMPATIBLE** (as of v0.3.0, 2026-07-07)

This section documents the Task 1 investigation that justified dropping
`b-open-io/overlay` from `go.mod` in Task 12 (see "Pinned dependencies"
above) in favor of `internal/enginestore`, an in-repo `engine.Storage`
implementation. It is kept verbatim as the record of that decision, not as a
description of the current dependency graph. It ran against the then-pinned
`v1.3.2`; the pin is now `v1.3.7`, whose `engine.Storage` and `engine.Output`
are identical, so the verdict stands.

**Verdict: `github.com/b-open-io/overlay` did NOT implement
the then-pinned `go-overlay-services@v1.3.2`'s `engine.Storage` interface, at any tag
published then (`v0.1.0`, `v0.2.0`, `v0.2.1`, `v0.3.0` — there is no v2.x/v3.x
line; the module has never left 0.x).** This contradicts the brief's
assumption that a `v2.x`/`v3.x` tag might resolve the mismatch — no such tags
exist. Per the brief's instruction, this is flagged rather than
improvised around: **the fallback (an in-repo Mongo `engine.Storage`
implementation) is the spec-level decision a later task needs to make.**

### How this was verified

1. `go get github.com/b-open-io/overlay@latest` resolves to `v0.3.0`.
2. `github.com/b-open-io/overlay@v0.3.0`'s own `go.mod` requires
   `github.com/bsv-blockchain/go-overlay-services v0.1.1` and additionally
   carries:
   ```
   replace github.com/bsv-blockchain/go-overlay-services => github.com/bsv-blockchain/go-overlay-services v0.1.2-0.20250808182921-aeae02752891
   ```
   i.e. b-open-io's own code was written and tested against a pre-`v0.1.2`
   snapshot of `engine.Storage` — many minor versions behind our then-pinned
   `v1.3.2` (now `v1.3.7`). **`replace` directives in a dependency's `go.mod` are ignored
   when that module is not the main module**, so in `overlay-go`'s build,
   Minimal Version Selection picks our higher pin (then `v1.3.2`, now `v1.3.7`) for the shared
   dependency — confirmed at the time via `go list -m github.com/bsv-blockchain/go-overlay-services` → `v1.3.2`. b-open-io/overlay's storage code is therefore
   compiled against an `engine.Storage` interface that has moved on since
   they wrote it.
3. Building `overlay-go` with a probe file that imports
   `github.com/b-open-io/overlay/storage` and assigns
   `*storage.MongoEventDataStorage` to an `engine.Storage`-typed variable
   surfaces two independent, stacked problems:

   **(a) A real bug in the published `v0.3.0` module itself**, unrelated to
   `engine.Storage`: `github.com/b-open-io/overlay/pubsub` fails to compile
   on its own —
   ```
   pubsub/channels.go:6:2: "time" imported and not used
   pubsub/redis.go:9:2: "time" imported and not used
   ```
   (verified: `grep -n "time\."` over both files returns zero uses). This
   bug is present in all four published tags' `pubsub` package in some form,
   and `storage/*.go` imports `pubsub` directly (`factory.go`, `mongo.go`,
   `base.go`, `sqlite.go`, `event_data.go`, `redis.go` all reference it), so
   this alone blocks `go build` for anyone who imports
   `b-open-io/overlay/storage`, before the `engine.Storage` question is even
   reached.

   **(b) A genuine `engine.Storage` interface mismatch**, visible once (a)
   is patched around locally to see past it (diagnostic only — not part of
   the pinned module):
   - `storage/event_data.go:39-40` — `EventDataStorage` embeds `engine.Storage`:
     ```go
     type EventDataStorage interface {
     	engine.Storage
     	GetBeefStorage() beef.BeefStorage
     	...
     }
     ```
   - `storage/factory.go:76,80,89,93,100` — `*RedisEventDataStorage`,
     `*MongoEventDataStorage`, `*SQLiteEventDataStorage` all fail to satisfy
     `EventDataStorage` with: **`missing method FindOutpointsByMerkleState`**
     (and, transitively, `ReconcileMerkleRoot`/`LoadAncillaryBeef` are also
     absent — these three methods were added to `engine.Storage` after
     b-open-io/overlay's last sync; confirmed absent via
     `grep -rn "FindOutpointsByMerkleState\|ReconcileMerkleRoot\|LoadAncillaryBeef" storage/*.go` → no matches).
   - `storage/mongo.go:157` — `s.beefStore.SaveBeef(ctx, &utxo.Outpoint.Txid, utxo.Beef)`
     fails to compile: `beef.BeefStorage.SaveBeef` (see `beef/{filesystem,junglebus,sqlite,redis}.go`)
     takes `beefBytes []byte`, but `utxo` is `*engine.Output` and
     `engine.Output.Beef` is typed `*transaction.Beef` in v1.3.2 and v1.3.7 (confirmed via
     `go doc .../engine Output`). Same shape of error recurs at
     `storage/mongo.go:211,238,271,305` for `LoadBeef`'s return value.
   - This same `FindOutpointsByMerkleState`/Beef-type failure pattern was
     independently confirmed by actually building against `v0.1.0`, `v0.2.0`,
     and `v0.2.1` (no local patching needed — their `pubsub` package doesn't
     block the build early the same way, so the real errors surface
     directly). All four tags fail the same way.

4. Conclusion: no published `b-open-io/overlay` tag built cleanly as an
   `engine.Storage` against the then-pinned `go-overlay-services@v1.3.2`, independent of the
   `pubsub` compile bug. At the time of this investigation, `go.mod` still
   pinned `b-open-io/overlay@v0.3.0` (the most recent tag, and the only one
   that got past the interface-shape issues once the unrelated `pubsub` bug
   was set aside) because the brief's Step 1 explicitly called for
   `@latest`, and no better-fitting tag existed — but nothing in `overlay-go`
   imported it, so it did not block `go build ./...` at the time. Task 12
   made the call this section flagged as open: it dropped
   `b-open-io/overlay` from `go.mod` entirely and wrote
   `internal/enginestore`, an in-repo `engine.Storage` implementation
   against MongoDB directly.

Constructor names kept for reference only, in case a future effort wants to
revisit b-open-io/overlay's Mongo-backed storage (e.g. against a patched
fork) instead of `internal/enginestore`:
`storage.NewMongoEventDataStorage(connString string, beefStore beef.BeefStorage, pubsub pubsub.PubSub) (*MongoEventDataStorage, error)`.
BEEF store: `beef.BeefStorage` interface (see `github.com/b-open-io/overlay/beef`),
concrete constructors include `beef.NewSQLiteBeefStorage`, `beef.NewFilesystemBeefStorage`,
`beef.NewJunglebusBeefStorage`, `beef.NewRedisBeefStorage` (signatures not
reconciled further here — moot since `internal/enginestore` already resolved
the Storage question).

## ctx-propagation verdict: **YES**

`Engine.Submit`'s `ctx` reaches `TopicManager.IdentifyAdmissibleOutputs`
unmodified — no `context.WithValue`, no `context.Background()` reset, no
derived/child context anywhere in the call chain. The exact same `ctx`
variable is threaded through every intermediate call:

```
$(go env GOMODCACHE)/github.com/bsv-blockchain/go-overlay-services@v1.3.7/pkg/core/engine/engine.go
```

(Line numbers re-checked against v1.3.7; the chain is unchanged from v1.3.2.)

- `engine.go:312` — `func (e *Engine) Submit(ctx context.Context, ...)`
- `engine.go:323` — `return e.SubmitParsedBeef(ctx, beef, txid, ...)` (same `ctx`)
- `engine.go:340` — `func (e *Engine) SubmitParsedBeef(ctx context.Context, ...)`
- `engine.go:341` — `return e.submitParsedBeefInternal(ctx, &submitParsedBeefParams{...})` (same `ctx`; note `ctx` is a separate positional arg, not a struct field)
- `engine.go:349` — `func (e *Engine) submitParsedBeefInternal(ctx context.Context, p *submitParsedBeefParams)`
- `engine.go:369` — `if err := e.identifyAdmissibleOutputsPerTopic(ctx, p, managers, inpoints, steak, topicInputs, dupeTopics); err != nil {` (same `ctx`)
- `engine.go:444-445` — `func (e *Engine) identifyAdmissibleOutputsPerTopic(ctx context.Context, p *submitParsedBeefParams, ...)`
- **`engine.go:472`** — `admit, err := managers[t].IdentifyAdmissibleOutputs(ctx, topicBeef, p.Txid, previousCoins)` — the call site, same `ctx` all the way from `Submit`.

**Decision: `ctx propagated: YES` → Task 10 uses the `context.WithValue`
strategy**, not the `sync.Map` fallback.

## Layout

```
overlay-go/
  go.mod
  cmd/overlay/main.go        — entrypoint: env config, wiring.Build, App.Start, graceful shutdown
  internal/brc162/           — generic BRC-162 (1Color): TS-parity chunker, OneColor codec, strict DAG-CBOR, token ledger
  internal/amount/           — exact token amounts: Decimal128 in Mongo, decimal string in JSON, big.Int inside
  internal/colorprofile/     — the issuer-v1 profile id and the Mandala deploy req (B7: issuer-v1 only)
  internal/mandala/          — Mandala policy: topics, envelope, layers B–D, managers, lookups (incl. color-*),
                                §6.6 store, attested v1 / σI v3 admission record, fold/refold, reconciler, KYC registry
  internal/mandalatest/      — importable test kit: parties, BEEF/envelope builders, deploy/issue/transfer flows
  internal/maintenance/      — per-topic shared/exclusive locks and the quiesce
  internal/lease/            — the Mongo writer lease (one writer, every replica reads)
  internal/enginestore/      — in-repo engine.Storage Mongo implementation (BEEF once per txid, opt-in retention)
  internal/wiring/           — Build: engine, TokenTopics registrar, boot union, eviction, owner-index maintenance,
                                the Replica (writer lease, topic poll)
  internal/httpapi/          — Fiber server: /submit (host rules, typed verdicts), /lookup, admin and token routes
  internal/activity/         — the /admin/activity feed
  internal/arcade/           — optional Arcade broadcaster + chaintracks client
  internal/testmongo/        — Mongo test databases (dropped before and after)
```
