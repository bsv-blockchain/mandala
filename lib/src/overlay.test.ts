import { describe, it, expect, vi, beforeEach } from 'vitest'
import {
  broadcastAcceptedTx, createOverlayFacilitator, OverlayRefusedError, overlayErrorFromResponse,
  sendWithPosted, submitAndBroadcast, submitToOverlay
} from './overlay.js'
import { journalList, journalClear } from './txJournal.js'
import { configureMandala } from './constants.js'
import { configureStorage, memoryStorage } from './storage.js'
import { Beef as SdkBeef, LockingScript as SdkScript, Transaction as SdkTx, Utils as SdkUtils } from '@bsv/sdk'
import { OVERLAY_KEY, signedSteak } from './__fixtures__/overlaySigner.js'

const OVERLAY = 'https://test-overlay'

// A real AtomicBEEF: with the overlay identity key configured (S5), every
// admitted STEAK entry is verified against the submitted tx's own id.
const SUBJECT = new SdkTx()
SUBJECT.addOutput({ satoshis: 1, lockingScript: SdkScript.fromHex('51') })
const SUBJECT_BEEF = new SdkBeef(); SUBJECT_BEEF.mergeTransaction(SUBJECT)
const TXID = SUBJECT.id('hex')
const BEEF = SUBJECT_BEEF.toBinaryAtomic(TXID)
const BEEF_HEX = SdkUtils.toHex(BEEF)
/** A facilitator whose answer is the signed STEAK of `entries` for TXID. */
const admitting = (entries: Record<string, number[]>): { send: any } =>
  ({ send: vi.fn().mockImplementation(async () => await signedSteak(TXID, entries)) })

/**
 * A wallet that really posts a `sendWith` batch: it answers with the
 * SendWithResult BRC-100 promises. Only that is proof of a broadcast — see
 * "the wallet must prove it posted" below.
 */
const postingWallet = async (args: any): Promise<any> => ({
  sendWithResults: ((args?.options?.sendWith ?? []) as string[]).map(txid => ({ txid, status: 'unproven' }))
})

beforeEach(async () => {
  await journalClear()
  configureMandala({ overlayUrl: OVERLAY, overlayIdentityKey: OVERLAY_KEY })
})

describe('submitToOverlay', () => {
  it('returns admitted indices on success', async () => {
    const facilitator = admitting({ tm_mandala: [0, 1] })
    const res = await submitToOverlay(BEEF, [4, 5], facilitator as any, ['tm_mandala'])
    expect(res.outputsToAdmit).toEqual([0, 1])
    expect(facilitator.send).toHaveBeenCalledWith(OVERLAY, { beef: BEEF, topics: ['tm_mandala'], offChainValues: [4, 5] })
  })
  it('surfaces the overlay admission signature', async () => {
    const steak = await signedSteak(TXID, { tm_mandala: [0] })
    const facilitator = { send: vi.fn().mockResolvedValue(steak) }
    const res = await submitToOverlay(BEEF, undefined, facilitator as any, ['tm_mandala'])
    expect(res).toMatchObject({ outputsToAdmit: [0], admissionSignature: steak.tm_mandala.admissionSignature, admissionIdentityKey: OVERLAY_KEY })
  })
  it('throws when nothing is admitted', async () => {
    const facilitator = { send: vi.fn().mockResolvedValue({ tm_mandala: { outputsToAdmit: [], coinsToRetain: [] } }) }
    await expect(submitToOverlay([1], undefined, facilitator as any, ['tm_mandala'])).rejects.toThrow('overlay rejected')
  })
  it('refuses to send when configureMandala has not set the overlay URL', async () => {
    // Without this a missing configureMandala would POST to a relative /submit.
    configureMandala({ overlayUrl: '' })
    const facilitator = { send: vi.fn() }
    await expect(submitToOverlay([1], undefined, facilitator as any, ['tm_mandala'])).rejects.toThrow(/configureMandala/)
    expect(facilitator.send).not.toHaveBeenCalled()
  })
})

describe('submitAndBroadcast (overlay-gated finalize)', () => {
  const signed = { tx: BEEF, txid: TXID }

  it('broadcasts via sendWith only after the overlay accepts', async () => {
    const facilitator = admitting({ tm_mandala: [0] })
    const wallet = { createAction: vi.fn().mockResolvedValue({}), abortAction: vi.fn() }
    const res = await submitAndBroadcast(wallet as any, signed, [9], 'ref-1', facilitator as any, ['tm_mandala'])
    expect(res.outputsToAdmit).toEqual([0])
    expect(wallet.createAction).toHaveBeenCalledWith({
      description: 'broadcast overlay-accepted tx',
      options: { sendWith: [TXID], acceptDelayedBroadcast: false }
    })
    expect(wallet.abortAction).not.toHaveBeenCalled()
  })

  it('never broadcasts and aborts (releasing inputs) when the overlay rejects', async () => {
    const facilitator = { send: vi.fn().mockResolvedValue({ tm_mandala: { outputsToAdmit: [] } }) }
    const wallet = { createAction: vi.fn(), abortAction: vi.fn().mockResolvedValue({}) }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', facilitator as any, ['tm_mandala']))
      .rejects.toThrow('overlay rejected')
    expect(wallet.createAction).not.toHaveBeenCalled() // tx never hit the network
    expect(wallet.abortAction).toHaveBeenCalledWith({ reference: 'ref-1' })
  })

  it('releases the held inputs and never broadcasts when the overlay URL is unconfigured', async () => {
    configureMandala({ overlayUrl: '' })
    const facilitator = { send: vi.fn() }
    const wallet = { createAction: vi.fn(), abortAction: vi.fn().mockResolvedValue({}) }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', facilitator as any, ['tm_mandala']))
      .rejects.toThrow(/configureMandala/)
    expect(facilitator.send).not.toHaveBeenCalled()
    expect(wallet.createAction).not.toHaveBeenCalled()
    expect(wallet.abortAction).toHaveBeenCalledWith({ reference: 'ref-1' })
    expect(await journalList()).toEqual([])
  })

  it('skips abort with no reference (genesis) and still never broadcasts on reject', async () => {
    const facilitator = { send: vi.fn().mockResolvedValue({ tm_mandala: { outputsToAdmit: [] } }) }
    const wallet = { createAction: vi.fn(), abortAction: vi.fn() }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, undefined, facilitator as any, ['tm_mandala']))
      .rejects.toThrow('overlay rejected')
    expect(wallet.createAction).not.toHaveBeenCalled()
    expect(wallet.abortAction).not.toHaveBeenCalled()
  })

  it('resolves at accept and keeps the journal entry when the background broadcast fails', async () => {
    const facilitator = admitting({ tm_mandala: [0] })
    const wallet = { createAction: vi.fn().mockRejectedValue(new Error('net down')), abortAction: vi.fn() }
    // Resolves at the overlay-accept commit point despite the doomed broadcast.
    await expect(submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', facilitator as any, ['tm_mandala']))
      .resolves.toMatchObject({ outputsToAdmit: [0] })
    await new Promise(r => setTimeout(r, 0)) // let the background broadcast settle
    // Accepted by the overlay → must NOT be aborted, must stay journaled for retry.
    expect(wallet.abortAction).not.toHaveBeenCalled()
    expect(await journalList()).toMatchObject([{ txid: TXID, stage: 'accepted' }])
  })

  it('journals a pending abort when the overlay rejects and abortAction fails', async () => {
    const facilitator = { send: vi.fn().mockResolvedValue({ tm_mandala: { outputsToAdmit: [] } }) }
    const wallet = { createAction: vi.fn(), abortAction: vi.fn().mockRejectedValue(new Error('offline')) }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', facilitator as any, ['tm_mandala']))
      .rejects.toThrow('overlay rejected')
    expect(await journalList()).toMatchObject([{ txid: TXID, stage: 'abort', reference: 'ref-1' }])
  })

  it('clears the journal after a successful accept + broadcast', async () => {
    const steak = await signedSteak(TXID, { tm_mandala: [0] })
    const facilitator = { send: vi.fn().mockResolvedValue(steak) }
    const wallet = { createAction: vi.fn().mockImplementation(postingWallet), abortAction: vi.fn() }
    const res = await submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', facilitator as any, ['tm_mandala'])
    expect(res.admissionSignature).toBe(steak.tm_mandala.admissionSignature)
    await new Promise(r => setTimeout(r, 0)) // background broadcast
    expect(await journalList()).toEqual([])
  })

  it('journals accepted BEFORE background broadcast starts (crash window is recoverable)', async () => {
    let resolveBroadcast!: () => void
    const broadcastGate = new Promise<void>(r => {
      resolveBroadcast = r
    })
    const facilitator = admitting({ tm_mandala: [0] })
    const wallet = {
      createAction: vi.fn().mockImplementation(async (args: any) => {
        await broadcastGate
        return await postingWallet(args)
      }),
      abortAction: vi.fn()
    }
    const done = submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', facilitator as any, ['tm_mandala'])
    // Commit point resolves with journal already written; broadcast still pending.
    await expect(done).resolves.toMatchObject({ outputsToAdmit: [0] })
    expect(await journalList()).toMatchObject([{ txid: TXID, stage: 'accepted' }])
    resolveBroadcast()
    await new Promise(r => setTimeout(r, 0))
    expect(await journalList()).toEqual([])
  })
})

