#!/bin/bash
# Tests for deploy/provision.sh's architecture rules: which TWS API pin each
# target installs from (the Lightsail server, the default, always IBKR's
# x86_64 installer; the Mac mini's arm64 container, TI_TARGET=mac-mini, the
# same release's pinned Mac/Unix archive: owner decision 2026-10-18, no
# emulation), that the Mac mini fetches no amd64 Tailscale, that both targets
# install tzdata for New York (ADR 0019, amended 2026-10-28), and that `services` refuses a
# Go program in dist/ built for another architecture than the machine's,
# installing nothing. Each case sources a copy of the provisioner, replaces
# every command that would change the machine with a stand-in that records
# its arguments, runs `main` with one step, and checks what was called. No
# root, no Docker and no network needed.
# The stand-ins are called by the sourced provisioner, and the variables they
# set are read by it, which shellcheck cannot see.
# shellcheck disable=SC2034,SC2329
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# The installers need flock(1); a machine without it (the Mac the tests run
# on) gets the stand-in beside this file.
if ! command -v flock >/dev/null 2>&1; then PATH=$here/stubs:$PATH; export PATH; fi
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# The caller's environment must not decide any case.
unset TI_DATA_BUILD TI_TARGET TI_REHEARSAL TI_REHEARSAL_ANY_ARCH TI_REHEARSAL_SKIP_INSTALLER TI_DIST
# The harness's own switches are the caller's to set per case, never inherited.
unset FAKE_ANY_ARCH FAKE_SKIP FAKE_DIST FAKE_NO_CLOCK FAKE_LIVE FAKE_MIGRATION_REFUSED

failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }

cp -R "$here/.." "$work/deploy"
# Redirect the release tree and the instance path the provisioner probes
# (docs/manual/server.md, Installing a build).
sed -e "s|/opt/|$work/root/opt/|g" -e "s|/var/lib/ti-gateway-trad-ira/Jts|$work/root&|g" \
  "$here/../provision.sh" >"$work/deploy/provision.sh"
test_bin=$work/root/opt/trend-investing/bin
test_lock=$work/root/opt/trend-investing/releases/.lock
mkdir -p "$test_bin"
# shellcheck disable=SC1091
. "$here/../versions.env"

