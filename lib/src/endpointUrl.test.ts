import { describe, it, expect, beforeEach } from 'vitest'
import { configureMandala, MESSAGEBOX_URL, OVERLAY_URL } from './constants.js'
import { createMandalaClient } from './index.js'

// S12: a plain-http overlay or MessageBox lets a network attacker forge or
// drop answers (and force the offline receive path). Only https, or http to
// a loopback host for local development, is accepted.
describe('configureMandala refuses insecure endpoints', () => {
  beforeEach(() => configureMandala({ overlayUrl: '', messageBoxUrl: '' }))

  it.each([
    'https://overlay.example',
    'https://overlay.example:8443/base',
    'http://localhost:8081',
    'http://LOCALHOST:8081',
    'http://127.0.0.1:8081',
    'http://[::1]:8081',
    'http://localhost'
  ])('accepts %s', (url) => {
    configureMandala({ overlayUrl: url, messageBoxUrl: url })
    expect(OVERLAY_URL).toBe(url)
    expect(MESSAGEBOX_URL).toBe(url)
  })

  it.each([
    'http://overlay.example',
    'http://10.0.0.5:8081',
    'http://localhost.evil.example',
    'http://localhost@evil.example',
    'http://127.0.0.1.nip.io',
    'ftp://overlay.example',
    'ws://localhost:8081',
    'overlay.example',
    'localhost:8081',
    'http://evil.example\\@localhost',
    'http://evil.example\\@localhost:8081',
    'http://evil.example @localhost',
    'http://evil.example\t@localhost',
    'http://evil.example\u0000@localhost'
  ])('refuses %j for both endpoints and leaves the bindings unchanged', (url) => {
    configureMandala({ overlayUrl: 'https://keep.example', messageBoxUrl: 'https://keep-mb.example' })
    expect(() => configureMandala({ overlayUrl: url })).toThrow(/overlayUrl/)
    expect(() => configureMandala({ messageBoxUrl: url })).toThrow(/messageBoxUrl/)
    // Validated before any assignment: a bad messageBoxUrl does not half-apply a good overlayUrl.
    expect(() => configureMandala({ overlayUrl: 'https://other.example', messageBoxUrl: url })).toThrow(/messageBoxUrl/)
    expect(OVERLAY_URL).toBe('https://keep.example')
    expect(MESSAGEBOX_URL).toBe('https://keep-mb.example')
  })

  it('still accepts the empty string (unconfigured)', () => {
    configureMandala({ overlayUrl: '', messageBoxUrl: '' })
    expect(OVERLAY_URL).toBe('')
  })

  it('createMandalaClient refuses an insecure messageBoxUrl', () => {
    expect(() => createMandalaClient({ messageBoxUrl: 'http://mb.example', wallet: {} as any })).toThrow(/messageBoxUrl/)
  })
})
