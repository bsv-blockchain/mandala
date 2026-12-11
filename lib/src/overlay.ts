import { Beef, Utils, WalletInterface } from '@bsv/sdk'
import {
  OVERLAY_URL, OVERLAY_URL_UNSET, OVERLAY_IDENTITY_KEY, OVERLAY_IDENTITY_KEY_UNSET, REGISTRY_TOPIC, TOPIC
} from './constants.js'
import { verifyAdmission } from './admission.js'
import { type Attestation, attestationFromSteak, verifyAttestation } from './attestation.js'
import { isColorTopic } from './naming.js'
import { journalGet, journalPut, journalRemove, type JournalEntry } from './txJournal.js'

/**
 * The verified primary STEAK entry of a submit (contract gap G8: C§8.1 types
 * the result as the raw STEAK; the lib keeps the verified primary). Every
 * per-topic entry was verified before this resolves.
 */
export interface OverlayAdmitResult {
  /** The primary topic: the first `tm_color_*` submitted, else the first topic. */
  topic?: string
  /**
   * The primary topic's own admitted output indexes: exactly the set its
   * attestation (or, on `tm_mandala`, its σI v3) commits to. Never trust an
   * admission for an output that is not in here.
   */
  outputsToAdmit: number[]
  /** The primary topic's signature: attested v1 on `tm_color_*`, σI v3 on `tm_mandala`, none on KYC. */
  admissionSignature?: string
  admissionIdentityKey?: string
  /** The verified BRC-207 attestation; set iff the primary topic is a color topic (C§3). */
  attestation?: Attestation
}

/**
 * The overlay's acceptance proof, threaded out of every pipeline that commits
 * a transaction (A12). Three fields travel together because σ_I is meaningless
 * without the set it signed over and the key that signed it.
 */
export interface AdmissionReceipt {
  /** Topic the signature was taken for (`tm_color_<assetId>` or `tm_mandala`). */
  topic?: string
  admissionSignature?: string
  admissionIdentityKey?: string
  outputsToAdmit?: number[]
}

/** Narrow an OverlayAdmitResult to the receipt fields a pipeline returns. */
export function admissionReceipt (r: OverlayAdmitResult): AdmissionReceipt {
  return {
    ...(r.topic != null ? { topic: r.topic } : {}),
    admissionSignature: r.admissionSignature,
    admissionIdentityKey: r.admissionIdentityKey,
    outputsToAdmit: r.outputsToAdmit
  }
}

// ---------------------------------------------------------------------------
// Structured refusals — wire contract v2 §2 (FIX D)
// ---------------------------------------------------------------------------

/**
 * The overlay's verdict codes. Only the topic manager's own `reject(...)` may
 * produce a 4xx/409 code; everything else (SPV, storage, broadcast, sanctions
 * provider, unknown internal error) is ERR_UNAVAILABLE.
 */
export type OverlayErrorCode =
  | 'ERR_CONSERVATION' | 'ERR_LINKAGE' | 'ERR_SHAPE' | 'ERR_SATOSHIS' | 'ERR_INPUT_SPENT'
  | 'ERR_PAUSED' | 'ERR_FROZEN' | 'ERR_SANCTIONED' | 'ERR_ACCESS' | 'ERR_MEMBERSHIP'
  | 'ERR_EVICTED' | 'ERR_UNAVAILABLE'
  // Client-side, never sent by a server: an "admitted" answer whose σ_I is
  // missing (ERR_NO_ADMISSION) or does not verify under the configured overlay
  // identity key (ERR_BAD_ADMISSION). Retryable — the operator may simply have
  // rotated or misconfigured a key — but NEVER an admission.
  | 'ERR_NO_ADMISSION' | 'ERR_BAD_ADMISSION'

/**
 * Whether the same bytes may be re-submitted later and succeed. The table is
 * the wire contract's, not the server's: a server that mislabels a liftable
 * policy refusal as permanent must not be able to strand a payment, and one
 * that mislabels a permanent refusal as retryable must not make a wallet spin.
 * An unrecognised code falls back to whatever the body claimed. Whatever the
 * code says, an HTTP 503 or 429 is a transient condition of the edge (busy,
 * rate-limited, unavailable), never a verdict on the bytes — see
 * `isTransientStatus`.
 */
const RETRYABLE_BY_CODE: Record<string, boolean> = {
  ERR_CONSERVATION: false,
  ERR_LINKAGE: false,
  ERR_SHAPE: false,
  ERR_SATOSHIS: false,
  ERR_INPUT_SPENT: false,
  ERR_EVICTED: false,
  ERR_PAUSED: true,
  ERR_FROZEN: true,
  ERR_SANCTIONED: true,
  ERR_ACCESS: true,
  ERR_MEMBERSHIP: true,
  ERR_UNAVAILABLE: true,
  ERR_NO_ADMISSION: true,
  ERR_BAD_ADMISSION: true,
  // An edge refusal (concurrency cap / saturation), not a manager verdict: the
  // server maps it to 503 ERR_UNAVAILABLE, but a proxy or an older overlay may
  // still surface the raw code, and it must never be read as final.
  ERR_SERVER_BUSY: true
}

