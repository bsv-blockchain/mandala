# Mandala

A **regulated stablecoin platform** on BSV: a self-hosted overlay that polices
token registration, issuance, transfer, redemption, and regulatory controls,
paired with a React frontend for the **issuer console** (admin) and a
**holder wallet** (neobank-style) UI.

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
  supply summary, and an overlay-wide activity feed with linkage-proven
  counterparties). See `overlay-go/README.md`.
- **App Frontend** (`app/`): React/Vite SPA, role-gated by wallet identity.
  - **Issuer console** (`/issuer/:section`) — sidebar sections: **Overview**
    (KPIs, admin history, register-asset strip), **Treasury** (issuer's own
    balance, send/receive), **Operations** (issue/redeem + regulatory
    controls), **Activity** (overlay-wide transaction feed), **Banking**
    (simulated bank transfers + reserve reconciliation).
  - **Holder wallet** — accounts overview, per-asset account with send/receive/
    history, contacts, QR receive.
- **Token client** (`lib/`): `@bsv/mandala` — send, receive, and administer
  assets with overlay-first commit and journaled recovery.
- **Token Flows**: Register asset (genesis outpoint = assetId) → Issue →
  Transfer (per-output `revealSpecificKeyLinkage` proves counterparties to the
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
`exec`) aborts with `required variable ... is missing a value`. Then start the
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
- `VITE_OVERLAY_URL`: `http://localhost:8081`
- `VITE_MESSAGEBOX_URL`: `https://messagebox.babbage.systems` (or your own MessageBox instance)

Run the dev server:

```bash
npm run dev
```

Open http://localhost:5173 in your browser.

### 3. Connect Your Wallet

The app requires a **BRC-100 (MetaNet) wallet** running locally. When the
wallet's identity key matches `VITE_OVERLAY_IDENTITY_KEY`, the app renders the
**issuer console**; any other wallet gets the **holder wallet** UI.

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

The issuer's own holdings of the selected asset: balance card and
Send / Receive tabs (the same flows a holder uses, locked to the asset).

### Operations

- **Issue tokens** — mint new units into circulation (optionally referencing a
  bank deposit ref from the Banking page).
- **Redeem tokens** — burn units out of circulation.
- **Regulatory controls** — pause/unpause transfers, block/allow identities,
  set access mode (denylist/allowlist), freeze/unfreeze outputs, and **reissue**
  from a frozen output (supply-conserving recovery: the frozen coin is evicted
  and replacement units are minted to the rightful owner).

### Activity

The **overlay-wide transaction feed** — every transaction admitted by the
overlay for the asset, with sender and recipient identities proven by the key
linkage revealed at submission. Each row is a semantic summary (issued /
transfer A→B / self / redeemed, with net units moved) plus a linkage-proof
badge. This is the operator’s oversight surface: not just the issuer’s own
transfers, but every party to every movement of the asset. Cursor-paginated
and virtualized — it stays snappy at thousands of transactions.

### Banking

A bank feed for reserve reconciliation: add incoming/outgoing transfers per
asset (persisted locally, deletable), and a reconciliation view comparing the
bank balance to net on-chain supply, flagging drift with guidance to issue or
redeem.

---

## Holder Operations

### Receive a Transfer

1. **Receive** shows your identity key as a QR code, plus pending inbound
   transfers from the message box.
2. **Accept** internalizes the tokens into your wallet basket; balance updates
   immediately.

### Send Tokens

1. **Send** — search recipients by name/@handle/email, pick a recent contact,
   paste an identity key (one field handles all three), or use the
   **Return to issuer** shortcut.
2. Amount keypad → review → send. The overlay validates conservation,
   key linkage, sanctions, pause state and access mode before admitting.
3. The recipient is notified via MessageBox.

### History

Per-asset transaction table (type, counterparty, amount, txid) with CSV
export. Counterparty identity keys resolve to names/avatars where the identity
network knows them.

---

## Overlay Admin Endpoints

Custom read endpoints registered by `overlay-go/internal/httpapi` (the
identity-bearing ones are gated by `ADMIN_API_TOKEN` when set):

| Endpoint | Purpose |
|---|---|
| `GET /admin/asset-state/:assetId` | Derived `AssetAdminState` (paused, access mode, blocked/allowed identities, frozen outpoints). |
| `GET /admin/admin-history/:assetId` | Full ordered admin-action history (used for CSV export). |
| `GET /admin/admin-history-page/:assetId?limit=&offset=` | Paged, newest-first admin history (drives the audit log UI). |
| `GET /admin/admin-summary/:assetId` | Aggregated `totalIssued` / `totalRedeemed` / `actionCount` (drives KPI + reconciliation math without shipping the full history). |
| `GET /admin/activity?assetId=&limit=&before=` | Cursor-paginated overlay-wide transaction feed with linkage-proven counterparties (see `overlay-go/internal/activity`). |

Mongo indexes backing the hot paths (`linkage.createdAt`,
`adminHistory.(assetId, admitSeq)`) are created at overlay boot.

