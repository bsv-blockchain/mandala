# Mandala

A **regulated stablecoin platform** on BSV: a self-hosted overlay that polices
token registration, issuance, transfer, redemption, and regulatory controls,
paired with a React **issuer console** (admin). Holders send and receive in a
BRC-207 wallet (BSV Desktop or the BSV wallet app), not in this app.

Every state change is a real on-chain BSV transaction. The overlay indexes and
enforces admissible transactions; MessageBox handles peer-to-peer handoff so
recipients can claim what was sent.

**Built on:** BRC-100 identity protocol. The overlay is the Go service
(`overlay-go/`): go-overlay-services v1.3.7 and go-sdk v1.7.1 on Go 1.26, with
MongoDB as its only datastore. The app and `lib/` are on @bsv/sdk v2.1.6 with
@bsv/templates v1.9.0. The TS overlay (`overlay/`: @bsv/overlay v2.6.2,
@bsv/overlay-express v2.7.3, @bsv/overlay-topics v1.6.0, Node 24) is kept only
as the wire-parity reference for the Go port; it is not deployed.

---

## Architecture Overview

- **Overlay Service** (`overlay-go/`): Go overlay on localhost:8081 running the
  `tm_mandala` topic manager and `ls_mandala` lookup service. MongoDB is the
  only datastore: engine transactions/outputs/BEEF plus tokens, key-linkage
  records, asset admin state and history (no SQLite, MySQL or Postgres).
  Exposes custom admin read endpoints (asset state, admin history, aggregated
  supply summary, and an overlay-wide activity feed with sender-declared
  counterparties). See `overlay-go/README.md`.
- **App Frontend** (`app/`): React/Vite SPA, role-gated by wallet identity.
  - **Issuer console** (`/issuer/:section`) — sidebar sections: **Overview**
    (KPIs, admin history, register-asset strip), **Treasury** (issuer's own
    balance, send/receive), **Operations** (issue/redeem + regulatory
    controls), **Activity** (overlay-wide transaction feed), **Banking**
    (simulated bank transfers + reserve reconciliation).
  - Any other identity sees a notice pointing to a BRC-207 wallet; the console
    has no holder views.
- **Token client** (`lib/`): `@bsv/mandala` — send, receive, and administer
  assets with overlay-first commit and journaled recovery.
- **Token Flows**: Register asset (genesis outpoint = assetId) → Issue →
  Transfer (per-output `revealSpecificKeyLinkage` declares counterparties to the
  overlay) → Receive (MessageBox internalize) → Redeem (burn) →
  Freeze/Reissue (regulatory recovery, supply-conserving).

---

## Quick Start

### 1. Start the Overlay Service

Requires Docker. Generate the overlay's identity key and configure it:

```bash
cd overlay-go
cp .env.example .env
openssl rand -hex 32   # -> SERVER_PRIVATE_KEY
openssl rand -hex 24   # -> MONGO_INITDB_ROOT_PASSWORD
openssl rand -hex 24   # -> MONGO_OVERLAY_PASSWORD
```

Paste the outputs into `.env` as `SERVER_PRIVATE_KEY`,
`MONGO_INITDB_ROOT_PASSWORD` and `MONGO_OVERLAY_PASSWORD`. Do this before any
other `docker compose` command: until `NODE_NAME` and the four `MONGO_*`
credentials are set, every compose command (`up`, `down`, `logs`, `ps`,
`exec`) aborts with `required variable ... is missing a value`. (Deployments
that mount the key as a secret file can instead set `SERVER_PRIVATE_KEY_FILE`
to the path inside the container and remove the `SERVER_PRIVATE_KEY` line; the
compose quick start mounts no such file.) Set `MANDALA_ISSUER_KEYS` to a JSON
array holding the identity key of the issuer's MetaNet wallet. The overlay key
and the issuer key must be different keys: the overlay key decrypts linkage
and signs admissions, the issuer key holds the token authority. With
`NETWORK=main` the overlay refuses to boot when its own identity key is in
`MANDALA_ISSUER_KEYS`; with `NETWORK=test` it logs a warning. Then start the
overlay and MongoDB:

```bash
docker compose up --build
```

The boot log line `mandala overlay-go: ... identity=<pubkey>` prints the
overlay's identity public key; save it for step 2.

MongoDB runs with authentication and is not published on any host port; only
the overlay reaches it over the compose network, as `MONGO_OVERLAY_USERNAME`
(readWrite on `<NODE_NAME>_lookup_services` only). The root user is for
administration: `docker compose exec mongodb mongosh -u mandala_root -p`.

