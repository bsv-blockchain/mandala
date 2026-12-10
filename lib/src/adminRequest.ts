/**
 * Wallet-signed requests for the overlay's identity-bearing admin routes
 * (GET /admin/registry, /admin/activity, /admin/admission/:txid). The overlay
 * fails closed on them: it accepts a request only when it is signed by one of
 * its MANDALA_ISSUER_KEYS, within ±120 s of its clock, with a nonce it has not
 * seen (overlay-go/internal/httpapi/admin_auth.go). No bearer token travels
 * from a browser.
 *
 * The wallet signs, with BRC-100 createSignature,
 *   "mandala-admin-v1\n<METHOD>\n<path?query as sent>\n<timestamp ms>\n<nonce>"
 * under ADMIN_REQUEST_PROTOCOL, keyID = the nonce, counterparty = the
 * overlay's identity key (so a signature for one overlay does not verify at
 * another). The overlay must be served at the root of OVERLAY_URL's origin: a
 * proxy that rewrites the path breaks the signature.
 */
import { Random, Utils, WalletInterface, WalletProtocol } from '@bsv/sdk'
import { OVERLAY_IDENTITY_KEY, OVERLAY_IDENTITY_KEY_UNSET } from './constants.js'

export const ADMIN_REQUEST_PROTOCOL: WalletProtocol = [2, 'mandala admin request']

/** The slice of a BRC-100 wallet that signs admin requests. */
export type AdminSigner = Pick<WalletInterface, 'getPublicKey' | 'createSignature'>

const ADMIN_REQUEST_TAG = 'mandala-admin-v1'

/** The exact string the wallet signs (and the overlay rebuilds). */
export function adminRequestMessage (method: string, target: string, timestamp: string, nonce: string): string {
  return `${ADMIN_REQUEST_TAG}\n${method}\n${target}\n${timestamp}\n${nonce}`
}

export interface AdminRequestHeaders extends Record<string, string> {
  'X-Mandala-Identity': string
  'X-Mandala-Timestamp': string
  'X-Mandala-Nonce': string
  'X-Mandala-Signature': string
}

/**
 * Sign one admin request. `url` is the absolute URL passed to fetch; the
 * signed target is its path and query as the WHATWG URL serializes them,
 * which is what fetch sends. `timestamp` and `nonce` are for test vectors;
 * leave them out otherwise (a nonce is single use).
 */
export async function signAdminRequest (
  wallet: AdminSigner,
  method: string,
  url: string,
  opts: { timestamp?: number, nonce?: string } = {}
): Promise<AdminRequestHeaders> {
  if (OVERLAY_IDENTITY_KEY === '') throw new Error(OVERLAY_IDENTITY_KEY_UNSET)
  const u = new URL(url)
  const target = u.pathname + u.search
  const timestamp = String(opts.timestamp ?? Date.now())
  const nonce = opts.nonce ?? Utils.toHex(Random(16))
  const { publicKey } = await wallet.getPublicKey({ identityKey: true })
  const { signature } = await wallet.createSignature({
    protocolID: ADMIN_REQUEST_PROTOCOL,
    keyID: nonce,
    counterparty: OVERLAY_IDENTITY_KEY,
    data: Utils.toArray(adminRequestMessage(method, target, timestamp, nonce), 'utf8')
  })
  return {
    'X-Mandala-Identity': publicKey,
    'X-Mandala-Timestamp': timestamp,
    'X-Mandala-Nonce': nonce,
    'X-Mandala-Signature': Utils.toHex(signature)
  }
}

/** GET `url` with freshly signed admin headers. */
export async function adminFetch (wallet: AdminSigner, url: string): Promise<Response> {
  const href = new URL(url).href
  return await fetch(href, { headers: await signAdminRequest(wallet, 'GET', href) })
}