---

## Manual End-to-End Verification Checklist

### Setup

- [ ] Overlay running on localhost:8081; `curl http://localhost:8081/health/ready` returns 200.
- [ ] App running on localhost:5173 with `VITE_OVERLAY_IDENTITY_KEY` set to overlay's identity pubkey.
- [ ] Issuer wallet connected (identity key matches the overlay's).

### Registration & Issuance

- [ ] Issuer console renders (only when wallet identity === overlay identity).
- [ ] Overview → Register "Gold" (ticker GLD) → asset appears in the top-bar switcher; assetId is `<genesis_txid>.0`.
- [ ] Operations → Issue 100 → Overview "In circulation" shows 100; Treasury balance shows 100.
- [ ] Activity page shows the issuance (`Issued +100`, minted → issuer identity).

### Transfer & Receive

- [ ] Connect a **second wallet** (different identity) — it gets the holder UI, no issuer console.
- [ ] Issuer: Treasury → Send 40 to the second wallet's identity.
- [ ] Second wallet: Receive shows 40 pending → Accept → balance 40.
- [ ] Issuer Treasury balance 60 (change).
- [ ] Activity page shows the transfer as `Transfer 40` from issuer to recipient (change output not shown — it's a technical detail).
- [ ] Second wallet sends 10 back → issuer accepts → balances 30 / 70.

### Redeem

- [ ] Operations → Redeem 20 → Overview "In circulation" drops to 50; Activity shows `Redeemed −20`.

### Regulatory Controls

- [ ] Operations → Pause → second wallet's send is rejected by the overlay (frontend guard bypassable via the Dev toggle to prove server-side enforcement).
- [ ] Freeze one of the second wallet's outpoints → that coin cannot be spent.
- [ ] Reissue from the frozen outpoint to the same identity → replacement units arrive; audit log records `freezeOutput` then `reissue`.

### Banking Reconciliation

- [ ] Banking → add incoming transfer 50 → reconciliation shows drift (bank 50 vs supply) with guidance.
- [ ] Issue 50 from Operations → reconciliation shows "Reconciled — 100%".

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
NODE_NAME=mandala
SERVER_PRIVATE_KEY=<openssl rand -hex 32>
HOSTING_URL=http://localhost:8081
MONGO_INITDB_ROOT_USERNAME=mandala_root
MONGO_INITDB_ROOT_PASSWORD=<openssl rand -hex 24>   # admin only
MONGO_OVERLAY_USERNAME=mandala                      # compose builds MONGO_URL from these two;
MONGO_OVERLAY_PASSWORD=<openssl rand -hex 24>       # only A-Z a-z 0-9 . _ ~ - allowed
MONGO_URL=mongodb://mongodb:27017/mandala           # read only outside compose
NETWORK=test                # or main
# Optional — makes the overlay a full network participant (broadcast + SPV):
# ARCADE_URL=<arcade host>
# ARCADE_API_KEY=<key>
# ARCADE_CALLBACK_TOKEN=<required with ARCADE_URL; /arc-ingest is not mounted without it>
# CHAINTRACKS_URL=<defaults to $ARCADE_URL/chaintracks>
```

Without `ARCADE_URL` the overlay validates scripts only and the wallet is the
sole broadcaster (local development mode).

### App (`app/.env`)

```env
VITE_OVERLAY_URL=http://localhost:8081
VITE_OVERLAY_IDENTITY_KEY=<identity= key from the overlay-go boot log>
VITE_MESSAGEBOX_URL=https://messagebox.babbage.systems
```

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

- Ensure wallet identity key matches the overlay's `identity=` key (overlay-go boot log).
- Check `app/.env` has correct `VITE_OVERLAY_IDENTITY_KEY`.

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
equals the overlay's identity key. Everyone else gets the holder wallet. Only
the token authority can mint, redeem, pause, freeze or reissue.

### Transfer Linkage & Operator Oversight

Every FT output submitted to the overlay carries a `revealSpecificKeyLinkage`
proof binding it to a controlling identity key. The overlay verifies the proof
before admission and retains the linkage record permanently — this is what
powers sanctions screening, access-mode enforcement, and the issuer's
**Activity** page (sender/recipient per transaction, derived by walking each
input back to its linkage-proven source output).

### Supply Conservation

Per asset, the overlay only admits transactions where
`outputs == inputs + authorizedIssuance`. Minting balances only because the
issuer's admin-authorized `+amount` is present; redemption is negative
issuance; a `reissue` mints replacement units while evicting the frozen coin
from the overlay's balance view, keeping net supply constant.

### MessageBox Integration

Pending transfers are delivered as MessageBox entries. The recipient's wallet
calls `internalizeAction` to accept, which inserts the output into its basket
and updates the balance.

---

## License

Mandala is part of the BSV Mandala Token stack. Refer to `docs/` for detailed
architecture (`docs/PROJECT-STATE.md`) and operator documentation
(`docs/STABLECOIN-ADMIN.md`).
