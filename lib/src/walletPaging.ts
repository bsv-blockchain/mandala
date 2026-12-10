/**
 * Paged BRC-100 listings (S13). A single `listOutputs`/`listActions` call
 * stops at its `limit`, so a treasury past 1000 outputs silently lost its
 * authority coin and value coins from every lib read. These walk `offset`
 * the way the console's own inventory reader does (app walletOutputs.ts):
 * stop once `total*` is reached or a page comes back short, and throw rather
 * than silently truncate past MAX_PAGES pages.
 */
import { Beef, type ListActionsArgs, type ListActionsResult, type ListOutputsArgs, type ListOutputsResult, type WalletInterface } from '@bsv/sdk'

export const PAGE_SIZE = 1000
const MAX_PAGES = 100

/** `args` for page `offset`; the first page keeps the caller's exact shape (no `offset` member). */
const pageArgs = <T>(args: T, limit: number, offset: number): T => ({ ...args, limit, ...(offset > 0 ? { offset } : {}) })

const reportedTotal = (t: unknown): number | undefined =>
  typeof t === 'number' && Number.isSafeInteger(t) && t >= 0 ? t : undefined

/**
 * Every output of a `listOutputs` query. Outputs are unique by outpoint
 * (separate pages need not share a snapshot). With `include: 'entire
 * transactions'`, `BEEF` is every page's BEEF merged (a single page's BEEF is
 * returned unchanged).
 */
export async function listAllOutputs (
  wallet: Pick<WalletInterface, 'listOutputs'>,
  args: ListOutputsArgs,
  pageSize = PAGE_SIZE
): Promise<ListOutputsResult> {
  const cap = MAX_PAGES * pageSize
  const outputs: ListOutputsResult['outputs'] = []
  const seen = new Set<string>()
  const beefs: number[][] = []
  let read = 0
  let total: number | undefined
  for (let page = 0; ; page++) {
    const res = await wallet.listOutputs(pageArgs(args, pageSize, read))
    total = reportedTotal(res.totalOutputs)
    if (total != null && total > cap) throw new Error(`@bsv/mandala: listOutputs of ${String(args.basket)} exceeds ${cap} outputs`)
    const got = Array.isArray(res.outputs) ? res.outputs : []
    read += got.length
    for (const o of got) {
      if (seen.has(o.outpoint)) continue
      seen.add(o.outpoint)
      outputs.push(o)
    }
    if (res.BEEF != null) beefs.push(res.BEEF as number[])
    if (got.length < pageSize || (total != null && read >= total)) break
    if (page + 1 >= MAX_PAGES) throw new Error(`@bsv/mandala: listOutputs of ${String(args.basket)} exceeds ${cap} outputs`)
  }
  const result: ListOutputsResult = { totalOutputs: total ?? outputs.length, outputs }
  if (beefs.length === 1) result.BEEF = beefs[0]
  if (beefs.length > 1) {
    const merged = new Beef()
    for (const b of beefs) merged.mergeBeef(b)
    result.BEEF = merged.toBinary()
  }
  return result
}

/** Every action of a `listActions` query, in the wallet's order (oldest first). */
export async function listAllActions (
  wallet: Pick<WalletInterface, 'listActions'>,
  args: ListActionsArgs,
  pageSize = PAGE_SIZE
): Promise<ListActionsResult> {
  const cap = MAX_PAGES * pageSize
  const actions: ListActionsResult['actions'] = []
  let total: number | undefined
  for (let page = 0; ; page++) {
    const res = await wallet.listActions(pageArgs(args, pageSize, actions.length))
    total = reportedTotal(res.totalActions)
    if (total != null && total > cap) throw new Error(`@bsv/mandala: listActions exceeds ${cap} actions`)
    const got = Array.isArray(res.actions) ? res.actions : []
    actions.push(...got)
    if (got.length < pageSize || (total != null && actions.length >= total)) break
    if (page + 1 >= MAX_PAGES) throw new Error(`@bsv/mandala: listActions exceeds ${cap} actions`)
  }
  return { totalActions: total ?? actions.length, actions }
}
