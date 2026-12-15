#!/bin/bash
# Tests for deploy/provision.sh's rehearsal-only installer checksums
# (docs/runbooks/lightsail-deployment.md, "Bumping a pinned version"):
# TI_REHEARSAL_INSTALLER_SHA256_GATEWAY and TI_REHEARSAL_INSTALLER_SHA256_TWSAPI
# replace the Gateway's and the TWS API installer's pinned checksums inside
# the container rehearsal only (TI_REHEARSAL=1). Outside it either setting
# stops the provisioner before it fetches anything. Without them a download
# that differs from its pin is still refused. Each case sources a copy of
# the provisioner, keeps its real fetch and checksum check, serves synthetic
# downloads from a curl stand-in, and stands in for every command that would
# change the machine. No root, no Docker and no network needed.
# The stand-ins are called by the sourced provisioner, which shellcheck
# cannot see.
# shellcheck disable=SC2034,SC2329
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# The caller's environment must not decide any case.
unset TI_TARGET TI_REHEARSAL TI_REHEARSAL_ANY_ARCH TI_REHEARSAL_SKIP_INSTALLER TI_DIST \
  TI_REHEARSAL_INSTALLER_SHA256_GATEWAY TI_REHEARSAL_INSTALLER_SHA256_TWSAPI TI_DOWNLOAD_CACHE
unset FAKE_REHEARSAL FAKE_TARGET

failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }

cp -R "$here/.." "$work/deploy"
# shellcheck disable=SC1091
. "$here/../versions.env"

# The synthetic downloads the curl stand-in serves, by URL, and their
# checksums. None is IBKR's file, so each differs from its pin.
body() {
  case $1 in
    "$GATEWAY_URL") echo "synthetic gateway installer" ;;
    "$TWSAPI_URL") echo "synthetic tws api installer" ;;
    "$IBC_URL") echo "synthetic ibc zip" ;;
    "$PROTOBUF_URL") echo "synthetic protobuf wheel" ;;
    *) echo "unexpected url $1" ;;
  esac
}
sha_of() { body "$1" | sha256sum | cut -d' ' -f1; }
gateway_sha=$(sha_of "$GATEWAY_URL")
twsapi_sha=$(sha_of "$TWSAPI_URL")

# scenario STEP [VAR=VALUE...]: runs `provision.sh STEP` in a subshell with
# the given environment, on an x86_64 Ubuntu 24.04 machine. FAKE_REHEARSAL=1
# sets TI_REHEARSAL=1 (with TI_REHEARSAL_SKIP_INSTALLER=1, so no installer is
# executed); FAKE_TARGET sets TI_TARGET. IBC's and protobuf's pins are set to
# their synthetic files' checksums, so only the Gateway's and the TWS API's
# pins decide a case. Output is in $work/out, downloads in $work/curls.
scenario() {
  local step=$1
  shift
  rm -rf "$work/cache"
  : >"$work/curls"
  local status=0
  (
    if test "${FAKE_REHEARSAL:-0}" = 1; then export TI_REHEARSAL=1 TI_REHEARSAL_SKIP_INSTALLER=1; fi
    if test -n "${FAKE_TARGET:-}"; then export TI_TARGET=$FAKE_TARGET; fi
    for kv in "$@"; do export "${kv?}"; done
    export TI_DOWNLOAD_CACHE=$work/cache
    # shellcheck source=/dev/null
    . "$work/deploy/provision.sh"
    IBC_SHA256=$(sha_of "$IBC_URL")
    PROTOBUF_SHA256=$(sha_of "$PROTOBUF_URL")
    uname() { if test "${1:-}" = -m && test "${TI_TARGET:-}" = mac-mini; then echo aarch64; else echo x86_64; fi; }
    read_os_release() { ID=ubuntu VERSION_ID=24.04; }
    systemd_running() { false; }
    id() { if test "${1:-}" = -u; then echo 0; fi; }
    curl() {
      local out="" url=""
      while test $# -gt 0; do
        case $1 in
          -o | --output) out=$2; shift 2 ;;
          --retry | --retry-max-time | --connect-timeout | --speed-limit | --speed-time | --max-time | --max-filesize) shift 2 ;;
          -*) shift ;;
          *) url=$1; shift ;;
        esac
      done
      echo "$url" >>"$work/curls"
      body "$url" >"$out"
    }
    unzip() { :; }
    install_ibc_tree() { :; }
    fix_ibc_modes() { :; }
    touch() { :; }
    install() { :; }
    runuser() { return 1; }
    apt-get() { return 1; }
    main "$step"
  ) >"$work/out" 2>&1 || status=$?
  return "$status"
}
said() { grep -qF -- "$1" "$work/out"; }
fetched() { grep -qxF -- "$1" "$work/curls"; }