/**
 * 503 and 429 are transient by definition: the same bytes may succeed once the
 * overlay (or a proxy in front of it) has capacity again. Treating one as final
 * would persist a refusal client-side and strand a payment that was never
 * actually judged.
 */
function isTransientStatus (httpStatus: number | undefined): boolean {
  return httpStatus === 503 || httpStatus === 429
}

/**
 * Codes that never prove the overlay applied nothing: ERR_UNAVAILABLE covers
 * storage and broadcast faults that may follow a fold, and the two client-side
 * codes are raised on a 200 STEAK that ADMITTED outputs (the overlay folded and
 * broadcast the tx; only its signature is missing or unverifiable).
 */
const AMBIGUOUS_CODES = new Set(['ERR_UNAVAILABLE', 'ERR_NO_ADMISSION', 'ERR_BAD_ADMISSION'])

/**
 * What a refusal proves about the overlay's state:
 * - `'refused'`: a typed `{status:'error', code}` verdict with a 4xx status.
 *   Only the topic manager's own reject produces one (wire contract), so the
 *   overlay folded nothing and broadcast nothing.
 * - `'unknown'`: everything else. A transport fault (the request may have
 *   arrived), a 5xx, an untyped body, an unparseable 200, or a 200 that
 *   admitted outputs without a verifying signature. The overlay MAY have
 *   applied (and broadcast) these bytes, so the action must never be aborted
 *   on it and nobody may be told "nothing was committed".
 */
export type OverlayRefusalOutcome = 'refused' | 'unknown'

function refusalOutcome (code: string, httpStatus: number | undefined): OverlayRefusalOutcome {
  return httpStatus != null && httpStatus >= 400 && httpStatus < 500 && !AMBIGUOUS_CODES.has(code) ? 'refused' : 'unknown'
}

/**
 * A structured refusal from `POST /submit` (wire contract §2).
 *
 * `retryable` is the only field callers should branch on for liveness: a
 * retryable refusal means the overlay's condition (pause, freeze, screening,
 * membership, or plain unavailability) can lift and the SAME transaction may
 * be submitted again — so its inputs must stay held. A non-retryable one is a
 * final verdict for these bytes, persisted server-side and served identically
 * to every later submitter of the same txid ("verdict wins").
 */
export class OverlayRefusedError extends Error {
  readonly code: string
  readonly retryable: boolean
  /** For ERR_INPUT_SPENT: the competing, still-admitted transaction. */
  readonly spendTxid?: string
  /** 0 when the request never produced a response (network fault). */
  readonly httpStatus: number
  /**
   * Whether this refusal PROVES the overlay applied nothing (`'refused'`) or
   * leaves it open (`'unknown'`); see `OverlayRefusalOutcome`. Branch on this,
   * not on `retryable`, before releasing an action or telling a user that
   * nothing happened.
   */
  readonly outcome: OverlayRefusalOutcome
  /**
   * True when the overlay answered with the contract's typed
   * `{status:'error', code}` body: the overlay was reached and judged, so the
   * receive path must never treat it as a transport failure (S12), whatever
   * the code or status.
   */
  readonly typed: boolean

  constructor (p: { code: string, description?: string, retryable?: boolean, spendTxid?: string, httpStatus?: number, outcome?: OverlayRefusalOutcome, typed?: boolean }) {
    super(p.description != null && p.description !== '' ? `overlay refused (${p.code}): ${p.description}` : `overlay refused (${p.code})`)
    this.name = 'OverlayRefusedError'
    this.code = p.code
    this.retryable = (RETRYABLE_BY_CODE[p.code] ?? p.retryable === true) || isTransientStatus(p.httpStatus)
    this.spendTxid = p.spendTxid
    this.httpStatus = p.httpStatus ?? 0
    // An explicit 'unknown' always wins; 'refused' must also satisfy the rule.
    const derived = refusalOutcome(p.code, this.httpStatus)
    this.outcome = p.outcome === 'unknown' ? 'unknown' : derived
    this.typed = p.typed === true
  }
}

/** True when `e` is a refusal that leaves open whether the overlay applied the bytes. */
export function isOutcomeUnknown (e: unknown): boolean {
  return e instanceof OverlayRefusedError && e.outcome === 'unknown'
}

/**
 * True when re-running the operation could pay twice: the overlay may have
 * applied the tx (an unknown-outcome refusal) or it is known committed
 * (ReceiptUnavailableError, or any error carrying `committed === true`).
 * The one check callers use to decide an intent/action must be kept, never
 * dropped or re-run. isOutcomeUnknown stays the narrower refusal-only check.
 */
