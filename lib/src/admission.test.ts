import { describe, it, expect, vi, beforeEach } from 'vitest'
import { Hash, PrivateKey, ProtoWallet, Utils } from '@bsv/sdk'
import { configureMandala } from './constants.js'
import {
  ADMISSION_PREFIX,
  admissionDigestV3,
  admissionMessageV3,
  verifyAdmission,
  fetchAdmission,
  payloadHash,
  verifyFetchedAdmission
} from './admission.js'

// A known key, so the vectors below are reproducible byte-for-byte.
const PRIV = PrivateKey.fromHex('00000000000000000000000000000000000000000000000000000000000000a1')
const KEY = PRIV.toPublicKey().toString()
const TXID = 'a'.repeat(64)
const OTHER_TXID = 'b'.repeat(64)
// σI v3 is scoped to the tm_mandala registry topic (C§3); token topics are attested v1.
const T = 'tm_mandala'
const LEGACY_T = 'tm_' + 'c'.repeat(64)

/** σ_I as both overlays mint it: ECDSA over SHA-256(message), DER hex. */
const sign = (message: string): string => {
  const der = PRIV.sign(Utils.toArray(message, 'utf8')).toDER()
  return typeof der === 'string' ? der : Utils.toHex(der)
}

describe('admissionDigestV3 (σI v3)', () => {
  it('is SHA-256 over "mandala-admit:v3:<topic>:<txid>:<ascending,comma,joined>"', () => {
    expect(admissionMessageV3(T, TXID, [0, 2, 3])).toBe(`${ADMISSION_PREFIX}${T}:${TXID}:0,2,3`)
    expect(admissionDigestV3(T, TXID, [0, 2, 3]))
      .toEqual(Hash.sha256(Utils.toArray(`${ADMISSION_PREFIX}${T}:${TXID}:0,2,3`, 'utf8')))
  })

  it('canonicalizes by sorting ascending, so caller order cannot change the digest', () => {
    expect(admissionDigestV3(T, TXID, [3, 0, 2])).toEqual(admissionDigestV3(T, TXID, [0, 2, 3]))
  })

  it('renders a single admitted output without a separator', () => {
    expect(admissionMessageV3(T, TXID, [0])).toBe(`${ADMISSION_PREFIX}${T}:${TXID}:0`)
  })

  it('refuses an empty set — no admitted outputs means no signature exists', () => {
    expect(() => admissionDigestV3(T, TXID, [])).toThrow(/outputsToAdmit/)
  })

  it('refuses a txid that is not 64 lowercase hex (an uppercase one would silently mis-verify)', () => {
    expect(() => admissionDigestV3(T, TXID.toUpperCase(), [0])).toThrow(/txid/)
    expect(() => admissionDigestV3(T, 'abc', [0])).toThrow(/txid/)
  })

  it('refuses a non-integer or negative output index', () => {
    expect(() => admissionDigestV3(T, TXID, [0, -1])).toThrow(/outputsToAdmit/)
    expect(() => admissionDigestV3(T, TXID, [1.5])).toThrow(/outputsToAdmit/)
  })
})

