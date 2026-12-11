import { describe, it, expect, vi } from 'vitest'
import { Beef, P2PKH, PrivateKey, Transaction } from '@bsv/sdk'
import { listAllActions, listAllOutputs, WalletListingIncompleteError } from './walletPaging.js'

const op = (i: number): string => `${i.toString(16).padStart(64, '0')}.0`

/** A wallet whose listOutputs honours limit/offset over `n` outputs. */
function pagedOutputs (n: number, opts: { total?: boolean } = {}) {
  const all = Array.from({ length: n }, (_, i) => ({ outpoint: op(i), satoshis: 1, spendable: true }))
  return {
    listOutputs: vi.fn(async (a: { limit?: number, offset?: number }) => {
      const page = all.slice(a.offset ?? 0, (a.offset ?? 0) + (a.limit ?? 10))
      return opts.total === false ? { outputs: page } : { totalOutputs: n, outputs: page }
    })
  }
}

describe('listAllOutputs', () => {
  it('pages past 1000 until totalOutputs is reached', async () => {
    const w = pagedOutputs(2345)
    const r = await listAllOutputs(w as any, { basket: 'b' })
    expect(r.outputs).toHaveLength(2345)
    expect(r.outputs[2344].outpoint).toBe(op(2344))
    expect(w.listOutputs.mock.calls.map(c => (c[0] as any).offset)).toEqual([undefined, 1000, 2000])
    // The first call keeps the old shape exactly (no offset member).
    expect(w.listOutputs.mock.calls[0][0]).toEqual({ basket: 'b', limit: 1000 })
  })

  it('stops on a short page when the wallet reports no totalOutputs', async () => {
    const w = pagedOutputs(1500, { total: false })
    expect((await listAllOutputs(w as any, { basket: 'b' })).outputs).toHaveLength(1500)
    expect(w.listOutputs).toHaveBeenCalledTimes(2)
  })

  it('makes one call when everything fits', async () => {
    const w = pagedOutputs(3)
    expect((await listAllOutputs(w as any, { basket: 'b' })).outputs).toHaveLength(3)
    expect(w.listOutputs).toHaveBeenCalledTimes(1)
  })

  it('drops an outpoint repeated across pages and re-walks until the listing is whole', async () => {
    let call = 0
    const w = {
      listOutputs: vi.fn(async () => {
        call++
        // First walk: the page boundary shifted, op(1) repeats and op(2) is never returned.
        if (call === 1) return { totalOutputs: 3, outputs: [{ outpoint: op(0) }, { outpoint: op(1) }] }
        if (call === 2) return { totalOutputs: 3, outputs: [{ outpoint: op(1) }] }
        if (call === 3) return { totalOutputs: 3, outputs: [{ outpoint: op(0) }, { outpoint: op(1) }] }
        return { totalOutputs: 3, outputs: [{ outpoint: op(2) }] }
      })
    }
    const r = await listAllOutputs(w as any, { basket: 'b' }, 2)
    expect(r.outputs.map(o => o.outpoint)).toEqual([op(0), op(1), op(2)])
  })

  it('a wallet that ignores offset: re-walks at most twice, then throws a typed error (never a short list)', async () => {
    const page = Array.from({ length: 1000 }, (_, i) => ({ outpoint: op(i) }))
    const w = { listOutputs: vi.fn(async () => ({ totalOutputs: 1500, outputs: page })) }
    const err = await listAllOutputs(w as any, { basket: 'b' }).catch(e => e)
    expect(err).toBeInstanceOf(WalletListingIncompleteError)
    expect(err).toMatchObject({ name: 'WalletListingIncompleteError', listed: 1000, total: 1500 })
    expect(w.listOutputs.mock.calls.length).toBeLessThanOrEqual(6)
  })

  it('a wallet that clamps limit: keeps paging on short pages while below the total', async () => {
    const all = Array.from({ length: 1500 }, (_, i) => ({ outpoint: op(i) }))
    const w = {
      listOutputs: vi.fn(async (a: any) => ({ totalOutputs: all.length, outputs: all.slice(a.offset ?? 0, (a.offset ?? 0) + Math.min(a.limit, 200)) }))
    }
    expect((await listAllOutputs(w as any, { basket: 'b' })).outputs).toHaveLength(1500)
  })

  it('an output spent between page calls is caught by the re-walk', async () => {
    let all = Array.from({ length: 1500 }, (_, i) => ({ outpoint: op(i) }))
    let calls = 0
    const w = {
      listOutputs: vi.fn(async (a: any) => {
        const page = { totalOutputs: all.length, outputs: all.slice(a.offset ?? 0, (a.offset ?? 0) + a.limit) }
        // After page 1, another tab spends op(5): every later row shifts down one.
        if (++calls === 1) all = all.filter(o => o.outpoint !== op(5))
        return page
      })
    }
    const r = await listAllOutputs(w as any, { basket: 'b' })
    expect(r.outputs).toHaveLength(1499)
    expect(r.outputs.map(o => o.outpoint)).not.toContain(op(5))
  })

  it('throws rather than truncating when a wallet never ends the listing', async () => {
    const w = { listOutputs: vi.fn(async () => ({ totalOutputs: 1e9, outputs: [{ outpoint: op(0) }, { outpoint: op(1) }] })) }
    await expect(listAllOutputs(w as any, { basket: 'b' }, 2)).rejects.toThrow(/exceeds/)
  })

  it('merges the BEEF of every page; one page returns its BEEF unchanged', async () => {
    const txs = [1, 2, 3].map(k => {
      const t = new Transaction()
      t.addOutput({ satoshis: k, lockingScript: new P2PKH().lock(new PrivateKey(k).toPublicKey().toHash() as number[]) })
      return t
    })
    const w = {
      listOutputs: vi.fn(async (a: { limit?: number, offset?: number }) => {
        const page = txs.slice(a.offset ?? 0, (a.offset ?? 0) + (a.limit ?? 10))
        const beef = new Beef()
        for (const t of page) beef.mergeTransaction(t)
        return { totalOutputs: 3, outputs: page.map(t => ({ outpoint: `${t.id('hex')}.0` })), BEEF: beef.toBinary() }
      })
    }
    const all = await listAllOutputs(w as any, { basket: 'b', include: 'entire transactions' }, 2)
    const merged = Beef.fromBinary(all.BEEF as number[])
    for (const t of txs) expect(merged.findTxid(t.id('hex'))).toBeDefined()

    const one = await listAllOutputs(w as any, { basket: 'b', include: 'entire transactions' }, 5)
    expect(one.BEEF).toEqual((await w.listOutputs.mock.results.at(-1)!.value).BEEF)
  })
})

