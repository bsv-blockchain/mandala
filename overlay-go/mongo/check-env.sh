#!/bin/sh
# Entrypoint wrapper for the compose MongoDB (overlay-go/docker-compose.yml and
# overlay/docker-compose.yml). The overlay's credentials are spliced into its
# MONGO_URL, so refuse to start when they hold anything a URI userinfo would
# need to escape: a mismatch would otherwise surface only as an auth failure,
# after the volume was initialised with the bad value.
set -eu
for name in MONGO_OVERLAY_USERNAME MONGO_OVERLAY_PASSWORD; do
  eval "value=\${$name:-}"
  case "$value" in
    '' | *[!A-Za-z0-9._~-]*)
      echo "mandala: $name must be non-empty and use only A-Z a-z 0-9 . _ ~ - (it is embedded in MONGO_URL)" >&2
      exit 1
      ;;
  esac
done
exec docker-entrypoint.sh "$@"