export function mayHaveCommitted (e: unknown): boolean {
  if (isOutcomeUnknown(e)) return true
  return typeof e === 'object' && e !== null && (e as { committed?: unknown }).committed === true
}

/**
 * Map an HTTP status + raw body to a refusal. Only a body that actually
 * carries the contract's `{status:'error', code}` shape is trusted for its
 * code; a non-JSON body, an empty body, or an unexpected shape is
 * ERR_UNAVAILABLE/retryable — "not a manager verdict" is the contract's own
 * catch-all, and it is the direction that keeps a payment alive.
 */
export function overlayErrorFromResponse (httpStatus: number, body: string | null | undefined): OverlayRefusedError {
  let parsed: any
  try {
    parsed = body == null || body === '' ? undefined : JSON.parse(body)
  } catch {
    parsed = undefined
  }
  if (parsed?.status === 'error' && typeof parsed.code === 'string' && parsed.code !== '') {
    return new OverlayRefusedError({
      code: parsed.code,
      description: typeof parsed.description === 'string' ? parsed.description : undefined,
      retryable: parsed.retryable === true,
      spendTxid: typeof parsed.spendTxid === 'string' ? parsed.spendTxid : undefined,
      httpStatus,
      typed: true
    })
  }
  return new OverlayRefusedError({
    code: 'ERR_UNAVAILABLE',
    description: `overlay returned ${httpStatus} with no structured error body`,
    retryable: true,
    httpStatus,
    // No typed verdict: a proxy, a crash mid-request, anything. Not proof.
    outcome: 'unknown'
  })
}

/** Anything thrown below the facilitator that is not already a structured refusal. */
function asRefusal (e: unknown): OverlayRefusedError {
  if (e instanceof OverlayRefusedError) return e
  return new OverlayRefusedError({
    code: 'ERR_UNAVAILABLE',
    description: String((e as any)?.message ?? e),
    retryable: true,
    httpStatus: 0
  })
}

// ---------------------------------------------------------------------------
// Submission
// ---------------------------------------------------------------------------

interface OverlayBroadcastFacilitator {
  send: (url: string, taggedBEEF: { beef: number[], topics: string[], offChainValues?: number[] }) => Promise<Record<string, any>>
}

/** The slice of `Response` the facilitator needs (keeps it mockable + RN-safe). */
export interface OverlayFetchResponse {
  ok: boolean
  status: number
  text: () => Promise<string>
}
export type OverlayFetch = (url: string, init: any) => Promise<OverlayFetchResponse>

/**
 * The default `POST /submit` facilitator.
 *
 * Wire-identical to @bsv/sdk's `HTTPSOverlayBroadcastFacilitator` (same path,
 * headers and varint-framed off-chain-values body) but it READS the error
 * body: the SDK's facilitator throws a bare `Error('Failed to facilitate
 * broadcast')` for every non-2xx, which discards exactly the structured
 * verdict FIX D depends on. Uses `fetch` only — no Node built-ins.
 */
export function createOverlayFacilitator (fetchImpl?: OverlayFetch): OverlayBroadcastFacilitator {
  const doFetch: OverlayFetch = fetchImpl ?? ((url, init) => (globalThis as any).fetch(url, init))
  return {
    async send (url, taggedBEEF) {
      const headers: Record<string, string> = {
        'Content-Type': 'application/octet-stream',
        'X-Topics': JSON.stringify(taggedBEEF.topics)
      }
      let body: Uint8Array
      // C§6: the header and the varint framing iff there ARE off-chain values;
      // an empty list is the bare BEEF, exactly as the overlay reads it.
      if (Array.isArray(taggedBEEF.offChainValues) && taggedBEEF.offChainValues.length > 0) {
        headers['x-includes-off-chain-values'] = 'true'
        const w = new Utils.Writer()
        w.writeVarIntNum(taggedBEEF.beef.length)
        w.write(taggedBEEF.beef)
        w.write(taggedBEEF.offChainValues)
        body = new Uint8Array(w.toArray())
      } else {
        body = new Uint8Array(taggedBEEF.beef)
      }

      let response: OverlayFetchResponse
      try {
        response = await doFetch(`${url}/submit`, { method: 'POST', headers, body })
      } catch (e) {
        // Network fault — never a verdict, always retryable.
        throw asRefusal(e)
      }
      let text = ''
      try {
        text = await response.text()
      } catch { /* treat an unreadable body as no body */ }
      if (!response.ok) throw overlayErrorFromResponse(response.status, text)
      try {
        return JSON.parse(text)
      } catch (e) {
        throw new OverlayRefusedError({
          code: 'ERR_UNAVAILABLE',
          description: `overlay returned ${response.status} with an unparseable STEAK body`,
          retryable: true,
          httpStatus: response.status
        })
      }
    }
  }
}

