/**
 * The console's Mandala configuration, read from Vite's env and checked
 * before anything touches a wallet (S5: fail closed). A missing or malformed
 * overlay identity key, overlay URL or MessageBox URL refuses start-up with a
 * reason naming the first bad variable; nothing is defaulted or repaired.
 *
 * Both identity keys must be the canonical form (contract §0): 33-byte
 * compressed, lowercase hex. An uppercase or padded copy is refused rather
 * than normalized, so key comparisons (the wallet's identity against
 * VITE_ISSUER_IDENTITY_KEY, signatures against the overlay key) can never
 * silently disagree with the configured key.
 *
 * The issuer console is gated on VITE_ISSUER_IDENTITY_KEY, the issuer
 * wallet's identity key, not on the overlay key. A missing or malformed value
 * refuses start-up like the overlay key. Equal keys are accepted here (an
 * unmigrated testnet still shares one); the overlay itself refuses to boot on
 * NETWORK=main when its key is a trusted issuer.
 */
import { assertSecureEndpoint } from '@bsv/mandala/endpointUrl'

export interface AppMandalaConfig {
  overlayUrl: string
  overlayIdentityKey: string
  issuerIdentityKey: string
  messageBoxUrl: string
}

export type MandalaConfigResult =
  | { ok: true; config: AppMandalaConfig }
  | { ok: false; reason: string }

const IDENTITY_KEY = /^0[23][0-9a-f]{64}$/

// S12: https, or plain http only to a loopback host (local development).
// The lib's own check, so a URL accepted here can never make configureMandala
// throw later (a blank page instead of the config-error screen).
function httpUrl(v: string | undefined): string | null {
  if (typeof v !== 'string' || v === '') return null
  try {
    assertSecureEndpoint('url', v)
  } catch {
    return null
  }
  return v
}

export function readMandalaConfig(env: Record<string, string | undefined>): MandalaConfigResult {
  const overlayIdentityKey = env.VITE_OVERLAY_IDENTITY_KEY
  if (typeof overlayIdentityKey !== 'string' || !IDENTITY_KEY.test(overlayIdentityKey)) {
    return {
      ok: false,
      reason: "VITE_OVERLAY_IDENTITY_KEY must be the overlay's 66-hex compressed identity key (lowercase, 02/03 prefix)"
    }
  }
  const issuerIdentityKey = env.VITE_ISSUER_IDENTITY_KEY
  if (typeof issuerIdentityKey !== 'string' || !IDENTITY_KEY.test(issuerIdentityKey)) {
    return {
      ok: false,
      reason: "VITE_ISSUER_IDENTITY_KEY must be the issuer wallet's 66-hex compressed identity key (lowercase, 02/03 prefix)"
    }
  }
  const overlayUrl = httpUrl(env.VITE_OVERLAY_URL)
  if (overlayUrl === null) {
    return { ok: false, reason: 'VITE_OVERLAY_URL must be an https URL of the Mandala overlay (plain http only to localhost, 127.0.0.1 or [::1])' }
  }
  const messageBoxUrl = httpUrl(env.VITE_MESSAGEBOX_URL)
  if (messageBoxUrl === null) {
    return { ok: false, reason: 'VITE_MESSAGEBOX_URL must be an https URL of the MessageBox server (plain http only to localhost, 127.0.0.1 or [::1])' }
  }
  return {
    ok: true,
    config: { overlayUrl, overlayIdentityKey, issuerIdentityKey, messageBoxUrl }
  }
}
