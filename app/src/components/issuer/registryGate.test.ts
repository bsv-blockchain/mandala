import { describe, it, expect } from 'vitest'
import { registryGateView } from './registryGate'

const row = { identityKey: '02aa', status: 'admitted' as const, txid: 't', outputIndex: 0, admitSeq: 1, createdAt: '' }
const ok = <T>(data: T) => ({ isSuccess: true, isError: false, data, error: null })
const failed = (msg: string) => ({ isSuccess: false, isError: true, data: undefined, error: new Error(msg) })
const pending = { isSuccess: false, isError: false, data: undefined, error: null }

describe('registryGateView', () => {
  it('reads the gate from a successful registry read', () => {
    expect(registryGateView(ok([row]), ok(null))).toMatchObject({ gate: 'on', needsOpen: true, error: null })
    expect(registryGateView(ok([]), ok({ authOutpoint: 'x.0' }))).toMatchObject({ gate: 'off', needsOpen: false, error: null })
  })

  it('never shows the gate Off, or a start/re-attach prompt, from a failed read', () => {
    const v = registryGateView(failed('registry fetch failed: 401'), failed('registry fetch failed: 401'))
    expect(v.gate).toBe('unknown')
    expect(v.needsOpen).toBe(false)
    expect(v.error).toMatch(/401/)
  })

  it('does not offer to open the chain when only the auth read failed', () => {
    const v = registryGateView(ok([row]), failed('user dismissed'))
    expect(v.gate).toBe('on')
    expect(v.needsOpen).toBe(false)
    expect(v.error).toMatch(/dismissed/)
  })

  it('is unknown while loading', () => {
    expect(registryGateView(pending, pending)).toMatchObject({ gate: 'unknown', needsOpen: false, error: null })
  })

  it('tells the user to fix the clock on a clock-skew refusal', () => {
    const v = registryGateView(failed('registry fetch failed: 401 (ERR_ADMIN_CLOCK_SKEW: this device\'s clock is more than 120 s off the overlay\'s; correct it and retry)'), pending)
    expect(v.error).toMatch(/clock/)
  })
})