# --- The normal path: a download that differs from its pin is refused.
if scenario gateway; then fail "a Gateway installer that differs from its pin was accepted outside the rehearsal"; fi
said "checksum mismatch for $GATEWAY_URL" || fail "the Gateway refusal is not a checksum mismatch: $(cat "$work/out")"
if FAKE_REHEARSAL=1 scenario gateway; then fail "a Gateway installer that differs from its pin was accepted in the rehearsal without the override"; fi
said "checksum mismatch for $GATEWAY_URL" || fail "the rehearsal's Gateway refusal is not a checksum mismatch: $(cat "$work/out")"
if FAKE_REHEARSAL=1 scenario twsapi; then fail "a TWS API installer that differs from its pin was accepted in the rehearsal without the override"; fi
said "checksum mismatch for $TWSAPI_URL" || fail "the TWS API refusal is not a checksum mismatch: $(cat "$work/out")"

# --- Outside the rehearsal either setting is refused before anything is fetched.
for var in TI_REHEARSAL_INSTALLER_SHA256_GATEWAY TI_REHEARSAL_INSTALLER_SHA256_TWSAPI; do
  for step in gateway twsapi; do
    if scenario "$step" "$var=$gateway_sha"; then fail "$var was accepted outside the rehearsal ($step)"; fi
    said "$var" || fail "the refusal of $var does not name it: $(cat "$work/out")"
    said "TI_REHEARSAL=1" || fail "the refusal of $var does not say it is the rehearsal's only: $(cat "$work/out")"
    test ! -s "$work/curls" || fail "$var outside the rehearsal fetched $(cat "$work/curls")"
  done
  # Set but empty is still set: refused, not ignored.
  if scenario gateway "$var="; then fail "an empty $var was accepted outside the rehearsal"; fi
  said "$var" || fail "the refusal of an empty $var does not name it: $(cat "$work/out")"
done

# --- Inside the rehearsal a malformed value, or the Mac mini target, is refused.
if FAKE_REHEARSAL=1 scenario gateway "TI_REHEARSAL_INSTALLER_SHA256_GATEWAY=not-a-checksum"; then fail "a malformed override was accepted"; fi
said "SHA-256" || fail "the malformed-override refusal does not say what is expected: $(cat "$work/out")"
test ! -s "$work/curls" || fail "a malformed override fetched $(cat "$work/curls")"
if FAKE_REHEARSAL=1 FAKE_TARGET=mac-mini scenario twsapi "TI_REHEARSAL_INSTALLER_SHA256_TWSAPI=$twsapi_sha"; then fail "the override was accepted on the Mac mini target"; fi
said "Mac mini" || fail "the Mac mini refusal does not say so: $(cat "$work/out")"

# --- Inside the rehearsal the override is honoured and both values are logged.
FAKE_REHEARSAL=1 scenario gateway "TI_REHEARSAL_INSTALLER_SHA256_GATEWAY=$gateway_sha" \
  || fail "the Gateway override was not honoured in the rehearsal: $(cat "$work/out")"
fetched "$GATEWAY_URL" || fail "the Gateway installer was not fetched: $(cat "$work/curls")"
said "pinned $GATEWAY_SHA256" || fail "the Gateway override does not log the pinned value: $(cat "$work/out")"
said "using $gateway_sha" || fail "the Gateway override does not log the value used: $(cat "$work/out")"
FAKE_REHEARSAL=1 scenario twsapi "TI_REHEARSAL_INSTALLER_SHA256_TWSAPI=$twsapi_sha" \
  || fail "the TWS API override was not honoured in the rehearsal: $(cat "$work/out")"
fetched "$TWSAPI_URL" || fail "the TWS API installer was not fetched: $(cat "$work/curls")"
said "pinned $TWSAPI_SHA256" || fail "the TWS API override does not log the pinned value: $(cat "$work/out")"
said "using $twsapi_sha" || fail "the TWS API override does not log the value used: $(cat "$work/out")"
# One installer's override does not loosen the other's pin.
if FAKE_REHEARSAL=1 scenario twsapi "TI_REHEARSAL_INSTALLER_SHA256_GATEWAY=$gateway_sha"; then fail "the Gateway override loosened the TWS API pin"; fi
said "checksum mismatch for $TWSAPI_URL" || fail "the TWS API refusal under the Gateway override is not a checksum mismatch: $(cat "$work/out")"
# The override is the checksum checked: a download that differs from it is refused.
if FAKE_REHEARSAL=1 scenario gateway "TI_REHEARSAL_INSTALLER_SHA256_GATEWAY=$twsapi_sha"; then fail "a Gateway installer that differs from the override was accepted"; fi
said "checksum mismatch for $GATEWAY_URL" || fail "the override mismatch is not a checksum mismatch: $(cat "$work/out")"

