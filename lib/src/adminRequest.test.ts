import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { PrivateKey, ProtoWallet, Utils } from '@bsv/sdk'
import { configureMandala, OVERLAY_IDENTITY_KEY_UNSET } from './constants.js'
import {
  ADMIN_REQUEST_PROTOCOL, AdminRequestError, OverlayUnreachableError, adminFetch, adminRequestMessage,
  canonicalOrigin, adminResponseError, signAdminRequest
} from './adminRequest.js'

// The overlay-go suite pins the same vector (internal/httpapi/admin_signed_test.go tsVector): issuer 0x66…, overlay
// 0x0a…, origin https://overlay.example, so both sides agree on the message bytes, the BRC-43 derivation and the
// header encoding.
const issuer = PrivateKey.fromHex('66'.repeat(32))
const overlay = PrivateKey.fromHex('0a'.repeat(32))
const OVERLAY_KEY = overlay.toPublicKey().toString()
const VECTOR = {
  url: 'https://overlay.example/admin/activity?tokenId=' + 'ab'.repeat(32) + '_0&limit=100',
  timestamp: 1765000000000,
  nonce: '000102030405060708090a0b0c0d0e0f',
  signature: '304402207d1f5d61632db603fc8722e360f6e92570bcfa840e41daf939392530c5a7cd84022026ec3a1edd710a3121b0ddc6136a9392535cdada5e88d2a600887bdba5e7729b'
}

const mockFetch = vi.fn()
vi.stubGlobal('fetch', mockFetch)

/** Verifies headers the way the overlay does: overlay key, counterparty = the claimed identity, its own origin. */
async function overlayAccepts (origin: string, method: string, target: string, h: Record<string, string>): Promise<boolean> {
  const { valid } = await new ProtoWallet(overlay).verifySignature({
    protocolID: ADMIN_REQUEST_PROTOCOL,
    keyID: h['X-Mandala-Nonce'],
    counterparty: h['X-Mandala-Identity'],
    data: Utils.toArray(adminRequestMessage(origin, method, target, h['X-Mandala-Timestamp'], h['X-Mandala-Nonce']), 'utf8'),
    signature: Utils.toArray(h['X-Mandala-Signature'], 'hex')
  }).catch(() => ({ valid: false }))
  return valid
}

describe('signAdminRequest', () => {
  beforeEach(() => {
    mockFetch.mockReset()
    configureMandala({ overlayUrl: 'https://test-overlay', overlayIdentityKey: OVERLAY_KEY })
  })
  afterEach(() => { vi.unstubAllGlobals(); vi.stubGlobal('fetch', mockFetch) })

  it('produces the shared Go/TS vector byte for byte', async () => {
    const h = await signAdminRequest(new ProtoWallet(issuer), 'GET', VECTOR.url, { timestamp: VECTOR.timestamp, nonce: VECTOR.nonce })
    expect(h).toEqual({
      'X-Mandala-Identity': issuer.toPublicKey().toString(),
      'X-Mandala-Timestamp': String(VECTOR.timestamp),
      'X-Mandala-Nonce': VECTOR.nonce,
      'X-Mandala-Signature': VECTOR.signature
    })
  })

  it('signs the origin, path and query as sent, with a fresh nonce and the current time', async () => {
    const before = Date.now()
    const a = await signAdminRequest(new ProtoWallet(issuer), 'GET', 'https://test-overlay/admin/registry')
    const b = await signAdminRequest(new ProtoWallet(issuer), 'GET', 'https://test-overlay/admin/registry')
    expect(a['X-Mandala-Nonce']).toMatch(/^[0-9a-f]{32}$/)
    expect(a['X-Mandala-Nonce']).not.toBe(b['X-Mandala-Nonce'])
    const ts = Number(a['X-Mandala-Timestamp'])
    expect(ts).toBeGreaterThanOrEqual(before)
    expect(ts).toBeLessThanOrEqual(Date.now())
    expect(await overlayAccepts('https://test-overlay', 'GET', '/admin/registry', a)).toBe(true)
    expect(await overlayAccepts('https://test-overlay', 'GET', '/admin/registry?x=1', a)).toBe(false)
    // Another overlay sharing the key refuses it: the origin is signed.
    expect(await overlayAccepts('https://other.example', 'GET', '/admin/registry', a)).toBe(false)
  })

  it('keeps a bare trailing "?" in the signed target, as fetch sends it', async () => {
    const h = await signAdminRequest(new ProtoWallet(issuer), 'GET', 'https://test-overlay/admin/registry?')
    expect(await overlayAccepts('https://test-overlay', 'GET', '/admin/registry?', h)).toBe(true)
  })

  it('drops the fragment and signs "/" for an empty path', async () => {
    const h = await signAdminRequest(new ProtoWallet(issuer), 'GET', 'https://test-overlay?x=1#frag')
    expect(await overlayAccepts('https://test-overlay', 'GET', '/?x=1', h)).toBe(true)
  })

  it('needs no URL global (React Native safe)', async () => {
    vi.stubGlobal('URL', undefined)
    const h = await signAdminRequest(new ProtoWallet(issuer), 'GET', 'https://test-overlay/admin/registry')
    vi.unstubAllGlobals()
    expect(await overlayAccepts('https://test-overlay', 'GET', '/admin/registry', h)).toBe(true)
  })

  it('refuses a URL that is not absolute http(s)', async () => {
    await expect(signAdminRequest(new ProtoWallet(issuer), 'GET', '/admin/registry')).rejects.toThrow(/http/)
    await expect(signAdminRequest(new ProtoWallet(issuer), 'GET', 'ftp://test-overlay/admin/registry')).rejects.toThrow(/http/)
  })

  it('refuses before touching the wallet when the overlay identity key is not configured', async () => {
    configureMandala({ overlayIdentityKey: '' })
    const wallet = new ProtoWallet(issuer)
    const spy = vi.spyOn(wallet, 'createSignature')
    await expect(signAdminRequest(wallet, 'GET', 'https://test-overlay/admin/registry')).rejects.toThrow(OVERLAY_IDENTITY_KEY_UNSET)
    expect(spy).not.toHaveBeenCalled()
  })
})

