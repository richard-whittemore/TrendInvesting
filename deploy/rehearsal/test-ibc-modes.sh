#!/bin/bash
# Tests for install_ibc_tree and fix_ibc_modes in deploy/provision.sh: the
# IBC tree is root's and readable by ti-gateway, whatever modes the zip or the
# umask gave its files; the gateway step repairs an existing tree without
# downloading again (the template holds no secrets). The Gateway install
# marker is made by ti-gateway, not root, and a link planted in the Gateway
# tree stops the step.
# Unprivileged: chown is a stand-in that records its arguments; the stand-in
# zip's tree holds a 0600 config.ini, as the real one came out on the server.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
work=$(mktemp -d)
trap 'chmod -R u+rwX "$work" 2>/dev/null || true; rm -rf "$work"' EXIT
failures=0
expect() { # description expected actual
  if test "$2" != "$3"; then
    echo "FAIL: $1: want '$2', got '$3'" >&2
    failures=$((failures + 1))
  fi
}
mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }

fns=$(awk '/^(fix_ibc_modes|install_ibc_tree)\(\)/,/^}/' "$here/../provision.sh")
test -n "$fns" || { echo "FAIL: provision.sh has no install_ibc_tree" >&2; exit 1; }

src="$work/src"
mkdir -p "$src/scripts" "$src/sub"
echo 'LogToConsole=yes' >"$src/config.ini"
echo '#!/bin/sh' >"$src/scripts/ibcstart.sh"
echo '#!/bin/sh' >"$src/gatewaystart.sh"
echo 'x' >"$src/sub/data.txt"
chmod 0600 "$src/config.ini" "$src/scripts/ibcstart.sh" "$src/gatewaystart.sh" "$src/sub/data.txt"
chmod 0700 "$src/sub" "$src/scripts"

run() { # DEST FUNCTION ARGS...; chown is recorded, not run
  local dest=$1; shift
  bash -c '
    chown() { echo "chown $*" >>"$CHOWN_LOG"; }
    eval "$1"; shift; "$@"' _ "$fns" "$@" >"$work/out" 2>&1 || { cat "$work/out" >&2; return 1; }
}
dest="$work/ibc"
export CHOWN_LOG="$work/chown"
: >"$CHOWN_LOG"

( umask 077; run "$dest" install_ibc_tree "$src" "$dest" )
expect "config.ini is 0644" 644 "$(mode "$dest/config.ini")"
expect "a subfolder is 0755" 755 "$(mode "$dest/sub")"
expect "scripts folder is 0755" 755 "$(mode "$dest/scripts")"
expect "a plain file is 0644" 644 "$(mode "$dest/sub/data.txt")"
expect "a script is 0755" 755 "$(mode "$dest/scripts/ibcstart.sh")"
expect "the start script is 0755" 755 "$(mode "$dest/gatewaystart.sh")"
grep -q 'chown -R root:root' "$CHOWN_LOG" || expect "the tree is given to root" yes no
if test "$(id -u)" -ne 0; then
  # A user other than the owner can read it: the owner here stands for root,
  # so the check is on the "other" bits.
  expect "others can read config.ini" 4 "$(( $(mode "$dest/config.ini") % 10 & 4 ))"
fi