/** The topic families a Mandala submit may name (C§0); anything else is refused before sending. */
function isSubmitTopic (t: unknown): t is string {
  return typeof t === 'string' && (isColorTopic(t) || t === TOPIC || t === REGISTRY_TOPIC)
}

/**
 * POST the BEEF to the overlay and verify every per-topic STEAK entry before
 * resolving (C§3, C§6).
 *
 * Fails closed (S5): with no effective signer (`expectedSigner`, default the
 * configured overlay identity key) it throws `OVERLAY_IDENTITY_KEY_UNSET`
 * before `facilitator.send`, so nothing is sent that could not be verified.
 * Topics are exactly `tm_color_<assetId>`, `tm_mandala` and `tm_mandala_kyc`;
 * a legacy `tm_<txid>` or any other name is a `TypeError` before sending.
 *
 * Per topic:
 * - `tm_color_<assetId>`: must admit ≥ 1 output and carry the attested v1
 *   statement by exactly the expected signer (missing ⇒ `ERR_NO_ADMISSION`,
 *   anything unverifiable ⇒ `ERR_BAD_ADMISSION`, both retryable);
 * - `tm_mandala`: must admit ≥ 1 output and carry σI v3 by the bare key;
 * - `tm_mandala_kyc`: unsigned; must admit only when it is the sole topic.
 */
export async function submitToOverlay (
  beef: number[],
  offChainValues?: number[],
  facilitator: OverlayBroadcastFacilitator = createOverlayFacilitator(),
  /** Required: `[colorTopic(assetId)]`, `[TOPIC, colorTopic(`${txid}_0`)]` or `[REGISTRY_TOPIC]`. */
  topics: string[] = [],
  /** The overlay key every signature must verify under; default the configured OVERLAY_IDENTITY_KEY. */
  expectedSigner?: string
): Promise<OverlayAdmitResult> {
  if (!Array.isArray(topics) || topics.length === 0) throw new Error('submitToOverlay: topics are required (colorTopic(assetId))')
  for (const t of topics) {
    if (!isSubmitTopic(t)) {
      throw new TypeError(`submitToOverlay: refusing topic ${JSON.stringify(t)} (expected tm_color_<assetId>, ${TOPIC} or ${REGISTRY_TOPIC})`)
    }
  }
  // Fail loudly: without configureMandala this would POST to a relative /submit.
  if (OVERLAY_URL === '') throw new Error(OVERLAY_URL_UNSET)
  // S5: an answer that cannot be verified is never asked for.
  const signer = expectedSigner ?? OVERLAY_IDENTITY_KEY
  if (typeof signer !== 'string' || signer === '') throw new Error(OVERLAY_IDENTITY_KEY_UNSET)
  const taggedBEEF = { beef, topics, offChainValues }
  let steak: Record<string, any>
  try {
    steak = await facilitator.send(OVERLAY_URL, taggedBEEF)
  } catch (e) {
    // Every transport/HTTP failure reaches the caller as a structured verdict,
    // so a retryable fault is never mistaken for a permanent refusal (FIX D).
    throw asRefusal(e)
  }
  if (steak == null || typeof steak !== 'object') steak = {}
  const entryOf = (t: string): any => Object.prototype.hasOwnProperty.call(steak, t) ? steak[t] : undefined
  const admittedOf = (t: string): number[] => {
    const o = entryOf(t)?.outputsToAdmit
    return Array.isArray(o) ? o : []
  }
  // Every signed topic must admit: a tx that one topic refused is not
  // admitted (the overlay applies per topic). KYC only needs to admit when it
  // is the sole topic.
  for (const t of topics) {
    if ((t !== REGISTRY_TOPIC || topics.length === 1) && admittedOf(t).length === 0) {
      throw new Error(`overlay rejected the transaction on ${t}`)
    }
  }
  // Verify EVERY signed topic, not only the primary. The txid is read from the
  // submitted bytes, never from the answer, and only when a signature needs it.
  let txid: string | undefined
  const attestations = new Map<string, Attestation>()
  for (const t of topics) {
    if (t === REGISTRY_TOPIC) continue
    txid ??= submittedTxid(beef)
    const a = requireVerifiedAdmission(txid, t, entryOf(t), steak, signer)
    if (a != null) attestations.set(t, a)
  }
  const primary = topics.find(t => isColorTopic(t)) ?? topics[0]
  const entry = entryOf(primary) ?? {}
  const attestation = attestations.get(primary)
  return {
    topic: primary,
    outputsToAdmit: admittedOf(primary),
    ...(typeof entry.admissionSignature === 'string' ? { admissionSignature: entry.admissionSignature } : {}),
    ...(typeof entry.admissionIdentityKey === 'string' ? { admissionIdentityKey: entry.admissionIdentityKey } : {}),
    ...(attestation != null ? { attestation } : {})
  }
}

