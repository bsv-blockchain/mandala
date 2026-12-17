# fuelkeeper

> **Status: parked. Do not deploy.**
>
> - **Not wired in.** Neither overlay calls it: there is no `/draft`,
>   `/consume` or `/settle` client in the overlays or the lib today.
> - **Ported to 1Color, never run against it.** It emits the BRC-162 value
>   script and BRC-207 `p color` fee keys (see "Token format (1Color)"), but
>   nothing exercises it end to end because no overlay or client calls it.
> - **Not published.** Its container image is no longer built or pushed by
>   CI. The `Dockerfile` stays for local builds.
>
> The rest of this file describes the code as it stands.

The Mandala fuel service: it signs fee drafts ("fuel pairs") paid from its
own fuel pool, keeps that pool topped up, tracks every issued fuel output
through the reservation state machine, and credits the fee outputs once the
overlay has admitted the transaction. Design:
[`docs/design/2026-09-22-mandala-token-fee-design.md`](../docs/design/2026-09-22-mandala-token-fee-design.md)
§4, with the P2 implementation notes in §13 (Revision 3).

## What runs in the process

One binary, one replica (see "Single replica" below):

- **Storage server** — an in-process go-wallet-toolbox storage server
  (BRC-103/104) started from the infra yaml at `FK_STORAGE_CONFIG`, listening
  on the yaml's `http.port`.
- **Fuel wallet** — a toolbox wallet for `FK_FUEL_ROOT_KEY` that talks to that
  server over loopback (`FK_STORAGE_URL`), plus a read-only in-process storage
  provider on the same DB for row-level fuel reads. It is the keeper's own
  key, never the token issuer's (see "Keys" below).
- **Pool keeper** — fans reserve funds out into `FUEL_D`-sized fuel outputs in
  the pool basket and keeps the pool between the low- and high-water marks.
- **Draft signer** (`POST /draft`) — verifies the requester's signed request,
  checks the asset's issuer against `FK_ISSUER_IDENTITY_KEY`, applies the
  optional requester allowlist, the deny list and the quotas, reserves `k`
  proven fuel outputs and returns the SIGHASH_SINGLE|ANYONECANPAY fuel-pair
  skeleton. A fuel output is issued at most once: a released draft's fuel is
  never re-drafted. The quotas count requests still being drafted, so they
  hold under a concurrent burst.
- **Reservation API** — `POST /consume` (all-or-nothing at submit time),
  `POST /release` (by `requestId`, or eviction by `{txid, outpoints}`),
  `POST /settle` (internalizes the fee outputs of a tx only after the
  overlay's admission record answers 200 for it, else
  `409 ERR_SETTLE_NOT_ADMITTED`: retryable on a 404 or non-final 400, not
  retryable on an eviction (410), a final 400 or with no overlay configured;
  a failed lookup (401/403, 5xx, transport) is a retryable `503`; a request
  that can never settle is a final `400 ERR_SETTLE_INVALID`),
  `DELETE /deny/{requester}`.
- **Sweeper** (every `FK_SWEEPER_INTERVAL_SECONDS`) — spec §4.7 rules 0–4
  (expired reservations, chain rechecks of released fuel, unsettled consumed
  fuel via the overlay's admission record), the §4.8 alerts, logged at
  Error with an `alert` attribute: `low_water`, `issuer_balance_low`,
  `pool_drain_unexplained`, `spent_external`, `consumedUnsettled`,
  `chain_check_untrusted` (and `settle_invalid` from `/settle`), and pruning
  of request nonces past the replay window. Rule 2 keeps re-checking a
  released row whose draft was signed (the signature stays spendable while
  the fuel is): after each unspent reading the next check waits twice as
  long, from 10 min up to 24 h, until the fuel is spent (deny) or the row
  leaves `released`.
- **Probes** — `GET /health` (pool, reservation and deny-list counts, fuel
  wallet balance, all cached for 10 s; the JSON field keeps its old name
  `issuerBsvSats`) and `GET /livez` (`{"ok":true}`, no I/O).

Every route except `/health` and `/livez` requires the `X-Fuel-Key` header: a
shared secret between the overlay and the keeper, compared in constant time
to `FK_API_KEY`. It is not a bearer token of any identity; treat it like a
password and rotate it on both sides together.

## Keys

The keeper holds only its own fuel key. `FK_FUEL_ROOT_KEY` owns the fuel
pool, signs the fuel inputs, derives the fee keys and holds the fee outputs
`/settle` credits (basket `p color <txid>v0`, one per asset). The token issuer is known only
by its public key, `FK_ISSUER_IDENTITY_KEY`, which `/draft` compares with the
overlay's `issuerIdentityKey`. The keeper refuses to start if
`ISSUER_ROOT_KEY` is set at all, or if the fuel key's identity equals the
issuer identity.

Consequence: the fees are credited to the fuel wallet, not to the issuer. A
fee output is locked to a BRC-207 `p color` key derived from the deriving
wallet's private key and the requester's public key, so crediting the issuer
directly would need the issuer's private key in this process. Moving
collected fees to the issuer is a separate step.

## Residual risk: fuel is a bearer instrument

A fuel input is signed SIGHASH_SINGLE|ANYONECANPAY: it commits to its own
1-sat fee output and nothing else. A requester can spend the fuel in a
transaction with no token inputs, so the fee output is worthless and the
issuer side gets nothing back, and any fresh keypair passes the signed
request check. The overlay registry gate the design assumed was never
built. The keeper cannot close this on its own; it bounds it:

- `FUEL_GLOBAL_DAILY_PAIRS` caps pairs across all requesters per 24 h, so
  the worst case is that many times `FUEL_D` satoshis a day.
- `FUEL_REQUESTER_ALLOWLIST` limits drafts to known requester keys.
- Released fuel spent outside the overlay still gets its requester denied
  (sweeper rule 2), but only with a chain check (`FK_WOC_API_KEY` on `main`
  or `test`), and a fresh key makes the deny moot.

## Token format (1Color)

The keeper uses the BRC-162 1Color token format and the BRC-207 wallet
module rules, the same as `lib/` and `overlay-go/`:

- Asset ids are `<txid>_0`. The script carries the 32-byte txid.
- Fee amounts are uint64. There is no 2^53 cap.
- Each fee output is a 1Color value output (`<id> <amount> OP_2DROP` +
  P2PKH). It locks to the keeper's fuel key (not the issuer's, see Keys)
  under the BRC-207 protocol
  `[2, "p color <assetTag> <hex(prefix)> <hex(suffix)>"]`, keyID `color`,
  counterparty = the requester. The keeper picks a new random prefix and
  suffix (base64 of 16 bytes) for each pair. `POST /draft` returns them in
  each pair (`protocolID`, `keyID`, `derivationPrefix`, `derivationSuffix`),
  with `counterparty` = the fuel identity.
