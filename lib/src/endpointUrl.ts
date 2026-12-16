/**
 * S12: the overlay and MessageBox endpoints must be https. A plain-http
 * endpoint lets anyone on the path forge or drop answers, and a dropped
 * overlay answer is exactly what sends a receive onto the offline (COVER)
 * path. Plain http is allowed only to a loopback host, for local
 * development.
 *
 * Parsed with a regex, not `URL`: React Native's URL polyfill does not
 * implement `protocol`/`hostname` on every version this package supports.
 */
const LOOPBACK = new Set(['localhost', '127.0.0.1', '[::1]'])
const ABSOLUTE = /^([a-z][a-z0-9+.-]*):\/\/([^/?#]*)/i
/**
 * WHATWG URL parsing (what `fetch` uses) reads `\` as `/` in http(s) URLs and
 * strips tabs and newlines, so `http://evil.example\@localhost` connects to
 * evil.example while this parser would see host "localhost". Such URLs are
 * refused outright rather than parsed the way fetch would.
 */
const AMBIGUOUS = /[\\\s\u0000-\u001f\u007f]/

/** The lowercase host of a URL authority (userinfo and port dropped). */
function hostOf (authority: string): string {
  const h = authority.slice(authority.lastIndexOf('@') + 1).toLowerCase()
  if (h.startsWith('[')) return h.slice(0, h.indexOf(']') + 1)
  const colon = h.indexOf(':')
  return colon < 0 ? h : h.slice(0, colon)
}

/** Throws unless `url` is '' (unconfigured), https, or http to localhost / 127.0.0.1 / [::1]. */
export function assertSecureEndpoint (name: string, url: string | undefined): void {
  if (url == null || url === '') return
  const m = AMBIGUOUS.test(url) ? null : ABSOLUTE.exec(url)
  const scheme = m?.[1].toLowerCase()
  if (m != null && (scheme === 'https' || (scheme === 'http' && LOOPBACK.has(hostOf(m[2]))))) return
  throw new TypeError(`@bsv/mandala: ${name} must be an https URL (plain http only to localhost, 127.0.0.1 or [::1]): ${JSON.stringify(url)}`)
}
