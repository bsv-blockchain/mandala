/**
 * S13: every lib read of the treasury basket and the mandala actions pages
 * past the wallet's 1000-per-call limit. Each case puts the record that
 * matters beyond the first page.
 */
import { describe, it, expect, vi, afterEach } from 'vitest'
import { OneColor } from '@bsv/templates'
import { adminCustomInstructions, listAdminAssets } from './assets.js'
import { listRegistryAuth, registryCustomInstructions } from './registry.js'
import { loadHistory } from './history.js'
import { configureMandala } from './constants.js'

const op = (i: number): string => `${i.toString(16).padStart(64, '0')}.0`
const filler = (n: number) => Array.from({ length: n }, (_, i) => ({ outpoint: op(i), satoshis: 1, spendable: true, customInstructions: '{}' }))

/** listOutputs/listActions that honour limit/offset and report the total. */
function pagedWallet (outputs: any[], actions: any[] = []) {
  const page = <T>(all: T[], a: { limit?: number, offset?: number }): T[] => all.slice(a.offset ?? 0, (a.offset ?? 0) + (a.limit ?? 10))
  return {
    listOutputs: vi.fn(async (a: any) => ({ totalOutputs: outputs.length, outputs: page(outputs, a) })),
    listActions: vi.fn(async (a: any) => ({ totalActions: actions.length, actions: page(actions, a) }))
  }
}

afterEach(() => { vi.unstubAllGlobals() })

describe('S13: wallet reads page past 1000', () => {
  it('listAdminAssets finds an authority coin at position 1200', async () => {
    const outs = filler(1500)
    outs[1200] = { ...outs[1200], customInstructions: adminCustomInstructions(`${'ab'.repeat(32)}_0`, 'USD', 'auth-k') }
    const w = pagedWallet(outs)
    const assets = await listAdminAssets(w as any)
    expect(assets.map(a => a.authOutpoint)).toEqual([op(1200)])
  })

  it('listRegistryAuth finds the registry authority at position 1100', async () => {
    configureMandala({ overlayUrl: 'https://o', overlayIdentityKey: '02' + 'cd'.repeat(32) })
    vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('offline') }))
    const outs = filler(1500)
    outs[1100] = { ...outs[1100], customInstructions: registryCustomInstructions(`${'cd'.repeat(32)}_0`, 'reg-k') }
    // The registry read is wallet-signed, so the wallet must sign before the offline fetch sends it to the basket.
    const wallet = {
      ...pagedWallet(outs),
      getPublicKey: vi.fn().mockResolvedValue({ publicKey: '02' + 'ab'.repeat(32) }),
      createSignature: vi.fn().mockResolvedValue({ signature: [0xbe, 0xef] })
    }
    const auth = await listRegistryAuth(wallet as any)
    expect(auth?.authOutpoint).toBe(op(1100))
  })

  it('loadHistory reads actions beyond the first 1000', async () => {
    const ID = `${'ab'.repeat(32)}_0`
    const lock = new OneColor().lock(ID, 5n, Array.from({ length: 20 }, (_, i) => i + 1)).toHex()
    const actions = Array.from({ length: 1600 }, (_, i) => ({
      txid: op(i).slice(0, 64), labels: ['mandala', 'issue'], outputs: [{ outputIndex: 0, lockingScript: lock }]
    }))
    const rows = await loadHistory(pagedWallet([], actions) as any, { scope: 'treasury' })
    expect(rows).toHaveLength(1600)
  })
})