describe('verifyAdmission', () => {
  const signature = sign(`${ADMISSION_PREFIX}${T}:${TXID}:0,2,3`)

  it('accepts the overlay signature over the exact admitted set', () => {
    expect(verifyAdmission({ topic: T, txid: TXID, outputsToAdmit: [0, 2, 3], signature, signerKey: KEY })).toBe(true)
  })

  it('accepts DER bytes as well as DER hex', () => {
    const bytes = Utils.toArray(signature, 'hex')
    expect(verifyAdmission({ topic: T, txid: TXID, outputsToAdmit: [0, 2, 3], signature: bytes, signerKey: KEY })).toBe(true)
    expect(verifyAdmission({ topic: T, txid: TXID, outputsToAdmit: [0, 2, 3], signature: new Uint8Array(bytes), signerKey: KEY })).toBe(true)
  })

  it('accepts the admitted set in any caller order (it is canonicalized)', () => {
    expect(verifyAdmission({ topic: T, txid: TXID, outputsToAdmit: [3, 2, 0], signature, signerKey: KEY })).toBe(true)
  })

  it('rejects a signature minted over a NON-canonical (unsorted) ordering', () => {
    const wrongOrder = sign(`${ADMISSION_PREFIX}${T}:${TXID}:3,2,0`)
    expect(verifyAdmission({ topic: T, txid: TXID, outputsToAdmit: [0, 2, 3], signature: wrongOrder, signerKey: KEY })).toBe(false)
  })

  it('rejects a subset of the signed admitted set (the phantom-coin guard)', () => {
    expect(verifyAdmission({ topic: T, txid: TXID, outputsToAdmit: [0, 2], signature, signerKey: KEY })).toBe(false)
  })

  it('rejects a superset of the signed admitted set', () => {
    expect(verifyAdmission({ topic: T, txid: TXID, outputsToAdmit: [0, 1, 2, 3], signature, signerKey: KEY })).toBe(false)
  })

  it('rejects the same signature replayed against another txid', () => {
    expect(verifyAdmission({ topic: T, txid: OTHER_TXID, outputsToAdmit: [0, 2, 3], signature, signerKey: KEY })).toBe(false)
  })

  it('rejects a signature from a different key', () => {
    const other = PrivateKey.fromHex('00000000000000000000000000000000000000000000000000000000000000b2')
    expect(verifyAdmission({
      topic: T, txid: TXID, outputsToAdmit: [0, 2, 3], signature, signerKey: other.toPublicKey().toString()
    })).toBe(false)
  })

  it('returns false (never throws) on malformed input', () => {
    expect(verifyAdmission({ topic: T, txid: TXID, outputsToAdmit: [0, 2, 3], signature: 'not-der', signerKey: KEY })).toBe(false)
    expect(verifyAdmission({ topic: T, txid: TXID, outputsToAdmit: [0, 2, 3], signature, signerKey: 'nope' })).toBe(false)
    expect(verifyAdmission({ topic: T, txid: TXID, outputsToAdmit: [], signature, signerKey: KEY })).toBe(false)
    expect(verifyAdmission({ topic: T, txid: 'short', outputsToAdmit: [0], signature, signerKey: KEY })).toBe(false)
  })
})

// ---------------------------------------------------------------------------
// fetchAdmission — GET /admin/admission/:txid (wire contract v2 §3)
// ---------------------------------------------------------------------------

const mockFetch = vi.fn()
vi.stubGlobal('fetch', mockFetch)
/** The issuer wallet every fetchAdmission call signs with (S4: the route is issuer-gated). */
const W = new ProtoWallet(PrivateKey.fromHex('66'.repeat(32)))

