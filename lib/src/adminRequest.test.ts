import { describe, it, expect, vi, beforeEach } from 'vitest'
import { PrivateKey, ProtoWallet, Utils } from '@bsv/sdk'
import { configureMandala, OVERLAY_IDENTITY_KEY_UNSET } from './constants.js'
import { ADMIN_REQUEST_PROTOCOL, adminFetch, adminRequestMessage, signAdminRequest } from './adminRequest.js'

// The overlay-go suite pins the same vector (internal/httpapi/admin_signed_test.go tsVector): issuer 0x66…, overlay
// 0x0a…, so both sides agree on the message bytes, the BRC-43 derivation and the header encoding.
const issuer = PrivateKey.fromHex('66'.repeat(32))
const overlay = PrivateKey.fromHex('0a'.repeat(32))
const OVERLAY_KEY = overlay.toPublicKey().toString()
const VECTOR = {
  url: 'http://test-overlay/admin/activity?assetId=a.0&limit=100',
  timestamp: 1765000000000,
  nonce: '000102030405060708090a0b0c0d0e0f',
  signature: '304402207f035445d4672aa1c2c77cb0cf9072ed059d76b1384a998a69901386fd0d2f94022003a56509368a532471f1389081791306eb1d4bd5b4d29b912d90041d22491160'
}

const mockFetch = vi.fn()
vi.stubGlobal('fetch', mockFetch)

/** Verifies headers the way the overlay does: overlay key, counterparty = the claimed identity. */
async function overlayAccepts (method: string, target: string, h: Record<string, string>): Promise<boolean> {
  const { valid } = await new ProtoWallet(overlay).verifySignature({
    protocolID: ADMIN_REQUEST_PROTOCOL,
    keyID: h['X-Mandala-Nonce'],
    counterparty: h['X-Mandala-Identity'],
    data: Utils.toArray(adminRequestMessage(method, target, h['X-Mandala-Timestamp'], h['X-Mandala-Nonce']), 'utf8'),
    signature: Utils.toArray(h['X-Mandala-Signature'], 'hex')
  }).catch(() => ({ valid: false }))
  return valid
}

describe('signAdminRequest', () => {
  beforeEach(() => {
    mockFetch.mockReset()
    configureMandala({ overlayUrl: 'http://test-overlay', overlayIdentityKey: OVERLAY_KEY })
  })

  it('produces the shared Go/TS vector byte for byte', async () => {
    const h = await signAdminRequest(new ProtoWallet(issuer), 'GET', VECTOR.url, { timestamp: VECTOR.timestamp, nonce: VECTOR.nonce })
    expect(h).toEqual({
      'X-Mandala-Identity': issuer.toPublicKey().toString(),
      'X-Mandala-Timestamp': String(VECTOR.timestamp),
      'X-Mandala-Nonce': VECTOR.nonce,
      'X-Mandala-Signature': VECTOR.signature
    })
  })

  it('signs the path and query as fetch will send them, with a fresh nonce and the current time', async () => {
    const before = Date.now()
    const a = await signAdminRequest(new ProtoWallet(issuer), 'GET', 'http://test-overlay/admin/registry')
    const b = await signAdminRequest(new ProtoWallet(issuer), 'GET', 'http://test-overlay/admin/registry')
    expect(a['X-Mandala-Nonce']).toMatch(/^[0-9a-f]{32}$/)
    expect(a['X-Mandala-Nonce']).not.toBe(b['X-Mandala-Nonce'])
    const ts = Number(a['X-Mandala-Timestamp'])
    expect(ts).toBeGreaterThanOrEqual(before)
    expect(ts).toBeLessThanOrEqual(Date.now())
    expect(await overlayAccepts('GET', '/admin/registry', a)).toBe(true)
    expect(await overlayAccepts('GET', '/admin/registry?x=1', a)).toBe(false)
  })

  it('refuses before touching the wallet when the overlay identity key is not configured', async () => {
    configureMandala({ overlayIdentityKey: '' })
    const wallet = new ProtoWallet(issuer)
    const spy = vi.spyOn(wallet, 'createSignature')
    await expect(signAdminRequest(wallet, 'GET', 'http://test-overlay/admin/registry')).rejects.toThrow(OVERLAY_IDENTITY_KEY_UNSET)
    expect(spy).not.toHaveBeenCalled()
  })
})

describe('adminFetch', () => {
  beforeEach(() => {
    mockFetch.mockReset()
    configureMandala({ overlayUrl: 'http://test-overlay', overlayIdentityKey: OVERLAY_KEY })
  })

  it('GETs the URL with signed headers the overlay accepts', async () => {
    mockFetch.mockResolvedValueOnce({ ok: true })
    await adminFetch(new ProtoWallet(issuer), 'http://test-overlay/admin/activity?assetId=tx+id.0&limit=5')
    expect(mockFetch).toHaveBeenCalledTimes(1)
    const [url, init] = mockFetch.mock.calls[0]
    expect(url).toBe('http://test-overlay/admin/activity?assetId=tx+id.0&limit=5')
    expect(init.headers.Authorization).toBeUndefined()
    expect(await overlayAccepts('GET', '/admin/activity?assetId=tx+id.0&limit=5', init.headers)).toBe(true)
  })
})