# A rerun goes through step_gateway itself: with the version marker present it
# must repair the tree in place and neither download nor unpack again. The
# function is run with its paths moved into the test's tree and every outside
# effect recorded.
chmod 0600 "$dest/config.ini"
chmod 0700 "$dest/sub"
gw="$work/gw"
mkdir -p "$gw/Jts/ibgateway/1050"
touch "$dest/.version-9.9.9" "$gw/Jts/ibgateway/1050/.installed-gwsha"
step=$(awk '/^step_gateway\(\)/,/^}/' "$here/../provision.sh" | sed -e "s#/opt/ibc#$dest#g" -e "s#/var/lib/ti-gateway#$gw#g")
test -n "$step" || { echo "FAIL: provision.sh has no step_gateway" >&2; exit 1; }
export EFFECTS="$work/effects"
: >"$EFFECTS"
bash -c '
  log() { :; }
  mac_mini() { return 1; }
  fetch() { echo "fetch $*" >>"$EFFECTS"; }
  unzip() { echo "unzip $*" >>"$EFFECTS"; }
  chown() { echo "chown $*" >>"$CHOWN_LOG"; }
  die() { echo "die $*"; exit 1; }
  installer_sha() { installer_sha=$2; }
  IBC_VERSION=9.9.9 IBC_URL=u IBC_SHA256=s GATEWAY_BUILD=b GATEWAY_MAJOR=1050 GATEWAY_SHA256=gwsha GATEWAY_URL=gu
  dl_cache=/nonexistent
  eval "$1"; fix_fns=$2; eval "$fix_fns"; step_gateway' _ "$step" "$fns" >"$work/out" 2>&1 \
  || { cat "$work/out" >&2; echo "FAIL: step_gateway failed on an existing tree" >&2; failures=$((failures + 1)); }
expect "step_gateway repairs config.ini on a rerun" 644 "$(mode "$dest/config.ini")"
expect "step_gateway repairs a folder on a rerun" 755 "$(mode "$dest/sub")"
expect "step_gateway unpacks nothing on a rerun" "" "$(grep '^unzip' "$work/effects" || true)"
expect "step_gateway fetches no Gateway installer on a rerun" "" "$(grep '^fetch .*ibgateway' "$work/effects" || true)"

# The Gateway tree belongs to ti-gateway, so root must not follow a link
# planted in it: the install marker is created by the service user with
# exclusive creation, root neither touches nor chowns it, and a linked marker,
# Gateway folder or parent stops the step (docs/manual/server.md, "What can
# go wrong"). step_gateway runs under set -euo pipefail as provision.sh does,
# with the real die and installer_sha; runuser is a stand-in that records its
# arguments and runs the command as the test's user, and root's install,
# touch and chown are recorded (touch also runs, so a followed link shows).
helpers=$(awk '/^(die|installer_sha)\(\)/,/^}/' "$here/../provision.sh")
outside="$work/outside"
gstep() { # CASE: runs step_gateway against $work/g-CASE; status in $work/status
  local g="$work/g-$1"
  mkdir -p "$g/ibc" "$g/cache"
  touch "$g/ibc/.version-9.9.9"
  cat >"$g/cache/ibgateway-b.sh" <<'INSTALLER'
#!/bin/sh
while test $# -gt 0; do case $1 in -dir) shift; d=$1;; esac; shift; done
mkdir -p "$d" && printf '#!/bin/sh\n' >"$d/ibgateway" && chmod 0755 "$d/ibgateway"
INSTALLER
  : >"$g/effects"
  local s
  s=$(awk '/^step_gateway\(\)/,/^}/' "$here/../provision.sh" | sed -e "s#/opt/ibc#$g/ibc#g" -e "s#/var/lib/ti-gateway#$g/home#g")
  set +e
  G_EFFECTS="$g/effects" G_HOME="$g/home" bash -c '
    set -euo pipefail
    log() { :; }
    mac_mini() { return 1; }
    fix_ibc_modes() { :; }
    fetch() { # G_SWAP_TO: the service user swaps Jts for a link to it meanwhile
      echo "fetch $*" >>"$G_EFFECTS"
      if test -n "${G_SWAP_TO:-}" && case $* in *ibgateway*) true;; *) false;; esac; then
        rm -rf "$G_HOME/Jts" && ln -s "$G_SWAP_TO" "$G_HOME/Jts"
      fi
    }
    chown() { echo "root-chown $*" >>"$G_EFFECTS"; }
    touch() { echo "root-touch $*" >>"$G_EFFECTS"; command touch "$@"; }
    install() { echo "root-install $*" >>"$G_EFFECTS"; mkdir -p "${@: -1}"; }
    runuser() { echo "runuser $*" >>"$G_EFFECTS"; shift 3; "$@"; }
    rehearsal=0
    IBC_VERSION=9.9.9 IBC_URL=u IBC_SHA256=s GATEWAY_BUILD=b GATEWAY_MAJOR=1050 GATEWAY_SHA256=gwsha GATEWAY_URL=gu
    dl_cache=$2
    eval "$3"; eval "$1"; step_gateway' _ "$s" "$g/cache" "$helpers" >"$work/out" 2>&1
  echo $? >"$work/status"
  set -e
}
gdir() { echo "$work/g-$1/home/Jts/ibgateway/1050"; }

