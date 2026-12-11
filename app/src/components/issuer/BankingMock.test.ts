/**
 * Smoke test: BankingMock module loads without throwing.
 */
import { describe, it, expect } from 'vitest'

describe('BankingMock smoke', () => {
  it('module is importable', async () => {
    await expect(import('./BankingMock')).resolves.toBeDefined()
  })

  it('default export is a function (React component)', async () => {
    const mod = await import('./BankingMock')
    expect(typeof mod.default).toBe('function')
  })
})

// The feed is simulated: its guidance must never tell an operator to issue or
// redeem real tokens to match it.
describe('BankingMock guidance', () => {
  it('says the feed is simulated and never asks to issue or redeem real tokens to match it', async () => {
    const src = (await import('./BankingMock.tsx?raw')).default as string
    expect(src).not.toMatch(/issue tokens from the Operations page to match/i)
    expect(src).not.toMatch(/redeem tokens from the Operations page \(or add deposits\) to match/i)
    expect(src).toMatch(/simulated/i)
    expect(src).toMatch(/not a real bank/i)
  })
})