/** The submitted transaction's id (AtomicBEEF subject, else the last tx). */
function submittedTxid (beef: number[]): string {
  try {
    const parsed = Beef.fromBinary(beef)
    const txid = parsed.atomicTxid ?? parsed.txs[parsed.txs.length - 1].txid
    if (typeof txid !== 'string' || !/^[0-9a-f]{64}$/.test(txid)) throw new Error('no txid')
    return txid
  } catch {
    throw new OverlayRefusedError({ code: 'ERR_BAD_ADMISSION', description: 'could not read the submitted txid', httpStatus: 200 })
  }
}

/**
 * An admitted set is not an admission. Only the overlay operator's signature
 * over (topic, txid, outputsToAdmit), verifying under the expected overlay
 * identity key, proves the operator folded this transaction into its state:
 * an answer without one could come from a misconfigured node, a stale
 * deployment or a man in the middle, and a wallet that broadcast on it would
 * put an unadmitted transaction on chain (2026-09-15 review). So an unsigned
 * or unverifiable "admitted" answer is a retryable refusal, never a success.
 *
 * The scheme is fixed by the topic and never falls back (C§3): attested v1
 * (BRC-42 child, exact lowercase signer, canonical outputs) on
 * `tm_color_<assetId>`, σI v3 (bare key) on `tm_mandala`. Returns the
 * verified attestation for a color topic.
 */
function requireVerifiedAdmission (
  txid: string,
  topic: string,
  entry: any,
  steak: Record<string, any>,
  expectedSigner: string
): Attestation | undefined {
  const sig = entry?.admissionSignature
  const signer = entry?.admissionIdentityKey
  if (typeof sig !== 'string' || sig === '' || typeof signer !== 'string' || signer === '') {
    throw new OverlayRefusedError({
      code: 'ERR_NO_ADMISSION',
      description: `the overlay admitted outputs on ${topic} but returned no admission signature`,
      httpStatus: 200
    })
  }
  const bad = (): OverlayRefusedError => new OverlayRefusedError({
    code: 'ERR_BAD_ADMISSION',
    description: `the admission signature on ${topic} does not verify under the expected overlay identity key`,
    httpStatus: 200
  })
  if (isColorTopic(topic)) {
    const assetId = topic.slice('tm_color_'.length)
    // Configuration may spell the key in any case; the wire signer must be
    // exactly lowercase (verifyAttestation compares exactly).
    const a = attestationFromSteak(txid, assetId, steak)
    if (a == null || !verifyAttestation(a, assetId, expectedSigner.toLowerCase())) throw bad()
    return a
  }
  // tm_mandala: σI v3 by the bare overlay key.
  const ok =
    signer.toLowerCase() === expectedSigner.toLowerCase() &&
    verifyAdmission({ topic, txid, outputsToAdmit: entry.outputsToAdmit, signature: sig, signerKey: signer })
  if (!ok) throw bad()
  return undefined
}

/**
 * Does a `createAction({ sendWith })` result PROVE the wallet posted the tx?
 *
 * A resolved promise does not (2026-09-15): a wallet whose storage deliberately
 * holds token requests for its own settlement drain returns a hold-shaped
 * result rather than throwing, and reading that as "broadcast" cleared the
 * 'accepted' journal entry while nothing had been sent. The BRC-100 contract
 * says the only evidence is a `sendWithResults` row for THIS txid whose status
 * is 'unproven' (posted, not yet proven) or 'sending' (posted, in flight);
 * 'failed', an unknown status, a missing row, a missing array, and any
 * differently-shaped result all mean "not posted, keep the entry".
 */
export function sendWithPosted (result: unknown, txid: string): boolean {
  const results = (result as { sendWithResults?: unknown })?.sendWithResults
  if (!Array.isArray(results)) return false
  const rows = results as Array<{ txid?: unknown, status?: unknown } | null>
  const match = rows.find(r => r?.txid === txid) ??
    // The batch was `sendWith: [txid]`, so a lone row the wallet did not label
    // with a txid can only be that one. Two unlabelled rows prove nothing.
    (rows.length === 1 && typeof rows[0]?.txid !== 'string' ? rows[0] : undefined)
  return match?.status === 'unproven' || match?.status === 'sending'
}

/**
 * Broadcast a previously-created `noSend` action now that the overlay has
 * accepted it. Synchronous (`acceptDelayedBroadcast: false`) so a broadcast
 * failure surfaces here rather than in a background process.
 *
 * Returns whether the wallet actually POSTED it (`sendWithPosted`). `false` is
 * not an error — the wallet may be holding the request on purpose — but it is
 * not a broadcast either, so the caller must keep its 'accepted' journal entry
 * and try again later.
 */