describe('fetchAdmission', () => {
  const signature = sign(`${ADMISSION_PREFIX}${T}:${TXID}:0,2,3`)

  beforeEach(() => {
    mockFetch.mockReset()
    configureMandala({ overlayUrl: 'https://test-overlay', overlayIdentityKey: PrivateKey.fromHex('0a'.repeat(32)).toPublicKey().toString() })
  })

  it('GETs /admin/admission/:txid signed by opts.wallet (identity-bearing route)', async () => {
    mockFetch.mockResolvedValueOnce({
      status: 200,
      ok: true,
      json: async () => ({ txid: TXID, admissions: { [T]: { outputsToAdmit: [0, 2, 3], admissionSignature: signature } }, admissionIdentityKey: KEY, at: 123 })
    })
    const wallet = new ProtoWallet(PrivateKey.fromHex('66'.repeat(32)))
    await fetchAdmission('https://test-overlay', TXID, { wallet })
    const [url, init] = mockFetch.mock.calls[0]
    expect(url).toBe('https://test-overlay/admin/admission/' + TXID)
    expect(init.headers['X-Mandala-Identity']).toBe(PrivateKey.fromHex('66'.repeat(32)).toPublicKey().toString())
    expect(init.headers['X-Mandala-Signature']).toMatch(/^30[0-9a-f]+$/)
    expect(init.headers.Authorization).toBeUndefined()
  })

  it('a wallet that cannot sign collapses to unavailable without fetching (never throws)', async () => {
    const wallet = { getPublicKey: vi.fn().mockRejectedValue(new Error('locked')), createSignature: vi.fn() }
    expect(await fetchAdmission('https://test-overlay', TXID, { wallet: wallet as any })).toEqual({ kind: 'unavailable', code: 'ERR_UNAVAILABLE', retryable: true })
    expect(mockFetch).not.toHaveBeenCalled()
  })

  it('200 → admitted, carrying signature/signerKey under the AdmissionCheck field names', async () => {
    mockFetch.mockResolvedValueOnce({
      status: 200,
      ok: true,
      json: async () => ({ txid: TXID, admissions: { [T]: { outputsToAdmit: [0, 2, 3], admissionSignature: signature } }, admissionIdentityKey: KEY, at: 123 })
    })
    const entry = await fetchAdmission('https://test-overlay', TXID, { wallet: W })
    expect(entry).toEqual({
      kind: 'admitted',
      txid: TXID,
      topic: T,
      outputsToAdmit: [0, 2, 3],
      signature,
      signerKey: KEY,
      at: 123
    })
  })

  it('410 → evicted', async () => {
    mockFetch.mockResolvedValueOnce({
      status: 410,
      ok: false,
      json: async () => ({ status: 'error', code: 'ERR_EVICTED', retryable: false, description: 'evicted' })
    })
    expect(await fetchAdmission('https://test-overlay', TXID, { wallet: W })).toEqual({ kind: 'evicted' })
  })

  it('400 with a final code → refused, forwarding spendTxid when present', async () => {
    mockFetch.mockResolvedValueOnce({
      status: 400,
      ok: false,
      json: async () => ({ status: 'error', code: 'ERR_INPUT_SPENT', retryable: false, description: 'spent', spendTxid: OTHER_TXID })
    })
    expect(await fetchAdmission('https://test-overlay', TXID, { wallet: W })).toEqual({ kind: 'refused', code: 'ERR_INPUT_SPENT', spendTxid: OTHER_TXID })
  })

  it('400 with a final code and no spendTxid → refused without the field', async () => {
    mockFetch.mockResolvedValueOnce({
      status: 400,
      ok: false,
      json: async () => ({ status: 'error', code: 'ERR_CONSERVATION', retryable: false, description: 'nope' })
    })
    const entry = await fetchAdmission('https://test-overlay', TXID, { wallet: W })
    expect(entry).toEqual({ kind: 'refused', code: 'ERR_CONSERVATION' })
    expect(entry != null && 'spendTxid' in entry).toBe(false)
  })

  it('404 → undefined (unknown txid)', async () => {
    mockFetch.mockResolvedValueOnce({ status: 404, ok: false, json: async () => ({ status: 'error', message: 'no admission on record for ' + TXID }) })
    expect(await fetchAdmission('https://test-overlay', TXID, { wallet: W })).toBeUndefined()
  })

  it('anything else (e.g. 500 / unstructured body) → unavailable, retryable', async () => {
    mockFetch.mockResolvedValueOnce({ status: 500, ok: false, json: async () => { throw new Error('not json') } })
    expect(await fetchAdmission('https://test-overlay', TXID, { wallet: W })).toEqual({ kind: 'unavailable', code: 'ERR_UNAVAILABLE', retryable: true })
  })

  it('a network/fetch throw → unavailable, retryable (never throws)', async () => {
    mockFetch.mockRejectedValueOnce(new Error('network down'))
    await expect(fetchAdmission('https://test-overlay', TXID, { wallet: W })).resolves.toEqual({ kind: 'unavailable', code: 'ERR_UNAVAILABLE', retryable: true })
  })

  // §9.1/§9.5 — a 200 without σ_I is not a verdict; it must never surface as
  // `admitted` with undefined signature/signerKey fields.
  it.each([
    ['no admissionSignature', { txid: TXID, outputsToAdmit: [0], admissionIdentityKey: KEY }],
    ['no admissionIdentityKey', { txid: TXID, outputsToAdmit: [0], admissionSignature: 'de' }],
    ['a non-string signature', { txid: TXID, admissions: { [T]: { outputsToAdmit: [0], admissionSignature: 123 } }, admissionIdentityKey: KEY }],
    ['a non-string identity key', { txid: TXID, admissions: { [T]: { outputsToAdmit: [0], admissionSignature: 'de' } }, admissionIdentityKey: { k: 1 } }],
    ['an empty signature', { txid: TXID, admissions: { [T]: { outputsToAdmit: [0], admissionSignature: '' } }, admissionIdentityKey: KEY }]
  ])('200 with %s → unavailable, never admitted and never a throw', async (_label, body) => {
    mockFetch.mockResolvedValueOnce({ status: 200, ok: true, json: async () => body })
    await expect(fetchAdmission('https://test-overlay', TXID, { wallet: W })).resolves.toEqual({
      kind: 'unavailable', code: 'ERR_UNAVAILABLE', retryable: true
    })
  })

  it('a σ_I-less 200 is safe end to end: verifyFetchedAdmission(…) is false, not a crash', async () => {
    mockFetch.mockResolvedValueOnce({
      status: 200, ok: true, json: async () => ({ txid: TXID, outputsToAdmit: [0, 2, 3] })
    })
    const entry = await fetchAdmission('https://test-overlay', TXID, { wallet: W })
    expect(verifyFetchedAdmission(entry, KEY)).toBe(false)
  })

  it('sends the payloadHash query when one is supplied (§9.3)', async () => {
    mockFetch.mockResolvedValueOnce({ status: 404, ok: false, json: async () => ({}) })
    const ph = payloadHash([1, 2, 3])
    await fetchAdmission('https://test-overlay', TXID, { wallet: W, payloadHash: ph })
    expect(mockFetch.mock.calls[0][0]).toBe(`https://test-overlay/admin/admission/${TXID}?payloadHash=${ph}`)
  })

  it('omits the query when no payloadHash is given (back-compatible call shape)', async () => {
    mockFetch.mockResolvedValueOnce({ status: 404, ok: false, json: async () => ({}) })
    await fetchAdmission('https://test-overlay', TXID, { wallet: W })
    expect(mockFetch.mock.calls[0][0]).toBe('https://test-overlay/admin/admission/' + TXID)
  })

  it.each([401, 403])('a %s is a final unauthorized result, not a retryable outage', async status => {
    mockFetch.mockResolvedValueOnce({ status, ok: false, json: async () => ({ error: 'unauthorized' }) })
    expect(await fetchAdmission('https://test-overlay', TXID, { wallet: W })).toEqual({ kind: 'unauthorized', status, retryable: false })
  })

  it('a clock-skew 401 carries its code', async () => {
    mockFetch.mockResolvedValueOnce({ status: 401, ok: false, json: async () => ({ error: 'unauthorized', code: 'ERR_ADMIN_CLOCK_SKEW' }) })
    expect(await fetchAdmission('https://test-overlay', TXID, { wallet: W })).toEqual({ kind: 'unauthorized', status: 401, code: 'ERR_ADMIN_CLOCK_SKEW', retryable: false })
  })

  it('needs no URL global (React Native safe)', async () => {
    vi.stubGlobal('URL', undefined)
    mockFetch.mockResolvedValueOnce({ status: 404, ok: false, json: async () => ({}) })
    try {
      expect(await fetchAdmission('https://test-overlay', TXID, { wallet: W })).toBeUndefined()
    } finally {
      vi.unstubAllGlobals()
      vi.stubGlobal('fetch', mockFetch)
    }
  })
})

