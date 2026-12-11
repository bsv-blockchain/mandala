/**
 * recoverAdminAuth re-attach (review P2-7): the internalize catch used to
 * swallow any error matching /already|duplicate|exists/, so an unrelated
 * wallet failure read as "already attached". An error now stands unless the
 * re-list shows the authority in the basket after all.
 */
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { Transaction } from '@bsv/sdk'
import { OneColor } from '@bsv/templates'
import { commitmentPayload } from './brc162.js'
import { recoverAdminAuth } from './assetRecover.js'
import { configureMandala } from './constants.js'

vi.mock('./metadata.js', () => ({ resolveAssetMetadata: vi.fn(async () => null) }))

const ASSET = `${'ee'.repeat(32)}_0`
const tx = new Transaction()
tx.addOutput({ satoshis: 1, lockingScript: new OneColor().lock(ASSET, 0n, new Array(20).fill(7), commitmentPayload([1])) })
const TXID = tx.id('hex')

const mockFetch = vi.fn()
beforeEach(() => {
  mockFetch.mockReset()
  vi.stubGlobal('fetch', mockFetch)
  configureMandala({ overlayUrl: 'https://test-overlay' })
  mockFetch.mockImplementation(async (url: string) => {
    if (url.includes('/admin/authorities/beef/')) return { ok: true, status: 200, json: async () => ({ beef: tx.toBEEF() }) }
    if (url.includes('/admin/authorities/')) return { ok: true, status: 200, json: async () => ({ authorities: [{ outpoint: `${TXID}.0`, identityKey: '02' + 'ab'.repeat(32) }] }) }
    return { ok: false, status: 404, json: async () => ({}), text: async () => '' }
  })
})
afterEach(() => { vi.unstubAllGlobals() })

describe('recoverAdminAuth re-attach', () => {
  it('internalizes the head and returns it', async () => {
    const wallet = {
      listOutputs: vi.fn().mockResolvedValue({ outputs: [], totalOutputs: 0 }),
      internalizeAction: vi.fn().mockResolvedValue({ accepted: true })
    }
    expect(await recoverAdminAuth({ wallet: wallet as any, assetId: ASSET })).toMatchObject({ assetId: ASSET, authOutpoint: `${TXID}.0` })
    expect(wallet.internalizeAction).toHaveBeenCalledTimes(1)
  })

  it('a wallet error is thrown when the authority is still not in the basket', async () => {
    const wallet = {
      listOutputs: vi.fn().mockResolvedValue({ outputs: [], totalOutputs: 0 }),
      internalizeAction: vi.fn().mockRejectedValue(new Error('IDBDatabase: the database connection is already closed'))
    }
    await expect(recoverAdminAuth({ wallet: wallet as any, assetId: ASSET })).rejects.toThrow(/already closed/)
  })
})