export async function broadcastAcceptedTx (wallet: WalletInterface, txid: string): Promise<boolean> {
  const res = await wallet.createAction({
    description: 'broadcast overlay-accepted tx',
    options: { sendWith: [txid], acceptDelayedBroadcast: false }
  })
  return sendWithPosted(res, txid)
}

/**
 * Broadcast errors that mean the network/wallet already has the tx — for
 * recovery purposes these ARE success (the journal entry can clear).
 */
export function isAlreadyBroadcast (e: unknown): boolean {
  // Word-anchored: a bare 'known' matched inside "unknown" (WERR_UNKNOWN).
  return /\balready\b|\bknown\b|\bduplicate\b|mempool|txn-already/i.test(String(e))
}

/**
 * The overlay admitted `txid` but its 'accepted' journal entry could not be
 * stored and the wallet did not post it, so no reconcile pass will retry the
 * broadcast. The transaction IS committed (`committed: true`, so
 * `mayHaveCommitted` holds): never re-run the operation. Broadcast it with
 * `broadcastAcceptedTx(wallet, txid)` once storage has room, or rely on the
 * overlay's own broadcast where it has one.
 */
export class AcceptedNotDurableError extends Error {
  readonly committed = true
  readonly txid: string
  constructor (txid: string, cause?: unknown) {
    super(
      `@bsv/mandala: the overlay admitted ${txid} but its journal entry could not be stored and the wallet did not broadcast it` +
      `${cause != null ? ` (${String((cause as Error)?.message ?? cause)})` : ''}; ` +
      'the transaction is committed: do NOT re-run the operation; broadcast it with broadcastAcceptedTx once storage has room'
    )
    this.name = 'AcceptedNotDurableError'
    this.txid = txid
  }
}

/**
 * Admitted transactions whose 'accepted' entry could not be stored at all
 * (submitAndBroadcast, a full store). In memory on purpose: it is the store
 * that failed. The reconcile sweep (and the registry recovery abort) skip
 * these txids and references, so this process never aborts an action the
 * overlay already counts. Another tab or a restart cannot see it; the
 * AcceptedNotDurableError the caller got names the txid for that case.
 */
// Not a journal mirror: a marker for what the journal could NOT hold.
const unjournaledAdmitted = new Set<string>()

export function markUnjournaledAdmitted (txid: string, reference?: string): void {
  unjournaledAdmitted.add(txid)
  if (reference != null && reference !== '') unjournaledAdmitted.add(`ref:${reference}`)
}

export function clearUnjournaledAdmitted (txid: string, reference?: string): void {
  unjournaledAdmitted.delete(txid)
  if (reference != null) unjournaledAdmitted.delete(`ref:${reference}`)
}

/** Whether `txid` or `reference` belongs to an admitted action with no journal entry (see markUnjournaledAdmitted). */
export function isUnjournaledAdmitted (txid?: string, reference?: string): boolean {
  return (txid != null && unjournaledAdmitted.has(txid)) || (reference != null && unjournaledAdmitted.has(`ref:${reference}`))
}

/** Whether the journal entry for `txid` reads back at `stage` (a read failure counts as no). */
async function journalLanded (txid: string, stage: string): Promise<boolean> {
  try {
    return (await journalGet(txid))?.stage === stage
  } catch {
    return false
  }
}

/**
 * Write an 'accepted' entry and read it back (journalPut swallows a store
 * failure, S14). If it did not land, retry once with a minimal entry (no
 * linkage or submit bytes): reconcile needs only the txid, reference and σ to
 * rebroadcast. False when neither landed; the caller must then broadcast in
 * the foreground (broadcastUnjournaled), since nothing else can see the tx.
 */
export async function journalAccepted (entry: JournalEntry): Promise<boolean> {
  await journalPut(entry)
  if (await journalLanded(entry.txid, 'accepted')) return true
  const { offChainHex: _offChain, submit: _submit, ...minimal } = entry
  await journalPut(minimal)
  return await journalLanded(entry.txid, 'accepted')
}

/** The foreground broadcast of an admitted tx that has no journal entry; throws AcceptedNotDurableError unless it is posted. */
export async function broadcastUnjournaled (wallet: WalletInterface, txid: string, reference?: string): Promise<void> {
  console.warn(`[mandala] the 'accepted' journal entry for ${txid} was not stored; broadcasting before resolving`)
  // Until it is posted, this process's reconcile sweep must not abort it.
  markUnjournaledAdmitted(txid, reference)
  let posted: boolean
  try {
    posted = await broadcastAcceptedTx(wallet, txid)
  } catch (e) {
    if (isAlreadyBroadcast(e)) {
      clearUnjournaledAdmitted(txid, reference)
      return
    }
    throw new AcceptedNotDurableError(txid, e)
  }
  if (!posted) throw new AcceptedNotDurableError(txid)
  clearUnjournaledAdmitted(txid, reference)
}