describe('listAllActions', () => {
  it('pages past 1000 in order (oldest first stays oldest first)', async () => {
    const all = Array.from({ length: 1700 }, (_, i) => ({ txid: op(i).slice(0, 64), status: 'completed' }))
    const w = {
      listActions: vi.fn(async (a: { limit?: number, offset?: number }) =>
        ({ totalActions: all.length, actions: all.slice(a.offset ?? 0, (a.offset ?? 0) + (a.limit ?? 10)) }))
    }
    const r = await listAllActions(w as any, { labels: ['mandala'] })
    expect(r.actions.map(a => a.txid)).toEqual(all.map(a => a.txid))
    expect(r.totalActions).toBe(1700)
  })

  it('drops an action repeated across pages (by txid)', async () => {
    const a = (i: number) => ({ txid: op(i).slice(0, 64), status: 'completed' })
    let call = 0
    const w = {
      listActions: vi.fn(async () => {
        call++
        if (call === 1) return { totalActions: 3, actions: [a(0), a(1)] }
        return { totalActions: 3, actions: [a(1), a(2)] }
      })
    }
    const r = await listAllActions(w as any, { labels: ['mandala'] }, 2)
    expect(r.actions.map(x => x.txid)).toEqual([a(0).txid, a(1).txid, a(2).txid])
  })
})
