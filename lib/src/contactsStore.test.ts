/**
 * contactsStore.test.ts
 *
 * Tests for the wallet-native contacts store.
 *
 * Strategy (mirroring assets.test.ts):
 *   - Pure arg-builder helpers (buildSaveContactArgs, buildRemoveContactArgs)
 *     are tested with no wallet needed.
 *   - listContacts is tested against a mocked wallet.listOutputs.
 *   - saveContact and removeContact are tested by asserting createAction args
 *     (via a mock wallet); the tx.sign() path is skipped by having
 *     createAction return a txid directly (no signableTransaction).
 */

import { describe, it, expect, vi } from 'vitest'
import { LockingScript, PrivateKey, ProtoWallet, PushDrop, Utils } from '@bsv/sdk'
import {
  StoredContact,
  CONTACTS_BASKET,
  contactKeyID,
  sealContact,
  buildSaveContactArgs,
  buildRemoveContactArgs,
  listContacts,
  saveContact,
  removeContact
} from './contactsStore.js'

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

const CONTACT_A: StoredContact = {
  identityKey: '02aabbccdd' + '00'.repeat(28),
  name: 'Alice',
  email: 'alice@example.com'
}

const CONTACT_B: StoredContact = {
  identityKey: '03112233ff' + '00'.repeat(28),
  name: 'Bob'
}

// ---------------------------------------------------------------------------
// Pure helpers
// ---------------------------------------------------------------------------

describe('contactKeyID', () => {
  it('uses the first 16 chars of the identityKey', () => {
    expect(contactKeyID(CONTACT_A.identityKey)).toBe('contact-' + CONTACT_A.identityKey.slice(0, 16))
  })
})

describe('sealContact', () => {
  it('encrypts to self: the bytes carry no plaintext and the same wallet opens them', async () => {
    const pw = new ProtoWallet(new PrivateKey(7))
    const sealed = await sealContact(pw as any, CONTACT_A)
    const text = Utils.toUTF8(sealed)
    expect(text).not.toContain('Alice')
    expect(text).not.toContain('alice@example.com')
    const { plaintext } = await pw.decrypt({ ciphertext: sealed, protocolID: [2, 'mandala contact records'], keyID: '1', counterparty: 'self' })
    expect(JSON.parse(Utils.toUTF8(plaintext))).toEqual(CONTACT_A)
  })
})

// ---------------------------------------------------------------------------
// buildSaveContactArgs
// ---------------------------------------------------------------------------

describe('buildSaveContactArgs', () => {
  it('create-only: no inputs, one output in CONTACTS_BASKET with the sealed CI', () => {
    const args = buildSaveContactArgs([1, 2, 3], 'fakeLockHex')

    expect(args.inputs).toBeUndefined()
    expect(args.inputBEEF).toBeUndefined()
    expect(args.outputs).toHaveLength(1)

    const out = args.outputs[0]
    expect(out.basket).toBe(CONTACTS_BASKET)
    expect(out.lockingScript).toBe('fakeLockHex')
    expect(JSON.parse(out.customInstructions)).toEqual({ v: 2, sealed: Utils.toBase64([1, 2, 3]) })
    expect(args.description).not.toContain('Alice')
    expect(out.tags).toContain('mandala')
    expect(out.tags).toContain('contact')
    expect(args.options.randomizeOutputs).toBe(false)
    expect(args.labels).toContain('contact-save')
  })

  it('replace: includes input with outpoint + inputBEEF', () => {
    const existing = { outpoint: 'prevTxid.0', beef: [1, 2, 3] }
    const args = buildSaveContactArgs([1, 2, 3], 'fakeLockHex', existing)

    expect(args.inputs).toHaveLength(1)
    expect(args.inputs![0].outpoint).toBe('prevTxid.0')
    expect(args.inputs![0].inputDescription).toContain('replace')
    expect(args.inputBEEF).toEqual([1, 2, 3])
    expect(args.outputs).toHaveLength(1)
    expect(args.description).toContain('update')
  })
})

// ---------------------------------------------------------------------------
// buildRemoveContactArgs
// ---------------------------------------------------------------------------

describe('buildRemoveContactArgs', () => {
  it('produces one input per outpoint with the BEEF', () => {
    const outpoints = ['txA.0', 'txB.1']
    const beef = [10, 20, 30]
    const args = buildRemoveContactArgs(CONTACT_A.identityKey, outpoints, beef)

    expect(args.inputs).toHaveLength(2)
    expect(args.inputs[0].outpoint).toBe('txA.0')
    expect(args.inputs[1].outpoint).toBe('txB.1')
    expect(args.inputBEEF).toEqual(beef)
    expect(args.labels).toContain('contact-remove')
    expect(args.options.randomizeOutputs).toBe(false)
  })
})