// ---------------------------------------------------------------------------
// Wire contract v2 §2 — structured refusals (FIX D)
// ---------------------------------------------------------------------------

describe('overlayErrorFromResponse — one row per §2 status', () => {
  const body = (code: string, retryable: boolean, extra: object = {}): string =>
    JSON.stringify({ status: 'error', code, retryable, description: `${code} happened`, ...extra })

  it.each([
    ['ERR_CONSERVATION', 400, false],
    ['ERR_LINKAGE', 400, false],
    ['ERR_SHAPE', 400, false],
    ['ERR_SATOSHIS', 400, false],
    ['ERR_INPUT_SPENT', 400, false],
    ['ERR_PAUSED', 409, true],
    ['ERR_FROZEN', 409, true],
    ['ERR_SANCTIONED', 409, true],
    ['ERR_ACCESS', 409, true],
    ['ERR_MEMBERSHIP', 409, true],
    ['ERR_EVICTED', 410, false],
    ['ERR_UNAVAILABLE', 503, true]
  ])('%s at HTTP %i is retryable=%s', (code, status, retryable) => {
    const err = overlayErrorFromResponse(status as number, body(code as string, retryable as boolean))
    expect(err).toBeInstanceOf(OverlayRefusedError)
    expect(err.code).toBe(code)
    expect(err.retryable).toBe(retryable)
    expect(err.httpStatus).toBe(status)
    expect(err.message).toContain(code as string)
  })

  it('carries the competing txid on ERR_INPUT_SPENT', () => {
    const err = overlayErrorFromResponse(400, body('ERR_INPUT_SPENT', false, { spendTxid: 'c'.repeat(64) }))
    expect(err.spendTxid).toBe('c'.repeat(64))
  })

  it('trusts the contract table over a body that mislabels retryability', () => {
    // A server claiming a pause is permanent must not be able to strand a payment…
    expect(overlayErrorFromResponse(409, body('ERR_PAUSED', false)).retryable).toBe(true)
    // …nor claim a conservation failure will fix itself.
    expect(overlayErrorFromResponse(400, body('ERR_CONSERVATION', true)).retryable).toBe(false)
  })

  it('falls back to the body for a code the contract does not know', () => {
    expect(overlayErrorFromResponse(409, body('ERR_FUTURE', true)).retryable).toBe(true)
    expect(overlayErrorFromResponse(400, body('ERR_FUTURE', false)).retryable).toBe(false)
  })

  it('never treats a transient edge status as final: ERR_SERVER_BUSY and any 503/429 are retryable', () => {
    // The overlay's edge answers 503 ERR_SERVER_BUSY when it is saturated. A body
    // that claims retryable:false must not turn that into a final verdict.
    const busy = overlayErrorFromResponse(503, body('ERR_SERVER_BUSY', false))
    expect(busy).toBeInstanceOf(OverlayRefusedError)
    expect(busy.code).toBe('ERR_SERVER_BUSY')
    expect(busy.retryable).toBe(true)
    expect(busy.httpStatus).toBe(503)
    // Rate limiting (a code the lib does not know) is keyed off the status.
    const rate = overlayErrorFromResponse(429, body('ERR_RATE', false))
    expect(rate.code).toBe('ERR_RATE')
    expect(rate.retryable).toBe(true)
    // …and so is any other 503, whatever code it carries.
    expect(overlayErrorFromResponse(503, body('ERR_SOMETHING_NEW', false)).retryable).toBe(true)
  })

  it('does not widen the permanent verdicts: a 400 ERR_CONSERVATION stays final', () => {
    const err = overlayErrorFromResponse(400, body('ERR_CONSERVATION', false))
    expect(err.code).toBe('ERR_CONSERVATION')
    expect(err.retryable).toBe(false)
    expect(overlayErrorFromResponse(400, body('ERR_RATE', false)).retryable).toBe(false)
  })

  it('a refusal built directly from a 503/429 is retryable even if the code is a known permanent one', () => {
    expect(new OverlayRefusedError({ code: 'ERR_CONSERVATION', httpStatus: 503 }).retryable).toBe(true)
    expect(new OverlayRefusedError({ code: 'ERR_SHAPE', httpStatus: 429 }).retryable).toBe(true)
    expect(new OverlayRefusedError({ code: 'ERR_SERVER_BUSY' }).retryable).toBe(true)
    expect(new OverlayRefusedError({ code: 'ERR_CONSERVATION', httpStatus: 400 }).retryable).toBe(false)
  })

  it('treats a non-JSON, empty or unstructured body as ERR_UNAVAILABLE/retryable', () => {
    for (const raw of ['<html>502 Bad Gateway</html>', '', null, undefined, '{"nope":1}']) {
      const err = overlayErrorFromResponse(502, raw)
      expect(err.code).toBe('ERR_UNAVAILABLE')
      expect(err.retryable).toBe(true)
    }
  })
})

