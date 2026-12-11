# Mandala Stablecoin — Operator Guide

> Covers the issuer-facing admin controls, what each one does, what the overlay
> enforces, and how to verify the audit trail. For the broader architecture see
> `docs/PROJECT-STATE.md`.

_Last updated: 2026-07-07. Branch `master`._

---

## 1. Control model

Every admin action is an on-chain BSV transaction that spends the issuer's
current **admin-auth UTXO** and produces the next one. The locking key of each
auth output is derived from `commitment(canonicalize(actionDetails))`, so a
given output is cryptographically tied to exactly one action and its parameters.
This forms an unbroken, verifiable chain — the **auth chain** — that only the
issuer's wallet can extend.

Derived enforcement state (`AssetAdminState`) is folded from the ordered
admin-action history by the overlay's lookup service and read by the topic
manager. The lookup service is the single writer; the topic manager only reads.
An action takes effect for transfers submitted **after** the admin tx is
admitted and indexed (one-submit enforcement lag — see §7).

**One holder per token.** A token's authority stays with the identity that
deployed it: every authority input and output of a token must be owned by the
same key, and a transaction creates at most one authority output per token.
Another key in `MANDALA_ISSUER_KEYS` cannot act on the token, and the authority
cannot be handed to another key. The KYC registry chain follows the same rule.

**Key rotation is not supported.** There is no action that moves a token's (or
the registry's) authority to a new key. Adding a key to `MANDALA_ISSUER_KEYS`
lets it deploy new tokens; it never gains authority over existing ones.

**If an issuer key is compromised**, this is what is actually possible:
- Removing the key from `MANDALA_ISSUER_KEYS` (and restarting) refuses every
  spend of its authorities (`ERR_UNTRUSTED`) and every new deploy by it. The
  attacker can no longer issue, but nobody can act on that key's tokens or
  registry again: no issue, redeem, pause, freeze, block or reissue.
- The asset state last folded stays in force. Holders keep transferring under
  it; a token paused before the removal stays paused for good.
- If you still control the key, an admin action submitted before the removal
  (for example `pause`) is the last one. The attacker can race it with their own
  action on the same authority; whichever is admitted first wins and the other
  is refused `ERR_INPUT_SPENT`.
- No other trusted key can take over. Replacing a token means deploying a new
  one with a new key and moving holders across off-chain.
- The registry cannot be redeployed while its deploy is admitted. The repair is
  manual: with the overlay stopped, delete the `registryTokenId` document and the
  identity rows in `mandalaRegistry`, then deploy a new registry with a trusted
  key and re-admit the members.

---

## 2. Admin controls

### pause / unpause

**What it does.** Toggles a global pause flag for the asset. While paused, all
peer-to-peer transfers of that asset are rejected by the overlay. The issuer's
own admin actions (unfreeze, reissue, unpause) are not blocked.

**What the overlay enforces (Gate 2).** For each admitted tx: if
`state.isPaused` and the tx is a peer transfer (no verified admin output for
this asset), reject.

**Use case.** Emergency suspension during an incident; regulatory halt.

---

### blockIdentity / unblockIdentity

**What it does.** Adds or removes an identity key from the `blockedIdentities`
denylist. Effective only when `accessMode` is `'denylist'` (the default).

**What the overlay enforces (Gate 3, denylist mode).** For peer transfers,
collect the identity keys of FT input senders (from input linkage) and FT output
recipients. Reject if any key is in `blockedIdentities`. The issuer's own
identity key is always authorized. Admin actions (issue/recover/reissue) are
exempt — the issuer can still reissue a frozen coin to a blocked rightful owner.

**Denylist mode alone is advisory.** The identity keys come from each output's
key linkage, and the counterparty there is **declared by the sender, not
proven**: the overlay checks only that the sender knows a linkage L with
C + L·G = output key (the SDK reveals specific linkage with ProofType 0). A
sender can declare an unlisted C′ = K − L·G for a key K the blocked holder
controls, so the holder still receives, and can later spend under C′. To make
the block hold, run allowlist mode, or keep KYC membership on (an active
`tm_mandala_kyc` registry; membership then refuses any declared identity the
registry has not admitted). The same applies to the sanctions list (§5).

---

### allowIdentity / unallowIdentity

**What it does.** Adds or removes an identity key from the `allowedIdentities`
allowlist. Effective only when `accessMode` is `'allowlist'`.