// ---------------------------------------------------------------------------
// Minimal mock wallet
// ---------------------------------------------------------------------------

function makeMockWallet (overrides: Partial<{
  listOutputsLockingScripts: any[]
  listOutputsBEEF: number[]
  createActionResult: any
}> = {}) {
  const {
    listOutputsLockingScripts = [],
    listOutputsBEEF = [0xbe, 0xef],
    createActionResult = { txid: 'deadbeef01' + '00'.repeat(27) }
  } = overrides

  const wallet = {
    listOutputs: vi.fn(async (args: any) => {
      if (args.include === 'entire transactions') {
        return { outputs: [], BEEF: listOutputsBEEF }
      }
      // 'locking scripts' mode
      return { outputs: listOutputsLockingScripts }
    }),
    createAction: vi.fn(async (_args: any) => createActionResult),
    signAction: vi.fn(async (_args: any) => ({ txid: 'signedTxid' + '00'.repeat(27), tx: [1] })),
    getPublicKey: vi.fn(async () => ({ publicKey: '02' + '00'.repeat(32) })),
    encrypt: vi.fn(async () => ({ ciphertext: [9, 9, 9] })),
    decrypt: vi.fn(async () => { throw new Error('not sealed by this mock') }),
    createSignature: vi.fn(async () => ({ signature: new Uint8Array(71) }))
  }
  return wallet
}

// ---------------------------------------------------------------------------
// listContacts
// ---------------------------------------------------------------------------

describe('listContacts', () => {
  it('returns empty array when basket is empty', async () => {
    const wallet = makeMockWallet({ listOutputsLockingScripts: [] })
    const result = await listContacts(wallet as any)
    expect(result).toEqual([])
  })

  it('parses contacts from customInstructions', async () => {
    const outputs = [
      { outpoint: 'tx1.0', customInstructions: JSON.stringify(CONTACT_A), lockingScript: '76a9' },
      { outpoint: 'tx2.0', customInstructions: JSON.stringify(CONTACT_B), lockingScript: '76a9' }
    ]
    const wallet = makeMockWallet({ listOutputsLockingScripts: outputs })
    const result = await listContacts(wallet as any)
    expect(result).toHaveLength(2)
    expect(result.map(c => c.identityKey)).toContain(CONTACT_A.identityKey)
    expect(result.map(c => c.identityKey)).toContain(CONTACT_B.identityKey)
  })

  it('dedupes by identityKey — last output wins', async () => {
    const contactAv2: StoredContact = { ...CONTACT_A, name: 'Alice Updated' }
    const outputs = [
      { outpoint: 'tx1.0', customInstructions: JSON.stringify(CONTACT_A), lockingScript: '76a9' },
      { outpoint: 'tx2.0', customInstructions: JSON.stringify(contactAv2), lockingScript: '76a9' }
    ]
    const wallet = makeMockWallet({ listOutputsLockingScripts: outputs })
    const result = await listContacts(wallet as any)
    // Only one entry for the same identityKey; the last one (index 1) wins.
    expect(result).toHaveLength(1)
    expect(result[0].name).toBe('Alice Updated')
  })

  it('skips outputs with missing or malformed customInstructions', async () => {
    const outputs = [
      { outpoint: 'tx1.0', customInstructions: null, lockingScript: '76a9' },
      { outpoint: 'tx2.0', customInstructions: 'not-json', lockingScript: '76a9' },
      { outpoint: 'tx3.0', customInstructions: JSON.stringify({ foo: 'bar' }), lockingScript: '76a9' },
      { outpoint: 'tx4.0', customInstructions: JSON.stringify(CONTACT_B), lockingScript: '76a9' }
    ]
    const wallet = makeMockWallet({ listOutputsLockingScripts: outputs })
    const result = await listContacts(wallet as any)
    expect(result).toHaveLength(1)
    expect(result[0].identityKey).toBe(CONTACT_B.identityKey)
  })
})

// ---------------------------------------------------------------------------
// saveContact
// ---------------------------------------------------------------------------