describe('createOverlayFacilitator', () => {
  const ok = (json: object): any => ({ ok: true, status: 200, text: async () => JSON.stringify(json) })

  it('posts to /submit with the topics header and returns the STEAK', async () => {
    const fetchImpl = vi.fn().mockResolvedValue(ok({ tm_mandala: { outputsToAdmit: [0] } }))
    const res = await createOverlayFacilitator(fetchImpl).send(OVERLAY, { beef: [1, 2], topics: ['tm_mandala'] })
    expect(res).toEqual({ tm_mandala: { outputsToAdmit: [0] } })
    const [url, init] = fetchImpl.mock.calls[0]
    expect(url).toBe(`${OVERLAY}/submit`)
    expect(init.headers['X-Topics']).toBe('["tm_mandala"]')
    expect(init.headers['x-includes-off-chain-values']).toBeUndefined()
    expect([...init.body]).toEqual([1, 2])
  })

  it('varint-frames the beef ahead of the off-chain values, as the overlay expects', async () => {
    const fetchImpl = vi.fn().mockResolvedValue(ok({ tm_mandala: { outputsToAdmit: [0] } }))
    await createOverlayFacilitator(fetchImpl).send(OVERLAY, { beef: [1, 2], topics: ['tm_mandala'], offChainValues: [9] })
    const [, init] = fetchImpl.mock.calls[0]
    expect(init.headers['x-includes-off-chain-values']).toBe('true')
    expect([...init.body]).toEqual([2, 1, 2, 9])
  })

  it('turns a structured error body into the matching OverlayRefusedError', async () => {
    const fetchImpl = vi.fn().mockResolvedValue({
      ok: false,
      status: 409,
      text: async () => JSON.stringify({ status: 'error', code: 'ERR_FROZEN', retryable: true, description: 'input frozen' })
    })
    await expect(createOverlayFacilitator(fetchImpl).send(OVERLAY, { beef: [1], topics: ['tm_mandala'] }))
      .rejects.toMatchObject({ code: 'ERR_FROZEN', retryable: true, httpStatus: 409 })
  })

  it('surfaces a 503 ERR_SERVER_BUSY edge refusal as retryable, never as a verdict', async () => {
    const fetchImpl = vi.fn().mockResolvedValue({
      ok: false,
      status: 503,
      text: async () => JSON.stringify({ status: 'error', code: 'ERR_SERVER_BUSY', retryable: false, description: 'busy' })
    })
    await expect(createOverlayFacilitator(fetchImpl).send(OVERLAY, { beef: [1], topics: ['tm_mandala'] }))
      .rejects.toMatchObject({ code: 'ERR_SERVER_BUSY', retryable: true, httpStatus: 503 })
  })

  it('surfaces a 429 as retryable, never as a verdict', async () => {
    const fetchImpl = vi.fn().mockResolvedValue({
      ok: false,
      status: 429,
      text: async () => JSON.stringify({ status: 'error', code: 'ERR_RATE', retryable: false })
    })
    await expect(createOverlayFacilitator(fetchImpl).send(OVERLAY, { beef: [1], topics: ['tm_mandala'] }))
      .rejects.toMatchObject({ code: 'ERR_RATE', retryable: true, httpStatus: 429 })
  })

  it('reports a network fault as ERR_UNAVAILABLE, never as a verdict', async () => {
    const fetchImpl = vi.fn().mockRejectedValue(new Error('ECONNREFUSED'))
    await expect(createOverlayFacilitator(fetchImpl).send(OVERLAY, { beef: [1], topics: ['tm_mandala'] }))
      .rejects.toMatchObject({ code: 'ERR_UNAVAILABLE', retryable: true, httpStatus: 0 })
  })

  it('reports an unparseable 200 body as ERR_UNAVAILABLE', async () => {
    const fetchImpl = vi.fn().mockResolvedValue({ ok: true, status: 200, text: async () => 'not json' })
    await expect(createOverlayFacilitator(fetchImpl).send(OVERLAY, { beef: [1], topics: ['tm_mandala'] }))
      .rejects.toMatchObject({ code: 'ERR_UNAVAILABLE', retryable: true })
  })
})

describe('submitToOverlay — refusal plumbing', () => {
  it('surfaces a structured refusal unchanged', async () => {
    const refusal = new OverlayRefusedError({ code: 'ERR_CONSERVATION', httpStatus: 400 })
    const facilitator = { send: vi.fn().mockRejectedValue(refusal) }
    await expect(submitToOverlay([1], undefined, facilitator as any, ['tm_mandala'])).rejects.toBe(refusal)
  })

  it('normalises any other transport failure to ERR_UNAVAILABLE/retryable', async () => {
    const facilitator = { send: vi.fn().mockRejectedValue(new Error('socket hang up')) }
    await expect(submitToOverlay([1], undefined, facilitator as any, ['tm_mandala']))
      .rejects.toMatchObject({ code: 'ERR_UNAVAILABLE', retryable: true })
  })
})

describe('submitAndBroadcast — refusals never broadcast', () => {
  const signed = { tx: BEEF, txid: TXID }

  it.each([
    ['ERR_CONSERVATION', 400],
    ['ERR_LINKAGE', 400],
    ['ERR_SHAPE', 400],
    ['ERR_SATOSHIS', 400],
    ['ERR_INPUT_SPENT', 400],
    ['ERR_EVICTED', 410]
  ])('aborts (releasing inputs) and never broadcasts on a final %s', async (code, status) => {
    const facilitator = { send: vi.fn().mockRejectedValue(new OverlayRefusedError({ code: code as string, httpStatus: status as number })) }
    const wallet = { createAction: vi.fn(), abortAction: vi.fn().mockResolvedValue({}) }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', facilitator as any, ['tm_mandala']))
      .rejects.toMatchObject({ code, retryable: false })
    expect(wallet.createAction).not.toHaveBeenCalled()
    expect(wallet.abortAction).toHaveBeenCalledWith({ reference: 'ref-1' })
  })

  it.each([
    ['ERR_PAUSED', 409],
    ['ERR_FROZEN', 409],
    ['ERR_SANCTIONED', 409],
    ['ERR_ACCESS', 409],
    ['ERR_MEMBERSHIP', 409],
    ['ERR_UNAVAILABLE', 503]
  ])('keeps the action alive (no abort, no broadcast) on a retryable %s', async (code, status) => {
    const facilitator = { send: vi.fn().mockRejectedValue(new OverlayRefusedError({ code: code as string, httpStatus: status as number })) }
    const wallet = { createAction: vi.fn(), abortAction: vi.fn().mockResolvedValue({}) }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', facilitator as any, ['tm_mandala']))
      .rejects.toMatchObject({ code, retryable: true })
    expect(wallet.createAction).not.toHaveBeenCalled()
    // Inputs stay held: the very same tx is re-submittable once the condition lifts.
    expect(wallet.abortAction).not.toHaveBeenCalled()
    // …and §9.11: held inputs need a durable record, or a crash here leaks the
    // live noSend action forever.
    expect(await journalList()).toMatchObject([{ txid: TXID, stage: 'retryable', code, reference: 'ref-1' }])
  })

  it('journals σ_I with the accepted entry (A12 durable receipt)', async () => {
    const steak = await signedSteak(TXID, { tm_mandala: [0, 2] })
    const sig = steak.tm_mandala.admissionSignature
    const facilitator = { send: vi.fn().mockResolvedValue(steak) }
    let release!: () => void
    const gate = new Promise<void>(r => { release = r })
    const wallet = { createAction: vi.fn().mockImplementation(async () => { await gate; return {} }), abortAction: vi.fn() }
    const res = await submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', facilitator as any, ['tm_mandala'])
    expect(res).toMatchObject({ outputsToAdmit: [0, 2], admissionSignature: sig, admissionIdentityKey: OVERLAY_KEY })
    expect(await journalList()).toMatchObject([{
      txid: TXID,
      stage: 'accepted',
      admissionSignature: sig,
      admissionIdentityKey: OVERLAY_KEY,
      outputsToAdmit: [0, 2]
    }])
    release()
    await new Promise(r => setTimeout(r, 0))
  })
})

