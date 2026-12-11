/// <reference types="vite/client" />
import { describe, it, expect, beforeEach } from 'vitest'
import * as constants from './constants.js'
import {
  MESSAGEBOX_URL, OVERLAY_IDENTITY_KEY, OVERLAY_URL, configureMandala
} from './constants.js'

// Captured at import time, before any test configures anything.
const seeded = [OVERLAY_URL, OVERLAY_IDENTITY_KEY, MESSAGEBOX_URL]

const reset = (): void =>
  configureMandala({ overlayUrl: '', overlayIdentityKey: '', messageBoxUrl: '' })

describe('D3a — the library reads no environment', () => {
  beforeEach(reset)

  it('has no import.meta anywhere in lib/src (Metro/Hermes reject it at parse time)', () => {
    // Vite inlines every sibling source at transform time; tests are exempt.
    const sources = import.meta.glob('./*.ts', { query: '?raw', import: 'default', eager: true }) as Record<string, string>
    const offenders = Object.entries(sources)
      .filter(([path]) => !path.endsWith('.test.ts'))
      .filter(([, src]) => src.includes('import.meta'))
      .map(([path]) => path)
    expect(Object.keys(sources).length).toBeGreaterThan(10)
    expect(offenders).toEqual([])
  })

  it('seeds every endpoint empty', () => {
    expect(seeded).toEqual(['', '', ''])
  })

  it('configureMandala fills the live bindings', () => {
    configureMandala({ overlayUrl: 'https://o', overlayIdentityKey: '02aa', messageBoxUrl: 'https://m' })
    expect([OVERLAY_URL, OVERLAY_IDENTITY_KEY, MESSAGEBOX_URL])
      .toEqual(['https://o', '02aa', 'https://m'])
  })

  it('leaves omitted fields untouched', () => {
    configureMandala({ overlayUrl: 'https://o', overlayIdentityKey: '02aa' })
    configureMandala({ messageBoxUrl: 'https://m' })
    expect(OVERLAY_URL).toBe('https://o')
    expect(OVERLAY_IDENTITY_KEY).toBe('02aa')
    expect(MESSAGEBOX_URL).toBe('https://m')
  })
})

describe('S4 — no admin bearer token in the library', () => {
  it('exports no ADMIN_API_TOKEN or adminAuthHeaders: admin routes are wallet-signed (adminRequest.ts)', () => {
    expect('ADMIN_API_TOKEN' in constants).toBe(false)
    expect('adminAuthHeaders' in constants).toBe(false)
  })
})

describe('1Color constants (C§8.1)', () => {
  it('pins the topics, box, basket, protocols and profile ids', () => {
    expect(constants.TOPIC).toBe('tm_mandala')
    expect(constants.LOOKUP).toBe('ls_mandala')
    expect(constants.REGISTRY_TOPIC).toBe('tm_mandala_kyc')
    expect(constants.REGISTRY_LOOKUP).toBe('ls_mandala_kyc')
    expect(constants.MESSAGEBOX).toBe('mandala-color')
    expect(constants.TREASURY_BASKET).toBe('mandala treasury')
    expect(constants.ADMIN_PROTOCOL).toEqual([2, 'mandala admin'])
    expect(constants.REGISTRY_PROTOCOL).toEqual([2, 'mandala registry'])
    expect('ATTESTED_PROFILE_ID' in constants).toBe(false) // B7: no attested companion
    expect(constants.MANDALA_PROFILE_ID)
      .toBe('https://github.com/bsv-blockchain/mandala/blob/master/docs/profiles/issuer-v1.md')
    expect(new TextEncoder().encode(constants.MANDALA_PROFILE_ID).length).toBe(80)
    expect(constants.OVERLAY_IDENTITY_KEY_UNSET)
      .toBe('@bsv/mandala: overlay identity key is not configured — call configureMandala({ overlayIdentityKey })')
  })

  it('removes FT_PROTOCOL and the configurable BASKET', () => {
    expect('FT_PROTOCOL' in constants).toBe(false)
    expect('BASKET' in constants).toBe(false)
  })

  it('no lib source names the old p mandala derivation, basket or box', () => {
    const sources = import.meta.glob('./**/*.ts', { query: '?raw', import: 'default', eager: true }) as Record<string, string>
    const nonTest = Object.entries(sources).filter(([path]) => !path.endsWith('.test.ts'))
    expect(nonTest.length).toBeGreaterThan(10)
    const offenders = nonTest
      .flatMap(([path, src]) => ['p mandala', 'mandala-tokens', 'mandala-payments']
        .filter(needle => src.includes(needle))
        .map(needle => `${path}: ${needle}`))
    expect(offenders).toEqual([])
  })
})