export interface SubmitAndBroadcastOptions {
  /**
   * Default true: a retryable refusal keeps the noSend action and journals
   * 'retryable' for reconcile. False: abort like a final refusal (see below).
   */
  holdRetryable?: boolean
}

/**
 * Overlay-gated finalize. The transaction must already be created + signed with
 * `noSend` (built, not broadcast). Submit it to the overlay FIRST; only when the
 * overlay accepts (admits outputs) is it broadcast to the network. On rejection,
 * abort the action so its inputs are released for a retry, then rethrow — the
 * transaction never reaches the network.
 *
 * Resolves at the overlay-accept commit point: acceptance is the moment the
 * outcome is decided, so callers (and the UI) don't wait on the network
 * broadcast. The broadcast continues in the background under journal
 * protection — a failure keeps the 'accepted' entry and reconcileWallet
 * retries it; it must never be aborted (that would desync wallet from overlay).
 *
 * **Nothing is ever broadcast by the wallet after an `OverlayRefusedError`**
 * — the lib only broadcasts on a verified admission. A refusal with outcome
 * `'refused'` means the overlay has not folded these bytes; one with outcome
 * `'unknown'` means it may have, which is why it is never aborted either.
 *
 * **A RETRYABLE refusal does not abort the action.** Pause, freeze, screening,
 * membership and plain unavailability all lift; the same transaction may be
 * submitted again, and releasing its inputs would force a rebuild (and, for an
 * offline hand-over, invalidate evidence the counterparty already holds). The
 * error is rethrown with `retryable: true` so the caller can back off and
 * retry, and the action stays alive for it. Only a FINAL verdict (or any
 * non-refusal failure, e.g. an unconfigured overlay URL) aborts.
 *
 * **An UNKNOWN outcome is always held** (`OverlayRefusedError.outcome`): a
 * transport fault after the send, a 5xx, an untyped or unparseable body, or a
 * 200 that admitted outputs without a verifying signature (ERR_NO_ADMISSION /
 * ERR_BAD_ADMISSION — the overlay folded and broadcast the tx). The overlay
 * may have applied these bytes, so the action is never aborted: a
 * `'retryable'` entry with the exact bytes is journaled, and reconcile's
 * idempotent re-POST settles it ('accepted' + broadcast, or abort on a
 * final verdict).
 *
 * **`holdRetryable: false`** (receipt-bearing txs: issuer payouts, reissues)
 * turns the hold off for refusals that PROVE nothing was applied (a typed 4xx
 * verdict such as ERR_PAUSED / ERR_FROZEN): they take the final path (abort,
 * `'abort'` journal entry if the abort fails) and NO `'retryable'` entry is
 * written. Holding one would let reconcile admit the tx later while the
 * operator, told "retry later", re-runs the payout and pays twice. The error
 * keeps its code and `retryable: true` (the condition still lifts) and its
 * message says nothing was committed, so re-running the whole operation is
 * the retry. An unknown outcome is still held (see above) and its message
 * says the outcome is unknown and NOT to re-run; the caller must keep its
 * receipt intent (R6) so the receipt can be completed if the tx lands.
 *
 * `reference` is the `createAction` signableTransaction.reference; pass it for
 * signable actions so a rejected tx's inputs are released. Genesis/register
 * actions have no signable reference — omit it (only wallet-managed funding is
 * held, which the wallet reclaims).
 */