// ---------------------------------------------------------------------------
// §9.11 — a retryable refusal leaves a DURABLE record of the live action
// ---------------------------------------------------------------------------

describe('submitAndBroadcast — retryable refusals are journaled (§9.11)', () => {
  const signed = { tx: BEEF, txid: TXID }

  const refusing = (code = 'ERR_PAUSED'): any => ({
    send: vi.fn().mockRejectedValue(new OverlayRefusedError({ code, httpStatus: 409 }))
  })

  it('journals the bytes, topics, reference and code so reconcile can re-POST them', async () => {
    const wallet = { createAction: vi.fn(), abortAction: vi.fn() }
    await expect(submitAndBroadcast(wallet as any, signed, [7, 8], 'ref-1', refusing(), ['tm_mandala_kyc']))
      .rejects.toMatchObject({ code: 'ERR_PAUSED', retryable: true })
    expect(await journalList()).toMatchObject([{
      txid: TXID,
      stage: 'retryable',
      code: 'ERR_PAUSED',
      reference: 'ref-1',
      attempts: 0,
      submit: { txHex: BEEF_HEX, offChainHex: '0708', topics: ['tm_mandala_kyc'] }
    }])
  })

  it('omits offChainHex when the flow had no off-chain payload', async () => {
    const wallet = { createAction: vi.fn(), abortAction: vi.fn() }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', refusing(), ['tm_mandala']))
      .rejects.toMatchObject({ retryable: true })
    const [entry] = await journalList()
    expect(entry.submit?.offChainHex).toBeUndefined()
    expect(entry.submit?.topics).toEqual(['tm_mandala'])
  })

  it('journals even with no reference (genesis): the record still names the txid', async () => {
    const wallet = { createAction: vi.fn(), abortAction: vi.fn() }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, undefined, refusing(), ['tm_mandala']))
      .rejects.toMatchObject({ retryable: true })
    expect(await journalList()).toMatchObject([{ txid: TXID, stage: 'retryable' }])
    expect(wallet.abortAction).not.toHaveBeenCalled()
  })

  it('a crash BETWEEN the journal write and the rethrow still leaves the record', async () => {
    // The write is awaited, so the rejection provably cannot reach the caller
    // before the entry is durable: hold setItem open and the promise is still
    // pending. A process that dies in this window finds the entry on reboot.
    let landed!: () => void
    const gate = new Promise<void>(r => { landed = r })
    const mem = memoryStorage()
    let wrote: string | null = null
    configureStorage({
      ...mem,
      setItem: async (key, value) => {
        await mem.setItem(key, value)
        wrote = key
        await gate // "crash" window: the store has it, the caller does not have the error
      }
    })
    try {
      const wallet = { createAction: vi.fn(), abortAction: vi.fn() }
      const p = submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', refusing(), ['tm_mandala'])
      let settled = false
      void p.catch(() => { settled = true })
      await new Promise(r => setTimeout(r, 0))
      expect(settled).toBe(false) // error withheld until the write lands
      expect(wrote).toBe(`mandala.txJournal.${TXID}`)
      landed()
      await expect(p).rejects.toMatchObject({ code: 'ERR_PAUSED' })
      expect(await journalList()).toMatchObject([{ txid: TXID, stage: 'retryable' }])
    } finally {
      configureStorage(null)
    }
  })

  it('a later successful submit of the same txid replaces the retryable entry with accepted', async () => {
    const wallet = { createAction: vi.fn().mockImplementation(postingWallet), abortAction: vi.fn() }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', refusing(), ['tm_mandala']))
      .rejects.toMatchObject({ retryable: true })
    expect(await journalList()).toMatchObject([{ stage: 'retryable' }])
    const ok = admitting({ tm_mandala: [0] })
    await submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', ok as any, ['tm_mandala'])
    await new Promise(r => setTimeout(r, 0))
    expect(await journalList()).toEqual([]) // accepted, broadcast, cleared
  })
})

// ---------------------------------------------------------------------------
// The 2026-09-15 incident — `createAction({sendWith})` RESOLVED without the
// wallet having posted anything (its storage intentionally holds token requests
// for its own settlement drain, returning a hold result rather than throwing).
// The lib read "resolved" as "broadcast" and dropped the 'accepted' entry; the
// sweep then aborted an action whose transaction was already on chain.
// ---------------------------------------------------------------------------

