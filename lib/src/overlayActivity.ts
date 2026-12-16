/**
 * Client for the overlay's /admin/activity endpoint — the operator-oversight
 * transaction feed. Each entry is a semantic summary (sender → recipient, net
 * units moved) derived by the overlay from its append-only key-linkage
 * records (identities declared via revealSpecificKeyLinkage at submission) and
 * the engine's raw-tx store. See overlay/src/activity.ts.
 */
import { OVERLAY_URL, OVERLAY_URL_UNSET } from './constants.js'
import { AdminSigner, adminFetch, adminResponseError } from './adminRequest.js'
import { parseDecimalAmount } from './amount.js'

export type ActivityKind = 'issue' | 'transfer' | 'self' | 'redeem'

export interface ActivityProof {
  outputIndex: number
  identityKey: string
  keyID: string
  counterparty: string
  proofType: number
}

export interface ActivityEntry {
  txid: string
  when: string
  assetId: string
  kind: ActivityKind
  from: string | null
  to: string | null
  /** Net units moved, exact. */
  amount: bigint
  proofs: ActivityProof[]
}

export interface ActivityPage {
  entries: ActivityEntry[]
  /** Inclusive cursor for the next (older) page; null when exhausted. */
  nextCursor: string | null
}

export const ACTIVITY_PAGE_SIZE = 100

export async function fetchOverlayActivity (
  wallet: AdminSigner,
  assetId?: string,
  opts: { limit?: number, before?: string } = {}
): Promise<ActivityPage> {
  if (OVERLAY_URL === '') throw new Error(OVERLAY_URL_UNSET)
  const params = new URLSearchParams()
  // The overlay filters on ?tokenId= (the asset id, `<txid>_<vout>`); an ?assetId= would be ignored.
  if (assetId != null && assetId !== '') params.set('tokenId', assetId)
  params.set('limit', String(opts.limit ?? ACTIVITY_PAGE_SIZE))
  if (opts.before != null) params.set('before', opts.before)
  // Identity-bearing route (S4): signed by the issuer's wallet (adminRequest.ts).
  const res = await adminFetch(wallet, `${OVERLAY_URL}/admin/activity?${params.toString()}`)
  if (!res.ok) throw await adminResponseError(res, 'activity fetch')
  const data = await res.json()
  if (data == null || !Array.isArray(data.entries)) return { entries: [], nextCursor: null }
  // Never coerced (C§0): an entry whose amount is not a decimal string is dropped.
  const entries: ActivityEntry[] = []
  let dropped = 0
  for (const e of data.entries) {
    const amount = parseDecimalAmount(e?.amount)
    if (amount == null) { dropped++; continue }
    // The overlay keys entries by `tokenId` (the asset id); keep the assetId view.
    entries.push({ ...e, assetId: e.assetId ?? e.tokenId, amount } as ActivityEntry)
  }
  if (dropped > 0) console.warn(`[mandala] activity: dropped ${dropped} entr${dropped === 1 ? 'y' : 'ies'} whose amount is not a decimal string`)
  return { entries, nextCursor: data.nextCursor ?? null }
}

/**
 * Flatten pages into one list, deduplicating by txid: the cursor is inclusive
 * so a boundary-straddling tx group can appear again on the next page — the
 * first (newest-page) occurrence wins.
 */
export function flattenActivityPages (pages: ActivityPage[]): ActivityEntry[] {
  const seen = new Set<string>()
  const out: ActivityEntry[] = []
  for (const page of pages) {
    for (const e of page.entries) {
      if (seen.has(e.txid)) continue
      seen.add(e.txid)
      out.push(e)
    }
  }
  return out
}

/** One-line human description of an entry, e.g. for tooltips/tests. */
export function describeActivity (e: ActivityEntry): string {
  switch (e.kind) {
    case 'issue': return `Issued ${e.amount.toString()} units`
    case 'transfer': return `Transferred ${e.amount.toString()} units`
    case 'self': return 'Transferred 0 units to self'
    case 'redeem': return `Redeemed (burned) ${e.amount.toString()} units`
  }
}