- `POST /settle` puts each fee output in the fuel wallet basket
  `p color <txid>v0`. Its customInstructions are the BRC-207 custody receipt
  `{version, assetId, derivationPrefix, derivationSuffix, senderIdentityKey}`.

The schema replaces `key_id` with `fee_prefix` and `fee_suffix`. A database
created by an older keeper gets the new columns when the keeper starts, but
its old unsettled rows carry no prefix or suffix. Delete any pre-1Color
`fuelkeeper.sqlite` (or drop the tables) before you start.

The overlay on `master` has no `/fuel/*` routes, and no client on `master`
builds a fuel pair. The keeper is not wired into a live flow today.

## Required environment

| Var | Purpose |
| --- | --- |
| `FK_FUEL_ROOT_KEY` | The keeper's own wallet root private key, 32 bytes hex. Must not be the issuer's key. |
| `FK_ISSUER_IDENTITY_KEY` | The token issuer's identity public key, 33-byte compressed hex. |
| `FK_API_KEY` | The `X-Fuel-Key` shared secret; at least 32 characters. |
| `FK_NETWORK` | BSV network: `main`, `test`, `ttn` or `tstn`. The sweeper's chain check only runs on `main` and `test` (see below). |
| `FK_STORAGE_CONFIG` | Path to the infra yaml handed to `infra.NewServer` (see below). |
| `FUEL_ASSET_IDS` | Comma-separated operator allowlist of 1Color token ids `<64 lowercase hex deploy txid>_0`. May be empty (allows nothing). |

## Optional environment (defaults)

| Var | Default |
| --- | --- |
| `FK_STORAGE_URL` | `http://127.0.0.1:8100` |
| `FK_API_PORT` | `8090` (must be in `[1025, 65535]`) |
| `FK_DB_DRIVER` | `sqlite` (`sqlite` or `postgres`) |
| `FK_DB_DSN` | `fuelkeeper.sqlite` (relative: resolves in the working directory, `/data` in the image) |
| `FUEL_D` | `200` (denomination, satoshis) |
| `FUEL_BSV_RATE` | `100` (sat/kb) |
| `FUEL_K_MAX` | `4` |
| `FUEL_N_MAX` | `20` |
| `FUEL_M_MAX` | `10` |
| `FUEL_TTL_SECONDS` | `600` |
| `FUEL_RESERVING_TTL_SECONDS` | `60` |
| `FUEL_MAX_OUTSTANDING` | `2` |
| `FUEL_DAILY_PAIRS` | `20` |
| `FUEL_PAIRS_PER_MIN` | `60` |
| `FUEL_GLOBAL_DAILY_PAIRS` | `2000` (pairs per 24 h across all requesters; reached → `ERR_FUEL_UNAVAILABLE`) |
| `FUEL_REQUESTER_ALLOWLIST` | `""` (comma-separated compressed public keys; empty lets any signed requester draft; an unlisted requester gets `403 ERR_FUEL_DENIED`, not retryable) |
| `FK_OVERLAY_URL` | `""` (unset disables sweeper rule 4 and makes `/settle` refuse every settle) |
| `FK_OVERLAY_ADMIN_TOKEN` | `""`; required when `FK_OVERLAY_URL` is set (boot fails otherwise). Must equal the overlay's `ADMIN_API_TOKEN`: overlay-go refuses `/admin/admission` without it |
| `FK_POOL_BASKET` | `fuel` |
| `FK_RESERVE_BASKET` | `reserve` |
| `FK_POOL_TARGET` | `100` |
| `FK_LOW_WATER_PERCENT` | `60` |
| `FK_HIGH_WATER_PERCENT` | `100` |
| `FK_FANOUT_OUTPUTS_PER_TX` | `20` |
| `FK_FANOUT_MAX_TXS_PER_ROUND` | `5` |
| `FK_KEEPER_INTERVAL_SECONDS` | `30` |
| `FK_SWEEPER_INTERVAL_SECONDS` | `30` |
| `FK_WOC_API_KEY` | `""` (enables the WhatsOnChain `IsUtxo` chain check on `main`/`test`; ignored on `ttn`/`tstn`) |