# A fresh install: the marker exists afterwards, made through runuser; root
# ran no touch or chown on it.
gstep fresh
expect "fresh install succeeds" 0 "$(cat "$work/status")"
test "$(cat "$work/status")" = 0 || cat "$work/out" >&2
expect "fresh install leaves a regular marker" yes "$(test -f "$(gdir fresh)/.installed-gwsha" && ! test -L "$(gdir fresh)/.installed-gwsha" && echo yes || echo no)"
expect "root does not touch the marker" "" "$(grep '^root-touch.*installed-' "$work/g-fresh/effects" || true)"
expect "root does not chown the marker" "" "$(grep '^root-chown.*installed-' "$work/g-fresh/effects" || true)"
expect "the service user creates the marker" 1 "$(grep -c '^runuser -u ti-gateway -- .*installed-gwsha' "$work/g-fresh/effects" || true)"
# Root creates no folder in the service user's tree: Jts is made by ti-gateway.
expect "Jts is created by the service user" 1 "$(grep -c '^runuser -u ti-gateway -- install -d -m 0750 .*/home/Jts$' "$work/g-fresh/effects" || true)"
expect "root creates no Jts for ti-gateway" "" "$(grep '^root-install -d -o' "$work/g-fresh/effects" || true)"

# A rerun with the genuine marker present installs nothing.
: >"$work/g-fresh/effects"
gstep fresh
expect "rerun with the marker succeeds" 0 "$(cat "$work/status")"
expect "rerun with the marker installs nothing" "" "$(grep -E '^(runuser|root-install|root-chown|root-touch|fetch .*ibgateway)' "$work/g-fresh/effects" || true)"

# A marker that is a link to a file outside the tree is refused, whether the
# file exists (a followed link would skip the install) or not (a followed
# link would create it outside the tree).
for kind in existing dangling; do
  mkdir -p "$outside" "$(gdir "link-$kind")"
  rm -f "$outside/$kind"
  test "$kind" = dangling || echo keep >"$outside/$kind"
  ln -s "$outside/$kind" "$(gdir "link-$kind")/.installed-gwsha"
  gstep "link-$kind"
  expect "the $kind linked marker is refused" 1 "$(cat "$work/status")"
  expect "the refusal names the link ($kind)" 1 "$(grep -c 'symbolic link' "$work/out" || true)"
  expect "nothing is chowned for the $kind linked marker" "" "$(grep '^root-chown' "$work/g-link-$kind/effects" || true)"
  expect "no installer runs for the $kind linked marker" "" "$(grep '^runuser' "$work/g-link-$kind/effects" || true)"
done
expect "the existing link target is unchanged" keep "$(cat "$outside/existing")"
expect "the dangling link target is not created" no "$(test -e "$outside/dangling" && echo yes || echo no)"