describe('canonicalOrigin (same table as overlay-go TestCanonicalOrigin)', () => {
  it.each([
    ['https://Overlay.Example/x?y', 'https://overlay.example'],
    ['https://overlay.example:443/', 'https://overlay.example'],
    ['http://localhost:80', 'http://localhost'],
    ['http://127.0.0.1:8081/', 'http://127.0.0.1:8081'],
    ['HTTP://user@host:9/', 'http://host:9'],
    ['http://[::1]:8081', 'http://[::1]:8081']
  ])('%s → %s', (input, want) => {
    expect(canonicalOrigin(input)).toBe(want)
  })
})

describe('adminFetch', () => {
  beforeEach(() => {
    mockFetch.mockReset()
    configureMandala({ overlayUrl: 'https://test-overlay', overlayIdentityKey: OVERLAY_KEY })
  })

  it('GETs the URL exactly as given, with signed headers the overlay accepts', async () => {
    mockFetch.mockResolvedValueOnce({ ok: true })
    await adminFetch(new ProtoWallet(issuer), 'https://test-overlay/admin/activity?tokenId=tx+id_0&limit=5')
    expect(mockFetch).toHaveBeenCalledTimes(1)
    const [url, init] = mockFetch.mock.calls[0]
    expect(url).toBe('https://test-overlay/admin/activity?tokenId=tx+id_0&limit=5')
    expect(init.headers.Authorization).toBeUndefined()
    expect(await overlayAccepts('https://test-overlay', 'GET', '/admin/activity?tokenId=tx+id_0&limit=5', init.headers)).toBe(true)
  })

  it('reports a transport failure as OverlayUnreachableError, and a signing failure as itself', async () => {
    mockFetch.mockRejectedValueOnce(new TypeError('Failed to fetch'))
    await expect(adminFetch(new ProtoWallet(issuer), 'https://test-overlay/admin/registry')).rejects.toBeInstanceOf(OverlayUnreachableError)
    const locked = { getPublicKey: vi.fn().mockRejectedValue(new Error('user dismissed')), createSignature: vi.fn() }
    const err = await adminFetch(locked as any, 'https://test-overlay/admin/registry').catch(e => e)
    expect(err).not.toBeInstanceOf(OverlayUnreachableError)
    expect(String(err)).toMatch(/dismissed/)
  })
})

describe('adminResponseError', () => {
  it('names a clock-skew refusal', async () => {
    const e = await adminResponseError({ status: 401, json: async () => ({ error: 'unauthorized', code: 'ERR_ADMIN_CLOCK_SKEW' }) } as any, 'registry fetch')
    expect(e).toBeInstanceOf(AdminRequestError)
    expect(e.status).toBe(401)
    expect(e.code).toBe('ERR_ADMIN_CLOCK_SKEW')
    expect(e.message).toMatch(/registry fetch failed: 401/)
    expect(e.message).toMatch(/clock/)
  })

  it('keeps a plain status when the body is unreadable', async () => {
    const e = await adminResponseError({ status: 500 } as any, 'activity fetch')
    expect(e.message).toBe('activity fetch failed: 500')
    expect(e.code).toBeUndefined()
  })
})