describe('payloadHash (§9.1)', () => {
  it('is sha256 of the bytes, lowercase hex', () => {
    expect(payloadHash([1, 2, 3])).toBe(Utils.toHex(Hash.sha256([1, 2, 3])))
    expect(payloadHash([1, 2, 3])).toMatch(/^[0-9a-f]{64}$/)
  })

  it('accepts a Uint8Array and a number[] interchangeably', () => {
    expect(payloadHash(new Uint8Array([1, 2, 3]))).toBe(payloadHash([1, 2, 3]))
  })

  it('hashes an absent/empty payload to sha256("") — the both-engines convention', () => {
    const EMPTY = 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855'
    expect(payloadHash([])).toBe(EMPTY)
    expect(payloadHash(new Uint8Array(0))).toBe(EMPTY)
    expect(payloadHash(undefined as unknown as number[])).toBe(EMPTY)
  })
})

describe('verifyFetchedAdmission', () => {
  const signature = sign(`${ADMISSION_PREFIX}${T}:${TXID}:0,2,3`)
  const admitted = { kind: 'admitted' as const, txid: TXID, topic: T, outputsToAdmit: [0, 2, 3], signature, signerKey: KEY, at: 1 }

  it('true for a valid admitted entry from the expected signer', () => {
    expect(verifyFetchedAdmission(admitted, KEY)).toBe(true)
  })

  it('false when the signer key does not match the expected one', () => {
    const other = PrivateKey.fromHex('00000000000000000000000000000000000000000000000000000000000000b2').toPublicKey().toString()
    expect(verifyFetchedAdmission(admitted, other)).toBe(false)
  })

  it('false for a non-admitted entry (evicted/refused/unavailable/undefined)', () => {
    expect(verifyFetchedAdmission({ kind: 'evicted' }, KEY)).toBe(false)
    expect(verifyFetchedAdmission({ kind: 'refused', code: 'ERR_SHAPE' }, KEY)).toBe(false)
    expect(verifyFetchedAdmission({ kind: 'unavailable', code: 'ERR_UNAVAILABLE', retryable: true }, KEY)).toBe(false)
    expect(verifyFetchedAdmission(undefined, KEY)).toBe(false)
  })

  it('false when the signature does not verify (tampered admitted set)', () => {
    expect(verifyFetchedAdmission({ ...admitted, outputsToAdmit: [0, 2] }, KEY)).toBe(false)
  })

  it('false — never a throw — when the entry carries no usable signerKey', () => {
    expect(verifyFetchedAdmission({ ...admitted, signerKey: undefined as unknown as string }, KEY)).toBe(false)
    expect(verifyFetchedAdmission({ ...admitted, signerKey: 7 as unknown as string }, KEY)).toBe(false)
    expect(verifyFetchedAdmission(admitted, undefined as unknown as string)).toBe(false)
  })
})