Verify it's running:

```bash
curl http://localhost:8081/health/ready
```

HTTP 200 once MongoDB is reachable, 503 before that.

### 2. Start the Frontend App

In a new terminal:

```bash
cd app
npm install
cp .env.example .env
```

Edit `app/.env` and set:
- `VITE_OVERLAY_IDENTITY_KEY`: the `identity=` public key from step 1
- `VITE_ISSUER_IDENTITY_KEY`: the issuer wallet's identity key (the one in `MANDALA_ISSUER_KEYS`)
- `VITE_OVERLAY_URL`: `http://localhost:8081`
- `VITE_MESSAGEBOX_URL`: `https://messagebox.babbage.systems` (or your own MessageBox instance)

Run the dev server:

```bash
npm run dev
```

Open http://localhost:5173 in your browser.

### 3. Connect Your Wallet

The app requires a **BRC-100 (MetaNet) wallet** running locally. When the
wallet's identity key matches `VITE_ISSUER_IDENTITY_KEY`, the app renders the
**issuer console**; any other wallet sees a notice that the console is for
the issuer only. The app refuses to start when `VITE_ISSUER_IDENTITY_KEY` or
`VITE_OVERLAY_IDENTITY_KEY` is missing or malformed.

---

## The Issuer Console

Navigate between sections in the left sidebar; the selected asset lives in the
URL (`?asset=`) so a reload restores exactly where you were.

### Overview

KPI tiles (in circulation, net issued, reserve ratio, restrictions) computed
from the overlay's aggregated supply summary, the ordered admin-action history
(virtualized, infinite scroll), and the **Register a new asset** strip in the
top bar (label, ticker, decimals → one genesis tx; its outpoint becomes the
assetId).

### Treasury

The issuer's treasury balance of the selected asset (the `mandala treasury`
basket) and the **payout** form, which pays treasury units to a holder's
identity key with a BRC-207 receipt delivered over MessageBox.

### Operations

- **Issue tokens** — mint new units into circulation, optionally referencing a
  bank deposit. The reference is committed on chain as `bankRef`, an HMAC
  under the issuer's wallet key (`bankRefDigest`), so a short reference cannot
  be guessed from the chain; an auditor asks the issuer to recompute it.
- **Redeem tokens** — burn units out of circulation.
- **Regulatory controls** — pause/unpause transfers, block/allow identities,
  set access mode (denylist/allowlist), freeze/unfreeze outputs, and **reissue**
  from a frozen output (supply-conserving recovery: the frozen coin is evicted
  and replacement units are minted to the rightful owner).

### Activity

The **overlay-wide transaction feed** — every transaction admitted by the
overlay for the asset, with the sender and recipient identities each output
declares in the key linkage revealed at submission (declared, not proven: see
Transfer Linkage below). Each row is a semantic summary (issued / transfer A→B /
self / redeemed, with net units moved) plus a declared-linkage badge. This is the operator’s oversight surface: not just the issuer’s own
transfers, but every party to every movement of the asset. Cursor-paginated
and virtualized — it stays snappy at thousands of transactions.

### Banking

A **simulated** bank feed for reserve reconciliation: add demo
incoming/outgoing transfers per asset (persisted in this browser only,
deletable), and a reconciliation view comparing that demo balance to net
on-chain supply and flagging drift. It is not connected to a bank: never issue
or redeem real tokens to match it.

---

## Holders