describe('the wallet must prove it posted the tx', () => {
  const signed = { tx: BEEF, txid: TXID }
  const accepting = () => admitting({ tm_mandala: [0] })

  describe('sendWithPosted', () => {
    it.each(['unproven', 'sending'])('accepts a %s status for the txid', status => {
      expect(sendWithPosted({ sendWithResults: [{ txid: TXID, status }] }, TXID)).toBe(true)
    })

    it.each([
      ['a hold-shaped result', {}],
      ['an undefined result', undefined],
      ['an empty batch', { sendWithResults: [] }],
      ['a failed status', { sendWithResults: [{ txid: TXID, status: 'failed' }] }],
      ['a status nobody defines', { sendWithResults: [{ txid: TXID, status: 'held' }] }],
      ['another txid entirely', { sendWithResults: [{ txid: 'zzz', status: 'unproven' }] }],
      ['a non-array sendWithResults', { sendWithResults: 'sent' }]
    ])('rejects %s', (_label, result) => {
      expect(sendWithPosted(result, TXID)).toBe(false)
    })

    it('accepts a lone result the wallet did not label with a txid', () => {
      // The batch was `sendWith: [txid]` — a single unlabelled result is that one.
      expect(sendWithPosted({ sendWithResults: [{ status: 'sending' }] }, TXID)).toBe(true)
    })
  })

  it('broadcastAcceptedTx reports whether the wallet posted it', async () => {
    const holding = { createAction: vi.fn().mockResolvedValue({}) }
    expect(await broadcastAcceptedTx(holding as any, 'abc')).toBe(false)
    const sending = { createAction: vi.fn().mockImplementation(postingWallet) }
    expect(await broadcastAcceptedTx(sending as any, 'abc')).toBe(true)
  })

  it("keeps the 'accepted' entry when createAction resolves without posting", async () => {
    const wallet = { createAction: vi.fn().mockResolvedValue({}), abortAction: vi.fn() }
    await submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', accepting() as any, ['tm_mandala'])
    await new Promise(r => setTimeout(r, 0)) // background broadcast settles
    expect(wallet.createAction).toHaveBeenCalled()
    expect(await journalList()).toMatchObject([{ txid: TXID, stage: 'accepted' }])
    expect(wallet.abortAction).not.toHaveBeenCalled()
  })

  it("keeps the 'accepted' entry when the wallet reports the sendWith as failed", async () => {
    const wallet = {
      createAction: vi.fn().mockResolvedValue({ sendWithResults: [{ txid: TXID, status: 'failed' }] }),
      abortAction: vi.fn()
    }
    await submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', accepting() as any, ['tm_mandala'])
    await new Promise(r => setTimeout(r, 0))
    expect(await journalList()).toMatchObject([{ txid: TXID, stage: 'accepted' }])
  })
})


// 2026-09-15 — an admitted set is not an admission without a verifying σ_I
import { PrivateKey, Beef, LockingScript, Transaction, Utils as U } from '@bsv/sdk'
import { admissionMessageV3 } from './admission.js'

describe('submitToOverlay requires a verifying admission signature when a key is configured', () => {
  const OVERLAY_PRIV = PrivateKey.fromHex('00000000000000000000000000000000000000000000000000000000000000d4')
  const OVERLAY_KEY = OVERLAY_PRIV.toPublicKey().toString()
  const IMPOSTOR = PrivateKey.fromHex('00000000000000000000000000000000000000000000000000000000000000e5')
  const tx = new Transaction()
  tx.addOutput({ satoshis: 1, lockingScript: LockingScript.fromHex('51') })
  const beef = new Beef(); beef.mergeTransaction(tx)
  const bytes = beef.toBinaryAtomic(tx.id('hex'))
  const sign = (key = OVERLAY_PRIV, outs = [0]) =>
    U.toHex(key.sign(U.toArray(admissionMessageV3('tm_mandala', tx.id('hex'), outs), 'utf8')).toDER() as number[])

  beforeEach(() => configureMandala({ overlayUrl: OVERLAY, overlayIdentityKey: OVERLAY_KEY }))

  it('accepts a σ_I by the configured key', async () => {
    const facilitator = { send: vi.fn().mockResolvedValue({ tm_mandala: { outputsToAdmit: [0], admissionSignature: sign(), admissionIdentityKey: OVERLAY_KEY } }) }
    await expect(submitToOverlay(bytes, undefined, facilitator as any, ['tm_mandala'])).resolves.toMatchObject({ outputsToAdmit: [0] })
  })
  it('an admitted set with NO signature is a retryable ERR_NO_ADMISSION, never a success', async () => {
    const facilitator = { send: vi.fn().mockResolvedValue({ tm_mandala: { outputsToAdmit: [0] } }) }
    await expect(submitToOverlay(bytes, undefined, facilitator as any, ['tm_mandala'])).rejects.toMatchObject({ code: 'ERR_NO_ADMISSION', retryable: true })
  })
  it('a signature by another key, or over another admitted set, is ERR_BAD_ADMISSION', async () => {
    const wrongKey = { send: vi.fn().mockResolvedValue({ tm_mandala: { outputsToAdmit: [0], admissionSignature: sign(IMPOSTOR), admissionIdentityKey: IMPOSTOR.toPublicKey().toString() } }) }
    await expect(submitToOverlay(bytes, undefined, wrongKey as any, ['tm_mandala'])).rejects.toMatchObject({ code: 'ERR_BAD_ADMISSION', retryable: true })
    const wrongSet = { send: vi.fn().mockResolvedValue({ tm_mandala: { outputsToAdmit: [0, 1], admissionSignature: sign(OVERLAY_PRIV, [0]), admissionIdentityKey: OVERLAY_KEY } }) }
    await expect(submitToOverlay(bytes, undefined, wrongSet as any, ['tm_mandala'])).rejects.toMatchObject({ code: 'ERR_BAD_ADMISSION' })
  })
  it('never broadcasts on an unsigned admission', async () => {
    const facilitator = { send: vi.fn().mockResolvedValue({ tm_mandala: { outputsToAdmit: [0] } }) }
    const wallet = { createAction: vi.fn().mockImplementation(postingWallet), abortAction: vi.fn().mockResolvedValue({ aborted: true }) }
    await expect(submitAndBroadcast(wallet as any, { tx: bytes, txid: tx.id('hex') } as any, undefined, 'ref', facilitator as any, ['tm_mandala'])).rejects.toMatchObject({ code: 'ERR_NO_ADMISSION' })
    expect(wallet.createAction).not.toHaveBeenCalled()
  })
})

// 2026-09-17 — σ_I rides on the tm_mandala entry only (wire contract §1/§2).
// A registry-only submit (tm_mandala_kyc) is never signed by either
// overlay, so demanding a signature there refused every identity-chain action
// AFTER the overlay had folded and broadcast it (testnet 4b0464ad…).
describe('submitToOverlay does not demand σ_I for a registry-only submit', () => {
  const OVERLAY_PRIV = PrivateKey.fromHex('00000000000000000000000000000000000000000000000000000000000000d4')
  const OVERLAY_KEY = OVERLAY_PRIV.toPublicKey().toString()
  const tx = new Transaction()
  tx.addOutput({ satoshis: 1, lockingScript: LockingScript.fromHex('51') })
  const beef = new Beef(); beef.mergeTransaction(tx)
  const bytes = beef.toBinaryAtomic(tx.id('hex'))
  const REGISTRY = ['tm_mandala_kyc']

  beforeEach(() => configureMandala({ overlayUrl: OVERLAY, overlayIdentityKey: OVERLAY_KEY }))

  it('accepts an unsigned tm_mandala_kyc admission when a key is configured', async () => {
    const facilitator = { send: vi.fn().mockResolvedValue({ tm_mandala_kyc: { outputsToAdmit: [0], coinsToRetain: [] } }) }
    await expect(submitToOverlay(bytes, undefined, facilitator as any, REGISTRY)).resolves.toMatchObject({ outputsToAdmit: [0] })
  })
  it('broadcasts a registry-only admission and journals it as accepted', async () => {
    const facilitator = { send: vi.fn().mockResolvedValue({ tm_mandala_kyc: { outputsToAdmit: [0], coinsToRetain: [] } }) }
    const wallet = { createAction: vi.fn().mockImplementation(postingWallet), abortAction: vi.fn() }
    await submitAndBroadcast(wallet as any, { tx: bytes, txid: tx.id('hex') } as any, undefined, undefined, facilitator as any, REGISTRY)
    expect(wallet.createAction).toHaveBeenCalledWith(expect.objectContaining({ options: expect.objectContaining({ sendWith: [tx.id('hex')] }) }))
  })
  it('still demands σ_I when the submit names tm_mandala', async () => {
    const facilitator = { send: vi.fn().mockResolvedValue({ tm_mandala: { outputsToAdmit: [0] }, tm_mandala_kyc: { outputsToAdmit: [], coinsToRetain: [] } }) }
    await expect(submitToOverlay(bytes, undefined, facilitator as any, ['tm_mandala', 'tm_mandala_kyc'])).rejects.toMatchObject({ code: 'ERR_NO_ADMISSION' })
  })
})

