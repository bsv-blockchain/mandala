/**
 * Wallet-signed requests for the overlay's identity-bearing admin routes
 * (GET /admin/registry, /admin/activity, /admin/admission/:txid). The overlay
 * fails closed on them: it accepts a request only when it is signed by one of
 * its MANDALA_ISSUER_KEYS, within ±120 s of its clock, with a nonce it has not
 * seen (overlay-go/internal/httpapi/admin_auth.go). No bearer token travels
 * from a browser.
 *
 * The wallet signs, with BRC-100 createSignature,
 *   "mandala-admin-v1\n<origin>\n<METHOD>\n<path?query as sent>\n<timestamp ms>\n<nonce>"
 * under ADMIN_REQUEST_PROTOCOL, keyID = the nonce, counterparty = the
 * overlay's identity key. The origin (canonicalOrigin of the request URL) must
 * equal the overlay's HOSTING_URL origin, so a signature for one overlay does
 * not verify at another that shares its key. The overlay must be served at the
 * root of that origin: a proxy that rewrites the path breaks the signature.
 *
 * React Native safe: the URL is split with a regular expression, never the
 * URL global, and the signed target is the URL's path and query exactly as
 * given. Pass an already-encoded URL (URLSearchParams output, hex txids), so
 * fetch sends the same bytes.
 */
import { Random, Utils, WalletInterface, WalletProtocol } from '@bsv/sdk'
import { OVERLAY_IDENTITY_KEY, OVERLAY_IDENTITY_KEY_UNSET } from './constants.js'

export const ADMIN_REQUEST_PROTOCOL: WalletProtocol = [2, 'mandala admin request']

/** The slice of a BRC-100 wallet that signs admin requests. */
export type AdminSigner = Pick<WalletInterface, 'getPublicKey' | 'createSignature'>

const ADMIN_REQUEST_TAG = 'mandala-admin-v1'

/** The overlay's 401 code for a timestamp outside its window (this device's clock is off). */
export const ADMIN_CLOCK_SKEW = 'ERR_ADMIN_CLOCK_SKEW'

/** The exact string the wallet signs (and the overlay rebuilds). */
export function adminRequestMessage (origin: string, method: string, target: string, timestamp: string, nonce: string): string {
  return `${ADMIN_REQUEST_TAG}\n${origin}\n${method}\n${target}\n${timestamp}\n${nonce}`
}

const ABSOLUTE_URL = /^([A-Za-z][A-Za-z0-9+.-]*):\/\/([^/?#]*)([^#]*)/

function splitUrl (url: string): { origin: string, target: string } {
  const m = ABSOLUTE_URL.exec(url)
  const scheme = m?.[1].toLowerCase()
  if (m == null || (scheme !== 'http' && scheme !== 'https')) {
    throw new Error(`@bsv/mandala: admin request URL must be an absolute http(s) URL, got ${JSON.stringify(url)}`)
  }
  const authority = m[2].slice(m[2].lastIndexOf('@') + 1).toLowerCase()
  let host = authority
  let port = ''
  const portAt = authority.lastIndexOf(':')
  if (portAt > authority.lastIndexOf(']')) {
    host = authority.slice(0, portAt)
    port = authority.slice(portAt + 1)
  }
  if (host === '') throw new Error(`@bsv/mandala: admin request URL has no host: ${JSON.stringify(url)}`)
  if ((scheme === 'http' && port === '80') || (scheme === 'https' && port === '443')) port = ''
  const rest = m[3]
  const target = rest === '' ? '/' : rest.startsWith('?') ? `/${rest}` : rest
  return { origin: `${scheme}://${host}${port !== '' ? `:${port}` : ''}`, target }
}

/**
 * scheme://host[:port] of an http(s) URL: lower case, no userinfo, no default
 * port. Same rules as overlay-go's httpapi.CanonicalOrigin.
 */
export function canonicalOrigin (url: string): string {
  return splitUrl(url).origin
}

export interface AdminRequestHeaders extends Record<string, string> {
  'X-Mandala-Identity': string
  'X-Mandala-Timestamp': string
  'X-Mandala-Nonce': string
  'X-Mandala-Signature': string
}

/**
 * Sign one admin request. `url` is the absolute URL passed to fetch; the
 * signed origin and target come from it as given. `timestamp` and `nonce`
 * are for test vectors; leave them out otherwise (a nonce is single use).
 */
export async function signAdminRequest (
  wallet: AdminSigner,
  method: string,
  url: string,
  opts: { timestamp?: number, nonce?: string } = {}
): Promise<AdminRequestHeaders> {
  if (OVERLAY_IDENTITY_KEY === '') throw new Error(OVERLAY_IDENTITY_KEY_UNSET)
  const { origin, target } = splitUrl(url)
  const timestamp = String(opts.timestamp ?? Date.now())
  const nonce = opts.nonce ?? Utils.toHex(Random(16))
  const { publicKey } = await wallet.getPublicKey({ identityKey: true })
  const { signature } = await wallet.createSignature({
    protocolID: ADMIN_REQUEST_PROTOCOL,
    keyID: nonce,
    counterparty: OVERLAY_IDENTITY_KEY,
    data: Utils.toArray(adminRequestMessage(origin, method, target, timestamp, nonce), 'utf8')
  })
  return {
    'X-Mandala-Identity': publicKey,
    'X-Mandala-Timestamp': timestamp,
    'X-Mandala-Nonce': nonce,
    'X-Mandala-Signature': Utils.toHex(signature)
  }
}

/** fetch itself failed (DNS, connection, CORS): the overlay was not reached. */
export class OverlayUnreachableError extends Error {
  constructor (readonly reason: unknown) {
    super(`overlay unreachable: ${String(reason)}`)
    this.name = 'OverlayUnreachableError'
  }
}

/** A non-ok answer from an admin route; `code` is the overlay's, when it sent one. */
export class AdminRequestError extends Error {
  constructor (message: string, readonly status: number, readonly code?: string) {
    super(message)
    this.name = 'AdminRequestError'
  }
}

/** Read a non-ok admin response into an AdminRequestError, naming a clock-skew refusal. */
export async function adminResponseError (res: Pick<Response, 'status'> & Partial<Pick<Response, 'json'>>, what: string): Promise<AdminRequestError> {
  let code: string | undefined
  try {
    const body = await res.json?.()
    if (typeof body?.code === 'string' && body.code !== '') code = body.code
  } catch { /* no JSON body */ }
  const hint = code === ADMIN_CLOCK_SKEW
    ? ` (${ADMIN_CLOCK_SKEW}: this device's clock is more than 120 s off the overlay's; correct it and retry)`
    : ''
  return new AdminRequestError(`${what} failed: ${res.status}${hint}`, res.status, code)
}

/**
 * GET `url` with freshly signed admin headers. A wallet that cannot sign
 * rejects with its own error; a transport failure rejects with
 * OverlayUnreachableError.
 */
export async function adminFetch (wallet: AdminSigner, url: string): Promise<Response> {
  const headers = await signAdminRequest(wallet, 'GET', url)
  try {
    return await fetch(url, { headers })
  } catch (e) {
    throw new OverlayUnreachableError(e)
  }
}