This app has no holder UI. Holders use a BRC-207 wallet (BSV Desktop or the
BSV wallet app), which hosts the color permission module and the host ledger
that `@bsv/mandala` needs for hand-overs (`lib/README.md`, "Holder send and
receive"). The wallet submits each hand-over to the overlay, which validates
conservation, key linkage, sanctions, pause state and access mode before
admitting it, and notifies the recipient over MessageBox.

---

## Overlay Admin Endpoints

Custom read endpoints registered by `overlay-go/internal/httpapi`. The
identity-bearing ones (`GET /admin/registry`, `GET /admin/activity`,
`GET /admin/admission/:txid`) fail closed: they answer only a request signed by
the console's wallet for a `MANDALA_ISSUER_KEYS` identity (headers
`X-Mandala-Identity`, `-Timestamp`, `-Nonce`, `-Signature`; ±120 s window,
single-use nonce, bound to the overlay's origin; see `overlay-go/README.md`), or,
for server-side callers, the `ADMIN_API_TOKEN` bearer when the overlay sets one.
A console whose clock is more than 120 s off gets 401 with code
`ERR_ADMIN_CLOCK_SKEW`. The rest are public.

| Endpoint | Purpose |
|---|---|
| `GET /admin/asset-state/:assetId` | Derived `AssetAdminState` (paused, access mode, blocked/allowed identities, frozen outpoints). |
| `GET /admin/admin-history/:assetId` | Full ordered admin-action history (used for CSV export). |
| `GET /admin/admin-history-page/:assetId?limit=&offset=` | Paged, newest-first admin history (drives the audit log UI). |
| `GET /admin/admin-summary/:assetId` | Aggregated `totalIssued` / `totalRedeemed` / `actionCount` (drives KPI + reconciliation math without shipping the full history). |
| `GET /admin/activity?tokenId=&limit=&before=` | Issuer-signed (or the `ADMIN_API_TOKEN` bearer). Cursor-paginated overlay-wide transaction feed with sender-declared counterparties (see `overlay-go/internal/activity`). |
| `GET /admin/registry` | Issuer-signed (or the `ADMIN_API_TOKEN` bearer). The KYC identity registry rows. |
| `GET /admin/admission/:txid?payloadHash=` | Issuer-signed (or the `ADMIN_API_TOKEN` bearer). The admission signatures the overlay recorded for a txid. |

Mongo indexes backing the hot paths (`linkage.createdAt`,
`adminHistory.(assetId, admitSeq)`) are created at overlay boot.

---

## Manual End-to-End Verification Checklist

### Setup

- [ ] Overlay running on localhost:8081; `curl http://localhost:8081/health/ready` returns 200.
- [ ] App running on localhost:5173 with `VITE_OVERLAY_IDENTITY_KEY` set to overlay's identity pubkey and `VITE_ISSUER_IDENTITY_KEY` set to the issuer wallet's identity key.
- [ ] Issuer wallet connected (identity key matches `VITE_ISSUER_IDENTITY_KEY`, listed in `MANDALA_ISSUER_KEYS`).

### Registration & Issuance

- [ ] Issuer console renders (only when wallet identity === `VITE_ISSUER_IDENTITY_KEY`).
- [ ] Overview → Register "Gold" (ticker GLD) → asset appears in the top-bar switcher; assetId is `<genesis_txid>.0`.
- [ ] Operations → Issue 100 → Overview "In circulation" shows 100; Treasury balance shows 100.
- [ ] Activity page shows the issuance (`Issued +100`, minted → issuer identity).

### Transfer & Receive

- [ ] Connect a **second wallet** (different identity) to the console — it gets the "issuer only" notice, no issuer console.
- [ ] Issuer: Treasury → pay out 40 to the second wallet's identity.
- [ ] Second wallet (a BRC-207 wallet): the payout arrives over MessageBox → balance 40.
- [ ] Issuer Treasury balance 60 (change).
- [ ] Activity page shows the transfer as `Transfer 40` from issuer to recipient (change output not shown — it's a technical detail).
- [ ] Second wallet sends 10 back from the BRC-207 wallet → Activity shows it.

### Redeem

- [ ] Operations → Redeem 20 → Overview "In circulation" drops to 50; Activity shows `Redeemed −20`.

### Regulatory Controls

- [ ] Operations → Pause → the second wallet's send (from its BRC-207 wallet) is rejected by the overlay.
- [ ] Freeze one of the second wallet's outpoints → that coin cannot be spent.
- [ ] Reissue from the frozen outpoint to the same identity → replacement units arrive; audit log records `freezeOutput` then `reissue`.

### Banking Reconciliation

- [ ] Banking → add a simulated incoming transfer equal to the current supply → reconciliation shows "Reconciled — 100%".
- [ ] Add another simulated transfer → reconciliation shows drift and says the feed is demo data (no instruction to issue or redeem).

---

## Running Tests

```bash
cd app && npm run test        # component, lib and flow tests (Vitest)
cd overlay-go && go test ./... # overlay (Mongo-backed tests skip without a local mongod)
```

The overlay's Mongo-backed tests use an unauthenticated MongoDB at
`localhost:27017` (the compose stack's MongoDB is neither published nor
unauthenticated, so it does not serve them). Start a throwaway one bound to
loopback only, and check `go test -v ./...` prints no `--- SKIP` lines:

```bash
docker run -d --rm --name mandala-test-mongo -p 127.0.0.1:27017:27017 mongo:7
```

Both suites must pass. Typecheck the app with `npx tsc --noEmit`.

---

## Environment Variables

### Overlay (`overlay-go/.env`)

See `overlay-go/.env.example` for every option. Required:

```env
# Fresh name. The database is <NODE_NAME>_lookup_services. Never reuse
# mandala (old-format state), mandala162, or mandala_q3.
NODE_NAME=mandala_1color
SERVER_PRIVATE_KEY=<openssl rand -hex 32>   # or, with a mounted secret, SERVER_PRIVATE_KEY_FILE=<path in the container> instead
HOSTING_URL=http://localhost:8081
MONGO_INITDB_ROOT_USERNAME=mandala_root
MONGO_INITDB_ROOT_PASSWORD=<openssl rand -hex 24>   # admin only
MONGO_OVERLAY_USERNAME=mandala                      # compose builds MONGO_URL from these two;
MONGO_OVERLAY_PASSWORD=<openssl rand -hex 24>       # only A-Z a-z 0-9 . _ ~ - allowed
# Read only outside compose. Any path in MONGO_URL is ignored; the database name comes from NODE_NAME.
MONGO_URL=mongodb://mongodb:27017/mandala
NETWORK=test                # or main (main requires ARCADE_URL and ARCADE_CALLBACK_TOKEN)
# Required. JSON array of compressed issuer identity public keys; must not contain the overlay's own key on main.
# Boot fails if it is missing or invalid. Keep the single quotes if a shell sources this.
MANDALA_ISSUER_KEYS='["<issuer wallet identity key>"]'
# Required on main (or SANCTIONS_DISABLED=true): JSON array of sanctioned identity keys
# SANCTIONS_LIST_FILE=/etc/mandala/sanctions/sanctions.json   # mount the directory; see overlay-go/README.md
# Optional on test, required on main — makes the overlay a full network participant (broadcast + SPV):
# ARCADE_URL=<arcade host>
# ARCADE_API_KEY=<key>
# ARCADE_CALLBACK_TOKEN=<at least 32 bytes; /arc-ingest is not mounted without it>
# CHAINTRACKS_URL=<defaults to $ARCADE_URL/chaintracks>
```

Without `ARCADE_URL` the overlay validates scripts only and the wallet is the
sole broadcaster (local development mode). `NETWORK=main` refuses to boot
without it or without a callback token.

**Behind an ingress or load balancer**, also set `TRUSTED_PROXY_HEADER` (e.g.
`X-Real-IP`) and `TRUSTED_PROXIES` (the proxy's addresses or CIDR). Without them
the overlay's per-client rate limits key on the proxy's address, so every client
shares one budget and one client can lock out the rest; it logs a `WARNING` at
boot and on the first request from a private address. Raise or disable
`HTTP_MAX_CONNS_PER_IP` (default 64) if the proxy keeps more upstream
connections than that. See `overlay-go/.env.example`.

### App (`app/.env`)

```env
VITE_OVERLAY_URL=http://localhost:8081
VITE_OVERLAY_IDENTITY_KEY=<identity= key from the overlay-go boot log>
VITE_ISSUER_IDENTITY_KEY=<issuer wallet identity key; gates the issuer console>
VITE_MESSAGEBOX_URL=https://messagebox.babbage.systems
```

`VITE_OVERLAY_URL` and `VITE_MESSAGEBOX_URL` must be `https://` URLs; plain
`http://` is accepted only for `localhost`, `127.0.0.1` and `[::1]`. The app
refuses to start otherwise, and `configureMandala` throws on the same rule.

---

## Key Dependencies

- **go-overlay-services** `v1.3.7` / **go-sdk** `v1.7.1` — overlay engine and blockchain primitives (`overlay-go/`).
- **mongo-driver** `v2` — the overlay's only storage driver.
- **@bsv/sdk** `^2.1.6` in the app and `lib/` — core blockchain and transaction utilities.
- **@bsv/templates** `^1.9.0` — `MandalaToken` / `MandalaAdmin` script templates. App and overlay MUST agree on the script encoding (assetId byte order).
- **@bsv/identity-react** `^1.1.14` — identity resolution hooks.
- **@bsv/message-box-client** `^2.2.0` — peer-to-peer transfer handoff.
- **React 19 / Vite 6 / Tailwind CSS 4** — frontend stack.
- **@tanstack/react-query + react-virtual** — cached/paged data fetching and virtualized lists.

---

## Troubleshooting

### Overlay won't start

- Ensure Docker and Docker Compose are installed and running.
- Check `docker compose logs mongodb` for MongoDB errors.
- Verify `.env` has the correct `SERVER_PRIVATE_KEY` (no leading/trailing whitespace).
- Clear volumes: `docker compose down -v && docker compose up --build`.
- `dependency failed to start: container ... mongodb ... is unhealthy`, or
  `Authentication failed` from the overlay: the MongoDB users are created only
  when the `mongo-data` volume is first initialised. A volume from before
  authentication was enabled has no users; add them in place, keeping its data
  (MongoDB's localhost exception allows creating the first user):

  ```bash
  docker compose up -d mongodb
  docker compose exec mongodb mongosh --quiet /docker-entrypoint-initdb.d/10-overlay-user.js
  docker compose up -d
  ```

  The script is idempotent and leaves existing users unchanged, so it cannot
  fix a password that differs from `.env`; change that one with
  `db.getSiblingDB("admin").changeUserPassword(...)` as root. For a throwaway
  local stack, `docker compose down -v` deletes the volume and all its data
  instead.
- `mongodb` exits with `MONGO_OVERLAY_... must be non-empty and use only ...`:
  the overlay credentials are embedded in `MONGO_URL`; use `openssl rand -hex 24`.

### App won't connect to overlay

- Verify `VITE_OVERLAY_URL=http://localhost:8081`.
- Check overlay is running: `curl http://localhost:8081/health/ready`.
- Clear browser cache and restart dev server.

### Issuer console not appearing

- Ensure the wallet's identity key matches `VITE_ISSUER_IDENTITY_KEY` in `app/.env`.
- That key must also be in the overlay's `MANDALA_ISSUER_KEYS`, or the overlay refuses the issuer's deploys.

### `overlay rejected the transaction` after a dependency bump

- A stale Vite pre-bundle cache can serve an old `@bsv/templates` after a bump,
  causing an assetId encoding mismatch → conservation failure. Fix:
  `rm -rf app/node_modules/.vite` and restart the dev server.

### Transfer not appearing in Receive

- Confirm both wallets are connected and running.
- Check overlay logs: `docker compose logs overlay`.
- Refresh the Receive tab.

---

## Architecture Notes

### Role Gating

The issuer console appears **only when** the connected wallet's identity key
equals the overlay's identity key. Everyone else gets an "issuer only" notice.
Only the token authority can mint, redeem, pause, freeze or reissue.

### Transfer Linkage & Operator Oversight

Every FT output submitted to the overlay carries a `revealSpecificKeyLinkage`
reveal naming a counterparty identity key C and the linkage L. The overlay
checks that the output key is C + L·G and retains the linkage record
permanently — this is what feeds sanctions screening, access-mode enforcement,
and the issuer's **Activity** page (sender/recipient per transaction, derived by
walking each input back to its source output's declared counterparty).

The check proves only that the sender knows L for that output key. The SDK
reveals specific linkage with ProofType 0 (no proof), so C is **declared by the
sender, not proven**: a sender can pick any L and declare C′ = K − L·G for a
key K someone else controls, and the overlay records C′ as the owner.
Consequences for operators:

- A **denylist** (blocked identities, and the sanctions list) is advisory on
  its own: a listed holder can still receive, and later spend, under a
  different declared identity.
- **Allowlist mode** and **KYC membership** (an active `tm_mandala_kyc`
  registry) are enforceable: every declared identity must be one the issuer
  admitted, and a coin declared to an admitted identity C is spendable only
  with C's private key. For regulated tokens run allowlist mode, or keep the
  KYC registry active so membership applies on top of the denylist.

### Supply Conservation

Per asset, the overlay only admits transactions where
`outputs == inputs + authorizedIssuance`. Minting balances only because the
issuer's admin-authorized `+amount` is present; redemption is negative
issuance; a `reissue` mints replacement units while evicting the frozen coin
from the overlay's balance view, keeping net supply constant.

### MessageBox Integration

Pending transfers are delivered as MessageBox entries. The recipient's wallet
calls `internalizeAction` to accept, which inserts the output into its basket
and updates the balance. MessageBox messages are authenticated, so the relay
and the recipient learn the sender's identity key even when the on-chain
output is blinded (see `lib/README.md`).

---

## License

Mandala is part of the BSV Mandala Token stack. Refer to `docs/` for detailed
architecture (`docs/PROJECT-STATE.md`) and operator documentation
(`docs/STABLECOIN-ADMIN.md`).
