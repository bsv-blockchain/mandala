import { existsSync } from 'node:fs'
import { it, expect, describe } from 'vitest'
import { selectTreasuryInputs, TreasuryCandidate } from './select.js'
import { MAX_UINT64 } from '../amount.js'

// Terse builder: amount, confirmed (default true), order (default = amount rank).
let seq = 0
const c = (amount: bigint, confirmed = true, order = seq++): TreasuryCandidate => ({
  outpoint: `tx${amount}_${order}.0`, amount, keyID: 'k', counterparty: 'cp', confirmed, order
})

const amounts = (s: { selected: TreasuryCandidate[] }): bigint[] => s.selected.map(x => x.amount)

describe('selectTreasuryInputs', () => {
  it('prefers an exact match in a single UTXO', () => {
    const r = selectTreasuryInputs([c(30n), c(50n), c(100n)], 50n)
    expect(amounts(r)).toEqual([50n])
    expect(r.total).toBe(50n)
  })

  it('overfunds by the least (smallest covering output), one UTXO', () => {
    // target 40: no exact; smallest >= 40 is 50 (not 100).
    const r = selectTreasuryInputs([c(20n), c(50n), c(100n)], 40n)
    expect(amounts(r)).toEqual([50n])
  })

  it('falls to largest-below and loops when nothing covers the remainder', () => {
    // target 120: no single output >= 120 → take 100 (largest below), remainder 20,
    // then smallest >= 20 is 30.
    const r = selectTreasuryInputs([c(30n), c(100n), c(15n)], 120n)
    expect(r.total >= 120n).toBe(true)
    expect(amounts(r)).toEqual([100n, 30n])
  })

  it('exact match ties break to the oldest (lowest order)', () => {
    const older = { ...c(50n, true, 1) }
    const newer = { ...c(50n, true, 9) }
    const r = selectTreasuryInputs([newer, older], 50n)
    expect(r.selected[0].order).toBe(1)
  })

  it('without an order, array position is the age rank', () => {
    const a: TreasuryCandidate = { outpoint: 'a.0', amount: 50n, keyID: 'a', counterparty: 'cp', confirmed: true }
    const b: TreasuryCandidate = { outpoint: 'b.0', amount: 50n, keyID: 'b', counterparty: 'cp', confirmed: true }
    expect(selectTreasuryInputs([a, b], 50n).selected[0].outpoint).toBe('a.0')
  })

  it('spends confirmed outputs before any unconfirmed one', () => {
    // Confirmed 50 covers the target; the unconfirmed 60 must be ignored.
    const r = selectTreasuryInputs([c(60n, false), c(50n, true)], 40n)
    expect(amounts(r)).toEqual([50n])
    expect(r.selected[0].confirmed).toBe(true)
  })

  it('dips into unconfirmed only when confirmed cannot cover', () => {
    // Confirmed total 30 < target 70 → take confirmed 30, then unconfirmed for the rest.
    const r = selectTreasuryInputs([c(30n, true), c(50n, false), c(100n, false)], 70n)
    expect(r.total >= 70n).toBe(true)
    expect(r.selected.some(x => x.confirmed === true && x.amount === 30n)).toBe(true)
    expect(r.selected.some(x => x.confirmed !== true)).toBe(true)
  })

  it('throws when the combined balance is insufficient', () => {
    expect(() => selectTreasuryInputs([c(10n), c(20n, false)], 100n)).toThrow(/insufficient treasury balance/)
  })

  it('returns nothing for a non-positive target', () => {
    expect(selectTreasuryInputs([c(10n)], 0n)).toEqual({ selected: [], total: 0n })
  })

  it('selection total exceeds 2^64 exactly', () => {
    const T = 'ab'.repeat(32)
    const K = '02' + '11'.repeat(32)
    const cands: TreasuryCandidate[] = [
      { outpoint: `${T}.0`, amount: MAX_UINT64, keyID: 'a', counterparty: K },
      { outpoint: `${T}.1`, amount: MAX_UINT64, keyID: 'b', counterparty: K }
    ]
    expect(selectTreasuryInputs(cands, MAX_UINT64 + 1n).total).toBe(2n * MAX_UINT64)
    expect(() => selectTreasuryInputs(cands, 2n * MAX_UINT64 + 1n)).toThrow(/insufficient/)
  })
})

