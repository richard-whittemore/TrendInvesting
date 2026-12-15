#!/bin/bash
# Tests for the bounded download both shell scripts share (docs/manual/server.md,
# "Installing a release"): deploy/provision.sh and deploy/release.sh (installed
# as one file, ti-release) each carry bounded_fetch, word for word. Every
# download passes a connect timeout, a time limit and a size cap to curl, and
# provision.sh's `fetch` (the Gateway installer, IBC, the TWS API, protobuf,
# Tailscale and ntfy) goes through it with a generous limit. A curl stand-in
# records its arguments; no network, no root.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }

extract() { sed -n '/^bounded_fetch() {/,/^}/p' "$1"; }

# One function, two files, no drift.
test -n "$(extract "$repo/deploy/provision.sh")" || fail "provision.sh has no bounded_fetch"
test -n "$(extract "$repo/deploy/release.sh")" || fail "release.sh has no bounded_fetch"
test "$(extract "$repo/deploy/provision.sh")" = "$(extract "$repo/deploy/release.sh")" ||
  fail "bounded_fetch differs between provision.sh and release.sh"

# The function passes the three limits and the arguments through.
mkdir -p "$work/path"
cat >"$work/path/curl" <<STUB
#!/bin/bash
printf '%s\n' "\$*" >"$work/curl.args"
STUB
chmod +x "$work/path/curl"
eval "$(extract "$repo/deploy/provision.sh")"
PATH="$work/path:$PATH" bounded_fetch https://example.invalid/f "$work/out" 3600 2147483648
args=$(cat "$work/curl.args")
case $args in *"--connect-timeout 20"*) ;; *) fail "no --connect-timeout 20: $args" ;; esac
case $args in *"--max-time 3600"*) ;; *) fail "no --max-time 3600: $args" ;; esac
case $args in *"--max-filesize 2147483648"*) ;; *) fail "no --max-filesize 2147483648: $args" ;; esac
case $args in *"-o $work/out"*"https://example.invalid/f") ;; *) fail "output or URL not passed: $args" ;; esac

# provision.sh's fetch downloads through it, and no raw curl download is left.
fetch_body=$(sed -n '/^fetch() {/,/^}/p' "$repo/deploy/provision.sh")
case $fetch_body in *'bounded_fetch "$url" "$dest.part"'*) ;; *) fail "provision.sh fetch does not use bounded_fetch" ;; esac
if grep -n 'curl -fsSL' "$repo/deploy/provision.sh" | grep -v 'curl -fsSL --retry 3 --connect-timeout 20 --max-time "\$3"'; then
  fail "provision.sh still has an unbounded curl download"
fi

if test "$failures" -ne 0; then echo "$failures failure(s)" >&2; exit 1; fi
echo "fetch bounds: all passed"