describe('saveContact', () => {
  it('calls createAction with CONTACTS_BASKET output and correct customInstructions', async () => {
    // No existing outputs → create-only path.
    const wallet = makeMockWallet({ listOutputsLockingScripts: [] })

    // Mock PushDrop to avoid real crypto in unit tests.
    const mockLock = vi.fn(async () => ({ toHex: () => 'pushdropLockHex' }))
    vi.doMock('@bsv/sdk', async (importOriginal) => {
      const actual = await importOriginal() as any
      return {
        ...actual,
        PushDrop: class {
          constructor (_w: any) {}
          lock = mockLock
          unlock () { return { sign: async () => ({ toHex: () => '' }), estimateLength: async () => 73 } }
        }
      }
    })

    // Because vi.doMock only affects future imports, we test the args that
    // createAction receives instead (the observable side-effect).
    // We call saveContact and assert on createAction's first call args.
    const result = await saveContact(wallet as any, CONTACT_A)

    // createAction must have been called at least once for the save.
    expect(wallet.createAction).toHaveBeenCalled()

    const callArgs = wallet.createAction.mock.calls[0][0] as any
    // Must have an output in the contacts basket.
    const contactOutput = callArgs.outputs?.find((o: any) => o.basket === CONTACTS_BASKET)
    expect(contactOutput).toBeDefined()
    expect(contactOutput.satoshis).toBe(1)

    // customInstructions carry the sealed record, never the plaintext.
    expect(contactOutput.customInstructions).not.toContain('Alice')
    expect(JSON.parse(contactOutput.customInstructions).v).toBe(2)

    expect(callArgs.options?.randomizeOutputs).toBe(false)
    expect(callArgs.labels).toContain('contact-save')

    expect(result.txid).toBeTruthy()

    vi.doUnmock('@bsv/sdk')
  })

  it('includes the existing outpoint as an input when replacing', async () => {
    // Return an existing contact output in the basket.
    const existingOutputs = [
      {
        outpoint: 'existingTx.0',
        customInstructions: JSON.stringify(CONTACT_A),
        lockingScript: '76a9'
      }
    ]
    const wallet = makeMockWallet({ listOutputsLockingScripts: existingOutputs })

    await saveContact(wallet as any, { ...CONTACT_A, name: 'Alice v2' })

    // Find the createAction call that has inputs (the replace call).
    const replaceCalls = wallet.createAction.mock.calls.filter(
      (call: any[]) => call[0].inputs != null && call[0].inputs.length > 0
    )
    expect(replaceCalls.length).toBeGreaterThan(0)

    const replaceArgs = replaceCalls[0][0] as any
    expect(replaceArgs.inputs[0].outpoint).toBe('existingTx.0')
    expect(replaceArgs.inputs[0].inputDescription).toContain('replace')
    expect(replaceArgs.inputBEEF).toBeDefined()
  })
})

// ---------------------------------------------------------------------------
// removeContact
// ---------------------------------------------------------------------------

describe('removeContact', () => {
  it('does nothing when no outputs match the identityKey', async () => {
    const outputs = [
      { outpoint: 'tx1.0', customInstructions: JSON.stringify(CONTACT_B), lockingScript: '76a9' }
    ]
    const wallet = makeMockWallet({ listOutputsLockingScripts: outputs })
    await removeContact(wallet as any, CONTACT_A.identityKey)
    // createAction should NOT be called if there is nothing to remove.
    expect(wallet.createAction).not.toHaveBeenCalled()
  })

  it('issues a spend of the matching outpoint', async () => {
    const outputs = [
      {
        outpoint: 'matchedTx.0',
        customInstructions: JSON.stringify(CONTACT_A),
        lockingScript: '76a9' + '14' + '00'.repeat(20) + '88ac'
      }
    ]
    const wallet = makeMockWallet({ listOutputsLockingScripts: outputs })

    await removeContact(wallet as any, CONTACT_A.identityKey)

    expect(wallet.createAction).toHaveBeenCalled()
    const callArgs = wallet.createAction.mock.calls[0][0] as any
    expect(callArgs.inputs).toHaveLength(1)
    expect(callArgs.inputs[0].outpoint).toBe('matchedTx.0')
    expect(callArgs.labels).toContain('contact-remove')
  })

  it('spends all matching outpoints when multiple duplicates exist', async () => {
    const outputs = [
      {
        outpoint: 'dup1.0',
        customInstructions: JSON.stringify(CONTACT_A),
        lockingScript: '76a9'
      },
      {
        outpoint: 'dup2.0',
        customInstructions: JSON.stringify(CONTACT_A),
        lockingScript: '76a9'
      }
    ]
    const wallet = makeMockWallet({ listOutputsLockingScripts: outputs })

    await removeContact(wallet as any, CONTACT_A.identityKey)

    const callArgs = wallet.createAction.mock.calls[0][0] as any
    expect(callArgs.inputs).toHaveLength(2)
    const outpoints = callArgs.inputs.map((i: any) => i.outpoint)
    expect(outpoints).toContain('dup1.0')
    expect(outpoints).toContain('dup2.0')
  })
})

// ---------------------------------------------------------------------------
// S15: the PushDrop output is broadcast, so the record is encrypted to self
// ---------------------------------------------------------------------------