**What the overlay enforces (Gate 3, allowlist mode).** For peer transfers,
reject if any party (sender or recipient) is not in `allowedIdentities`. The
issuer's identity key is always authorized. Admin actions are exempt.

**Footgun guard.** Switching to allowlist mode with an empty `allowedIdentities`
list locks out all non-issuer peer transfers. The `RegulatoryControls` UI
requires at least one allowed identity before switching modes.

---

### setAccessMode

**What it does.** Sets `accessMode` to `'denylist'` or `'allowlist'`, selecting
which list the overlay enforces for peer transfers.

**Default.** `'denylist'` (open transfers, only explicitly blocked identities
are rejected). Switching to `'allowlist'` inverts the model to closed-loop.

**For enforceable controls** run `'allowlist'` mode, or keep the KYC registry
active so membership applies. Allowlist mode and membership both require every
declared counterparty to be an identity the issuer admitted, and a coin
declared to an admitted identity is spendable only with that identity's key. A
denylist without KYC membership is advisory (see blockIdentity above).

---

### freezeOutput / unfreezeOutput

**What it does.** Adds or removes a specific FT outpoint (by `txid.outputIndex`)
from `frozenOutpoints`. The stored record includes the outpoint, the FT amount
at the time of freezing, and the owner's identity key.

**What the overlay enforces (Gate 1 — universal, no exemptions).** Any tx that
spends a frozen outpoint as an input is rejected — **for all tx types**, including
issuer `recover` and `redeem`. This is intentional: the only valid resolutions
for a frozen coin are `unfreezeOutput` (restore normal access) or `reissue`
(evict the frozen coin and mint a replacement). Attempting to spend a frozen coin
via recover/redeem is blocked. A `freezeOutput` of an outpoint a reissue already
evicted is refused (`ERR_SHAPE`, not persisted), so a reissued coin cannot be
frozen and reissued a second time.

**Holder experience.** The holder's `AssetAccount` view shows an alert banner
("$X.XX of your balance has been frozen") computed by intersecting their wallet
outputs with `state.frozenOutpoints`.

---

### reissue

**What it does.** Targets an already-frozen outpoint; evicts it (making it
permanently unspendable via this overlay) and mints an equal-amount FT output to
the specified recipient identity key. Sends the minted tokens to the recipient
via the message box.

**What the overlay enforces.** Three guards in addition to the base gates and
the rule that an outpoint is reissued at most once (a target already in
`evictedOutpoints` is refused): (a) `details.outpoint` must be in `frozenOutpoints`; (b) `details.amount` must
equal the stored `FrozenRef.amount` (recorded at freeze time); (c) the reissue tx
must have zero FT inputs of this asset (`in == 0`), preventing inflation via
minting on top of moved inputs. The `+amount` authorized issuance satisfies the
standard conservation check (`out == in + authorized`).

**Optional `bankRef`.** An issue can carry `actionDetails.bankRef`, 32 bytes
committed into the auth key derivation and shown in the audit log. The console
never commits the banking reference itself (e.g. `BR-1042`): it commits
`bankRefDigest`, an HMAC-SHA256 of the reference under the issuer's wallet key
(protocol `[2, 'mandala bank reference']`, keyID = the asset id). A bare hash
of a short reference could be brute-forced by anyone who reads the chain; the
HMAC can only be recomputed by the issuer's wallet, so an auditor matches a
bank record by asking the issuer to recompute its digest.

**Off-chain-only conservation note.** A reissue increases the on-chain FT token
count by `amount`. Net supply is unchanged **only in the overlay's derived
balance view**, where the evicted outpoint is excluded as a query-time filter.
This is not an on-chain invariant. A different overlay that admitted the evicted
coin's spend would double-count. This trade-off is accepted by design — do not
remove the Gate 1 eviction check or the evicted-outpoint filter, as doing so
would reintroduce inflation.

---

## 3. One-submit enforcement lag