# --- After the install, the rehearsal's version check (ibapi_build_verdict,
# deploy/rehearsal/twsapi-build.sh) names what was imported. Pinned file:
# the pinned version passes, any other fails naming both. Override file: the
# pinned version passes with a note that the file is not the pinned one, and
# another version fails saying the file served today is not the pinned
# release, never that ibapi does not import.
# shellcheck source=/dev/null
. "$here/twsapi-build.sh"
want=1051.1
other=1052.1
pin=$TWSAPI_SHA256
verdict() { local status=0; ibapi_build_verdict "$@" >"$work/out" 2>&1 || status=$?; return "$status"; }
verdict "$want" "$want" "$pin" "$pin" || fail "the pinned build was refused: $(cat "$work/out")"
if said "not the pinned"; then fail "the pinned file was called another: $(cat "$work/out")"; fi
if verdict "$other" "$want" "$pin" "$pin"; then fail "another ibapi version from the pinned file was accepted"; fi
if ! { said "$other" && said "$want"; }; then fail "the version refusal does not name both versions: $(cat "$work/out")"; fi
verdict "$want" "$want" "$pin" "$twsapi_sha" || fail "an override file reporting the pinned version was refused: $(cat "$work/out")"
if ! { said "not the pinned file" && said "$twsapi_sha" && said "$pin"; }; then
  fail "an override file passing the version check does not say it is not the pinned file: $(cat "$work/out")"
fi
if verdict "$other" "$want" "$pin" "$twsapi_sha"; then fail "an override file installing another ibapi version was accepted"; fi
if ! { said "$other" && said "not the pinned release" && said "Bumping a pinned version"; }; then
  fail "the override version refusal does not say the file served today is another release: $(cat "$work/out")"
fi
if said "does not import"; then fail "the override version refusal says ibapi does not import: $(cat "$work/out")"; fi

# --- The version the rehearsal reads from the imported ibapi
# (IBAPI_VERSION_PY, deploy/rehearsal/twsapi-build.sh) is MAJOR.MINOR whatever
# order the release lists its keys in, and a release whose VERSION has other
# keys, or values that are not plain integers, is refused rather than guessed at.
fake_ibapi() { # DIR BODY: an ibapi package whose VERSION is BODY
  mkdir -p "$1/ibapi"
  printf 'VERSION = %s\n' "$2" >"$1/ibapi/__init__.py"
}
read_version() { # DIR: the snippet, run against the fake package in DIR
  python3 -c "import sys; sys.path.insert(0, sys.argv[1])
$IBAPI_VERSION_PY" "$1"
}
fake_ibapi "$work/v1" '{"major": 1051, "minor": 1}'
fake_ibapi "$work/v2" '{"minor": 1, "major": 1051}'
fake_ibapi "$work/v3" '{"major": 1051, "minor": 1, "micro": 2}'
fake_ibapi "$work/v4" '{"major": 1051}'
fake_ibapi "$work/v5" '{"major": 1051.9, "minor": 1}'
fake_ibapi "$work/v6" '{"major": 1051, "minor": True}'
fake_ibapi "$work/v7" '{"major": "1051", "minor": 1}'
test "$(read_version "$work/v1" 2>&1)" = "$want" || fail "the version is not normalised to MAJOR.MINOR: $(read_version "$work/v1" 2>&1)"
test "$(read_version "$work/v2" 2>&1)" = "$want" || fail "the version depends on the order of the release's keys: $(read_version "$work/v2" 2>&1)"
if read_version "$work/v3" >/dev/null 2>&1; then fail "a VERSION with an extra key was accepted"; fi
if read_version "$work/v4" >/dev/null 2>&1; then fail "a VERSION missing a key was accepted"; fi
if read_version "$work/v5" >/dev/null 2>&1; then fail "a float major in VERSION was accepted"; fi
if read_version "$work/v6" >/dev/null 2>&1; then fail "a bool minor in VERSION was accepted"; fi
if read_version "$work/v7" >/dev/null 2>&1; then fail "a string major in VERSION was accepted"; fi

# --- The production pins themselves are untouched by the tests' environment.
grep -qx "GATEWAY_SHA256=$GATEWAY_SHA256" "$here/../versions.env" || fail "the Gateway pin changed"

if test "$failures" -gt 0; then
  echo "test-installer-override: $failures failure(s)" >&2
  exit 1
fi
echo "test-installer-override: ok"