export async function submitAndBroadcast (
  wallet: WalletInterface,
  signed: { tx: number[], txid: string },
  offChainValues: number[] | undefined,
  reference?: string,
  facilitator?: OverlayBroadcastFacilitator,
  /** Required (see submitToOverlay). */
  topics: string[] = [],
  options: SubmitAndBroadcastOptions = {}
): Promise<OverlayAdmitResult> {
  let admitted: OverlayAdmitResult
  try {
    admitted = await submitToOverlay(signed.tx, offChainValues, facilitator, topics)
  } catch (e) {
    // Retryable: keep the inputs held so the identical tx can be re-submitted
    // once the overlay's condition lifts — unless the caller opted out.
    // Unknown outcome: ALWAYS keep them held. The overlay may already have
    // folded (and broadcast) these bytes; aborting would desync the wallet
    // from the chain, and only a reconcile pass can tell which it was.
    const retryable = e instanceof OverlayRefusedError && e.retryable
    const unknown = isOutcomeUnknown(e)
    const hold = unknown || (retryable && options.holdRetryable !== false)
    if (options.holdRetryable === false && e instanceof OverlayRefusedError) {
      e.message += unknown
        ? ': outcome unknown — the overlay may have applied this transaction, so its action is held (not aborted) ' +
          'and reconcileWallet settles it; do NOT re-run the operation'
        : retryable
          ? ': the inputs were released and nothing was committed; re-run the operation once the condition lifts'
          : ''
    }
    if (hold) {
      // §9.11. A live noSend action with NO durable record was the hole: the
      // caller is told "retry later", and if it never does (crash, tab closed,
      // user walks away) the inputs stay held by an action nothing remembers,
      // and the bulk sweep cannot tell it from an abandoned one. Journal the
      // refusal — with the exact bytes — BEFORE rethrowing, so reconcile can
      // re-submit it and, at RETRY_CAP, release the inputs.
      //
      // Awaited: a crash between this write and the rethrow must leave the
      // entry behind, not the error.
      // Deferred-lib item 3: a journal fault must never replace the refusal
      // (callers branch on isOutcomeUnknown(e) to keep or drop receipt intents).
      try {
        await journalPut({
          txid: signed.txid,
          stage: 'retryable',
          at: Date.now(),
          code: (e as OverlayRefusedError).code,
          outcome: unknown ? 'unknown' : 'refused',
          attempts: 0,
          ...(reference != null ? { reference } : {}),
          submit: {
            txHex: Utils.toHex(signed.tx),
            ...(offChainValues != null ? { offChainHex: Utils.toHex(offChainValues) } : {}),
            topics
          }
        })
      } catch (je) {
        console.warn(`[mandala] could not journal the held ${signed.txid}; the refusal stands:`, je)
      }
    } else if (reference != null) {
      // A refusal that proves nothing was applied (or a failure before the
      // send) — release the held inputs.
      try {
        await wallet.abortAction({ reference })
      } catch {
        // Inputs still held by the dead action — journal so reconcileWallet
        // retries the abort on the next load instead of the asset vanishing.
        // Awaited: the entry must be durable before we hand the error back.
        await journalPut({ txid: signed.txid, stage: 'abort', reference, at: Date.now() })
      }
    }
    throw e
  }

  // Overlay has folded this tx into its state — from here the tx MUST reach the
  // network. Journal first, then broadcast in the background: the entry only
  // clears on success, so an interrupted/failed broadcast is retried by
  // reconcileWallet.
  //
  // THE COMMIT POINT. This write is awaited, so the broadcast provably does not
  // start until the 'accepted' entry has landed in the store — a crash in the
  // window between them is recoverable by construction (storage.test.ts holds
  // the write open and asserts createAction({sendWith}) has not been called).
  //
  // It also carries σ_I (A12): the acceptance proof lands durably here, at no
  // extra I/O, so a client that loses the overlay's admission record still
  // holds its own copy — and `offChainHex`, so a later OFFLINE hand-over can
  // forward this tx's linkage bytes verbatim (handover.ts).
  // `reference` rides along too: it is never used to abort an accepted tx (that
  // is forbidden), but it lets a host — and the reconcile sweep — recognise the
  // noSend action behind this txid as one the lib still owns.
  const linkageReceipt = offChainValues != null ? { offChainHex: Utils.toHex(offChainValues) } : {}
  const acceptedEntry: JournalEntry = {
    txid: signed.txid,
    stage: 'accepted',
    at: Date.now(),
    ...(reference != null ? { reference } : {}),
    ...linkageReceipt,
    ...admissionReceipt(admitted)
  }
  // S14: journalPut swallows a store failure (a full localStorage quota), so
  // read the entry back (and retry a minimal one), as sendHandover does. Without it nothing could retry
  // a failed background broadcast, and the reconcile sweep could later abort
  // the unrecorded noSend action the overlay already counts. Failing or
  // aborting here is wrong too: the overlay has folded the tx in (and, with
  // Arcade configured, broadcasts it itself). So broadcast in the foreground:
  // a proven post leaves nothing to recover; anything else is reported as
  // committed (never re-run the operation) with the txid to broadcast.
  if (!await journalAccepted(acceptedEntry)) {
    await broadcastUnjournaled(wallet, signed.txid, reference)
    return admitted
  }
  void broadcastAcceptedTx(wallet, signed.txid)
    .then(async posted => {
      // ONLY a proven post clears the entry. A wallet that resolved without
      // posting (a storage hold) leaves the tx unbroadcast, and dropping the
      // entry there is what let the reconcile sweep abort an on-chain tx.
      if (posted) {
        await journalRemove(signed.txid)
        return
      }
      console.warn(
        `[mandala] overlay accepted ${signed.txid} but the wallet did not report it as posted ` +
        "(no sendWithResults status of 'unproven'/'sending'); keeping the 'accepted' entry for reconcile"
      )
    })
    .catch(async e => {
      if (isAlreadyBroadcast(e)) {
        // The network already has it — recovery complete, clear the entry.
        await journalRemove(signed.txid)
        return
      }
      console.warn(
        `[mandala] overlay accepted ${signed.txid} but broadcast failed; will retry via reconcile:`,
        e
      )
    })
  return admitted
}
