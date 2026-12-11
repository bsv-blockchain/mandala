/**
 * contactsStore.ts — wallet-native managed contacts via PushDrop + WalletClient.
 *
 * Contacts live as wallet-owned PushDrop outputs in CONTACTS_BASKET; the
 * PushDrop output makes each contact a real spendable UTXO. That output is
 * broadcast, so the record (name, email, handle, note) is encrypted to self
 * (`wallet.encrypt`, CONTACT_RECORD_PROTOCOL) before it goes into the PushDrop
 * field, and `customInstructions` carry the same ciphertext as
 * `{"v":2,"sealed":"<base64>"}`. Records written before that (plaintext
 * contact JSON in customInstructions) are still read.
 *
 * Public API:
 *   listContacts(wallet)                → Promise<StoredContact[]>
 *   saveContact(wallet, contact)        → Promise<{ txid: string }>
 *   removeContact(wallet, identityKey)  → Promise<void>
 */

import { PushDrop, Utils, Transaction, WalletProtocol, WalletInterface, LockingScript, type ListOutputsResult, type WalletOutput } from '@bsv/sdk'
import { listAllOutputs } from './walletPaging.js'

// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

export const CONTACTS_BASKET = 'mandala-contacts'
export const CONTACTS_PROTOCOL: WalletProtocol = [2, 'mandala contacts']
/** Encryption of the record itself (to self); never the PushDrop signing protocol. */
export const CONTACT_RECORD_PROTOCOL: WalletProtocol = [2, 'mandala contact records']
const CONTACT_RECORD_KEY_ID = '1'

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

export interface StoredContact {
  identityKey: string
  name: string
  email?: string
  handle?: string
  note?: string
  avatarURL?: string
  badgeLabel?: string
}

// ---------------------------------------------------------------------------
// Pure arg-builder helpers — unit-testable without wallet/signing machinery.
// ---------------------------------------------------------------------------

/** Returns the keyID string for a given identityKey. */
export function contactKeyID (identityKey: string): string {
  return 'contact-' + identityKey.slice(0, 16)
}

/** The contact JSON encrypted to self: the only bytes that go on chain. */
export async function sealContact (wallet: Pick<WalletInterface, 'encrypt'>, contact: StoredContact): Promise<number[]> {
  const { ciphertext } = await wallet.encrypt({
    plaintext: Utils.toArray(JSON.stringify(contact), 'utf8'),
    protocolID: CONTACT_RECORD_PROTOCOL,
    keyID: CONTACT_RECORD_KEY_ID,
    counterparty: 'self'
  })
  return ciphertext
}

const isContact = (v: unknown): v is StoredContact =>
  typeof (v as Partial<StoredContact> | null)?.identityKey === 'string' && (v as StoredContact).identityKey !== ''

const parseJson = (text: string): unknown => {
  try {
    return JSON.parse(text) as unknown
  } catch {
    return undefined
  }
}

/** The SDK's AES-GCM failure: these bytes do not open under this key (corrupt, or sealed elsewhere). */
const isUndecryptable = (e: unknown): boolean => /^Decryption failed/.test(String((e as Error)?.message ?? ''))

/**
 * The contact in one output's customInstructions: a sealed (v2) record opened
 * with the wallet, or a legacy plaintext one. Undefined only when the record
 * is absent, malformed, or its ciphertext does not open under this key. A
 * wallet error (permission denied, locked, timeout) is rethrown: reading it as
 * "no contact" would make save add a duplicate and remove do nothing.
 */
async function openContact (wallet: Pick<WalletInterface, 'decrypt'>, ci: unknown): Promise<StoredContact | undefined> {
  if (typeof ci !== 'string' || ci === '') return undefined
  const parsed = parseJson(ci)
  const sealed = parsed as { v?: unknown, sealed?: unknown } | null | undefined
  if (sealed?.v !== 2 || typeof sealed.sealed !== 'string') return isContact(parsed) ? parsed : undefined
  let ciphertext: number[]
  try {
    ciphertext = Utils.toArray(sealed.sealed, 'base64')
  } catch {
    return undefined
  }
  let plaintext: number[]
  try {
    plaintext = (await wallet.decrypt({
      ciphertext,
      protocolID: CONTACT_RECORD_PROTOCOL,
      keyID: CONTACT_RECORD_KEY_ID,
      counterparty: 'self'
    })).plaintext
  } catch (e) {
    if (isUndecryptable(e)) return undefined
    throw e
  }
  const contact = parseJson(Utils.toUTF8(plaintext))
  return isContact(contact) ? contact : undefined
}

/** Decrypts in flight at once: a wallet round trip each, without flooding the wallet. */
const OPEN_CONCURRENCY = 8

