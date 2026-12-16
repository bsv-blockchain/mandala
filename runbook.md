# Mandala demo runbook (agent pickup)

> **Stack decision (2026-10-03):** the overlay is `overlay-go/` (Go, MongoDB only — no SQLite/MySQL/Postgres), started with `cd overlay-go && docker compose up` on `:8081` (set `NODE_NAME`, `MONGO_INITDB_ROOT_*` and `MONGO_OVERLAY_*` in `overlay-go/.env` first: MongoDB runs with authentication and no host port; an older unauthenticated `mongo-data` volume needs its users added in place, see the compose file's header). The TS `overlay/` notes below describe the earlier live setup and the parity reference only.

Last updated: 2026-10-03. TS overlay (`:8080`) runs the **BRC-162 P2 build** (feat/brc162: @bsv/overlay-topics/templates 2.0.0 from vendored tarballs in overlay/vendor) on a **fresh node**: `NODE_NAME=mandala162` → Mongo db `mandala162_lookup_services`, `SQLITE_FILE=/tmp/mandala162-overlay.sqlite`. Started via `.claude/launch.json` `mandala-overlay`; boot log shows `engine migrations`, `owner index refold`, and `owner index tm_mandala: scanned …` lines, then ready. The old-format state (`mandala_lookup_services`, `/tmp/mandala-overlay.sqlite`) is untouched and obsolete. Never point the P2 build at it; there is no boot guard. `overlay/.env` pre-P2 backup: `overlay/.env.bak-premandala162`.

Previous (2026-09-15): TS overlay (`:8080`) rebuilt from `overlay/dist` and restarted **~23:44 local** (superseding the earlier ~22:35 restart below — this rebuild ships wire contract v2: digest v2, the `/submit` verdict taxonomy, `GET /admin/admission/:txid`, reject-not-skip, eviction restore, admission records; see "Settlement contract (2026-09-15)" below). Restart log: `/private/tmp/claude-502/-Users-personal-git-demos-mandala/1d8c5cb1-3448-49bc-b255-3df7840f24b8/scratchpad/overlay.log`. `overlay/vitest.config.ts` now scopes vitest to `src/**/*.test.ts` (excludes the stale compiled copies `npm run build` emits into `dist/`). App (`:5173`) and Mongo `local-mongo-1` already running. `overlay-go` (`:8081`) is **not** running. Registry head unchanged through this restart (`dc810603…:0`, admitSeq 2) — that sequence is now persisted in Mongo (`mandalaCounters`), so it survives a restart. Resume by continuing the identity-admin admit.

## BRC-162 P2 overlay (2026-10-03)

- `MANDALA_ISSUER_KEYS` (required, JSON array of compressed identity pubkeys, lowercase) is set to `["0215643bc656ca42007faa32e94f70050f64a566ffd9e3a2ebc098389936dea57e"]`, the issuer identity (on this testnet still the same key as the overlay; see "Issuer and overlay keys must differ"). Boot fails if it is missing or invalid.
- Readiness: `GET /health/ready` is **public** and includes the non-critical `mandala-owner-index` check (degraded before the first run, on error, or when rows are unrepairable). Messages carry counts and error classes only.
- Maintenance: at boot and every 30 min, the overlay refolds all tokens with `/submit` briefly paused (log: `owner index refold: N token(s) in Xms`, watch it), then reconciles while submits keep flowing. An eviction can answer a retryable 503 if a pass exceeds 60s.
- v3 admin routes are keyed by tokenId `<txid>_0`: `/admin/authorities/:tokenId`, `/admin/authorities/beef/:txid`, `/admin/asset-state/:tokenId`, `/admin/admin-history[-page]/:tokenId`, `/admin/admin-summary/:tokenId`. An old `txid.vout` id answers 400. `/admin/asset-auth*` is gone.
- The wallet and the lib can't produce BRC-162 transactions until P4 (lib) and P6 (wallet). P2 is proven by `overlay/src/brc162Flow.test.ts` on the real engine.

**overlay-go engine storage upgrade (P5, per-txid BEEF):** stop the running overlay-go, then start the new build; never run an older and a newer build against one `<NODE_NAME>_lookup_services` at once. No new `NODE_NAME` is needed (old output documents keep their inline BEEF and still read). There is no rollback to an older build after the new one has written: take a Mongo backup before the upgrade and restore that instead. Optional retention: `ENGINE_RETENTION_DEPTH` (off by default, minimum 100, needs `ARCADE_URL`); see `overlay-go/README.md` "Engine storage".

Do **not** print `SERVER_PRIVATE_KEY` (or any other hex private key) in chat.

---

## STATE RESET — 2026-09-15 (read before anything below)

All overlay state was wiped on request to start fresh: Mongo `mandala_lookup_services`, the Go engine databases `overlay_local` / `overlay_validation_20260909`, and the TS engine SQLite (`/tmp/mandala-overlay.sqlite`, recreated empty by the migrations on restart). The live TS overlay on :8080 was restarted and is empty.

Consequences:
- Every "do not open a new genesis" warning below is obsolete: the registry chain (`dc810603…` / `ec5584b5…`) and both assets (`7cf8d33c…`, `e1c664af…`) no longer exist on the overlay. The next `registerAsset` and the next `registerIdentities` ARE the new geneses.
- The issuer's MetaNet wallet still holds the old admin/registry/token outputs in its basket. The console will list them as assets the overlay does not know; relinquish them in MetaNet (or ignore them) before registering fresh assets so `listAdminAssets` does not pick a stale prior.
- The historical txids quoted in the sections below are kept for context only.

## What we were doing

Issuer console Identities page: mock-KYC admit of an arbitrary compressed pubkey onto the **overlay-wide identity registration chain** (`tm_mandala_registry`).

That chain is **not** the per-asset allow/block list in Operations. Two independent gates:

| Gate | Topic / UI | Live head |
| --- | --- | --- |
| Per-asset admin (issue/redeem/allow/block) | `tm_mandala` · Operations | `mandala-admin` CI in basket `mandala-tokens` |
| Overlay-wide identity (KYC) | `tm_mandala_registry` · Identities | overlay `GET /admin/registry` + 1-sat auth UTXO |

Asset genesis does **not** create the identity chain.

Correct admit pattern (copy per-asset `submitAdminAction` / `buildAdminActionArgs` in `lib/src/assets.ts`):

1. Spend the **live identity-admin outpoint** as a `createAction` **input**.
2. Create a **new** 1-sat identity-admin **output** (next head).
3. Submit **only** to `tm_mandala_registry` with off-chain `admin: [{ index, actionDetails }]`.
4. Next admit/revoke spends **that new outpoint**, not the old one.

Genesis (`registerIdentities`) is the only `createAction` with **no inputs**.

---

## Live identity-admin head (do not open a new genesis)

Overlay cache (last known):

```
GET /admin/registry →
[{
  identityKey: 0215643bc656ca42007faa32e94f70050f64a566ffd9e3a2ebc098389936dea57e,
  status: admitted,
  txid: dc810603d764fd843fb979ad9b4412f0dbeb03eeaa6124a3af097f3316046179,
  outputIndex: 0,
  admitSeq: 2
}]
```

- On-chain, unspent: [dc810603…](https://whatsonchain.com/tx/dc810603d764fd843fb979ad9b4412f0dbeb03eeaa6124a3af097f3316046179) vout 0 (1 sat P2PKH `044fd4ce…` / `1PoLYQJz6zuYUu3HebkwtVkQL65LqYmcU`).
- A **second** 1-sat to the same PKH also exists and is unspent: [ec5584b5…](https://whatsonchain.com/tx/ec5584b53916cd01bcdd125bb66c0d163a978716d41997715364239542302cd1) vout 0. That was a mistaken extra genesis. **Spend `dc810603…0`**, not `ec5584b5…0`.
- Overlay BEEF for the live head: `GET /admin/registry/beef/dc810603d764fd843fb979ad9b4412f0dbeb03eeaa6124a3af097f3316046179?vout=0` (AtomicBEEF, parent `0b0177c6…` + `dc810603…`).

Target admit key the user was testing:

`0299e59759c5b1460ec80fa9cde787d4c57ae9f85337f853a7d211b0da6c687c38`

Issuer identity (the issuer's MetaNet wallet; until the split below it is also the overlay key, `overlay-go/.env` `SERVER_PRIVATE_KEY`):

`0215643bc656ca42007faa32e94f70050f64a566ffd9e3a2ebc098389936dea57e`

### Issuer and overlay keys must differ

The overlay key (`SERVER_PRIVATE_KEY`, or a mounted file named by `SERVER_PRIVATE_KEY_FILE`) decrypts every
linkage and signs every admission. The issuer key holds the token authority (deploy, issue, freeze, reissue) and
is listed in `MANDALA_ISSUER_KEYS`. If one key is both, a compromised overlay pod can mint, freeze and deploy as the
issuer. So:

- `NETWORK=main`: overlay-go **refuses to boot** when its own identity key is in `MANDALA_ISSUER_KEYS`.
- `NETWORK=test`: it logs one loud warning at boot and keeps running (the current testnet still shares `0215643b…`).
- The console grants the issuer UI to the wallet whose identity equals `VITE_ISSUER_IDENTITY_KEY`, not
  `VITE_OVERLAY_IDENTITY_KEY`. overlay-go needs no shared root key with the issuer: it verifies the issuer's
  admin locks from the linkage the issuer reveals to the overlay key.

Testnet migration (split the shared `0215643b…` key):

1. Keep `0215643b…` as the issuer (its wallet holds the authority outputs). Keep it in `MANDALA_ISSUER_KEYS` and set
   repository variable `VITE_ISSUER_IDENTITY_KEY` to it. The workflow defaults it to `0215643b…` only while
   `VITE_OVERLAY_IDENTITY_KEY` is unset too; once the overlay variable is set, the console build fails until the
   issuer variable is set.
2. Generate a new overlay key (`openssl rand -hex 32`), store it in SSM as `SERVER_PRIVATE_KEY` (or mount it and
   use `SERVER_PRIVATE_KEY_FILE`), and set repository variable `VITE_OVERLAY_IDENTITY_KEY` to its identity key (the
   `identity=` field of the boot log). Rebuild the console (new `v*` tag).
3. Every deploy's `req` names the overlay identity key K, and the overlay refuses a deploy whose `req` names another
   K. Tokens deployed under `0215643b…` as K are not usable through the new overlay: start it on a fresh
   `NODE_NAME` and have the issuer **deploy new tokens**. Existing testnet tokens are abandoned, not migrated.

---

## Local services

| Piece | How | URL |
| --- | --- | --- |
| Mongo | Existing Docker `local-mongo-1` replica set. **Do not stop it.** | `127.0.0.1:27017` |
| Overlay | **Native Node 24**, BRC-162 P2 build, NODE_NAME=mandala162, started via launch.json (2026-10-03). | `http://localhost:8080` (`HOSTING_URL=https://deggen.ngrok.app`) |
| overlay-go | Not running this session. Compose service in `overlay-go/docker-compose.yml`, published on host `:8081`. | `http://localhost:8081` |
| Vite app | `app/` | `http://127.0.0.1:5173/` (`VITE_OVERLAY_URL=https://deggen.ngrok.app`) |
| ngrok | User runs it | `https://deggen.ngrok.app` → `http://localhost:8080` |
| MessageBox | hosted | `https://messagebox.bsvblockchain.tech` |
| Network | main / Arcade | real mainnet txs |

**Do not** `docker compose up` from repo root (no compose file there). Compose lives at `overlay/docker-compose.yml` and the overlay container cannot talk to this replica set (`mongodb://mongodb:27017` vs advertised `127.0.0.1:27017`). Native overlay + host Mongo is the working setup.

Start:

```bash
docker start local-mongo-1   # if exited

# overlay — overlay/.env sets ARCADE_URL, so the boot REFUSES to start unless
# ARCADE_CALLBACK_TOKEN is 32–16384 UTF-8 bytes (no leading/trailing whitespace —
# a trailing newline from a secret store fails it) and HOSTING_URL is an https
# ORIGIN (no path/query/credentials; https://deggen.ngrok.app qualifies).
# Generate a token once, e.g. `openssl rand -hex 32`, and keep it in overlay/.env.
# P2: overlay/.env must set NODE_NAME=mandala162 and MANDALA_ISSUER_KEYS
cd overlay
MONGO_URL=mongodb://127.0.0.1:27017/mandala \
SQLITE_FILE=/tmp/mandala162-overlay.sqlite \
npm start
# after code changes: npm run build && npm start  (start runs dist/index.js)

# app
cd app
VITE_OVERLAY_URL=https://deggen.ngrok.app npm run dev -- --host 127.0.0.1 --port 5173
```

Logs used this session:

- Overlay (current, 2026-09-15 restart): `/private/tmp/claude-502/-Users-personal-git-demos-mandala/1d8c5cb1-3448-49bc-b255-3df7840f24b8/scratchpad/overlay.log`
- Prior session logs (historical, may be stale/rotated):
  - `/Users/personal/.grok/long-running-background-tasks/mandala-overlay-native.log`
  - `/Users/personal/.grok/long-running-background-tasks/mandala-app.log`

Health: `GET http://127.0.0.1:8080/health` (not `/api/v1/info`). Topics: `tm_mandala` + `tm_mandala_registry`.

SQLite overlay DB: `/tmp/mandala-overlay.sqlite`.

First boot on `@bsv/overlay` 2.6.2 with an existing sqlite: **do not wipe by default.** The 2026-09-20 spent-by migration only adds a NULL `spentBy` column, which the spent-input guard reads through its legacy (`consumedBy`) path. The topical-uniqueness migration (`2026-09-17-001-topical-uniqueness.js`) aborts only when duplicate `(txid, outputIndex, topic)` or `(txid, topic)` rows already exist.

Only if the boot fails with `Cannot enforce outputs uniqueness while duplicate … rows exist`, reset the TS overlay's state **as one unit**: the sqlite (`overlay-data` / `/tmp/mandala-overlay.sqlite`) AND its Mongo lookup db `${NODE_NAME}_lookup_services` (`mandala_lookup_services`: `mandalaAdmissions`, token rows, balances, asset states, admin history, linkage, fee rates). Under compose overlay-go shares that db, so stop overlay-go and reset it too. Or start the TS overlay on a fresh `NODE_NAME` / Mongo db instead. Never wipe the sqlite alone. The engine would forget every output the lookup still reports. A spend of a pre-wipe coin would then reach the manager with empty `previousCoins` and be refused `ERR_CONSERVATION`, a FINAL verdict persisted in `mandalaAdmissions` that overlay-go honours too. σI records would also keep vouching for transactions the engine no longer knows, which offline-settlement COVER relies on. This overlay runs on mainnet, so this is the real upgrade path.

npm 12 and later skip dependency install scripts unless `package.json` `allowScripts` covers them. `overlay/package.json` approves exactly one, `"allowScripts": {"sqlite3@5.1.7": true}`, so a plain `npm ci` builds the `sqlite3` native binding on npm 12.0.1; check with `node -e "require('sqlite3')"`. The entry names the version, so after a `sqlite3` bump re-approve with `npm approve-scripts sqlite3`, run `npm rebuild sqlite3 --foreground-scripts`, and re-run the check. Without the approval the rebuild obeys the same policy and builds nothing (on npm 12.0.1 it printed success anyway), and `--allow-scripts` is refused in a project-scoped install (`EALLOWSCRIPTS`). The `node:24-bookworm` Docker image ships npm 11, which runs install scripts regardless.

After `lib/` changes: `cd lib && npm test && npm run build` (app imports `@bsv/mandala` from `lib/dist`). Hard-reload the Vite app.

---

## Identity registry code (where to look)

| File | Role |
| --- | --- |
| `lib/src/registry.ts` | `registerIdentities` (no inputs), `buildRegistrySpendArgs` (must list live outpoint as input), `admitOrRevokeIdentity`, `mockKycAdmit` / `Open` / `Revoke` |
| `lib/src/registryRecover.ts` | Overlay BEEF fetch, `loadRegistryInputBeef` (**only** the live tx, not basket BEEF), `recoverRegistryAuth`, `abortStuckRegistryActions` |
| `lib/src/assets.ts` | **Correct** per-asset spend-and-replace: `buildAdminActionArgs` + `submitAdminAction` |
| `overlay/src/registry.ts` | `RegistryTopicManager`, Mongo `mandalaRegistry` cache, `foldRegistry` |
| `overlay/src/index.ts` | `GET /admin/registry`, `GET /admin/registry/beef/:txid?vout=` |
| `overlay/src/assetAuth.ts` | Per-asset admin-auth head: `GET /admin/asset-auth/:assetId`, `GET /admin/asset-auth/beef/:txid?vout=`, `hasFrozenRow` annotation on `/admin/asset-state` |
| `overlay/src/adminChainGuard.ts` | Admin-chain anchoring wrapper for `tm_mandala` (closes the admin-forgery gap until upstream ships it) + `freezeOutput`-with-no-token-row refusal |
| `lib/src/assetRecover.ts` | `recoverAdminAuth` — per-asset admin-head recovery from the overlay, mirror of `registryRecover.ts` |
| `app/src/components/issuer/IdentityRegistry.tsx` | Identities UI |
| `app/src/hooks/useRegistryMutations.ts` | Open / admit / revoke |

Lock script: BRC-42 `REGISTRY_PROTOCOL` + `MandalaAdmin.commitment(details)`, 1 sat. New outputs add an OP_DROP `{t:mandala-registry}` prefix so they are not vanilla P2PKH (wallet was dropping basket CI on refresh). **Live head `dc810603` is still vanilla P2PKH.**

Unlock must use the details that **locked** the head (`{ kind: 'register', issuer, identityKey }` for this first spend).

Submit topics: `[REGISTRY_TOPIC]` only. Submitting to `tm_mandala` as well yields `conservation violated` (noise in overlay logs from other txs).

---

## New overlay routes (2026-09-15)

On both stacks (TS `overlay/src/index.ts`, Go `overlay-go/internal/httpapi/admin.go`) unless marked otherwise:

- `GET /admin/asset-auth/:assetId` → `{authOutpoint, authDetails}` — the asset's admin-auth chain head by `(height, offset, admitSeq)`. Same re-attach idea as `/admin/registry`, but per-asset; powers the new "Re-attach asset authority" card (`app/src/hooks/useAssetAuth.ts`).
- `GET /admin/asset-auth/beef/:txid?vout=` — BEEF for a specific admin-auth output.
- `GET /admin/registry/beef/:txid?vout=` — Go now has this too (parity with TS).
- `GET /admin/admission/:txid` — **now on both stacks** (updated 2026-09-15 ~23:44 build; an earlier note in this file said TS-only, that is stale — Go wires it in `overlay-go/internal/httpapi/admin.go`'s `registerAdmissionRoute`/`admissionHandler`, called from `server.go`). See "Settlement contract" below for the response shapes.
- `GET /admin/asset-state/:assetId` — each frozen ref now carries `hasFrozenRow` (both stacks): whether the frozen coin still has a live token row, i.e. whether a reissue of it can succeed.

New admission gates (both stacks): an admin action must spend a **recorded** admin output of the asset (chain anchoring by spend history, not key re-derivation — see `overlay/src/adminChainGuard.ts` / Go `topic_manager.go`); registry `register` is genesis-only; `freezeOutput` of an outpoint with no token row is refused (identical error string on both stacks); membership screening exempts asset issuers + the overlay's own identity on both stacks (overlay-go no longer exempts the overlay identity: only the trusted issuers are exempt). **Known/accepted mismatch:** TS's membership refusal surfaces the upstream `@bsv/overlay-topics` string `"sanctioned party involved in transfer"`; Go's dedicated gate says `"identity not admitted: <key>"`. Different strings, same effect — not yet reconciled.

---

## Settlement contract (2026-09-15)

Wire contract v2 is now binding on both stacks — spec of record: `docs/design/2026-09-15-mandala-wire-contract-v2.md` (companions: `2026-09-15-mandala-offline-settlement-design.md`, `2026-09-15-mandala-stablecoin-ux-design.md`; admin plan `docs/design/2026-09-14-admin-plan.md`). This is the build the ~23:44 overlay restart above shipped.

**σI digest v2** — `SHA-256("mandala-admit:" + txid + ":" + outputsToAdmit.sort(asc).dedupe.join(","))`, attached only to the `tm_mandala` STEAK entry (never a registry-only admission). The v1 digest (txid-only) is removed on both stacks: TS `overlay/src/admission.ts`, Go `overlay-go/internal/httpapi/admission.go`.

**`POST /submit` error taxonomy** (TS `overlay/src/submitVerdict.ts`, Go `overlay-go/internal/httpapi/verdict.go`) — body always `{status, code, retryable, description, message, spendTxid?}`:

| Code | HTTP | Retryable | Final (persisted) |
| --- | --- | --- | --- |
| `ERR_CONSERVATION` / `ERR_LINKAGE` / `ERR_SHAPE` / `ERR_SATOSHIS` / `ERR_INPUT_SPENT` | 400 | no | yes — persisted per txid |
| `ERR_PAUSED` / `ERR_FROZEN` / `ERR_SANCTIONED` / `ERR_ACCESS` / `ERR_MEMBERSHIP` | 409 | yes | no (liftable) |
| `ERR_EVICTED` | 410 | no | yes |
| `ERR_UNAVAILABLE` | 503 | yes | no |

Codes come only from a genuine topic-manager reject reason, matched by a shared substring table (same strings, same order, on both stacks) — anything else (SPV/chaintracker, storage, broadcast/Arcade, sanctions-provider fault) is `ERR_UNAVAILABLE`.

**Known quirk on BOTH stacks (this file previously risked implying TS-only; it is not): `ERR_FROZEN` is effectively unreachable in practice.** The pinned TS `@bsv/overlay-topics` manager collapses gates 1 (frozen/evicted input), 2 (paused) and 3 (access-mode) into one thrown string, `"control gate rejected the transaction (paused asset or access mode)"` (`MandalaTopicManager.js` in `overlay/node_modules/@bsv/overlay-topics/dist/mandala/`). Go's own native `topic_manager.go` deliberately reproduces the identical collapsed string for wire parity (`errors.New("control gate rejected the transaction (paused asset or access mode)")`). Since the substring table checks `"paused"` before `"frozen"` on both stacks, and the fixed string always contains `"paused"`, a genuinely frozen-input rejection reports `ERR_PAUSED` on both engines. HTTP behavior (409, retryable) is identical either way, so no wallet-visible bug — only the `code` field is misleading.

**`GET /admin/admission/:txid`** (both stacks now, gated like `/admin/registry`: overlay-go takes an issuer-signed request or the `ADMIN_API_TOKEN` bearer and fails closed; the TS reference still takes only the bearer):
- `200 {txid, outputsToAdmit, admissionSignature, admissionIdentityKey, at}`
- `410 {status:"error", code:"ERR_EVICTED", ...}` · `400 {status:"error", code:<final code>, ...}` (persisted final refusal) · `404 {status:"error", message:"no admission on record for <txid>"}`
- Idempotent dupe re-signs from the engine's own applied-transaction proof even when the `mandalaAdmissions` record is missing (FIX C).
- Live-verified this session: `GET /admin/admission/e1c664af…` (a tx admitted before the admission-record mechanism existed) returned a σI the lib's `verifyAdmission` accepts (see `/private/tmp/claude-502/-Users-personal-git-demos-mandala/1d8c5cb1-3448-49bc-b255-3df7840f24b8/scratchpad/adm.json`). `7cf8d33c…` (a genesis) 404s on the TS engine because it was admitted through overlay-go's separate engine store, not TS's.

**Reject-not-skip** — an un-linked MandalaToken-decodable output rejects the whole submission (was silently skipped before): `"output <idx>: MandalaToken-decodable output with no verified linkage"`, identical on both stacks (TS `overlay/src/tokenLinkageGuard.ts` wrapper around the pinned manager; Go native in `topic_manager.go`). Phantom-coin regression tests exist on both (`overlay/src/tokenLinkageGuard.test.ts` / `wrapperStack.test.ts`; `overlay-go/internal/mandala/topic_manager_test.go`).

**Eviction restore (FIX E) + conflicting spend (FIX L):** eviction now restores inputs from the admission record's snapshot before deleting the evicted outputs (TS `overlay/src/eviction.ts`; Go `wiring/engine.go`'s `evictTx`). Since 2026-09-22 eviction also purges the tx's `mandalaAdminHistory` rows and rebuilds each touched asset state  — before that, an evicted admin action stayed the asset-auth head (2026-09-21 incident). Since 2026-09-23 the rebuild runs BEFORE the delete (assets touched → rebuild each from history excluding the txid → delete rows; TS `assetsTouchedBy`/`rebuildAssetStateExcluding`/`purgeAdminHistory`, Go `FindAssetsTouchedByTxid`/`RebuildStateExcluding`/`DeleteAdminHistoryByTxid`), so a 503 retry after a failed rebuild still finds the rows and converges. Two residual windows, both closed by a retry: an incremental admit for the same asset landing between the rebuild's read and its state write is overwritten (its row stays, so the next rebuild restores it); and a rebuild that succeeds but whose delete fails leaves the rolled-back state live while `PickAssetAuthHead` still names the evicted tx until the callback is re-delivered. The purge runs on repeat callbacks too, so re-POSTing a terminal status to `/arc-ingest` (header `x-callback-token`; the edge strips `Authorization` on mandala-test) is the repair for heads stuck behind an older eviction (on Go the re-POST queues the re-run; the worker runs it within a minute, see below). Without a callback token the two stacks differ (wire contract §11.6). TS refuses to boot when `ARCADE_URL` is set and `ARCADE_CALLBACK_TOKEN` is missing or not 32–16384 bytes, and it also requires an https-origin `HOSTING_URL`. Go refuses to boot on a set token shorter than 32 bytes, and on `NETWORK=main` without `ARCADE_URL`; with the token unset it logs an error, skips mounting `/arc-ingest` and still starts, so its route answers 404. **Go eviction (S2):** overlay-go's `/arc-ingest` never evicts on a callback. A `REJECTED`/`INVALID`/`MALFORMED` callback is queued in `mandalaPendingEvictions` and answered 200 (`"Terminal status queued for confirmation"`, data `txid`/`txStatus`/`reason`: the §9.12 restore counts are no longer in the body); `DOUBLE_SPEND_ATTEMPTED`, `MINED_IN_STALE_BLOCK` and `*ORPHAN*` callbacks, and synchronous broadcasts answered with one of them, are queued too (202 on the callback, never proof-ingested unless an orphan `extraInfo` comes with a merkle path). A failed queue write answers 503. The eviction worker (every minute) re-reads `GET $ARCADE_URL/tx/{txid}`, classifying by status first: `MINED`/`IMMUTABLE`/a block hash or merkle path (not on `MINED_IN_STALE_BLOCK`) drops the entry; `REJECTED` read twice at least `EVICTION_SETTLE_DELAY` (default 10m) apart decides; `SEEN_*`/`ACCEPTED_BY_NETWORK` and anything else restart the settle clock and back off (1m doubling to 30m), giving up after 48h with an `ALERT eviction:` log. A failed query, busy gate or store error never gives up (past 48h each retry logs `ALERT eviction:`). Entry writes are guarded on a `version` field, so a callback landing mid-pass is never lost. A decision evicts the transaction with every admitted descendant (found through engine spend marks/consumedBy, and the admission records' restore snapshots of transactions the engine took in: an applied record or a spend mark; a provisional record alone is ignored), children first, after recording the closure in the entry, so a failed run is finished on later passes without asking Arcade again (each failure logs `ALERT eviction:`). It is abandoned with an alert, nothing evicted, if any member has a stored merkle proof whose root the chain tracker still accepts, Arcade reports block evidence for a descendant, or the closure exceeds 100 descendants; a descendant Arcade reports `SEEN` defers it (back-off, no give-up). Each member is re-checked for a proof right before it is evicted; one that gained a proof mid-run stops the run there (leaves go first), logs `ALERT wiring:` when members were already evicted, and abandons the entry (`lastError` "stopped part-way"): operator repair. A proof stored inside the one-`evictOnce` window after that re-check is not seen; the `ALERT arc-ingest:` below reports it. A `MINED` callback or merkle path for an evicted txid logs `ALERT arc-ingest:`; nothing un-evicts automatically, that is an operator repair. Abandoned entries stay in `mandalaPendingEvictions` with `exhausted: true` and `lastError`; a new terminal callback revives an undecided one. A terminal status re-POSTed for an already-evicted txid queues its eviction steps to run again (a decided entry with closure `[txid]`, or the revived recorded closure), without asking Arcade: that is the repair for a stuck head on Go. The TS overlay keeps the wider set and evicts on the callback alone. A conflicting spend is refused `ERR_INPUT_SPENT{spendTxid}` (compare-and-swap mark-spent, naming the competing still-admitted tx); a storage CAS conflict itself is `ERR_UNAVAILABLE` (503, retryable), never surfaced as a policy refusal.

**Admission record** — new Mongo collection `mandalaAdmissions` on both stacks (`overlay/src/index.ts`'s `admissionsCol`; Go `overlay-go/internal/mandala/admissions.go`'s `AdmissionsCollection`), carrying the restore snapshot plus `refusedCode`/`refusedDescription`/`refusedSpendTxid`/`evictedAt`. Written synchronously **before** the `/submit` response is sent, so a client that got a 200 is guaranteed the very next `GET /admin/admission/:txid` succeeds.

**Env:** `ADMIN_API_TOKEN` (overlay-go: optional service bearer, e.g. fuelkeeper's `FK_OVERLAY_ADMIN_TOKEN`; a secret, never a console build arg), `ADMIN_CORS_ORIGINS`, `ARCADE_CALLBACK_TOKEN` — documented in `overlay/.env.example` and `overlay-go/.env.example`.

**`lib/` (`@bsv/mandala`) additions:** `admission.ts` (`admissionDigestV2`, `verifyAdmission`), `bundle.ts` (`AdmissionBundle`, `canonicalBundleId`, pure `cover()`), `OverlayRefusedError` + `createOverlayFacilitator` in `overlay.ts`; σI is now captured on every admin/registry/transfer pipeline call and journaled; `receive.ts` verifies an optional `admission` body field (unverifiable ⇒ treated as absent, not rejected); `configureMandala({basket, storage})` is new. `lib/dist` has been rebuilt.

**Still pending — do not treat as done:** the ts-stack PR to make `@bsv/overlay-topics`' `verifyFtOutputs` throw instead of silently skip (the repo-local `tokenLinkageGuard.ts` wrapper is a mitigation, not a substitute — see its file header); publishing `@bsv/mandala` to npm (the wallet still consumes it via the `file:../lib` symlink in `app/package.json`); the stuck identity admit of `0299e597…` above (still not retried).

---

## Failures already seen (do not repeat)

1. **Operations allowlist ≠ KYC.** Per-asset allow/block still requires every party if mode is allowlist (including the issuer).
2. **Token launch did not create the identity chain.** User opened Identities later; first admit/open wrote `dc810603` to overlay + chain.
3. **Wallet lost CI on refresh.** 1-sat P2PKH reclassified; Identities showed issuer on overlay list but “this wallet does not hold live registry authorization.”
4. **Second genesis `ec5584b5`.** Opening again while overlay was already live. Do not create a third.
5. **`createAction` missing `sourceTransaction`.** Basket-wide `listOutputs` BEEF did not contain `dc810603`. Fix: overlay/WoC BEEF for that txid.
6. **`no live registry auth — call registerIdentities first`.** `admitIdentity` re-listed the basket after recover and threw. Fix: `recoverRegistryAuth` overlay-first; pass `live` into `admitOrRevokeIdentity`.
7. **`already consumed by this action batch` (latest).** `inputBEEF` was a merge of the **entire** `mandala-tokens` basket (USD-BSV genesis, etc.). A previous noSend admit still held `dc810603…0`. Fix in tree (needs lib rebuild + hard reload):
   - `loadRegistryInputBeef` = **only** overlay/WoC BEEF for that tx
   - `abortStuckRegistryActions` before createAction
   - `noSend: true` on the spend `createAction`

If admit fails again with “consumed by this action batch”: abort/reject any hanging MetaNet noSend/unsigned action that spends `dc810603…0`, then retry once. Do not open a new chain.

---

## What to do next

1. Services are already up (overlay rebuilt + restarted 2026-09-15 ~23:44 with the wire-contract-v2 build, app + Mongo already running — see Local services). If not: start Mongo, native overlay (`npm run build` in `overlay/` if `dist/` is stale), Vite, ngrok.
2. Confirm `GET /admin/registry` still points at `dc810603…0` (it did as of the ~23:44 restart — admitSeq 2, now Mongo-persisted so a restart cannot desync it). On overlay-go this route is issuer-signed: read it through the console's Identities page; a bare `curl` gets 401 unless it sends the `ADMIN_API_TOKEN` bearer.
3. Hard-reload `http://127.0.0.1:5173/issuer/identities` with MetaNet on the overlay-go identity.
4. If UI says re-attach, click **Re-attach identity chain** (internalize `dc810603…0`). Do **not** Open a new genesis.
5. Admit `0299e597…` — **still not retried**. Wallet prompt must spend `dc810603…0` and create a new 1-sat registry output.
6. Overlay registry row should move to the new txid; next admit spends **that**.
7. Bring `overlay-go` up (`:8081`, currently not running) and re-run the settlement-contract checks against it too — the wire-contract-v2 parity work above was verified by reading both codebases, not by an equivalent live GET/submit pass against Go the way `e1c664af…` was checked against TS.
8. Land the still-pending items: the ts-stack PR to make `verifyFtOutputs` throw instead of skip; publish `@bsv/mandala` to npm (drop the `file:../lib` symlink in `app/package.json` once published).

If createAction still rejects the input as unknown: the wallet does not have `dc810603…0` as a spendable basket output. `recoverRegistryAuth` / `internalizeAction` with overlay BEEF is the path. `trustSelf: 'known'` is already set.

If unlock/overlay PKH fails: overlay `RegistryTopicManager` derives with `REGISTRY_PROTOCOL` and `forSelf: false`; client lock/unlock must stay on that protocol, not `ADMIN_PROTOCOL`.

Note: this identity-chain re-attach (step 4) is separate from the new **per-asset** "Re-attach asset authority" card on the Issuer Dashboard (`app/src/hooks/useAssetAuth.ts`, overlay `GET /admin/asset-auth/:assetId`) — that one recovers a single asset's admin-auth outpoint into the wallet basket, not the overlay-wide identity chain. Use whichever matches what actually went missing.

---

## Tests / verify

```bash
cd lib && npm test -- src/registry.test.ts src/registryRecover.test.ts && npm run build
cd overlay && npx tsc --noEmit && npm test
cd app && npx vitest run src/components/issuer/IdentityRegistry.test.ts src/robustness.wiring.test.ts
```

`overlay/vitest.config.ts` scopes `npm test` to `src/**/*.test.ts` only — `npm run build` emits compiled `*.test.js` into `dist/`, which the default vitest include would otherwise also pick up and run stale.

Lib tests covering spend args: `buildRegistrySpendArgs` must include `inputs[0].outpoint === priorOutpoint`.

Settlement-contract tests (wire contract v2): `cd overlay && npm test -- src/submitVerdict.test.ts src/admission.test.ts src/admissionRoute.test.ts src/tokenLinkageGuard.test.ts src/eviction.test.ts`; Go equivalent `cd overlay-go && go test ./internal/httpapi/... ./internal/mandala/... ./internal/wiring/...`; lib equivalent `cd lib && npm test -- src/admission.test.ts src/bundle.test.ts`.

---

## Env (non-secret)

- `overlay/.env`: `HOSTING_URL=https://deggen.ngrok.app`, `SERVER_PRIVATE_KEY` copied from **`overlay-go/.env`** (so overlay signs as `0215643b…`).
- `app/.env`: `VITE_OVERLAY_URL=https://deggen.ngrok.app`, `VITE_OVERLAY_IDENTITY_KEY=0215643bc656ca42007faa32e94f70050f64a566ffd9e3a2ebc098389936dea57e`.
- `ADMIN_API_TOKEN` and `ADMIN_CORS_ORIGINS` (documented in both `overlay/.env.example` and `overlay-go/.env.example`) are **unset** in the local overlay. On overlay-go `/admin/registry`, `/admin/activity` and `/admin/admission/:txid` still require a request signed by the console wallet for a `MANDALA_ISSUER_KEYS` identity (fail closed); the default admin CORS admits the Vite dev origins only when `HOSTING_URL` is itself `localhost`/`127.0.0.1`. With `HOSTING_URL=https://deggen.ngrok.app` (above), `0.0.0.0` or `host.docker.internal`, set `ADMIN_CORS_ORIGINS=http://127.0.0.1:5173,http://localhost:5173` or the console's admin reads are CORS-blocked. `HOSTING_URL` must carry its scheme (`http://` or `https://`): overlay-go refuses to boot without one, because the signed requests are bound to its origin. `ARCADE_CALLBACK_TOKEN` is **required** now: `overlay/.env` sets `ARCADE_URL`, and since the P0 re-base (overlay-express 2.7.3) the TS overlay refuses to boot with Arcade unless the token is 32–16384 bytes with no trailing newline, and `HOSTING_URL` is an https origin (the ngrok URL qualifies). The ~23:44 2026-09-15 restart log, which showed the token unset and `/arc-ingest` unmounted, predates that and no longer describes a bootable configuration.
- Cancelled earlier: do not try to set admin from pubkey `02210a518b6accdc…` alone.

Network is **main**. Overlay-first, then broadcast (Arcade).

### Contract amendment v2.1 (2026-09-15, post-review) — overrides the section above where they differ

- Final refusals are persisted per `(txid, payloadHash)` (`sha256` of the exact off-chain payload bytes; empty → `e3b0c442…b855`); a different payload is evaluated fresh. `ERR_INPUT_SPENT` is never persisted, and neither is a refusal that reads live state (overlay-go: conservation and the delta rules, an authority output without an admitted authority input, the aggregate storage range, a reissue whose target is not frozen or whose amount does not match, a freeze of a reissued outpoint): a child submitted before its parent is admitted is refused (still `retryable: false` on the wire, so resubmit it after the parent is admitted), and the same bytes are admitted once the parent is. A refusal persisted before that rule with `ERR_CONSERVATION`, `ERR_AUTHORITY` or `ERR_SHAPE` is re-evaluated, not replayed.
- Admission record is written provisionally (`pending:true`, with the restore snapshot) BEFORE the engine broadcasts, finalised after; finalise failure → 503; boot aborts if the `mandalaAdmissions` index cannot be created.
- `GET /admin/admission/:txid?payloadHash=<hex>` — a persisted refusal is served only on a matching hash; malformed txid → `400 ERR_SHAPE`; empty stored set → 404.
- Store/provider faults inside any gate → `503 ERR_UNAVAILABLE`, never a final code (fail closed). Guard order both engines: unlinked-token → conflicting-spend → admin-chain → manager; unanchored admin actions reject the whole submission on Go too.
- TS: per-request verdict scope (AsyncLocalStorage) + in-flight outpoint set (concurrent conflicting spends → one 200, one 503). Eviction stamps `evictedAt` only after the restore succeeded.
- lib: `cover(tip, bundle, { expectedSignerKey })` — third arg required; `payloadHash()`, `fetchAdmission(url, txid, {payloadHash})` (since lib 0.6.0 `{wallet, payloadHash}`: the wallet is required, only issuer keys get a verdict, 401/403 is `{kind:'unauthorized'}`), `'retryable'`/`'stranded'` journal stages, `journalListStranded()`.
- Live overlay on :8080 restarted ~00:05 on the v2.1 build (payload hash verified identical across lib/TS/Go). Suites: lib 467, app 53, overlay 339, Go 294 (all green).
- bsv-wallet: full toolbox suite 3143/3144 (the one failure is `services/capWalletArgs.test.ts`, the maintainer's separate in-flight vault work). `@bsv/mandala` consumed via `file:../demos/mandala/lib` (symlink + lockfile) until published.

---

## Flux deployment (testnet, 2026-09-15)

Cluster `bsva-us-1`, namespace `mandala-test`, manifests in
`bsva-infra-flux/apps/base/mandala-test` (PR bsv-blockchain/bsva-infra-flux#348).

| Piece | Image | URL |
| --- | --- | --- |
| overlay-go | `ghcr.io/bsv-blockchain/mandala-overlay-go:0.1.0` (`overlay-go/Dockerfile`) | `https://mandala-test-overlay.bsvblockchain.tech` |
| console | `ghcr.io/bsv-blockchain/mandala-app:0.1.0` (`app/Dockerfile`, context = repo root) | `https://mandala-test.bsvblockchain.tech` |
| Mongo | `mongo:8` in-cluster, gp3-retain PVC | `mongodb:27017` (cluster-internal) |

- `NETWORK=test`; Arcade = `https://arcade-v2-testnet-us-1.bsvblockchain.tech` (broadcast + chaintracks). `/arc-ingest` gated by `ARCADE_CALLBACK_TOKEN`.
- Sanctions: `SANCTIONS_LIST_FILE` is optional on test (unset = no screening, one boot warning). A `NETWORK=main` deploy must set it, or set `SANCTIONS_DISABLED=true` deliberately; otherwise the overlay refuses to boot. Mount the list as a ConfigMap (or Secret) volume on a directory, **without `subPath`** (a `subPath` or single-file mount never sees an update), e.g. volume at `/etc/mandala/sanctions`, `SANCTIONS_LIST_FILE=/etc/mandala/sanctions/sanctions.json`. Edits land after the kubelet sync delay (up to a minute or two), not instantly. While the file is missing or malformed, token submits answer 503 `ERR_UNAVAILABLE`, the overlay logs the cause once, and `/health/ready` shows `mandala-sanctions-list` degraded (still 200). See `overlay-go/README.md` "Sanctions list".
- Secrets: SSM us-east-2 `/apps/mandala-test/{SERVER_PRIVATE_KEY,ARCADE_CALLBACK_TOKEN,MONGO_URL,MONGO_ROOT_PASSWORD}` (profile `bsva`). `SERVER_PRIVATE_KEY` is still the same key as `overlay-go/.env` and the issuer identity `0215643b…`, so the testnet overlay logs the shared-key warning at boot until it is migrated (see "Issuer and overlay keys must differ").
- Images are built by `.github/workflows/docker-publish.yml` on every `v*` tag (both images, linux/amd64, GHCR). Console `VITE_*` are baked at build time from repository variables (defaults = testnet values above). Release:

```bash
git tag v0.1.0 && git push origin v0.1.0
```

Then bump the tags in the flux manifests. The console no longer carries any admin token: it signs `/admin/registry`, `/admin/activity` and `/admin/admission/:txid` with the issuer wallet, and overlay-go refuses anything else. The overlay deployment must set `ADMIN_CORS_ORIGINS=https://mandala-test.bsvblockchain.tech` (the default is only `HOSTING_URL`'s own origin), and the issuer wallet's identity key must be in `MANDALA_ISSUER_KEYS`. Set `ADMIN_API_TOKEN` (from SSM, never a build arg) only if a service caller such as fuelkeeper needs `/admin/admission`; it must equal that caller's `FK_OVERLAY_ADMIN_TOKEN`.

**Required manifest settings (overlay-go, since the HTTP hardening):** the overlay sits behind the cluster ingress, so the manifest must set
- `TRUSTED_PROXY_HEADER=X-Real-IP` (ingress-nginx overwrites it with the client address) and `TRUSTED_PROXIES=<ingress pods' CIDR>`. Without them the per-client rate limits (`RATE_LIMIT_SUBMIT/LOOKUP/ADMIN_PER_MINUTE`) key on the ingress's address: every client shares one budget and one client can lock out the rest. The overlay logs `WARNING: rate limits key on the TCP peer` at boot and on the first request from a private address.
- `HTTP_MAX_CONNS_PER_IP` above the ingress's upstream connection count, or `0`: the per-peer cap (default 64) counts TCP connections, so behind the ingress it caps the ingress itself, whatever the proxy header says.
- On `NETWORK=main`: `ARCADE_URL` and an `ARCADE_CALLBACK_TOKEN` of at least 32 bytes, or the overlay refuses to boot.

**overlay-go replicas.** More than one overlay-go pod may share the Mongo: one holds the writer lease (`mandalaWriterLease`) and admits `/submit`, `/arc-ingest` and mutating `/admin` calls and runs all maintenance; the others serve `/lookup` and the read routes and answer writes 503 `ERR_UNAVAILABLE` `not the writer; retry` (Arcade re-delivers on 503, the client retries). Correctness never depends on the ingress, but writes are cheaper on the writer: if the ingress can, route `/submit`, `/arc-ingest` and non-GET `/admin` to a separate Service whose readiness probe is `GET /health/writer` (200 only on the writer); keep `/health/ready` (stays 200 on readers, reports `role`) for the read Service. `OVERLAY_INSTANCE_ID` defaults to the hostname (the pod name, unique and stable across a restart of the pod); never give two live pods the same id. A rolling restart hands over at once when the shutdown drains in time (it releases the lease); a crashed or partitioned writer is replaced after `OVERLAY_LEASE_TTL` plus one more TTL (default 15s + 15s), during which writes answer 503, and a crashed writer that restarts under its own id takes the lease back after TTL minus one renewal interval (default 10s). A compensation the old writer could not run is handed to the next one (`mandalaOwedCompensations`; an entry that stays there means its repair keeps failing: see the writer's log). Keep Mongo's clock NTP-slewed, not stepped. Each new writer marks every token with admin history pending until its refold, so those tokens' reads answer 503 briefly after a failover, on every replica. fuelkeeper is NOT replicated: run exactly one (see "fuelKeeper local run").

Go bump reaches flux only via a new `v*` tag (user-pushed): a dependency or toolchain bump in `overlay-go/` (go-overlay-services v1.3.7, go-sdk v1.7.1, `golang:1.26`) changes nothing deployed until the user pushes a new `v*` tag, the workflow publishes the image, and the flux manifest is bumped to that tag.

## Token-fee P0 deploy check

Before relying on the P0 register-hardening rule (a `register` naming an
existing `assetId` is refused) on either engine, audit for pre-P0 grafted
register rows in `mandalaAdminHistory` (same collection on both engines):

```js
db.mandalaAdminHistory.find({
  "actionDetails.kind": "register",
  $expr: { $ne: ["$assetId", { $concat: ["$txid", ".", { $toString: "$outputIndex" }] }] }
})
```

For any hit, delete the row and rebuild that asset's state — a register row
keyed under a foreign `assetId` is a forged prior (spec §12 P5).

## fuelKeeper local run (P2)

**Parked:** fuelKeeper is not wired into either overlay, and its image is no
longer published. Run it locally only; see `fuelkeeper/README.md`.

New Go module `fuelkeeper/` (spec `docs/design/2026-09-22-mandala-token-fee-design.md`
§4, P2 done 2026-09-23). One binary: an in-process go-wallet-toolbox storage
server, the keeper's own fuel wallet client over loopback, the pool keeper, the fuel HTTP
API (guarded by the `X-Fuel-Key` shared-secret header; `/health` and `/livez`
excepted), and the sweeper. Not wired into the TS/Go overlays yet (P3) — this
section is for running fuelKeeper on its own to exercise the
draft/consume/settle/sweep flow directly.

**Single replica.** Run exactly one keeper per issuer: sweeper rule 2's
"spent" readings, rule 4's observations and the pool-drain snapshot are
in-process memory, the pool keeper assumes it is the only one fanning out,
and the default store is a SQLite file. A restart only delays those
decisions. overlay-go's writer lease does not cover the keeper: more overlay
replicas still means one keeper. In the cluster (P5) the NetworkPolicy must cover `FK_API_PORT`
(default 8090) as well as the storage port: only the overlay pods may reach
the API, and only the keeper's own pod the storage server (the toolbox binds
it on every interface; it has no bind-address option).

### Env

Required:

```bash
export FK_FUEL_ROOT_KEY=<32-byte hex — the keeper's own fuel wallet key, never the issuer's>
export FK_ISSUER_IDENTITY_KEY=<33-byte compressed hex — the issuer's identity PUBLIC key>
# ISSUER_ROOT_KEY must not be set: the keeper refuses to start if it is.
export FK_API_KEY=<random string, at least 32 chars>
export FK_NETWORK=test
export FK_STORAGE_CONFIG=./fuelkeeper-infra.yaml   # path to the yaml below
export FUEL_ASSET_IDS=                             # comma list of 1Color token ids "<64 hex deploy txid>_0", or empty = nothing eligible yet
```

A few you would plausibly change for a local run (defaults shown; full surface
is in `fuelkeeper/internal/config/config.go`):

```bash
export FK_API_PORT=8090                # must be >= 1025
export FK_STORAGE_URL=http://127.0.0.1:8100   # must match the infra yaml's http.port
export FK_DB_DRIVER=sqlite             # or postgres
export FK_DB_DSN=fuelkeeper.sqlite     # fuelKeeper's own reservation-table DB, separate from the storage DB below (relative: in the image it resolves under /data, the PVC mount)
export FUEL_D=200                      # must equal the infra yaml's denomination_satoshis
export FK_FANOUT_OUTPUTS_PER_TX=20     # must equal the infra yaml's fanout_outputs_per_tx — the keeper exits 1 on mismatch at startup
export FUEL_GLOBAL_DAILY_PAIRS=2000    # pairs per 24 h across all requesters
# export FUEL_REQUESTER_ALLOWLIST=...  # optional comma list of requester public keys allowed to draft
# export FK_OVERLAY_URL=...            # required for /settle (it confirms admission with the overlay) and sweeper rule 4
# export FK_WOC_API_KEY=...            # optional; without it the sweeper's chain check (rule 2) is disabled and needs_recheck rows stay pending (on ttn/tstn it is always off: WhatsOnChain has no index for them)
```

### Minimal infra yaml (`fuelkeeper-infra.yaml`)

Modeled on `go-wallet-toolbox/infra-config-docker-throughput-tstn.yaml`'s key
names, trimmed to what a local sqlite run needs (generate your own
`server_private_key`, e.g. `openssl rand -hex 32` — do not reuse any key
committed elsewhere in this repo or in go-wallet-toolbox's example configs):

```yaml
name: fuelkeeper-local
server_private_key: "<32-byte hex, generated locally>"

bsv_network: test

db:
  engine: sqlite
  sqlite:
    connection_string: ./fuelkeeper-storage.sqlite

http:
  port: 8100

fee_model:
  type: sat/kb
  value: 100

utxo_management:
  strategy: throughput
  throughput:
    denomination_satoshis: 200
    pool_basket: fuel
    reserve_basket: reserve
    fanout_outputs_per_tx: 20
    fanout_max_txs_per_round: 5
    top_up:
      enabled: true

observability:
  metrics:
    enabled: false   # required: a second metrics provider in the same process would register duplicate gauges

monitor:
  enabled: true
```

Fields left out (logging, change_basket, tracing, commission, …) fall back to
go-wallet-toolbox's own defaults; see `pkg/defs` there for the full schema.
`denomination_satoshis`, `pool_basket`/`reserve_basket`,
`fanout_outputs_per_tx` and `bsv_network` here MUST agree with `FUEL_D` /
`FK_POOL_BASKET` / `FK_RESERVE_BASKET` / `FK_FANOUT_OUTPUTS_PER_TX` /
`FK_NETWORK` above, `strategy` must be `throughput` and
`observability.metrics.enabled` must be `false`. The keeper compares network,
strategy, both baskets, denomination, fan-out width and metrics at startup and
exits 1 on any mismatch (it reads fuel rows through its own read-only
in-process storage provider built from this same config, on the same DB). A
`http.port` that differs from `FK_STORAGE_URL`'s port is only warned about.

### Run

```bash
cd fuelkeeper && GOTOOLCHAIN=auto go run ./cmd/fuelkeeper
```

Check it came up (`/livez` does no I/O; `/health` reads the pool, the
reservation counts and the fuel wallet balance, all cached for 10 s):

```bash
curl http://127.0.0.1:8090/livez
curl http://127.0.0.1:8090/health
```

In the container image (`fuelkeeper/Dockerfile`, distroless `nonroot`) the
working directory is `/data`: mount the PVC there and set `securityContext.fsGroup: 65532`
(the distroless `nonroot` uid/gid) so the volume is writable.

**The fuel wallet must be funded before the keeper can mint fuel.** Send
BSV to the fuel wallet's receiving address via the storage server (any
go-wallet-toolbox client pointed at `FK_STORAGE_URL` with
`FK_FUEL_ROOT_KEY`) — `/health`'s `issuerBsvSats` (the fuel wallet's
balance; the field kept its name) stays at 0 and the pool
stays empty until this happens, and every `/draft` call fails
`ERR_FUEL_UNAVAILABLE` (no proven fuel) until the keeper's first fan-out
round confirms.

### Alerts

Logged at Error with an `alert` attribute: `low_water` (proven pool below
`FK_POOL_TARGET × FK_LOW_WATER_PERCENT / 100`), `issuer_balance_low` (below
`20 × FUEL_D × FK_POOL_TARGET`), `pool_drain_unexplained` (the pool shrank by
more than the keeper's own claims since the last tick), `spent_external`,
`consumedUnsettled`, `chain_check_untrusted` (the chain service failed on, or
called spent, a pool output the wallet holds as spendable — rule 2 is skipped
for that tick) and `settle_invalid` (a `/settle` that can never succeed,
answered `400 ERR_SETTLE_INVALID`).

A released draft's fuel is never re-drafted (spec §13 rev 3); each release
strands `FUEL_D` sat in a `released` row until the planned relink task
returns it to the pool.

### Tests

```bash
cd fuelkeeper && GOTOOLCHAIN=auto go test ./... -count=1 -race
```
