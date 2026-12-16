/**
 * Smoke test: OverlayActivity module loads without throwing.
 */
import { describe, it, expect, vi } from 'vitest'
import { readFileSync } from 'node:fs'
import { resolve, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

vi.mock('../../context/WalletContext', () => ({
  useWallet: () => ({ wallet: null, identityKey: null })
}))

describe('OverlayActivity smoke', () => {
  it('module is importable', async () => {
    await expect(import('./OverlayActivity')).resolves.toBeDefined()
  })

  it('default export is a function (React component)', async () => {
    const mod = await import('./OverlayActivity')
    expect(typeof mod.default).toBe('function')
  })
})

// The linkage check proves only that the sender knows the linkage for the
// output key; the counterparty identity is declared by the sender, not proven.
// The page must not claim otherwise.
describe('OverlayActivity copy', () => {
  const source = readFileSync(resolve(dirname(fileURLToPath(import.meta.url)), 'OverlayActivity.tsx'), 'utf8')

  it('never calls counterparties proven', () => {
    expect(source).not.toMatch(/proven/i)
    expect(source).not.toContain('ShieldCheck')
  })

  it('labels counterparties as declared', () => {
    expect(source).toMatch(/declared/i)
  })
})