/** Every readable contact record in `outputs`, in order, with its output. */
async function openAll (wallet: Pick<WalletInterface, 'decrypt'>, outputs: WalletOutput[]): Promise<Array<{ output: WalletOutput, contact: StoredContact }>> {
  const contacts: Array<StoredContact | undefined> = new Array(outputs.length)
  let next = 0
  const worker = async (): Promise<void> => {
    while (next < outputs.length) {
      const i = next++
      contacts[i] = await openContact(wallet, outputs[i].customInstructions)
    }
  }
  await Promise.all(Array.from({ length: Math.min(OPEN_CONCURRENCY, outputs.length) }, worker))
  const found: Array<{ output: WalletOutput, contact: StoredContact }> = []
  outputs.forEach((output, i) => {
    const contact = contacts[i]
    if (contact != null) found.push({ output, contact })
  })
  return found
}

export interface ContactSaveArgs {
  description: string
  labels: string[]
  outputs: Array<{
    satoshis: number
    lockingScript: string
    outputDescription: string
    basket: string
    customInstructions: string
    tags: string[]
  }>
  options: { randomizeOutputs: boolean }
  /** Present when replacing an existing output. */
  inputBEEF?: number[]
  inputs?: Array<{
    outpoint: string
    unlockingScriptLength: number
    inputDescription: string
  }>
}

/**
 * Pure builder: given the sealed record (sealContact), its lockingScript hex
 * and an optional existing outpoint to replace, returns the createAction args
 * for saveContact. Nothing of the plaintext contact goes into the args.
 */
export function buildSaveContactArgs (
  sealed: number[],
  lockingScriptHex: string,
  existing?: { outpoint: string, beef: number[] }
): ContactSaveArgs {
  const ci = JSON.stringify({ v: 2, sealed: Utils.toBase64(sealed) })
  const output = {
    satoshis: 1,
    lockingScript: lockingScriptHex,
    outputDescription: 'contact record',
    basket: CONTACTS_BASKET,
    customInstructions: ci,
    tags: ['mandala', 'contact']
  }

  if (existing != null) {
    return {
      description: 'update contact record',
      labels: ['mandala', 'contact-save'],
      inputBEEF: existing.beef,
      inputs: [{
        outpoint: existing.outpoint,
        unlockingScriptLength: 74,
        inputDescription: 'replace contact'
      }],
      outputs: [output],
      options: { randomizeOutputs: false }
    }
  }

  return {
    description: 'save contact record',
    labels: ['mandala', 'contact-save'],
    outputs: [output],
    options: { randomizeOutputs: false }
  }
}

export interface ContactRemoveArgs {
  description: string
  labels: string[]
  inputBEEF: number[]
  inputs: Array<{
    outpoint: string
    unlockingScriptLength: number
    inputDescription: string
  }>
  options: { randomizeOutputs: boolean }
}

/**
 * Pure builder: given the outpoints to remove and their BEEF, returns the
 * createAction args for removeContact.
 */
export function buildRemoveContactArgs (
  identityKey: string,
  outpoints: string[],
  beef: number[]
): ContactRemoveArgs {
  return {
    description: `remove contact ${identityKey.slice(0, 12)}`,
    labels: ['mandala', 'contact-remove'],
    inputBEEF: beef,
    inputs: outpoints.map(op => ({
      outpoint: op,
      unlockingScriptLength: 74,
      inputDescription: 'remove contact'
    })),
    options: { randomizeOutputs: false }
  }
}

// ---------------------------------------------------------------------------
// listContacts — read from wallet basket
// ---------------------------------------------------------------------------

/**
 * List all stored contacts, deduped by identityKey (latest wins).
 * Records are read from customInstructions, which the wallet stores
 * alongside each PushDrop output in CONTACTS_BASKET (sealed or legacy
 * plaintext; malformed or unopenable records are skipped).
 */
export async function listContacts (wallet: WalletInterface): Promise<StoredContact[]> {
  const res = await listAllOutputs(wallet, {
    basket: CONTACTS_BASKET,
    include: 'locking scripts',
    includeCustomInstructions: true
  })

  // Use a Map to dedupe — last entry for each identityKey wins.
  const map = new Map<string, StoredContact>()
  for (const { contact } of await openAll(wallet, res.outputs)) map.set(contact.identityKey, contact)
  return [...map.values()]
}

// ---------------------------------------------------------------------------
// saveContact — create or replace a contact output
// ---------------------------------------------------------------------------

/**
 * Save (or update) a contact. If an existing output for the same identityKey
 * is found, it is spent in the same action so the record is replaced, not
 * duplicated. Falls back to create-only if BEEF is unavailable; deduplication
 * via listContacts still works in that case.
 */
