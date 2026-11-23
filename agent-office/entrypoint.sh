#!/usr/bin/env bash
set -euo pipefail

: "${MULTICA_TOKEN:?MULTICA_TOKEN is required}"
if [ "${DEMO:-}" != "1" ]; then
  : "${ADMIN_PASSWORD_HASH:?ADMIN_PASSWORD_HASH is required (generate: node server.mjs --hash-password '<password>')}"
  : "${SESSION_SECRET:?SESSION_SECRET is required}"
fi

umask 077 # config holds the CLI login; keep it private to this user
multica login --token "$MULTICA_TOKEN" >/dev/null
chmod 700 "$HOME/.multica" 2>/dev/null || true
chmod 600 "$HOME/.multica/config.json" 2>/dev/null || true
unset MULTICA_TOKEN # the CLI keeps its own stored login; do not leave the token in the server's env

exec node server.mjs