// ---------------------------------------------------------------------------
// 1Color (Task 7): tm_color_* topics, attested STEAK verification, S5 fail-closed
// ---------------------------------------------------------------------------
import { colorTopic } from './naming.js'
import { signSigmaV3 } from './__fixtures__/overlaySigner.js'
const C0_KEY = OVERLAY_KEY
import { signAttestation } from './attestation.js'
import { ProtoWallet } from '@bsv/sdk'

describe('submitToOverlay on tm_color_* (attested v1), tm_mandala (σI v3), S5', () => {
  const tx = new Transaction()
  tx.addOutput({ satoshis: 1, lockingScript: LockingScript.fromHex('51') })
  tx.addOutput({ satoshis: 1, lockingScript: LockingScript.fromHex('52') })
  const BEEF = new Beef(); BEEF.mergeTransaction(tx)
  const TXID = tx.id('hex')
  const bytes = BEEF.toBinaryAtomic(TXID)
  const ID = 'c7d0f61946bc8bde6c01219c67bb99cbf2f89a39bcaea9c2ecf67c54224edb4f_0'
  const OTHER = new PrivateKey(7777)
  const steakOf = (s: Record<string, any>) => ({ send: vi.fn().mockResolvedValue(s) })

  beforeEach(() => configureMandala({ overlayUrl: OVERLAY, overlayIdentityKey: C0_KEY }))

  it('submitToOverlay refuses without an identity key (S5)', async () => {
    configureMandala({ overlayUrl: OVERLAY, overlayIdentityKey: '' })
    const f = { send: vi.fn() }
    await expect(submitToOverlay(bytes, [1], f as any, [colorTopic(ID)])).rejects.toThrow(/overlay identity key is not configured/)
    expect(f.send).not.toHaveBeenCalled()
  })

  it('S5 holds for every topic family, KYC-only included, and for an explicit empty expectedSigner', async () => {
    configureMandala({ overlayUrl: OVERLAY, overlayIdentityKey: '' })
    for (const topics of [['tm_mandala'], ['tm_mandala_kyc'], [colorTopic(ID)]]) {
      const f = { send: vi.fn() }
      await expect(submitToOverlay(bytes, undefined, f as any, topics)).rejects.toThrow(/overlay identity key is not configured/)
      expect(f.send).not.toHaveBeenCalled()
    }
    configureMandala({ overlayIdentityKey: C0_KEY })
    const f = { send: vi.fn() }
    await expect(submitToOverlay(bytes, undefined, f as any, [colorTopic(ID)], '')).rejects.toThrow(/overlay identity key is not configured/)
    expect(f.send).not.toHaveBeenCalled()
  })

  it('submitAndBroadcast fails closed without an identity key: no send, no broadcast, no journal', async () => {
    configureMandala({ overlayUrl: OVERLAY, overlayIdentityKey: '' })
    const f = { send: vi.fn() }
    const wallet = { createAction: vi.fn(), abortAction: vi.fn().mockResolvedValue({}) }
    await expect(submitAndBroadcast(wallet as any, { tx: bytes, txid: TXID }, undefined, 'ref-1', f as any, [colorTopic(ID)]))
      .rejects.toThrow(/overlay identity key is not configured/)
    expect(f.send).not.toHaveBeenCalled()
    expect(wallet.createAction).not.toHaveBeenCalled()
    expect(await journalList()).toEqual([])
  })

  it('an attested entry resolves with the verified attestation', async () => {
    const steak = await signedSteak(TXID, { [colorTopic(ID)]: [0, 1] })
    const res = await submitToOverlay(bytes, undefined, steakOf(steak) as any, [colorTopic(ID)])
    expect(res.topic).toBe(colorTopic(ID))
    expect(res.outputsToAdmit).toEqual([0, 1])
    expect(res.attestation).toEqual({
      txid: TXID, outputs: [0, 1], signer: C0_KEY, signature: steak[colorTopic(ID)].admissionSignature
    })
  })

  it('verifies against an explicit expectedSigner instead of the configured key', async () => {
    const steak = await signedSteak(TXID, { [colorTopic(ID)]: [0] }, OTHER)
    await expect(submitToOverlay(bytes, undefined, steakOf(steak) as any, [colorTopic(ID)]))
      .rejects.toMatchObject({ code: 'ERR_BAD_ADMISSION', retryable: true })
    await expect(submitToOverlay(bytes, undefined, steakOf(steak) as any, [colorTopic(ID)], OTHER.toPublicKey().toString()))
      .resolves.toMatchObject({ outputsToAdmit: [0] })
  })

  it('a σI v3 signature on tm_color_<id> is ERR_BAD_ADMISSION (no fallback between schemes)', async () => {
    const sig = U.toHex(new PrivateKey(5555).sign(U.toArray(admissionMessageV3(colorTopic(ID), TXID, [0]), 'utf8')).toDER() as number[])
    const steak = { [colorTopic(ID)]: { outputsToAdmit: [0], admissionSignature: sig, admissionIdentityKey: C0_KEY } }
    await expect(submitToOverlay(bytes, undefined, steakOf(steak) as any, [colorTopic(ID)]))
      .rejects.toMatchObject({ code: 'ERR_BAD_ADMISSION', retryable: true })
  })

  it('an attestation by another key is ERR_BAD_ADMISSION; an unsigned entry is ERR_NO_ADMISSION', async () => {
    const other = await signedSteak(TXID, { [colorTopic(ID)]: [0] }, OTHER)
    await expect(submitToOverlay(bytes, undefined, steakOf(other) as any, [colorTopic(ID)]))
      .rejects.toMatchObject({ code: 'ERR_BAD_ADMISSION', retryable: true })
    const unsigned = { [colorTopic(ID)]: { outputsToAdmit: [0], coinsToRetain: [] } }
    await expect(submitToOverlay(bytes, undefined, steakOf(unsigned) as any, [colorTopic(ID)]))
      .rejects.toMatchObject({ code: 'ERR_NO_ADMISSION', retryable: true })
  })

  it('an attestation whose signer claims the expected key but was signed by another is ERR_BAD_ADMISSION', async () => {
    const steak = await signedSteak(TXID, { [colorTopic(ID)]: [0] }, OTHER)
    steak[colorTopic(ID)].admissionIdentityKey = C0_KEY
    await expect(submitToOverlay(bytes, undefined, steakOf(steak) as any, [colorTopic(ID)]))
      .rejects.toMatchObject({ code: 'ERR_BAD_ADMISSION' })
  })

  it('a non-canonical (unsorted) admitted set on a color topic is ERR_BAD_ADMISSION, never re-sorted', async () => {
    const steak = await signedSteak(TXID, { [colorTopic(ID)]: [0, 1] })
    steak[colorTopic(ID)].outputsToAdmit = [1, 0]
    await expect(submitToOverlay(bytes, undefined, steakOf(steak) as any, [colorTopic(ID)]))
      .rejects.toMatchObject({ code: 'ERR_BAD_ADMISSION' })
  })

  it('an attestation for another txid is ERR_BAD_ADMISSION', async () => {
    const steak = await signedSteak('ab'.repeat(32), { [colorTopic(ID)]: [0] })
    await expect(submitToOverlay(bytes, undefined, steakOf(steak) as any, [colorTopic(ID)]))
      .rejects.toMatchObject({ code: 'ERR_BAD_ADMISSION' })
  })

  it('a tm_mandala entry carrying an attested-format signature is ERR_BAD_ADMISSION', async () => {
    const sig = await signAttestation(new ProtoWallet(new PrivateKey(5555)), ID, TXID, [0])
    const steak = { tm_mandala: { outputsToAdmit: [0], admissionSignature: sig, admissionIdentityKey: C0_KEY } }
    await expect(submitToOverlay(bytes, undefined, steakOf(steak) as any, ['tm_mandala']))
      .rejects.toMatchObject({ code: 'ERR_BAD_ADMISSION', retryable: true })
  })

  it('deploy topics [TOPIC, colorTopic(`${txid}_0`)]: both verified, primary is the color topic', async () => {
    const id = `${TXID}_0`
    const topics = ['tm_mandala', colorTopic(id)]
    const steak = await signedSteak(TXID, { tm_mandala: [0], [colorTopic(id)]: [0] })
    const res = await submitToOverlay(bytes, undefined, steakOf(steak) as any, topics)
    expect(res.topic).toBe(colorTopic(id))
    expect(res.attestation).toMatchObject({ txid: TXID, outputs: [0], signer: C0_KEY })
    // σI v3 on tm_mandala is checked too.
    const bad = await signedSteak(TXID, { tm_mandala: [0], [colorTopic(id)]: [0] })
    bad.tm_mandala.admissionSignature = signSigmaV3(TXID, [0], OTHER)
    await expect(submitToOverlay(bytes, undefined, steakOf(bad) as any, topics)).rejects.toMatchObject({ code: 'ERR_BAD_ADMISSION' })
  })

  it('deploy topics with tm_mandala admitting [] reject', async () => {
    const id = `${TXID}_0`
    const steak = await signedSteak(TXID, { tm_mandala: [], [colorTopic(id)]: [0] })
    await expect(submitToOverlay(bytes, undefined, steakOf(steak) as any, ['tm_mandala', colorTopic(id)])).rejects.toThrow(/overlay rejected/)
  })

  it('a color topic missing from the STEAK or admitting [] rejects', async () => {
    await expect(submitToOverlay(bytes, undefined, steakOf({}) as any, [colorTopic(ID)])).rejects.toThrow(/overlay rejected/)
    const steak = await signedSteak(TXID, { [colorTopic(ID)]: [] })
    await expect(submitToOverlay(bytes, undefined, steakOf(steak) as any, [colorTopic(ID)])).rejects.toThrow(/overlay rejected/)
  })

  it('a non-tm_mandala primary carries no attestation (σI v3 receipt fields only)', async () => {
    const steak = await signedSteak(TXID, { tm_mandala: [0] })
    const res = await submitToOverlay(bytes, undefined, steakOf(steak) as any, ['tm_mandala'])
    expect(res).toMatchObject({ topic: 'tm_mandala', outputsToAdmit: [0], admissionIdentityKey: C0_KEY })
    expect(res.attestation).toBeUndefined()
  })

  it('refuses legacy tm_<txid> and unknown topics before sending', async () => {
    for (const t of ['tm_' + 'c'.repeat(64), 'tm_other', colorTopic(ID).toUpperCase(), `tm_color_${'c'.repeat(64)}_01`]) {
      const f = { send: vi.fn() }
      await expect(submitToOverlay(bytes, undefined, f as any, [t])).rejects.toThrow(TypeError)
      expect(f.send).not.toHaveBeenCalled()
    }
  })

  it('tm_mandala_kyc as the sole topic is unsigned and needs no parseable BEEF', async () => {
    const steak = await signedSteak(TXID, { tm_mandala_kyc: [0] })
    await expect(submitToOverlay([1, 2, 3], undefined, steakOf(steak) as any, ['tm_mandala_kyc'])).resolves.toMatchObject({ outputsToAdmit: [0] })
  })

  it('facilitator frames off-chain values iff non-empty', async () => {
    const ok = { ok: true, status: 200, text: async () => '{}' }
    const fetchImpl = vi.fn().mockResolvedValue(ok)
    const beef = [1, 2, 3]
    await createOverlayFacilitator(fetchImpl).send(OVERLAY, { beef, topics: ['tm_mandala'], offChainValues: [] })
    let [, init] = fetchImpl.mock.calls[0]
    expect(init.headers['x-includes-off-chain-values']).toBeUndefined()
    expect([...init.body]).toEqual(beef)
    await createOverlayFacilitator(fetchImpl).send(OVERLAY, { beef, topics: ['tm_mandala'], offChainValues: [7, 8] })
    ;[, init] = fetchImpl.mock.calls[1]
    expect(init.headers['x-includes-off-chain-values']).toBe('true')
    expect([...init.body]).toEqual([beef.length, ...beef, 7, 8])
  })
})