Admin actions take effect for transfers submitted **after** the admin tx has been
both admitted (Phase 1 of `@bsv/overlay`'s Engine) **and** indexed by the lookup
service (Phase 3). Because Phase 1 runs before Phase 3 in every submit cycle:

- An admin action admitted in submit *N* gates transfers from submit *N+1* onward.
- Submit *N* itself is not subject to the new control (the state hasn't been
  folded yet).

In practice this lag is sub-second (the next submit after the admin tx). It is
well ahead of block confirmation (minutes) but operators should not expect the
same submit to be blocked.

---

## 4. Frozen-coin resolution paths

Once an outpoint is frozen, the valid resolutions are:

| Resolution | Steps | Effect |
|---|---|---|
| **Unfreeze** | Submit `unfreezeOutput` for that outpoint | Removes from `frozenOutpoints`; the coin can be spent normally again. |
| **Reissue** | Submit `reissue` naming the frozen outpoint + recipient + amount | Evicts the frozen outpoint; mints equal amount to recipient. Net supply unchanged in overlay view. |

**Blocked paths:** `recover` and `redeem` of a frozen coin are **rejected by
Gate 1** (they would spend the frozen input). Do not attempt them; use reissue
instead.

---

## 5. Sanctions screening

Separate from access-mode controls. `ScreeningProvider.isSanctioned` is called
for **every** identity key the tx touches, including admin-action parties. No
issuer override exists for sanctions: you cannot reissue or recover to a
sanctioned key. Access-mode screening (§2 gate 3) is a distinct check that
applies only to peer transfers and exempts admin actions. Do not conflate the two.

The overlay reads the list from `SANCTIONS_LIST_FILE`: a JSON array of
compressed identity keys (`[]` lists nobody; keys are lowercased and repeats
collapse, but any entry that is not a valid compressed key fails the file).
Screening runs on token and registry submits (`tm_color_*`, `tm_mandala`);
`tm_mandala_kyc` submits are not screened, since admitting or revoking an
identity moves no value.

Replace the file by atomic rename (write a temp file in the same directory,
then rename it over the list); the overlay picks up the change on the next
submit, no restart. In a container, mount the directory that holds the list:
a single-file bind mount pins the old inode and never sees the rename. In
Kubernetes use a ConfigMap or Secret volume without `subPath`; the change
lands after the kubelet sync delay (up to a minute or two).

It fails closed: while the file is missing or malformed, every token or
registry submit that reaches the sanctions screen answers 503
`ERR_UNAVAILABLE` (retryable), never "not sanctioned". Refusals from earlier
checks keep their own codes, and a replay of an already-applied transaction
still answers 200. The overlay logs each change of the list's state once (the
key count, or the cause), and `/health/ready` reports `mandala-sanctions-list`
as degraded until the file is fixed. `NETWORK=main` refuses to boot without
the file unless `SANCTIONS_DISABLED=true` is set explicitly. The screen sees the identity each
output declares (see §2 on declared counterparties), so a listed holder can
still be paid under a fresh identity unless KYC membership or allowlist mode is
on.

---

## 6. Audit log and proof verification

`GET /admin/admin-history/:assetId` returns the full `AdminHistoryRow[]`
ordered by `(height, offset, admitSeq)` — used for CSV export. The audit log
UI reads `GET /admin/admin-history-page/:assetId?limit=&offset=` (newest-first
pages) and renders through a virtualized infinite-scroll list, so histories of
thousands of actions stay responsive. Each row carries:

```
txid, outputIndex, priorOutpoint, kind, assetId, [action-specific fields],
height, offset
```

The app's `exportAdminHistoryCsv` serialises the following columns per row:

| Column | Content |
|---|---|
| `txid` | Transaction ID |
| `outputIndex` | Output index of the admin auth output in the tx |
| `priorOutpoint` | The auth UTXO this action spent |
| `kind` | Action kind |
| `canonicalDetailsJson` | `MandalaAdmin.canonicalize(actionDetails)` — the exact JSON used to derive the key |
| `commitment` | `MandalaAdmin.commitment(actionDetails)` = sha256 of `canonicalDetailsJson` — this is the `keyID` |
| `height` | Block height (or `Number.MAX_SAFE_INTEGER` if unconfirmed) |
| `offset` | In-block merkle leaf offset |
| `description` | Human-readable description |

### Verification recipe

To independently verify an audit-log row:

1. **Re-derive the expected admin pubKeyHash.**
   - Take `canonicalDetailsJson` from the CSV row.
   - Compute `sha256(canonicalDetailsJson)` — this must equal `commitment`.
   - Use `commitment` as `keyID` and call `getPublicKey({ protocolID: [2, 'mandala admin'], keyID: commitment, counterparty: <issuer identity key> })` on the issuer's wallet (the wallet whose identity key is in the overlay's `MANDALA_ISSUER_KEYS`; lib `lockIssuerToken` passes the issuer's own identity key as counterparty, which derives the same key as `'self'`). Hash the result with `hash160` → `expectedPubKeyHash`. The overlay's key plays no part: it only verifies the linkage the issuer reveals and signs the admission.
   - Fetch the tx by `txid` and decode `outputs[outputIndex]` as a `MandalaAdmin` script. Compare its `pubKeyHash` against `expectedPubKeyHash`. A match proves this output was produced by the issuer key for exactly these action parameters.