# A linked Gateway folder, or a linked Jts above it, is refused before root
# creates, installs into or marks anything through it.
for part in gwdir ibgateway jts; do
  rm -rf "${outside:?}/$part"
  mkdir -p "$outside/$part" "$work/g-$part/home/Jts/ibgateway"
  if test "$part" = gwdir; then
    ln -s "$outside/$part" "$(gdir "$part")"
  elif test "$part" = ibgateway; then
    rmdir "$work/g-$part/home/Jts/ibgateway"
    ln -s "$outside/$part" "$work/g-$part/home/Jts/ibgateway"
  else
    rmdir "$work/g-$part/home/Jts/ibgateway" "$work/g-$part/home/Jts"
    ln -s "$outside/$part" "$work/g-$part/home/Jts"
  fi
  gstep "$part"
  expect "a linked $part is refused" 1 "$(cat "$work/status")"
  expect "the refusal names the linked $part" 1 "$(grep -c 'symbolic link' "$work/out" || true)"
  expect "nothing is created, installed or chowned through a linked $part" "" "$(grep -E '^(runuser|root-install|root-chown|root-touch)' "$work/g-$part/effects" || true)"
  expect "the linked $part's target stays empty" "" "$(ls -A "$outside/$part")"
done

# Jts swapped for a link while the installer downloads is refused before
# anything is created or installed through it.
rm -rf "${outside:?}/swap"
mkdir -p "$outside/swap" "$work/g-swap/home/Jts"
G_SWAP_TO="$outside/swap" gstep swap
expect "a Jts linked during the download is refused" 1 "$(cat "$work/status")"
expect "the refusal names the link swapped in" 1 "$(grep -c 'symbolic link' "$work/out" || true)"
expect "nothing is created or installed through the swapped Jts" "" "$(grep -E '^(runuser|root-install|root-chown|root-touch)' "$work/g-swap/effects" || true)"
expect "the swapped link's target stays empty" "" "$(ls -A "$outside/swap")"

# The rendered config makes the Gateway itself refuse API clients that are not
# on the server: Tailscale's own firewall rules accept the tailnet before ufw
# looks, so the firewall is not the guard. (BindAddress is IBC's command
# server's address, not the API's, so it is not set.)
render="$here/../libexec/render-ibc-config.sh"
run_dir="$work/run"
mkdir -p "$run_dir"
printf 'TWS_USERID=u\nTWS_PASSWORD=p\n' >"$run_dir/login.env"
printf '%s\n' '# comment' 'SecondFactorDevice=' 'IbLoginId=' 'IbPassword=' 'TradingMode=live' 'ReadOnlyApi=no' \
  'AutoRestartTime=' 'ColdRestartTime=' 'ReloginAfterSecondFactorAuthenticationTimeout=no' \
  'AcceptNonBrokerageAccountWarning=no' 'CommandServerPort=7462' 'ExistingSessionDetectedAction=manual' \
  'TrustedTwsApiClientIPs=100.64.0.1' 'AcceptIncomingConnectionAction=manual' 'LoginDialogDisplayTimeout=20' >"$work/template.ini"
RUNTIME_DIRECTORY=$run_dir IBC_TEMPLATE=$work/template.ini "$render" >/dev/null
grep -qx 'ExistingSessionDetectedAction=primary' "$run_dir/config.ini" || expect "Gateway takes its session back" ExistingSessionDetectedAction=primary "$(grep '^ExistingSessionDetectedAction' "$run_dir/config.ini" || echo missing)"
grep -qx 'LoginDialogDisplayTimeout=60' "$run_dir/config.ini" || expect "login dialog timeout is pinned to IBC's documented default" LoginDialogDisplayTimeout=60 "$(grep '^LoginDialogDisplayTimeout' "$run_dir/config.ini" || echo missing)"
grep -qx 'AcceptIncomingConnectionAction=reject' "$run_dir/config.ini" || expect "incoming API connections are rejected" reject "$(grep '^AcceptIncomingConnectionAction' "$run_dir/config.ini" || echo missing)"
grep -qx 'TrustedTwsApiClientIPs=' "$run_dir/config.ini" || expect "no trusted API client addresses" "TrustedTwsApiClientIPs=" "$(grep '^TrustedTwsApiClientIPs' "$run_dir/config.ini" || echo missing)"

test "$failures" -eq 0 || exit 1
echo "ibc modes tests ok"
