#!/usr/bin/env bash
# Asserts the console image's security headers (app/security-headers.conf) on
# every kind of response app/nginx.conf serves. nginx drops inherited
# add_header in any location that sets its own, so a missing include shows up
# only on that location's paths.
#   .github/scripts/check-app-headers.sh http://127.0.0.1:8080
set -euo pipefail
base="${1:?usage: check-app-headers.sh <base-url>}"

asset=$(curl -fsS "$base/" | grep -oE '/assets/[^"]+\.js' | head -n1)
[ -n "$asset" ] || { echo "::error::no /assets/*.js script in $base/"; exit 1; }

fail=0
err() { echo "::error::$1"; fail=1; }
for path in / /index.html "$asset" /assets/missing.js /healthz /issuer/overview; do
  headers=$(curl -sS -D - -o /dev/null "$base$path" | tr -d '\r')
  for want in "x-frame-options: DENY" "x-content-type-options: nosniff" "referrer-policy: no-referrer"; do
    grep -qixF "$want" <<<"$headers" || err "$path: missing '$want'"
  done
  csp=$(grep -ci '^content-security-policy: ' <<<"$headers" || true)
  [ "$csp" = 1 ] || err "$path: $csp Content-Security-Policy headers, want 1"
  csp_line=$(grep -i '^content-security-policy: ' <<<"$headers" || true)
  grep -qF "frame-ancestors 'none'" <<<"$csp_line" || err "$path: CSP lacks frame-ancestors 'none'"
  if grep -qiE '^server: nginx/' <<<"$headers"; then err "$path: Server header leaks the nginx version"; fi
  echo "$path: checked"
done
ct=$(curl -sS -D - -o /dev/null "$base/healthz" | tr -d '\r' | grep -ci '^content-type: ' || true)
[ "$ct" = 1 ] || err "/healthz: $ct Content-Type headers, want 1"
exit "$fail"
