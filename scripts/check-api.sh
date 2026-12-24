#!/usr/bin/env bash
# Run on the host for Go + PostgreSQL, or pass --web to test the Next.js gateway.
set -euo pipefail
if [[ ${1:-} == --web ]]; then
  base=${2:-http://127.0.0.1:3001}
  web=true
else
  base=${1:-http://127.0.0.1:8080}
  web=false
fi
check() {
  local path=$1 pattern=$2 body
  shift 2
  body=$(curl -fsS --connect-timeout 3 --max-time 10 "$@" "${base%/}$path") ||
    { echo "FAIL $path" >&2; return 1; }
  if ! grep -Eq "$pattern" <<< "$body"; then
    echo "Unexpected response for $path" >&2
    return 1
  fi
  echo "OK $path"
}

if [[ "$web" == false ]]; then
  check /healthz '"status"[[:space:]]*:[[:space:]]*"ok"'
fi
check /api/v1/providers '"storage"[[:space:]]*:[[:space:]]*"postgresql"'
check /api/v1/scenes '"id"[[:space:]]*:[[:space:]]*"work"'
check /api/v1/billing/quotes '"mode"[[:space:]]*:[[:space:]]*"free"' \
  -H 'Content-Type: application/json' \
  -d '{"ruleIds":[2],"scene":"work","provider":"bank","count":5}'