describe('submitAndBroadcast — holdRetryable: false (receipt-bearing txs)', () => {
  // A payout or reissue carries a recipient receipt whose inputs exist only in
  // memory. Holding a retryable refusal would let reconcile re-POST and
  // broadcast the tx later with no receipt ever sent (a stranded output) and
  // invite the operator to pay again. So such a tx takes the final path.
  const signed = { tx: BEEF, txid: TXID }
  const refusing = (code = 'ERR_PAUSED'): any => ({
    send: vi.fn().mockRejectedValue(new OverlayRefusedError({ code, httpStatus: 409 }))
  })

  it('a retryable refusal aborts the action, journals nothing and keeps the code', async () => {
    const wallet = { createAction: vi.fn(), abortAction: vi.fn().mockResolvedValue({ aborted: true }) }
    const err = await submitAndBroadcast(wallet as any, signed, [7], 'ref-1', refusing(), [colorTopicOf()], { holdRetryable: false })
      .then(() => undefined, (e: unknown) => e)
    expect(err).toBeInstanceOf(OverlayRefusedError)
    expect(err).toMatchObject({ code: 'ERR_PAUSED', retryable: true })
    expect(String((err as Error).message)).toMatch(/nothing was committed/)
    expect(wallet.abortAction).toHaveBeenCalledWith({ reference: 'ref-1' })
    expect(wallet.createAction).not.toHaveBeenCalled()
    expect(await journalList()).toEqual([])
  })

  it('a failed abort journals an abort entry, never a retryable one', async () => {
    const wallet = { createAction: vi.fn(), abortAction: vi.fn().mockRejectedValue(new Error('wallet down')) }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', refusing('ERR_FROZEN'), [colorTopicOf()], { holdRetryable: false }))
      .rejects.toMatchObject({ code: 'ERR_FROZEN', retryable: true })
    expect(await journalList()).toMatchObject([{ txid: TXID, stage: 'abort', reference: 'ref-1' }])
  })

  it('deferred item 3: a journal fault on the hold path never replaces the unknown-outcome refusal', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {})
    const mem = memoryStorage()
    configureStorage({ ...mem, setItem: async () => { throw new Error('disk full') } })
    try {
      const wallet = { createAction: vi.fn(), abortAction: vi.fn() }
      const facilitator = { send: vi.fn().mockRejectedValue(new OverlayRefusedError({ code: 'ERR_UNAVAILABLE', httpStatus: 503 })) }
      const err = await submitAndBroadcast(wallet as any, signed, [7], 'ref-1', facilitator as any, [colorTopicOf()], { holdRetryable: false })
        .then(() => undefined, (e: unknown) => e)
      expect(err).toBeInstanceOf(OverlayRefusedError)
      expect(err).toMatchObject({ code: 'ERR_UNAVAILABLE', outcome: 'unknown' })
      expect(wallet.abortAction).not.toHaveBeenCalled()
    } finally {
      configureStorage(null)
    }
  })

  it('a typed 4xx verdict proves nothing was applied (outcome refused)', async () => {
    const wallet = { createAction: vi.fn(), abortAction: vi.fn().mockResolvedValue({ aborted: true }) }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', refusing('ERR_PAUSED'), [colorTopicOf()], { holdRetryable: false }))
      .rejects.toMatchObject({ code: 'ERR_PAUSED', outcome: 'refused' })
    expect(wallet.abortAction).toHaveBeenCalledWith({ reference: 'ref-1' })
  })

  // An ambiguous outcome: the overlay may have folded (and broadcast) these
  // bytes. The action is never aborted and the error never says "nothing was
  // committed": the entry is journaled for reconcile to settle.
  const expectHeldUnknown = async (facilitator: any, code: string): Promise<void> => {
    const wallet = { createAction: vi.fn(), abortAction: vi.fn().mockResolvedValue({ aborted: true }) }
    const err = await submitAndBroadcast(wallet as any, signed, [7], 'ref-1', facilitator, [colorTopicOf()], { holdRetryable: false })
      .then(() => undefined, (e: unknown) => e)
    expect(err).toBeInstanceOf(OverlayRefusedError)
    expect(err).toMatchObject({ code, outcome: 'unknown' })
    expect(String((err as Error).message)).toMatch(/outcome unknown/)
    expect(String((err as Error).message)).not.toMatch(/nothing was committed/)
    expect(wallet.abortAction).not.toHaveBeenCalled()
    expect(wallet.createAction).not.toHaveBeenCalled()
    expect(await journalList()).toMatchObject([{
      txid: TXID, stage: 'retryable', reference: 'ref-1', code,
      submit: { txHex: BEEF_HEX, offChainHex: '07', topics: [colorTopicOf()] }
    }])
  }

  it('a 200 STEAK that admitted outputs but carries no signature: held, outcome unknown', async () => {
    await expectHeldUnknown({ send: vi.fn().mockResolvedValue({ [colorTopicOf()]: { outputsToAdmit: [0] } }) }, 'ERR_NO_ADMISSION')
  })

  it('a transport fault after the send: held, outcome unknown', async () => {
    await expectHeldUnknown({ send: vi.fn().mockRejectedValue(new Error('socket hang up')) }, 'ERR_UNAVAILABLE')
  })

  it('a typed 503 ERR_UNAVAILABLE: held, outcome unknown', async () => {
    const fetchImpl = vi.fn().mockResolvedValue({
      ok: false, status: 503, text: async () => JSON.stringify({ status: 'error', code: 'ERR_UNAVAILABLE', retryable: true })
    })
    await expectHeldUnknown(createOverlayFacilitator(fetchImpl), 'ERR_UNAVAILABLE')
  })

  it('holdRetryable: true (the default) still holds and journals the refusal', async () => {
    const wallet = { createAction: vi.fn(), abortAction: vi.fn() }
    await expect(submitAndBroadcast(wallet as any, signed, undefined, 'ref-1', refusing(), ['tm_mandala'], { holdRetryable: true }))
      .rejects.toMatchObject({ retryable: true })
    expect(wallet.abortAction).not.toHaveBeenCalled()
    expect(await journalList()).toMatchObject([{ txid: TXID, stage: 'retryable' }])
  })
})