Without a chain check (no key, or `ttn`/`tstn`, where the toolbox would ask
public testnet and read every fuel output as spent) sweeper rule 2 never acts:
released rows awaiting a recheck stay pending, and nobody is marked
`spent_external` or denied.

## Infra yaml requirements

`FK_STORAGE_CONFIG` must point at an infra yaml where:

- `utxo_management.strategy: throughput`
- the resolved denomination (`utxo_management.throughput.denomination_satoshis`)
  equals `FUEL_D`
- `utxo_management.throughput.pool_basket` equals `FK_POOL_BASKET` (`fuel`)
- `utxo_management.throughput.reserve_basket` equals `FK_RESERVE_BASKET` (`reserve`)
- `utxo_management.throughput.fanout_outputs_per_tx` equals
  `FK_FANOUT_OUTPUTS_PER_TX` (the toolbox default is 100, the keeper's 20)
- `bsv_network` equals `FK_NETWORK`
- `observability.metrics.enabled: false` (the read-only provider would register
  a second set of the same gauges)
- `http.port` equals the port in `FK_STORAGE_URL`

The keeper checks all of these at startup and exits 1 on a mismatch, except
`http.port`, which it only warns about (the wallet then retries for two
minutes and gives up).

## Container

`Dockerfile` builds a CGO binary onto `gcr.io/distroless/base-debian12:nonroot`
and runs it as `nonroot` with working directory `/data`. Mount the persistent
volume at `/data`: the `FK_DB_DSN` default (`fuelkeeper.sqlite`) and any
relative sqlite `connection_string` in the infra yaml resolve there. The
image's user is uid/gid 65532, so the pod spec needs `securityContext.fsGroup: 65532`
(or a pre-chowned volume) for `/data` to be writable. Point
Kubernetes liveness at `/livez` and readiness at `/health`.

## Evicted transactions that mined

`/settle` credits only a tx the overlay admits (200). If the overlay evicted
a tx (`410`) or finally refused it (`400`) after `/consume`, the keeper
released its fuel; should that tx mine anyway, sweeper rule 2 finds the fuel
spent, moves the rows to `spent_external` with a `spent_external` alert
naming the txid, and does not deny the requester. Every `/settle` for that
txid answers `409 ERR_SETTLE_NOT_ADMITTED` (not retryable), so the mined fee
outputs are never credited and the rows stay `spent_external`. That is the
policy: the keeper never settles without an admission. The fee is still
spendable by the fuel wallet; to recover it, internalize the mined tx into
the fuel wallet by hand, as `/settle` would: for each row of the txid, the
output at the index of the input that spends the row's fuel outpoint
(SIGHASH_SINGLE pairs them), as a basket insertion into the asset's `p color <txid>v0` basket
whose custom instructions are the BRC-207 custody receipt (the row's asset id,
`fee_prefix`, `fee_suffix` and requester as sender identity key). There is no
tool for this yet. Leave the rows `spent_external`.

## Single replica

Run exactly one keeper per issuer. Sweeper rule 2's "spent" readings, rule 4's
observations and the pool-drain snapshot live in process memory, the pool
keeper assumes it is the only one fanning out, and the default store is a
SQLite file.

## Storage server exposure

Only the in-process fuel wallet uses the storage server, so it should listen
on loopback only. go-wallet-toolbox (v0.186.3, and still v0.193.0) binds it
to every interface (`:<http.port>`) and offers no bind-address option, so
the keeper cannot restrict it. Until the toolbox gains one, keep the storage
port unreachable from outside the pod (no Service port for it, and a
NetworkPolicy), and keep `FK_API_PORT` reachable only from the overlay pods.
With `request_price: 0`, any BRC-103 identity that reaches the storage port
can register a user and use it as free wallet storage.

overlay-go's writer lease does not cover the keeper: scaling the overlay to
several replicas leaves this at one.

## Test

```
cd fuelkeeper && GOTOOLCHAIN=auto go test ./... -count=1 -race
```