# scenario TARGET ARCH STEP: runs `provision.sh STEP` in a subshell with
# TI_TARGET=TARGET ("" for unset) on a machine reporting ARCH. Its output is
# in $work/out, the commands it called in $work/calls, one per line; its
# exit status is returned. FAKE_ANY_ARCH=1 sets TI_REHEARSAL_ANY_ARCH=1,
# FAKE_SKIP=1 TI_REHEARSAL_SKIP_INSTALLER=1, and FAKE_DIST the dist/ folder.
# FAKE_LIVE=1 runs without TI_REHEARSAL, so the systemctl branches execute
# against the stand-ins. The systemd unit folder is always $work/units, never
# the host's /etc/systemd/system.
scenario() {
  local target=$1 arch=$2 step=$3
  : >"$work/calls"
  rm -f "$work"/calls.*
  local status=0
  (
    export TEST_CALLS="$work/calls"
    if test -n "$target"; then export TI_TARGET=$target; fi
    if test "${FAKE_ANY_ARCH:-0}" = 1; then export TI_REHEARSAL_ANY_ARCH=1; fi
    if test "${FAKE_SKIP:-0}" = 1; then export TI_REHEARSAL_SKIP_INSTALLER=1; fi
    export TI_REHEARSAL=1 TI_DIST=${FAKE_DIST:-$work/no-dist}
    # shellcheck source=/dev/null
    . "$work/deploy/provision.sh"
    uname() { echo "$arch"; }
    read_os_release() { ID=ubuntu VERSION_ID=24.04; }
    systemd_running() { false; }
    id() { if test "${1:-}" = -u; then echo 0; fi; }
    record() { echo "$*" >>"$TEST_CALLS"; }
    install() {
      record install "$@"
      if [[ $# = 4 && $4 = "$test_bin/"*.services && $3 = "$test_lock/"* ]]; then
        command cp "$3" "$4" || exit 97
      fi
      # What the provisioner writes from a here-document, kept by its whole
      # destination path (two steps write a 50-trend-investing.conf).
      if test "${3:-}" = /dev/stdin || test "${5:-}" = /dev/stdin; then dest=${*: -1}; cat >"$TEST_CALLS.${dest//\//_}"; fi
    }
    systemctl() { record systemctl "$@"; }
    nft() { record nft "$@"; }
    secrets_migrate() {
      record secrets-migrate
      test "${FAKE_MIGRATION_REFUSED:-0}" != 1
    }
    init_gateway_login() { record init-gateway-login; }
    apt-get() { record apt-get "$@"; }
    useradd() { record useradd "$@"; }
    chmod() { record chmod "$@"; }
    chown() { record chown "$@"; }
    ln() { record ln "$@"; }
    # Only the test's own lock and private copy may be created and removed
    # for real (docs/manual/server.md, Installing a build).
    mkdir() {
      if [[ $# = 2 && $1 = -p && $2 = "${test_lock%/*}" ]] || [[ $# = 1 && $1 = "$test_lock" ]]; then
        command mkdir "$@"
      else
        exit 97
      fi
    }
    tee() { [[ $# = 1 && $1 = "$test_lock/pid" ]] || exit 97; command tee "$@"; }
    rmdir() { [[ $# = 1 && $1 = "$test_lock" ]] || exit 97; command rmdir "$@"; }
    rm() {
      record rm "$@"
      if [[ $# = 2 && $1 = -f && $2 = "$test_lock/pid" ]] ||
        [[ $# = 2 && $1 = -rf && ${2%/*} = "$test_lock" && ${2##*/} = build.???????? ]]; then
        command rm "$@"
      fi
    }
    mv() {
      record mv "$@"
      if [[ $# = 3 && $1 = -f && $2 = "$test_bin/"*.services && $3 = "$test_bin/"* ]]; then
        command mv "$@" || exit 97
      fi
    }
    sync() { record sync "$@"; }
    tar() { record tar "$@"; }
    systemd-tmpfiles() { record systemd-tmpfiles "$@"; }
    fetch() { record fetch "$@"; }
    # The TWS API step ends at its first unpacking command, once the pin it
    # fetched is recorded.
    python3() { record python3 "$@"; return 1; }
    runuser() {
      record runuser "$@"
      # The IRA Gateway's settings folder, made as its own user, succeeds.
      case "$*" in '-u ti-gateway -- install -d -m 0700 '*) return 0 ;; esac
      # The TWS API installer, run with the environment the step gives it, is
      # the stand-in below in the vendor file's place.
      case "$*" in '-u nobody -- env '*'/installer.sh -q -dir '*)
        shift 3
        local arg
        for arg; do case $arg in */installer.sh) cp "$work/standin-installer.sh" "$arg" ;; esac; done
        "$@"
        ;;
      esac
      return 1
    }
    mktemp() {
      case ${*: -1} in
        "$test_lock"/build.*) command mktemp "$@" ;;
        *) command mktemp -d "$work/scratch.XXXXXX" ;;
      esac
    }
    # The service users are test-target.sh's subject, not this test's.
    ensure_user() { record ensure_user "$@"; }
    ensure_operator_user() { record ensure_operator_user "$@"; }
    # The clock check reads the machine's time daemon, which the stand-ins do not model.
    if test "${FAKE_NO_CLOCK:-0}" = 1; then step_clock() { record step_clock; }; fi
    # Memory behavior is exercised with guarded files in test-target.sh.
    set_gateway_heap() { record set_gateway_heap; }
    etc=$work/etc
    unit_dir=$work/units
    if test "${FAKE_LIVE:-0}" = 1; then rehearsal=0; fi
    twsapi_root=$work/twsapi
    adapter_venv=$work/venv
    case ${releases:-} in
      "$work/root/opt/trend-investing/releases") ;;
      *) echo "unsafe rehearsal release directory: $releases" >&2; exit 97 ;;
    esac
    main "$step"
  ) >"$work/out" 2>&1 || status=$?
  if test "$status" = 97; then cat "$work/out" >&2; exit 1; fi
  test ! -e "$test_lock" || fail "$step left its lock behind"
  return "$status"
}
# A stand-in for IBKR's TWS API installer, an install4j program: its Java takes
# user.home from the account's passwd entry (nobody's is /nonexistent), not from
# HOME, unless -Duser.home sets it. install4j documents -J<VM parameter> on an
# installer's command line; INSTALL4J_ADD_VM_PARAMS is the launcher's variable.
# It records the home each names.
cat >"$work/standin-installer.sh" <<'INSTALLER'
option_home=/nonexistent variable_home=/nonexistent
for param; do
  case $param in -J-Duser.home=*) option_home=${param#-J-Duser.home=} ;; esac
done
for param in ${INSTALL4J_ADD_VM_PARAMS:-}; do
  case $param in -Duser.home=*) variable_home=${param#-Duser.home=} ;; esac
done
echo "standin-installer HOME=$HOME variable=$variable_home user.home=$option_home" >>"$TEST_CALLS"
INSTALLER
called() { grep -qF -- "$1" "$work/calls"; }
said() { grep -qF -- "$1" "$work/out"; }

# elf FILE MACHINE: a file with an ELF header naming MACHINE (62 x86-64,
# 183 AArch64), as `go build` writes for linux/amd64 and linux/arm64.
elf() {
  printf '\177ELF\002\001\001' >"$1"
  head -c 11 /dev/zero >>"$1"
  case $2 in
    62) printf '\076\000' >>"$1" ;;
    183) printf '\267\000' >>"$1" ;;
  esac
  head -c 44 /dev/zero >>"$1"
}
# dist DIR MACHINE: the five Go programs, all for MACHINE, with the checksum
# manifest deploy/build-engine.sh writes beside them.
dist() {
  mkdir -p "$1"
  printf 'test-build\n' >"$1/BUILD"
  local b
  for b in ti-engine ti-reporter ti-dashboard operator journal-query; do elf "$1/$b" "$2"; done
  # Go records the -X ldflag in the engine's build info; services compares
  # that one stamp with BUILD (docs/manual/server.md, Installing a build).
  printf '\000buildinfo.Version=test-build\000' >>"$1/ti-engine"
  # The reporter knows the host watch units its unit file names.
  printf 'ti-cpu-steal|ti-network-watchdog\n' >>"$1/ti-reporter"
  seal "$1"
}
# seal DIR: that manifest. A fixture that changes a program reseals it, so
# only the check under test can refuse the folder.
seal() {
  (cd "$1" && sha256sum ti-engine ti-reporter ti-dashboard operator journal-query BUILD) >"$1/checksums.txt"
}

# --- The TWS API pin each target installs from.
if scenario mac-mini aarch64 twsapi; then :; fi
called "fetch $TWSAPI_ARCHIVE_URL $TWSAPI_ARCHIVE_SHA256" || fail "the Mac mini does not fetch the pinned archive: $(cat "$work/out")"
if called "fetch $TWSAPI_URL "; then fail "the Mac mini fetches the x86_64 installer"; fi
called "twsapi-archive.py" || fail "the Mac mini does not unpack the archive with twsapi-archive.py: $(cat "$work/calls")"
if called "runuser"; then fail "the Mac mini runs the x86_64 installer"; fi

if scenario "" x86_64 twsapi; then :; fi
called "fetch $TWSAPI_URL $TWSAPI_SHA256" || fail "Lightsail does not fetch the pinned installer: $(cat "$work/out")"
if called "$TWSAPI_ARCHIVE_URL"; then fail "Lightsail fetches the Mac/Unix archive"; fi
# The installer's Java writes under the scratch home the step made for nobody,
# never under nobody's passwd home (docs/manual/paper-trading.md, "Installing
# IBKR's `ibapi` on the server").
user_home=$(sed -n 's/^standin-installer .* user\.home=//p' "$work/calls")
variable_home=$(sed -n 's/^standin-installer .* variable=\(.*\) user\.home=.*/\1/p' "$work/calls")
shell_home=$(sed -n 's/^standin-installer HOME=\(.*\) variable=.*/\1/p' "$work/calls")
test -n "$user_home" || fail "Lightsail did not run the TWS API installer: $(cat "$work/out" "$work/calls")"
test "$user_home" = "$shell_home" || fail "the TWS API installer's Java has user.home $user_home, not the scratch home $shell_home"
test "$variable_home" = "$shell_home" || fail "INSTALL4J_ADD_VM_PARAMS names user.home $variable_home, not the scratch home $shell_home"
grep -qE -- "^install -d -o nobody -g nogroup -m 0700 (.* )?$user_home( |\$)" "$work/calls" || fail "the TWS API installer's user.home $user_home is not a folder the step made for nobody"

# Lightsail rehearsed on an arm64 Docker host still installs Lightsail's pin.
if FAKE_ANY_ARCH=1 scenario "" aarch64 twsapi; then :; fi
called "fetch $TWSAPI_URL $TWSAPI_SHA256" || fail "Lightsail on an arm64 rehearsal host does not fetch the installer: $(cat "$work/calls")"
if called "$TWSAPI_ARCHIVE_URL"; then fail "the archive path is reachable without TI_TARGET=mac-mini"; fi

if scenario "" aarch64 twsapi; then fail "Lightsail accepted arm64 for twsapi"; fi
said "x86_64 only" || fail "Lightsail's arm64 refusal changed: $(cat "$work/out")"
if scenario mac-mini x86_64 twsapi; then fail "the Mac mini target accepted x86_64"; fi
said "arm64" || fail "the Mac mini's x86_64 refusal does not say arm64: $(cat "$work/out")"

FAKE_SKIP=1 scenario "" x86_64 twsapi || fail "Lightsail's rehearsal skip failed: $(cat "$work/out")"
said "installer not executed" || fail "the skip does not say the installer was not executed: $(cat "$work/out")"
if said "not x86_64"; then fail "the skip on x86_64 says 'not x86_64': $(cat "$work/out")"; fi
if called "runuser"; then fail "the skip ran the installer"; fi

# --- base: tzdata without legacy aliases everywhere; no amd64 Tailscale on the Mac mini.
scenario "" x86_64 base || fail "Lightsail base failed: $(cat "$work/out")"
called " tzdata " || fail "Lightsail base does not install tzdata"
if called "tzdata-legacy"; then fail "Lightsail base still installs tzdata-legacy"; fi
# A library update never restarts a trading unit: needrestart would restart
# the Gateway, which may need the owner's phone (docs/manual/server.md,
# "Automatic security updates").
called "/etc/needrestart/conf.d/50-trend-investing.conf" || fail "Lightsail base does not keep needrestart off the trading units"
# shellcheck disable=SC2016 # the Perl line is matched literally
grep -qxF '$nrconf{override_rc}->{qr(^ti-)} = 0;' "$work/calls._etc_needrestart_conf.d_50-trend-investing.conf" || fail "the needrestart file does not exclude ti-* units: $(cat "$work/calls._etc_needrestart_conf.d_50-trend-investing.conf" 2>/dev/null)"
nr=$(grep -n '50-trend-investing.conf' "$work/calls" | head -1 | cut -d: -f1)
apt=$(grep -n '^apt-get install' "$work/calls" | head -1 | cut -d: -f1)
test -n "$nr" && test -n "$apt" && test "$nr" -lt "$apt" || fail "needrestart's exclusion is not written before base installs packages (line $nr, apt-get $apt)"
called "fetch $TAILSCALE_URL" || fail "Lightsail base no longer fetches Tailscale"
scenario mac-mini aarch64 base || fail "Mac mini base failed: $(cat "$work/out")"
called " tzdata " || fail "Mac mini base does not install tzdata"
if called "tzdata-legacy"; then fail "Mac mini base still installs tzdata-legacy"; fi
if called "tailscale"; then fail "Mac mini base fetches the amd64 Tailscale tarball: $(cat "$work/calls")"; fi

# --- The Mac mini runs no Linux Gateway: `gateway` fetches and runs nothing,
# `all` is base, clock, services (no Gateway unit installed) and no firewall.
scenario mac-mini aarch64 gateway || fail "Mac mini gateway failed: $(cat "$work/out")"
said "no Linux Gateway" || fail "the Mac mini's gateway step does not say it installs none: $(cat "$work/out")"
if called "fetch"; then fail "the Mac mini gateway step fetches something: $(cat "$work/calls")"; fi
if called "runuser"; then fail "the Mac mini gateway step runs an installer"; fi
if called "systemctl"; then fail "the Mac mini gateway step touches systemd"; fi

dist "$work/arm64all" 183
dist "$work/amd64" 62
FAKE_NO_CLOCK=1 FAKE_DIST=$work/arm64all scenario mac-mini aarch64 all || fail "Mac mini all failed: $(cat "$work/out")"
if called "fetch $GATEWAY_URL" || called "fetch $IBC_URL"; then fail "Mac mini all fetches the Gateway or IBC: $(cat "$work/calls")"; fi
if called "runuser"; then fail "Mac mini all runs an installer"; fi
if called "ti-gateway.service"; then fail "Mac mini all installs the Gateway unit: $(cat "$work/calls")"; fi
if called "fetch $TAILSCALE_URL"; then fail "Mac mini all fetches Tailscale"; fi
FAKE_DIST=$work/amd64 scenario "" x86_64 services || fail "Lightsail services failed"
called "$work/deploy/systemd/ti-gateway.service" || fail "Lightsail services no longer installs the Gateway unit: $(cat "$work/calls")"

# --- The Mac mini's services step with the systemctl branches executing: a
# stray regular-file Gateway unit is deleted, the Gateway is masked and never
# enabled or installed, and every other unit is still installed.
mkdir -p "$work/units"
echo stray >"$work/units/ti-gateway.service"
FAKE_LIVE=1 FAKE_DIST=$work/arm64all scenario mac-mini aarch64 services || fail "Mac mini live services failed: $(cat "$work/out")"
called "rm -f $work/units/ti-gateway.service" || fail "the Mac mini does not delete a regular-file Gateway unit: $(cat "$work/calls")"
called "systemctl mask ti-gateway.service" || fail "the Mac mini does not mask the Gateway: $(cat "$work/calls")"
if called "systemctl enable ti-gateway.service"; then fail "the Mac mini enables the Gateway: $(cat "$work/calls")"; fi
if called "systemd/ti-gateway.service"; then fail "the Mac mini installs the Gateway unit: $(cat "$work/calls")"; fi
for u in ti-dashboard.service ti-data.timer ti-reporter@.service; do
  called "install -m 0644 $work/deploy/systemd/$u $work/units/" || fail "the Mac mini skipped installing $u: $(cat "$work/calls")"
done
called "systemctl enable ti-dashboard.service" || fail "the Mac mini does not enable the dashboard: $(cat "$work/calls")"
# The container has no network or CPU credits of its own to watch.
if grep -E 'systemctl (enable|start).*ti-(network-watchdog|cpu-steal)' "$work/calls" >/dev/null; then fail "the Mac mini enables the host watch timers"; fi
# A link (what mask leaves) is not a file to delete.
rm -f "$work/units/ti-gateway.service"
ln -s /dev/null "$work/units/ti-gateway.service"
FAKE_LIVE=1 FAKE_DIST=$work/arm64all scenario mac-mini aarch64 services || fail "Mac mini live services (masked) failed: $(cat "$work/out")"
if called "rm -f $work/units/ti-gateway.service"; then fail "the Mac mini deletes the masking link: $(cat "$work/calls")"; fi
called "systemctl mask ti-gateway.service" || fail "the Mac mini does not re-mask the Gateway: $(cat "$work/calls")"
rm -f "$work/units/ti-gateway.service"
FAKE_LIVE=1 FAKE_DIST=$work/amd64 scenario "" x86_64 services || fail "Lightsail live services failed: $(cat "$work/out")"
called "systemctl enable ti-gateway.service" || fail "Lightsail does not enable the Gateway: $(cat "$work/calls")"
for u in ti-data@roth-ira.timer ti-reporter@roth-ira.timer; do
  called "$u" || fail "Roth timer not enabled: $u"
done
called "systemctl disable ti-adapter-boost.service ti-adapter@trad-ira.service ti-adapter@roth-ira.service" || fail "Roth adapter not disabled"
for instance in boost trad-ira roth-ira; do
  called "install -m 0644 $work/deploy/systemd/ti-flex@$instance.timer.d/stagger.conf $work/units/ti-flex@$instance.timer.d/" || fail "missing Flex stagger for $instance"
done
called "install -m 0644 $work/deploy/systemd/ti-data@roth-ira.timer.d/stagger.conf $work/units/ti-data@roth-ira.timer.d/" || fail "missing Roth data stagger"
# The network watchdog and the CPU steal check run unattended, so they are
# enabled (docs/manual/server.md, "The network watchdog" and "CPU steal").
called "systemctl enable --now ti-network-watchdog.timer ti-cpu-steal.timer" || fail "the host watch timers are not enabled"
called "install -m 0755 $work/deploy/network_watchdog.py /usr/local/libexec/trend-investing/" || fail "the network watchdog is not installed"
for u in ti-network-watchdog.service ti-network-watchdog.timer ti-cpu-steal.service ti-cpu-steal.timer; do
  called "install -m 0644 $work/deploy/systemd/$u $work/units/" || fail "$u is not installed"
done
if grep -E 'systemctl (enable|start).*ti-memory' "$work/calls" >/dev/null; then fail "measurement enabled without owner"; fi
if called "systemctl mask"; then fail "Lightsail masks a unit: $(cat "$work/calls")"; fi

# Migration precedes every installation, and refusal propagates through main
# (docs/runbooks/gateway-login.md). These stand-ins change no host files.
if FAKE_MIGRATION_REFUSED=1 FAKE_DIST=$work/amd64 scenario "" x86_64 services; then
  fail "services acknowledged success after migration refused"
fi
said "before installing Gateway" || fail "migration refusal does not explain that Gateway files were preserved"
if grep -v "secrets.sh /usr/local/sbin/ti-secrets" "$work/calls" | grep -q "^install "; then fail "migration refusal installed files"; fi
if called "init-gateway-login"; then fail "migration refusal wrote the selector"; fi
FAKE_LIVE=1 FAKE_DIST=$work/amd64 scenario "" x86_64 services || fail "coordinated Gateway install failed"
python3 - "$work/calls" <<'PYCODE' || fail "Gateway install/reload ordering differs"
from pathlib import Path
import sys
calls = Path(sys.argv[1]).read_text().splitlines()
migration = calls.index("secrets-migrate")
# The new ti-secrets and ti-unlock are in place before the login rename, so an
# interrupted run cannot leave an old ti-unlock to delete the unlocked login.
tool = next(i for i, call in enumerate(calls) if call.endswith("secrets.sh /usr/local/sbin/ti-secrets"))
link = calls.index("ln -sfn ti-secrets /usr/local/sbin/ti-unlock")
assert tool < link < migration, (tool, link, migration)
first_install = next(i for i, call in enumerate(calls) if call.startswith("install ") and "secrets.sh" not in call)
staging = next(i for i, call in enumerate(calls) if "libexec/stage-gateway-login.sh" in call)
unit = next(i for i, call in enumerate(calls) if "systemd/ti-gateway.service" in call)
assert migration < first_install <= staging < unit
template = next(i for i, call in enumerate(calls) if "systemd/ti-gateway@.service" in call)
assert template == unit + 1
assert calls[template + 1] == "systemctl daemon-reload"
for name in ("ti-gateway.service", "ti-gateway@.service"):
    installs = [call for call in calls if call.startswith("install -m 0644 ") and f"/systemd/{name} " in call]
    assert len(set(installs)) == 1, f"conflicting installs for {name}: {installs}"
assert "render-ibc-config.sh" in calls[staging]
guard_calls = [
    "install -d -m 0755 /etc/nftables",
    next(call for call in calls if call.startswith("install -m 0644 ") and "etc/nftables/ti-gateway-guard.nft" in call),
    next(call for call in calls if call.startswith("install -m 0644 ") and "systemd/ti-gateway-guard.service" in call),
    "systemctl daemon-reload",
    "systemctl enable ti-gateway-guard.service",
    "nft -f /etc/nftables/ti-gateway-guard.nft",
    "systemctl start ti-gateway-guard.service",
]
assert calls[staging + 1:unit] == guard_calls, "Lightsail services must install and start the guard before installing ti-gateway.service"
assert not any(call.startswith("systemctl restart ti-gateway") for call in calls)
PYCODE

# Installation leaves the owner's new Gateway disabled (server.md,
# "The Traditional IRA's Gateway"); Boost retains its existing enable policy.
FAKE_LIVE=1 FAKE_DIST=$work/amd64 scenario "" x86_64 services || fail "instance services failed"
called "runuser -u ti-gateway -- install -d -m 0700 $work/root/var/lib/ti-gateway-trad-ira/Jts" || fail "instance settings directory not prepared as its own user"
if called "install -d -o ti-gateway -g ti-gateway -m 0700 $work/root/var/lib/ti-gateway-trad-ira/Jts"; then fail "root created the settings folder under the service-owned home"; fi
grep -q 'test ! -L /var/lib/ti-gateway-trad-ira/Jts' "$here/../provision.sh" || fail "provisioning does not refuse a linked instance settings folder"
called "$work/deploy/systemd/ti-gateway@.service" || fail "instance template not installed"
called "$work/etc/gateway-trad-ira.env" || fail "instance environment not installed"
called '/var/lib/ti-gateway-heal/trad-ira' || fail "instance healer state not prepared"
if grep -E 'systemctl (enable|start).*ti-gateway@' "$work/calls"; then
  fail "provisioning enabled or started an instance Gateway"
fi

# Reject stale selectors before installation (docs/manual/server.md, The Traditional IRA's Gateway).
mkdir -p "$work/etc"
for selection in trad-ira roth-ira unknown ''; do
  printf '%s\n' "$selection" >"$work/etc/gateway-login"
  if FAKE_DIST=$work/amd64 scenario "" x86_64 services; then fail "services accepted a stale selector"; fi
  said 'sudo ti-gateway-login joint' || fail "selector refusal lacks the recovery command"
  if called 'install '; then fail "stale selector installed files"; fi
  test "$(cat "$work/etc/gateway-login")" = "$selection" || fail "selector was rewritten"
done
# The staging script removes at most one final newline, so provisioning refuses
# the same bytes it would (docs/runbooks/gateway-login.md).
for raw in 'joint\n\n' 'live\n\n' ' joint\n' 'joint \n'; do
  printf '%b' "$raw" >"$work/etc/gateway-login"
  if FAKE_DIST=$work/amd64 scenario "" x86_64 services; then fail "services accepted selector bytes the staging script refuses"; fi
  if called 'install '; then fail "malformed selector installed files"; fi
done
printf 'joint' >"$work/etc/gateway-login"
FAKE_DIST=$work/amd64 scenario "" x86_64 services || fail "services refused joint with no final newline"
for selection in joint live; do
  printf '%s\n' "$selection" >"$work/etc/gateway-login"
  FAKE_DIST=$work/amd64 scenario "" x86_64 services || fail "services refused $selection selector"
  test "$(cat "$work/etc/gateway-login")" = "$selection" || fail "valid selector was rewritten"
done
rm "$work/etc/gateway-login"

# --- services refuses a Go program built for another architecture.
rm -f "$test_bin/ti-reporter"
FAKE_DIST=$work/amd64 scenario "" x86_64 services || fail "Lightsail services refused an x86_64 dist/: $(cat "$work/out")"
cmp -s "$work/amd64/ti-reporter" "$test_bin/ti-reporter" || fail "wrong reporter bytes"
if ! grep -F "install -m 0755 $test_lock/build." "$work/calls" | grep -F "/ti-reporter $test_bin/" >/dev/null; then
  fail "Lightsail services did not install the private reporter copy"
fi

dist "$work/arm64" 183
if FAKE_DIST=$work/arm64 scenario "" x86_64 services; then fail "Lightsail services accepted an arm64 dist/"; fi
said "ti-engine" || fail "the refusal does not name the program: $(cat "$work/out")"
said "x86_64" || fail "the refusal does not name the server's architecture: $(cat "$work/out")"
if called "$test_bin/"; then fail "a refused dist/ installed something: $(cat "$work/calls")"; fi

dist "$work/mixed" 62
elf "$work/mixed/journal-query" 183
seal "$work/mixed"
if FAKE_DIST=$work/mixed scenario "" x86_64 services; then fail "Lightsail services accepted one arm64 program"; fi
said "$work/mixed/journal-query is not a Linux program for this machine (x86_64; its ELF machine is 183)" || fail "the refusal does not name the arm64 program and its architecture: $(cat "$work/out")"
if called "$test_bin/"; then fail "a dist/ with one arm64 program installed the others: $(cat "$work/calls")"; fi

dist "$work/notelf" 62
echo '#!/bin/sh' >"$work/notelf/operator"
seal "$work/notelf"
if FAKE_DIST=$work/notelf scenario "" x86_64 services; then fail "Lightsail services accepted a Go program that is not ELF"; fi
said "$work/notelf/operator is not a Linux program for this machine (x86_64; its ELF machine is none, not ELF)" || fail "the refusal does not name the non-ELF program: $(cat "$work/out")"

FAKE_DIST=$work/arm64 scenario mac-mini aarch64 services || fail "Mac mini services refused an arm64 dist/: $(cat "$work/out")"
if FAKE_DIST=$work/amd64 scenario mac-mini aarch64 services; then fail "Mac mini services accepted an x86_64 dist/"; fi

test "$failures" -eq 0 || exit 1
echo "provision architecture tests ok"
