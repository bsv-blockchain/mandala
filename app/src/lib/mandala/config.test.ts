import { describe, it, expect } from 'vitest'
import { readMandalaConfig } from './config'

const K = '02' + 'ab'.repeat(32)
const good = { VITE_OVERLAY_URL: 'http://localhost:8082', VITE_OVERLAY_IDENTITY_KEY: K, VITE_MESSAGEBOX_URL: 'https://mb.example' }

describe('readMandalaConfig (S5: fail closed)', () => {
  it('accepts a complete config', () => {
    const r = readMandalaConfig(good)
    expect(r).toEqual({ ok: true, config: { overlayUrl: 'http://localhost:8082', overlayIdentityKey: K, messageBoxUrl: 'https://mb.example', adminApiToken: '' } })
  })

  it('passes the optional admin API token through', () => {
    const r = readMandalaConfig({ ...good, VITE_ADMIN_API_TOKEN: 'tok' })
    expect(r).toEqual({ ok: true, config: { overlayUrl: 'http://localhost:8082', overlayIdentityKey: K, messageBoxUrl: 'https://mb.example', adminApiToken: 'tok' } })
  })

  it.each([
    [{ ...good, VITE_OVERLAY_IDENTITY_KEY: undefined }, 'VITE_OVERLAY_IDENTITY_KEY'],
    [{ ...good, VITE_OVERLAY_IDENTITY_KEY: 'paste_identity_key_from_overlay-go_boot_log' }, 'VITE_OVERLAY_IDENTITY_KEY'],
    [{ ...good, VITE_OVERLAY_IDENTITY_KEY: K.toUpperCase() }, 'VITE_OVERLAY_IDENTITY_KEY'],
    [{ ...good, VITE_OVERLAY_IDENTITY_KEY: '04' + 'ab'.repeat(32) }, 'VITE_OVERLAY_IDENTITY_KEY'],
    [{ ...good, VITE_OVERLAY_IDENTITY_KEY: ` ${K}` }, 'VITE_OVERLAY_IDENTITY_KEY'],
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

// S12: plain http lets a network attacker forge or drop overlay answers (and
// force the offline receive path); only loopback hosts may skip TLS.
describe('readMandalaConfig refuses plain http except to a loopback host', () => {
  it.each(['http://127.0.0.1:8082', 'http://[::1]:8082', 'http://LOCALHOST:8082', 'https://overlay.example'])('accepts %s', (url) => {
    const r = readMandalaConfig({ ...good, VITE_OVERLAY_URL: url, VITE_MESSAGEBOX_URL: url })
    expect(r.ok).toBe(true)
  })

  // The same rule as the lib's configureMandala (assertSecureEndpoint), so a
  // URL the app accepts can never throw later at configureMandala.
  it.each(['http://overlay.example', 'http://10.0.0.5:8082', 'http://localhost@evil.example', 'http://localhost.evil.example',
    'http://127.1:8082', 'http:/localhost:8082', 'https:/overlay.example', 'http://evil.example\\@localhost'])('refuses %s', (url) => {
    const o = readMandalaConfig({ ...good, VITE_OVERLAY_URL: url })
    expect(o.ok).toBe(false)
    expect((o as any).reason).toContain('VITE_OVERLAY_URL')
    const m = readMandalaConfig({ ...good, VITE_MESSAGEBOX_URL: url })
    expect(m.ok).toBe(false)
    expect((m as any).reason).toContain('VITE_MESSAGEBOX_URL')
  })
})