describe('S15: contact records are encrypted to self', () => {
  /** A real ProtoWallet (keys, encrypt, sign) with a recording basket. */
  function sealingWallet () {
    const pw = new ProtoWallet(new PrivateKey(42))
    const stored: any[] = []
    let n = 0
    const w: any = {
      getPublicKey: pw.getPublicKey.bind(pw),
      createSignature: pw.createSignature.bind(pw),
      encrypt: pw.encrypt.bind(pw),
      decrypt: pw.decrypt.bind(pw),
      listOutputs: vi.fn(async (a: any) => a.include === 'entire transactions'
        ? { outputs: [], BEEF: [0xbe, 0xef] }
        : { outputs: stored }),
      createAction: vi.fn(async (a: any) => {
        for (const o of a.outputs ?? []) stored.push({ outpoint: `t${n}.0`, customInstructions: o.customInstructions, lockingScript: o.lockingScript })
        return { txid: `${String(n++).padStart(64, '0')}` }
      }),
      signAction: vi.fn()
    }
    return { w, stored }
  }

  it('saveContact puts no name, email, handle or note on chain or in customInstructions, and listContacts reads it back', async () => {
    const { w, stored } = sealingWallet()
    const c: StoredContact = { ...CONTACT_A, handle: '@alice', note: 'met at the fair' }
    await saveContact(w, c)
    expect(stored).toHaveLength(1)
    const fields = PushDrop.decode(LockingScript.fromHex(stored[0].lockingScript)).fields
    for (const bytes of [...fields.map(f => Utils.toUTF8(f)), stored[0].customInstructions]) {
      for (const secret of ['Alice', 'alice@example.com', '@alice', 'met at the fair']) expect(bytes).not.toContain(secret)
    }
    expect(await listContacts(w)).toEqual([c])
  })

  it('old plaintext records still read, alongside sealed ones; removeContact finds a sealed record', async () => {
    const { w, stored } = sealingWallet()
    stored.push({ outpoint: 'old.0', customInstructions: JSON.stringify(CONTACT_B), lockingScript: '76a9' })
    await saveContact(w, CONTACT_A)
    const listed = await listContacts(w)
    expect(listed).toHaveLength(2)
    expect(listed).toEqual(expect.arrayContaining([CONTACT_A, CONTACT_B]))

    w.createAction.mockClear()
    w.createAction.mockResolvedValueOnce({})
    await removeContact(w, CONTACT_A.identityKey)
    expect(w.createAction.mock.calls[0][0].inputs.map((i: any) => i.outpoint)).toEqual(['t0.0'])
  })

  // Review P1-5: a wallet that cannot decrypt right now (denied, locked,
  // timed out) must not read as "no contacts": list would show nothing, save
  // would add a duplicate, remove would silently do nothing.
  it('a wallet error on decrypt is rethrown by list, save and remove; nothing is created or spent', async () => {
    const { w, stored } = sealingWallet()
    await saveContact(w, CONTACT_A)
    w.createAction.mockClear()
    w.decrypt = vi.fn(async () => { throw new Error('Permission denied: protocol mandala contact records') })
    await expect(listContacts(w)).rejects.toThrow(/Permission denied/)
    await expect(saveContact(w, { ...CONTACT_A, name: 'Alice v2' })).rejects.toThrow(/Permission denied/)
    await expect(removeContact(w, CONTACT_A.identityKey)).rejects.toThrow(/Permission denied/)
    expect(w.createAction).not.toHaveBeenCalled()
    expect(stored).toHaveLength(1)
  })

  it('opens records concurrently, at most 8 decrypts in flight, keeping basket order', async () => {
    const { w, stored } = sealingWallet()
    const contacts = Array.from({ length: 20 }, (_, i) => ({ identityKey: `02${String(i).padStart(64, '0')}`, name: `C${i}` }))
    for (const c of contacts) stored.push({ outpoint: `${c.name}.0`, customInstructions: JSON.stringify({ v: 2, sealed: Utils.toBase64(await sealContact(w, c)) }) })
    const real = w.decrypt
    let inFlight = 0
    let peak = 0
    w.decrypt = async (a: any) => {
      peak = Math.max(peak, ++inFlight)
      await new Promise(resolve => setTimeout(resolve, 2))
      try { return await real(a) } finally { inFlight-- }
    }
    expect((await listContacts(w)).map(c => c.name)).toEqual(contacts.map(c => c.name))
    expect(peak).toBeGreaterThan(1)
    expect(peak).toBeLessThanOrEqual(8)
  })

  it('a sealed record this wallet cannot open is skipped, not thrown', async () => {
    const { w, stored } = sealingWallet()
    const other = new ProtoWallet(new PrivateKey(43))
    stored.push({ outpoint: 'x.0', customInstructions: JSON.stringify({ v: 2, sealed: Utils.toBase64(await sealContact(other as any, CONTACT_A)) }) })
    expect(await listContacts(w)).toEqual([])
  })
})
