/**
 * Treasury coin selection: picks the issuer's own value coins of one asset
 * (Mandala keys, `mandala treasury` basket) to cover a token amount.
 *
 * Mirrors the wallet-toolbox change-allocation strategy
 * (StorageKnex.allocateChangeInput / generateChange) but selects on the token
 * amount carried by each 1Color value output rather than on satoshis:
 *
 *   Prefer CONFIRMED outputs entirely; only dip into unconfirmed ones when the
 *   confirmed balance cannot cover the target. Within a pool, allocate one input
 *   at a time against the remaining target:
 *     1. exact match  — an output whose amount equals the remainder (oldest first)
 *     2. overfund least — the smallest output ≥ the remainder (oldest first);
 *                          taking it satisfies the target in a single UTXO
 *     3. largest below — the largest output < the remainder (newest first), then
 *                          loop for the rest
 *   This keeps the input count low (a single covering output wins) and spends
 *   confirmed, older coins first.
 *
 * Amounts are exact `bigint` (each 0..2^64-1); totals are unbounded, so a
 * selection may exceed 2^64 exactly.
 */

export interface TreasuryCandidate {
  outpoint: string
  /** Exact uint64 token amount of the coin. */
  amount: bigint
  keyID: string
  counterparty: string
  /** True only when the creating action is known to be completed; absent or false = unconfirmed. */
  confirmed?: boolean
  /**
   * Relative age rank, lower = older (derived from listActions position by the
   * loader). Extension over the contract shape; absent ⇒ the candidate's
   * position in the input array.
   */
  order?: number
}

export interface TreasurySelection {
  selected: TreasuryCandidate[]
  total: bigint
}

interface Ranked { c: TreasuryCandidate, rank: number }

/**
 * One pool's coins grouped by (amount, rank), keys ascending, each group in
 * input order; spent groups are skipped through two path-compressed
 * "nearest live key" links. Every pick is a binary search plus near-constant
 * link work, so a selection is O(n log n) instead of a full scan per pick.
 *
 * In this order the former three scans collapse to two lookups:
 *  - exact match (oldest) and overfund-least (smallest ≥, oldest) are both
 *    the first live key with amount ≥ remaining;
 *  - largest-below (largest <, newest) is the last live key with amount <
 *    remaining.
 * Within one (amount, rank) group the earliest input wins, as before.
 */
class Pool {
  private readonly amounts: bigint[] = []
  private readonly groups: Ranked[][] = []
  private readonly heads: number[] = []
  /** up[i]: the first live key ≥ i (m = none). */
  private readonly up: number[]
  /** down[i + 1]: the last live key ≤ i (0 = none). */
  private readonly down: number[]

  constructor (pool: Ranked[]) {
    const sorted = pool.map((r, i) => ({ r, i })).sort((a, b) =>
      a.r.c.amount < b.r.c.amount ? -1 : a.r.c.amount > b.r.c.amount ? 1 : a.r.rank - b.r.rank || a.i - b.i)
    for (const { r } of sorted) {
      const last = this.groups.length - 1
      if (last >= 0 && this.amounts[last] === r.c.amount && this.groups[last][0].rank === r.rank) {
        this.groups[last].push(r)
      } else {
        this.amounts.push(r.c.amount)
        this.groups.push([r])
        this.heads.push(0)
      }
    }
    const m = this.groups.length
    this.up = Array.from({ length: m + 1 }, (_, i) => i)
    this.down = Array.from({ length: m + 1 }, (_, i) => i)
  }

  private static find (link: number[], i: number): number {
    let root = i
    while (link[root] !== root) root = link[root]
    while (link[i] !== root) { const next = link[i]; link[i] = root; i = next }
    return root
  }

  /** The next coin to allocate against `remaining`, removed from the pool; undefined when empty. */
  take (remaining: bigint): Ranked | undefined {
    let lo = 0
    let hi = this.amounts.length
    while (lo < hi) {
      const mid = (lo + hi) >> 1
      if (this.amounts[mid] < remaining) lo = mid + 1
      else hi = mid
    }
    let k = Pool.find(this.up, lo)
    if (k === this.amounts.length) k = Pool.find(this.down, lo) - 1
    if (k < 0) return undefined
    const chosen = this.groups[k][this.heads[k]++]
    if (this.heads[k] === this.groups[k].length) {
      this.up[k] = k + 1
      this.down[k + 1] = k
    }
    return chosen
  }
}

/**
 * Select treasury inputs to cover `target` units. Confirmed outputs are
 * exhausted (as needed) before any unconfirmed output is touched. Throws
 * `insufficient treasury balance` if the combined balance cannot cover it.
 */
export function selectTreasuryInputs (candidates: TreasuryCandidate[], target: bigint): TreasurySelection {
  if (typeof target !== 'bigint') throw new TypeError('selectTreasuryInputs: target must be a bigint')
  for (const c of candidates) {
    if (typeof c.amount !== 'bigint') throw new TypeError(`selectTreasuryInputs: amount of ${c.outpoint} must be a bigint`)
  }
  const selected: TreasuryCandidate[] = []
  let total = 0n
  if (target <= 0n) return { selected, total }

  const ranked: Ranked[] = candidates.map((c, i) => ({ c, rank: c.order ?? i }))
  const allocateFrom = (ranked: Ranked[]): void => {
    const pool = new Pool(ranked)
    while (total < target) {
      const chosen = pool.take(target - total)
      if (chosen == null) break
      selected.push(chosen.c)
      total += chosen.c.amount
    }
  }

  allocateFrom(ranked.filter(r => r.c.confirmed === true))
  if (total < target) allocateFrom(ranked.filter(r => r.c.confirmed !== true))

  if (total < target) {
    const have = candidates.reduce((sum, c) => sum + c.amount, 0n)
    throw new Error(`insufficient treasury balance: need ${target}, have ${have} across ${candidates.length} spendable output(s)`)
  }
  return { selected, total }
}
