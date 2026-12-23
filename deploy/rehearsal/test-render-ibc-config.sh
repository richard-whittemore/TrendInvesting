#!/bin/bash
# Exercise the renderer directly so staging cannot mask a leak to the journal
# (docs/runbooks/gateway-login.md, "Login files and selection").
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
secret=synthetic-secret-XYZ
failures=0

check_refusal() {
  local line=$1 reason=$2 status=0
  printf '# login\n\nTWS_USERID=fixture\nTWS_PASSWORD=fixture\n%b' "$line" >"$work/login.env"
  RUNTIME_DIRECTORY="$work" IBC_TEMPLATE="$work/template.ini" \
    bash "$here/../libexec/render-ibc-config.sh" >"$work/stdout" 2>"$work/stderr" || status=$?
  if grep -Fq "$secret" "$work/stdout" "$work/stderr"; then
    echo "FAIL: $reason leaked login content" >&2
    failures=$((failures + 1))
  fi
  if [[ $status != 64 || -s "$work/stdout" || -e "$work/config.ini" ]] ||
     ! printf 'render-ibc-config: %s\n' "$reason" | cmp -s - "$work/stderr"; then
    echo "FAIL: expected only '$reason' with exit 64, got exit $status" >&2
    failures=$((failures + 1))
  fi
}

check_refusal "$secret" "line 5: not a KEY=value assignment"
check_refusal "$secret=fixture" "line 5: unknown key"
check_refusal "TWS_PASSWORD" "line 5: not a KEY=value assignment"
check_refusal '\000\n' "NUL byte"
check_refusal "TWS_PASSWORD=$secret\000" "NUL byte"
test "$failures" -eq 0
echo "renderer login refusal tests ok"
