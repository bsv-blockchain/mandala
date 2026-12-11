import { describe, it, expect } from 'vitest'
import { readMandalaConfig } from './config'

const K = '02' + 'ab'.repeat(32)
const I = '03' + 'cd'.repeat(32)
const good = { VITE_OVERLAY_URL: 'http://localhost:8082', VITE_OVERLAY_IDENTITY_KEY: K, VITE_ISSUER_IDENTITY_KEY: I, VITE_MESSAGEBOX_URL: 'https://mb.example' }

describe('readMandalaConfig (S5: fail closed)', () => {
  it('accepts a complete config', () => {
    const r = readMandalaConfig(good)
    expect(r).toEqual({ ok: true, config: { overlayUrl: 'http://localhost:8082', overlayIdentityKey: K, issuerIdentityKey: I, messageBoxUrl: 'https://mb.example' } })
  })

  it('never carries an admin token into the bundle (S4: admin reads are wallet-signed)', () => {
    const r = readMandalaConfig({ ...good, VITE_ADMIN_API_TOKEN: 'tok' } as Record<string, string | undefined>)
    expect(r).toEqual({ ok: true, config: { overlayUrl: 'http://localhost:8082', overlayIdentityKey: K, issuerIdentityKey: I, messageBoxUrl: 'https://mb.example' } })
  })

  it.each([
    [{ ...good, VITE_OVERLAY_IDENTITY_KEY: undefined }, 'VITE_OVERLAY_IDENTITY_KEY'],
    [{ ...good, VITE_OVERLAY_IDENTITY_KEY: 'paste_identity_key_from_overlay-go_boot_log' }, 'VITE_OVERLAY_IDENTITY_KEY'],
    [{ ...good, VITE_OVERLAY_IDENTITY_KEY: K.toUpperCase() }, 'VITE_OVERLAY_IDENTITY_KEY'],
    [{ ...good, VITE_OVERLAY_IDENTITY_KEY: '04' + 'ab'.repeat(32) }, 'VITE_OVERLAY_IDENTITY_KEY'],
    [{ ...good, VITE_OVERLAY_IDENTITY_KEY: ` ${K}` }, 'VITE_OVERLAY_IDENTITY_KEY'],
    // The issuer console is gated on its own key, never the overlay's.
    [{ ...good, VITE_ISSUER_IDENTITY_KEY: undefined }, 'VITE_ISSUER_IDENTITY_KEY'],
    [{ ...good, VITE_ISSUER_IDENTITY_KEY: '' }, 'VITE_ISSUER_IDENTITY_KEY'],
    [{ ...good, VITE_ISSUER_IDENTITY_KEY: 'paste_the_issuer_wallet_identity_key' }, 'VITE_ISSUER_IDENTITY_KEY'],
    [{ ...good, VITE_ISSUER_IDENTITY_KEY: I.toUpperCase() }, 'VITE_ISSUER_IDENTITY_KEY'],
    [{ ...good, VITE_ISSUER_IDENTITY_KEY: '04' + 'cd'.repeat(32) }, 'VITE_ISSUER_IDENTITY_KEY'],
    [{ ...good, VITE_ISSUER_IDENTITY_KEY: `${I} ` }, 'VITE_ISSUER_IDENTITY_KEY'],
    [{ ...good, VITE_OVERLAY_URL: '' }, 'VITE_OVERLAY_URL'],
    [{ ...good, VITE_OVERLAY_URL: undefined }, 'VITE_OVERLAY_URL'],
    [{ ...good, VITE_OVERLAY_URL: 'ftp://x' }, 'VITE_OVERLAY_URL'],
    [{ ...good, VITE_OVERLAY_URL: 'localhost:8082' }, 'VITE_OVERLAY_URL'],
    [{ ...good, VITE_MESSAGEBOX_URL: undefined }, 'VITE_MESSAGEBOX_URL'],
    [{ ...good, VITE_MESSAGEBOX_URL: 'not a url' }, 'VITE_MESSAGEBOX_URL']
  ])('fails closed (S5): %#', (env, name) => {
    const r = readMandalaConfig(env)
    expect(r.ok).toBe(false)
    expect((r as any).reason).toContain(name)
  })
})