2. **Verify the auth-chain order.**
   - Follow `priorOutpoint` from row to row. Each row's admin output (`txid.outputIndex`) should equal the next row's `priorOutpoint`. Gaps indicate a missing row; forks indicate a branch (should not occur under normal operation).

3. **SPV-verify each txid.**
   - Each txid can be verified against its block header using the `height` and `offset` columns and a BSV SPV library (e.g. `Transaction.verify(new WhatsOnChain('main'))`).

4. **Reissue cross-check.**
   - For a `reissue` row, confirm that the `outpoint` field (the frozen outpoint) appears as a `freezeOutput` in an earlier row, and that the `amount` fields match.

---

## 7. Banking reconciliation

`BankingMock` (front-end only; the simulated feed persists per-asset in
localStorage and starts empty — the operator adds incoming/outgoing transfers
explicitly) tracks:

- **Bank balance** = sum of simulated incoming transfers − outgoing transfers.
- **Net circulating supply** = total `issued` base units − total `redeemed` base
  units, fetched pre-aggregated from `GET /admin/admin-summary/:assetId`.
  `reissue` is net-zero in the overlay view (evicted coin is excluded from
  the supply sum), so it does not appear as drift.

A redemption reduces `netSupply` without reducing `bankBalance` (the bank leg of
a redemption — the return of fiat to the holder — is modeled as a withdrawal and
must be accounted for in the bank-balance sum). The reconciliation view flags
genuine drift only when these two figures diverge after correct accounting.
The feed is demo data, not a bank connection: the view never tells the
operator to issue or redeem tokens to match it.

---

## 8. Operator oversight — the Activity feed

`GET /admin/activity?assetId=&limit=&before=` (surfaced as the issuer
console's **Activity** page) lists every transaction the overlay has admitted
for an asset, with counterparties resolved from the key-linkage proofs
(`revealSpecificKeyLinkage`) each output carried at submission. The overlay
retains these linkage records permanently, so the feed covers spent outputs
too.

Each entry is a semantic summary derived by token conservation — outputs are a
technical detail (one is usually change back to the sender):

| kind | meaning | amount shown |
|---|---|---|
| `issue` | no FT inputs — minted supply | total minted to the recipient |
| `transfer` | outputs to someone besides the sender | units received by the counterparty (change excluded) |
| `self` | all outputs back to the sender, conserved | 0 (a self-transfer moves nothing) |
| `redeem` | all outputs back to the sender, inputs > outputs | units burned |

The sender is identified by walking each input back to its source outpoint in
the linkage store. Every row carries the proof metadata (`keyID`,
`counterparty`, `proofType` per output) as evidence of what the operator can
see. The endpoint is cursor-paginated (limit clamped 1–500; the `before`
cursor is inclusive so a tx group straddling a page boundary is re-served
complete — clients dedupe by txid) and the UI virtualizes rows, so thousands
of transactions scroll smoothly.

This page intentionally demonstrates the transparency trade-off of the
overlay model: the operator holds identity-linkage evidence for every
admitted movement of the asset.

---

## 9. Quick-reference: action → overlay effect

| kind | `isPaused` | `blockedIdentities` | `allowedIdentities` | `frozenOutpoints` | `evictedOutpoints` | `accessMode` |
|---|---|---|---|---|---|---|
| `pause` | → `true` | — | — | — | — | — |
| `unpause` | → `false` | — | — | — | — | — |
| `blockIdentity` | — | add key | — | — | — | — |
| `unblockIdentity` | — | remove key | — | — | — | — |
| `allowIdentity` | — | — | add key | — | — | — |
| `unallowIdentity` | — | — | remove key | — | — | — |
| `setAccessMode` | — | — | — | — | — | → `mode` |
| `freezeOutput` | — | — | — | add `{outpoint,amount,owner}` | — | — |
| `unfreezeOutput` | — | — | — | remove outpoint | — | — |
| `reissue` | — | — | — | remove outpoint | add outpoint | — |