describe('legacy holder/FT modules are gone', () => {
  it.each(['ftSelect.ts', 'ftCandidates.ts', 'unlock.ts', 'ftChange.ts', 'ftCandidatesBeef.test.ts'])('src/%s does not exist', f => {
    expect(existsSync(new URL(`../${f}`, import.meta.url))).toBe(false)
  })
})

// P9: selection is O(n log n). The reference below is the former O(n²)
// implementation, kept verbatim in shape; the new one must choose exactly the
// same coins, in the same order, on every fixture.
function referenceSelect (candidates: TreasuryCandidate[], target: bigint): { selected: TreasuryCandidate[], total: bigint } {
  type R = { c: TreasuryCandidate, rank: number }
  const selected: TreasuryCandidate[] = []
  let total = 0n
  if (target <= 0n) return { selected, total }
  const exact = (p: R[], rem: bigint): number => { let b = -1; for (let i = 0; i < p.length; i++) { if (p[i].c.amount !== rem) continue; if (b < 0 || p[i].rank < p[b].rank) b = i } return b }
  const over = (p: R[], rem: bigint): number => {
    let b = -1
    for (let i = 0; i < p.length; i++) {
      const r = p[i]; if (r.c.amount < rem) continue
      if (b < 0 || r.c.amount < p[b].c.amount || (r.c.amount === p[b].c.amount && r.rank < p[b].rank)) b = i
    }
    return b
  }
  const below = (p: R[], rem: bigint): number => {
    let b = -1
    for (let i = 0; i < p.length; i++) {
      const r = p[i]; if (r.c.amount >= rem) continue
      if (b < 0 || r.c.amount > p[b].c.amount || (r.c.amount === p[b].c.amount && r.rank > p[b].rank)) b = i
    }
    return b
  }
  const ranked: R[] = candidates.map((c, i) => ({ c, rank: c.order ?? i }))
  const from = (pool: R[]): void => {
    const avail = [...pool]
    while (total < target && avail.length > 0) {
      const rem = target - total
      let i = exact(avail, rem)
      if (i < 0) i = over(avail, rem)
      if (i < 0) i = below(avail, rem)
      if (i < 0) break
      const [x] = avail.splice(i, 1)
      selected.push(x.c)
      total += x.c.amount
    }
  }
  from(ranked.filter(r => r.c.confirmed === true))
  if (total < target) from(ranked.filter(r => r.c.confirmed !== true))
  if (total < target) throw new Error('insufficient')
  return { selected, total }
}

describe('selectTreasuryInputs matches the former O(n²) selection (P9)', () => {
  // Deterministic PRNG so a failure reproduces.
  let s = 12345
  const rnd = (n: number): number => { s = (s * 1103515245 + 12345) % 2147483648; return s % n }

  it('chooses the same coins on 3000 random fixtures (duplicate amounts, shared and missing ranks)', () => {
    for (let round = 0; round < 3000; round++) {
      const n = 1 + rnd(25)
      const cands: TreasuryCandidate[] = Array.from({ length: n }, (_, i) => ({
        outpoint: `o${i}.0`,
        amount: BigInt(1 + rnd(12)),
        keyID: 'k',
        counterparty: '',
        confirmed: rnd(3) !== 0,
        // Shared ranks (several outputs of one tx) and absent ones (txid unknown to listActions).
        ...(rnd(4) === 0 ? {} : { order: rnd(6) })
      }))
      const sum = cands.reduce((a, x) => a + x.amount, 0n)
      const target = BigInt(rnd(Number(sum) + 3)) - 1n
      let want: unknown, got: unknown
      try { want = referenceSelect(cands, target).selected.map(x => x.outpoint) } catch (e) { want = 'insufficient' }
      try { got = selectTreasuryInputs(cands, target).selected.map(x => x.outpoint) } catch (e) { got = /insufficient/.test(String(e)) ? 'insufficient' : e }
      expect(got, `round ${round}: target ${target} over ${JSON.stringify(cands, (_k, v) => typeof v === 'bigint' ? `${v}n` : v)}`).toEqual(want)
    }
  })

  it('stays fast on 50000 dust coins that all have to be taken', () => {
    const cands = Array.from({ length: 50000 }, (_, i) => c(1n, true, i))
    const r = selectTreasuryInputs(cands, 50000n)
    expect(r.selected).toHaveLength(50000)
    expect(r.total).toBe(50000n)
  })
})
