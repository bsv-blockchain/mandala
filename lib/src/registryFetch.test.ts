import { describe, it, expect, vi, beforeEach } from 'vitest'
import { PrivateKey, ProtoWallet } from '@bsv/sdk'
import { configureMandala } from './constants.js'
import { fetchRegistry, listRegistryAuth } from './registry.js'

const mockFetch = vi.fn()
vi.stubGlobal('fetch', mockFetch)

const rows = [
  { identityKey: '02aa', status: 'admitted', txid: 't', outputIndex: 0, admitSeq: 1, createdAt: '2026-01-01' }
]
const wallet = new ProtoWallet(PrivateKey.fromHex('66'.repeat(32)))
const OVERLAY_KEY = PrivateKey.fromHex('0a'.repeat(32)).toPublicKey().toString()

describe('fetchRegistry', () => {
  beforeEach(() => {
    mockFetch.mockReset()
    configureMandala({ overlayUrl: 'https://test-overlay', overlayIdentityKey: OVERLAY_KEY })
  })

  it('GETs /admin/registry signed by the wallet (identity-bearing route) and parses rows', async () => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => rows })
    const out = await fetchRegistry(wallet)
    expect(mockFetch).toHaveBeenCalledTimes(1)
    const [url, init] = mockFetch.mock.calls[0]
    expect(url).toBe('https://test-overlay/admin/registry')
    expect(init.headers['X-Mandala-Identity']).toBe(PrivateKey.fromHex('66'.repeat(32)).toPublicKey().toString())
    expect(init.headers['X-Mandala-Signature']).toMatch(/^30[0-9a-f]+$/)
    expect(init.headers.Authorization).toBeUndefined()
    expect(out).toHaveLength(1)
    expect(out[0].identityKey).toBe('02aa')
  })

  it('throws on a non-ok response', async () => {
    mockFetch.mockResolvedValueOnce({ ok: false, status: 500 })
    await expect(fetchRegistry(wallet)).rejects.toThrow('500')
  })

  it('names a clock-skew 401', async () => {
    mockFetch.mockResolvedValueOnce({ ok: false, status: 401, json: async () => ({ error: 'unauthorized', code: 'ERR_ADMIN_CLOCK_SKEW' }) })
    await expect(fetchRegistry(wallet)).rejects.toThrow(/clock/)
  })

  it('throws before fetching when configureMandala has not set the overlay URL', async () => {
    configureMandala({ overlayUrl: '' })
    await expect(fetchRegistry(wallet)).rejects.toThrow(/configureMandala/)
    expect(mockFetch).not.toHaveBeenCalled()
  })

  it('throws before fetching when the overlay identity key (the signature counterparty) is not configured', async () => {
    configureMandala({ overlayIdentityKey: '' })
    await expect(fetchRegistry(wallet)).rejects.toThrow(/overlayIdentityKey/)
    expect(mockFetch).not.toHaveBeenCalled()
  })
})

describe('listRegistryAuth falls back to the basket only when the overlay cannot be reached', () => {
  const stale = `${'aa'.repeat(32)}.0`
  const live = `${'bb'.repeat(32)}.0`
  const ci = (authKeyID: string) => JSON.stringify({ type: 'mandala-registry', authKeyID, tokenId: '' })
  const issuerWallet = () => Object.assign(new ProtoWallet(PrivateKey.fromHex('66'.repeat(32))), {
    listOutputs: vi.fn().mockResolvedValue({
      outputs: [{ outpoint: stale, customInstructions: ci('k1') }, { outpoint: live, customInstructions: ci('k2') }]
    })
  })

  beforeEach(() => {
    mockFetch.mockReset()
    configureMandala({ overlayUrl: 'https://test-overlay', overlayIdentityKey: OVERLAY_KEY })
  })

  it('uses the overlay head when the signed read succeeds', async () => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => [{ identityKey: '02aa', status: 'admitted', txid: 'bb'.repeat(32), outputIndex: 0, admitSeq: 1, createdAt: '' }] })
    expect((await listRegistryAuth(issuerWallet() as any))?.authOutpoint).toBe(live)
  })

  it.each([
    ['a network error', () => mockFetch.mockRejectedValueOnce(new TypeError('Failed to fetch'))],
    ['a 503', () => mockFetch.mockResolvedValueOnce({ ok: false, status: 503, json: async () => ({}) })]
  ])('guesses from the basket on %s', async (_, arrange) => {
    arrange()
    expect((await listRegistryAuth(issuerWallet() as any))?.authOutpoint).toBe(stale)
  })

  it.each([401, 403])('rethrows a %s instead of guessing', async status => {
    mockFetch.mockResolvedValueOnce({ ok: false, status, json: async () => ({ error: 'unauthorized' }) })
    await expect(listRegistryAuth(issuerWallet() as any)).rejects.toThrow(String(status))
  })

  it('rethrows a signing failure instead of guessing', async () => {
    const w = issuerWallet()
    vi.spyOn(w, 'createSignature').mockRejectedValueOnce(new Error('user dismissed the prompt'))
    await expect(listRegistryAuth(w as any)).rejects.toThrow(/dismissed/)
    expect(mockFetch).not.toHaveBeenCalled()
  })
})
