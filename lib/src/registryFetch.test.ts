import { describe, it, expect, vi, beforeEach } from 'vitest'
import { PrivateKey, ProtoWallet } from '@bsv/sdk'
import { configureMandala } from './constants.js'
import { fetchRegistry } from './registry.js'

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
    configureMandala({ overlayUrl: 'http://test-overlay', overlayIdentityKey: OVERLAY_KEY })
  })

  it('GETs /admin/registry signed by the wallet (identity-bearing route) and parses rows', async () => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => rows })
    const out = await fetchRegistry(wallet)
    expect(mockFetch).toHaveBeenCalledTimes(1)
    const [url, init] = mockFetch.mock.calls[0]
    expect(url).toBe('http://test-overlay/admin/registry')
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