// C§3 / BRC-207 C.0: a tm_color_<assetId> admission is the attested v1 statement,
// signed by the BRC-42 child [2,'color admission attestation'] keyID '1'.
describe('verifyFetchedAdmission per topic scheme (attested v1 vs σI v3)', () => {
  const ID = 'c7d0f61946bc8bde6c01219c67bb99cbf2f89a39bcaea9c2ecf67c54224edb4f_0'
  const TX = '05fabadb4a03eb7d5e54713824a483161a82ecc7061b124e99a13e9778131931'
  const SIGNER = '02798b81951a6a8c7ef8beda09b06a23031d7efaf37b663265e0188ab378124046'
  const LOW = '3045022100d1f48fc13a1ffd18196bcb6166aff936b8dc6cb7b0866fe9226ef1db89fb06be02203eff5870ae5215047d1d624733b29f563d5037660ce5c4ed0ce4ac52cc56758a'
  const HIGH = '3046022100d1f48fc13a1ffd18196bcb6166aff936b8dc6cb7b0866fe9226ef1db89fb06be022100c100a78f51adeafb82e29db8cc4d60a87d5ea580a262db4eb2edb23a03dfcbb7'
  const COLOR_T = `tm_color_${ID}`
  const P5555 = new PrivateKey(5555)
  const v3 = (topic: string): string => P5555.sign(Utils.toArray(`${ADMISSION_PREFIX}${topic}:${TX}:0,2`, 'utf8')).toDER('hex') as string
  const entry = (topic: string, signature: string) =>
    ({ kind: 'admitted' as const, txid: TX, topic, outputsToAdmit: [0, 2], signature, signerKey: SIGNER, at: 1 })

  it('an admitted tm_color_<id> entry with the attested C.0 signature verifies (low- and high-S)', () => {
    expect(verifyFetchedAdmission(entry(COLOR_T, LOW), SIGNER)).toBe(true)
    expect(verifyFetchedAdmission(entry(COLOR_T, HIGH), SIGNER)).toBe(true)
  })

  it('the same tm_color_<id> entry carrying a σI v3 signature does not verify', () => {
    expect(verifyFetchedAdmission(entry(COLOR_T, v3(COLOR_T)), SIGNER)).toBe(false)
  })

  it('the attested branch is exact: other signer, uppercase expected signer, unsorted set ⇒ false', () => {
    expect(verifyFetchedAdmission(entry(COLOR_T, LOW), KEY)).toBe(false)
    expect(verifyFetchedAdmission(entry(COLOR_T, LOW), SIGNER.toUpperCase())).toBe(false)
    expect(verifyFetchedAdmission({ ...entry(COLOR_T, LOW), outputsToAdmit: [2, 0] }, SIGNER)).toBe(false)
  })

  it('σI v3 verifies on tm_mandala, and an attested signature there does not', () => {
    expect(verifyFetchedAdmission(entry('tm_mandala', v3('tm_mandala')), SIGNER)).toBe(true)
    expect(verifyFetchedAdmission(entry('tm_mandala', LOW), SIGNER)).toBe(false)
  })

  it('σI v3 is refused on any other topic (legacy tm_<txid> token topics are gone)', () => {
    expect(verifyFetchedAdmission(entry(LEGACY_T, v3(LEGACY_T)), SIGNER)).toBe(false)
    expect(verifyFetchedAdmission(entry('tm_mandala_kyc', v3('tm_mandala_kyc')), SIGNER)).toBe(false)
  })
})