describe('OverlayRefusedError.outcome', () => {
  it("is 'refused' only for a typed 4xx verdict; everything else is 'unknown'", () => {
    const typed = (code: string): string => JSON.stringify({ status: 'error', code })
    expect(overlayErrorFromResponse(409, typed('ERR_PAUSED')).outcome).toBe('refused')
    expect(overlayErrorFromResponse(400, typed('ERR_CONSERVATION')).outcome).toBe('refused')
    expect(overlayErrorFromResponse(503, typed('ERR_UNAVAILABLE')).outcome).toBe('unknown')
    expect(overlayErrorFromResponse(500, typed('ERR_PAUSED')).outcome).toBe('unknown')
    expect(overlayErrorFromResponse(409, 'not json').outcome).toBe('unknown')
    expect(overlayErrorFromResponse(400, '').outcome).toBe('unknown')
    expect(overlayErrorFromResponse(409, typed('ERR_UNAVAILABLE')).outcome).toBe('unknown')
    expect(new OverlayRefusedError({ code: 'ERR_NO_ADMISSION', httpStatus: 200 }).outcome).toBe('unknown')
    expect(new OverlayRefusedError({ code: 'ERR_UNAVAILABLE', httpStatus: 0 }).outcome).toBe('unknown')
  })
})

function colorTopicOf (): string {
  return `tm_color_${'c'.repeat(64)}_0`
}