export async function saveContact (
  wallet: WalletInterface,
  contact: StoredContact
): Promise<{ txid: string }> {
  const keyID = contactKeyID(contact.identityKey)

  // Build the PushDrop locking script over the sealed record (S15: this
  // output is broadcast; the plaintext never leaves the wallet).
  const sealed = await sealContact(wallet, contact)
  const lockingScript = await new PushDrop(wallet).lock(
    [sealed], CONTACTS_PROTOCOL, keyID, 'self', true, false
  )
  const lockingScriptHex = lockingScript.toHex()

  // Look for an existing output to replace.
  let existing: { outpoint: string, beef: number[] } | undefined

  let listed: { scriptRes: ListOutputsResult, beefRes: ListOutputsResult } | undefined
  try {
    const scriptRes = await listAllOutputs(wallet, {
      basket: CONTACTS_BASKET,
      include: 'locking scripts',
      includeCustomInstructions: true
    })
    const beefRes = await listAllOutputs(wallet, {
      basket: CONTACTS_BASKET,
      include: 'entire transactions'
    })
    listed = { scriptRes, beefRes }
  } catch {
    // If we can't list existing outputs, proceed with create-only.
  }
  if (listed != null) {
    // Outside the catch: a wallet that cannot decrypt must stop the save, not
    // turn it into a duplicate.
    const match = (await openAll(wallet, listed.scriptRes.outputs)).find(r => r.contact.identityKey === contact.identityKey)
    if (match != null && listed.beefRes.BEEF != null) {
      existing = { outpoint: match.output.outpoint, beef: listed.beefRes.BEEF as number[] }
    }
  }

  const actionArgs = buildSaveContactArgs(sealed, lockingScriptHex, existing)

  if (existing != null) {
    // Replace path: spend prior output + create new one in a single action.
    const created = await wallet.createAction(actionArgs as any)
    if (created.signableTransaction == null) {
      // No signing needed (wallet auto-signed) or error.
      return { txid: (created as any).txid ?? '' }
    }

    const tx = Transaction.fromBEEF(created.signableTransaction.tx as number[])
    const pd = new PushDrop(wallet)
    tx.inputs[0].unlockingScriptTemplate = pd.unlock(
      CONTACTS_PROTOCOL, keyID, 'self', 'all', false
    )
    await tx.sign()

    const signed = await wallet.signAction({
      reference: created.signableTransaction.reference,
      spends: { '0': { unlockingScript: tx.inputs[0].unlockingScript!.toHex() } }
    })

    if (signed.txid == null) throw new Error('saveContact: signAction returned no txid')
    return { txid: signed.txid }
  }

  // Create-only path (no existing output found).
  const created = await wallet.createAction(actionArgs as any)
  if (created.txid != null) return { txid: created.txid }
  if (created.signableTransaction != null) {
    // Wallet required signing even for a create-only action (unusual but handle it).
    const signed = await wallet.signAction({
      reference: created.signableTransaction.reference,
      spends: {}
    })
    return { txid: signed.txid ?? '' }
  }
  throw new Error('saveContact: createAction returned neither txid nor signableTransaction')
}

// ---------------------------------------------------------------------------
// removeContact — spend all outputs for the given identityKey
// ---------------------------------------------------------------------------

/**
 * Remove a contact by spending all its outputs from CONTACTS_BASKET.
 * Mirrors the spend pattern used by submitAdminAction in assets.ts.
 */
export async function removeContact (
  wallet: WalletInterface,
  identityKey: string
): Promise<void> {
  const scriptRes = await listAllOutputs(wallet, {
    basket: CONTACTS_BASKET,
    include: 'locking scripts',
    includeCustomInstructions: true
  })
  const beefRes = await listAllOutputs(wallet, {
    basket: CONTACTS_BASKET,
    include: 'entire transactions'
  })

  if (beefRes.BEEF == null) throw new Error('removeContact: listOutputs returned no BEEF')

  // Find matching outpoints (sealed or legacy plaintext records).
  const outpointsToRemove = (await openAll(wallet, scriptRes.outputs))
    .filter(r => r.contact.identityKey === identityKey)
    .map(r => r.output.outpoint)

  if (outpointsToRemove.length === 0) return // nothing to remove

  const keyID = contactKeyID(identityKey)
  const actionArgs = buildRemoveContactArgs(identityKey, outpointsToRemove, beefRes.BEEF as number[])

  const created = await wallet.createAction(actionArgs as any)
  if (created.signableTransaction == null) return // auto-signed or done

  const tx = Transaction.fromBEEF(created.signableTransaction.tx as number[])
  const pd = new PushDrop(wallet)

  // Find the locking script for the output being spent so PushDrop.unlock can
  // use it for sighash computation. We need the script from scriptRes.
  for (let i = 0; i < outpointsToRemove.length; i++) {
    const outpoint = outpointsToRemove[i]
    const matchedOutput = scriptRes.outputs.find(o => o.outpoint === outpoint)
    const lockingScriptHex = matchedOutput != null
      ? (matchedOutput as { lockingScript?: string }).lockingScript
      : undefined
    const lockScript = lockingScriptHex != null
      ? LockingScript.fromHex(lockingScriptHex)
      : undefined

    tx.inputs[i].unlockingScriptTemplate = pd.unlock(
      CONTACTS_PROTOCOL, keyID, 'self', 'all', false, 1, lockScript
    )
  }
  await tx.sign()

  const spends: Record<string, { unlockingScript: string }> = {}
  for (let i = 0; i < outpointsToRemove.length; i++) {
    spends[String(i)] = { unlockingScript: tx.inputs[i].unlockingScript!.toHex() }
  }

  await wallet.signAction({
    reference: created.signableTransaction.reference,
    spends
  })
}