describe('fetchAdmission default topic (^tm_color_<64hex>_0$ | ^tm_mandala$)', () => {
  const ID = 'c'.repeat(64) + '_0'
  const COLOR_T = `tm_color_${ID}`
  const body = (admissions: Record<string, unknown>) =>
    ({ status: 200, ok: true, json: async () => ({ txid: TXID, admissions, admissionIdentityKey: KEY, at: 5 }) })
  const one = { outputsToAdmit: [0], admissionSignature: 'de' }

  beforeEach(() => {
    mockFetch.mockReset()
    configureMandala({ overlayUrl: 'https://test-overlay', overlayIdentityKey: PrivateKey.fromHex('0a'.repeat(32)).toPublicKey().toString() })
  })

  it('picks the tm_color_<id>_0 entry', async () => {
    mockFetch.mockResolvedValueOnce(body({ tm_mandala_kyc: one, [COLOR_T]: one }))
    expect((await fetchAdmission('https://test-overlay', TXID, { wallet: W })) as any).toMatchObject({ kind: 'admitted', topic: COLOR_T })
  })

  it('picks tm_mandala when no color topic is present', async () => {
    mockFetch.mockResolvedValueOnce(body({ tm_mandala_kyc: one, tm_mandala: one }))
    expect((await fetchAdmission('https://test-overlay', TXID, { wallet: W })) as any).toMatchObject({ kind: 'admitted', topic: 'tm_mandala' })
  })

  it('ignores a legacy tm_<64hex> topic and a non-_0 color topic', async () => {
    mockFetch.mockResolvedValueOnce(body({ [LEGACY_T]: one, [`tm_color_${'c'.repeat(64)}_1`]: one }))
    expect(await fetchAdmission('https://test-overlay', TXID, { wallet: W })).toEqual({ kind: 'unavailable', code: 'ERR_UNAVAILABLE', retryable: true })
  })
})
