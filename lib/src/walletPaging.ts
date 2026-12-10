/**
 * Paged BRC-100 listings (S13). A single `listOutputs`/`listActions` call
 * stops at its `limit`, so a treasury past 1000 outputs silently lost its
 * authority coin and value coins from every lib read.
 *
 * A walk pages by `offset` and keeps rows unique (outputs by outpoint,
 * actions by txid). With a reported total it keeps going on a short page (a
 * wallet may clamp `limit`) and stops when the unique rows reach the total, a
 * page comes back empty, or a page adds nothing new (a wallet ignoring
 * `offset`). Without one it stops on a short page. A walk is complete only
 * when the unique rows reach the total AND every page reported the same total
 * (pages need not share a snapshot: a row spent mid-walk shifts the rest).
 * An incomplete walk is repeated at most twice, then
 * WalletListingIncompleteError is thrown: a lib flow never gets a silently
 * short list. Past MAX_PAGES pages it throws rather than truncate.
 */
import { Beef, type ListActionsArgs, type ListActionsResult, type ListOutputsArgs, type ListOutputsResult, type WalletInterface } from '@bsv/sdk'

export const PAGE_SIZE = 1000
const MAX_PAGES = 100
const MAX_WALKS = 3

/** The wallet kept answering with fewer unique rows than it reported, or a changing total. */
export class WalletListingIncompleteError extends Error {
  readonly listed: number
  readonly total: number
  constructor (what: string, listed: number, total: number) {
    super(`@bsv/mandala: ${what} returned ${listed} unique rows of ${total} reported after ${MAX_WALKS} walks; refusing a partial listing`)
    this.name = 'WalletListingIncompleteError'
    this.listed = listed
    this.total = total
  }
}

/** `args` for page `offset`; the first page keeps the caller's exact shape (no `offset` member). */
const pageArgs = <T>(args: T, limit: number, offset: number): T => ({ ...args, limit, ...(offset > 0 ? { offset } : {}) })

const reportedTotal = (t: unknown): number | undefined =>
  typeof t === 'number' && Number.isSafeInteger(t) && t >= 0 ? t : undefined

interface Page<T> { rows: T[], total?: number, beef?: number[] }
interface Walk<T> { rows: T[], total?: number, beefs: number[][], complete: boolean }

async function walkOnce<T> (fetch: (offset: number) => Promise<Page<T>>, key: (r: T) => string | undefined, pageSize: number, what: string): Promise<Walk<T>> {
  const cap = MAX_PAGES * pageSize
  const rows: T[] = []
  const seen = new Set<string>()
  const beefs: number[][] = []
  const totals = new Set<number | undefined>()
  let read = 0
  let total: number | undefined
  for (let page = 0; ; page++) {
    const res = await fetch(read)
    total = res.total
    totals.add(total)
    if (total != null && total > cap) throw new Error(`@bsv/mandala: ${what} exceeds ${cap} rows`)
    read += res.rows.length
    let added = 0
    for (const r of res.rows) {
      const k = key(r)
      if (k != null) {
        if (seen.has(k)) continue
        seen.add(k)
      }
      rows.push(r)
      added++
    }
    if (res.beef != null) beefs.push(res.beef)
    if (res.rows.length === 0) break
    if (total == null ? res.rows.length < pageSize : rows.length >= total || added === 0) break
    if (page + 1 >= MAX_PAGES) throw new Error(`@bsv/mandala: ${what} exceeds ${cap} rows`)
  }
  const complete = total == null || (rows.length >= total && totals.size === 1)
  return { rows, total, beefs, complete }
}

async function walkAll<T> (fetch: (offset: number) => Promise<Page<T>>, key: (r: T) => string | undefined, pageSize: number, what: string): Promise<Walk<T>> {
  let last: Walk<T> | undefined
  for (let i = 0; i < MAX_WALKS; i++) {
    last = await walkOnce(fetch, key, pageSize, what)
    if (last.complete) return last
  }
  const w = last as Walk<T>
  throw new WalletListingIncompleteError(what, w.rows.length, w.total ?? w.rows.length)
}

/**
 * Every output of a `listOutputs` query, unique by outpoint. With `include:
 * 'entire transactions'`, `BEEF` is the complete walk's pages' BEEF merged (a
 * single page's BEEF is returned unchanged).
 */
export async function listAllOutputs (
  wallet: Pick<WalletInterface, 'listOutputs'>,
  args: ListOutputsArgs,
  pageSize = PAGE_SIZE
): Promise<ListOutputsResult> {
  const what = `listOutputs of ${String(args.basket)}`
  const w = await walkAll(async offset => {
    const res = await wallet.listOutputs(pageArgs(args, pageSize, offset))
    return {
      rows: Array.isArray(res.outputs) ? res.outputs : [],
      total: reportedTotal(res.totalOutputs),
      ...(res.BEEF != null ? { beef: res.BEEF as number[] } : {})
    }
  }, o => o.outpoint, pageSize, what)
  const result: ListOutputsResult = { totalOutputs: w.total ?? w.rows.length, outputs: w.rows }
  if (w.beefs.length === 1) result.BEEF = w.beefs[0]
  if (w.beefs.length > 1) {
    const merged = new Beef()
    for (const b of w.beefs) merged.mergeBeef(b)
    result.BEEF = merged.toBinary()
  }
  return result
}

/** Every action of a `listActions` query, unique by txid, in the wallet's order (oldest first). */
export async function listAllActions (
  wallet: Pick<WalletInterface, 'listActions'>,
  args: ListActionsArgs,
  pageSize = PAGE_SIZE
): Promise<ListActionsResult> {
  const w = await walkAll(async offset => {
    const res = await wallet.listActions(pageArgs(args, pageSize, offset))
    return { rows: Array.isArray(res.actions) ? res.actions : [], total: reportedTotal(res.totalActions) }
  }, a => typeof a.txid === 'string' ? a.txid : undefined, pageSize, 'listActions')
  return { totalActions: w.total ?? w.rows.length, actions: w.rows }
}
