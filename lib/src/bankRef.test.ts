/**
 * S15 (b): bankRef is an issuer-keyed HMAC of the deposit reference, not its
 * bare SHA-256, so anyone reading the chain cannot brute-force a short
 * reference (BR-1042) back out of it. Same 32 bytes on the wire.
 */
import { describe, it, expect } from 'vitest'
import { Hash, PrivateKey, ProtoWallet, Utils } from '@bsv/sdk'
import { bankRefDigest, withBankRef } from './assets.js'
import { decodeAdminDetails, encodeAdminDetails } from './brc162.js'
import { guardIssueSubmit } from './submitGuards.js'

const A = `${'ab'.repeat(32)}_0`
const B = `${'cd'.repeat(32)}_0`
const issuer = new ProtoWallet(new PrivateKey(5))

describe('bankRefDigest', () => {
  it('is 64 lowercase hex, deterministic per issuer and asset, and not the bare sha256', async () => {
    const d = await bankRefDigest(issuer as any, A, 'BR-1042')
    expect(d).toMatch(/^[0-9a-f]{64}$/)
    expect(await bankRefDigest(issuer as any, A, ' BR-1042 ')).toBe(d)
    expect(d).not.toBe(Utils.toHex(Hash.sha256(Utils.toArray('BR-1042', 'utf8'))))
    expect(await bankRefDigest(issuer as any, B, 'BR-1042')).not.toBe(d)
    expect(await bankRefDigest(new ProtoWallet(new PrivateKey(6)) as any, A, 'BR-1042')).not.toBe(d)
  })

  it('passes the issue guard and still encodes as the overlay\'s 32-byte bankRef', async () => {
    const d = await bankRefDigest(issuer as any, A, 'BR-1042')
    expect(guardIssueSubmit({ assetId: A, amount: 1n, bankRef: d, walletReady: true }).ok).toBe(true)
    const details = withBankRef({ kind: 'issue' as const }, d)
    expect(decodeAdminDetails(encodeAdminDetails(details))).toEqual({ kind: 'issue', bankRef: d })
  })

  it('refuses an empty reference', async () => {
    await expect(bankRefDigest(issuer as any, A, '  ')).rejects.toThrow(/reference/)
  })
})
