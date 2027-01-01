#!/bin/bash
# Tests for deploy/release.sh (the server's `ti-release`): the checksum,
# Linux-program and attestation checks that gate an install, the attestation
# bound to this repository and to the tag's commit, the refusal without gh,
# the refusal while an engine unit is mid-restart (checked again just before
# the swap), the download limits, the install that restarts the dashboard and
# never the engine, an install step that fails partway, the previous build
# kept and re-verified before it is put back, the dashboard that must stay
# active, and --rollback. The release is a local fake release folder reached
# through file://, the tag's commit comes from a fake API folder, and the
# server is a temporary prefix with stand-ins for systemctl, gh, curl and mv
# that record their calls; no network, no root, no systemd. The fake programs
# are ELF headers for this machine followed by text, never executed.
set -euo pipefail

# With no argument run every section. Each shard starts this script afresh,
# so a section must set up its own server (docs/development.md, "What CI runs").
if test "$#" -gt 1; then echo "usage: $0 [section]" >&2; exit 2; fi
wanted=${1-all}
matched=false
section() {
  if test "$wanted" != all && test "$wanted" != "$1"; then return 1; fi
  matched=true
}

# The stop-protection checks need HUP, INT and TERM at their defaults, and
# bash cannot undo a signal ignored on entry (CI and nohup start it that way).
# Re-exec once through python3, which can (docs/manual/server.md, "Installing
# a build"). Without python3 the checks skip and the section fails closed.
# Python itself ignores PIPE and XFSZ, so those are reset too. The guard is
# this process's pid (exec keeps it) and is dropped before any test runs.
if test "${TEST_RELEASE_SIGNALS_RESET:-}" != "$$" && command -v python3 >/dev/null; then
  for sig in HUP INT TERM; do
    trap : "$sig"
    if [[ $(trap -p "$sig") != *:* ]]; then
      TEST_RELEASE_SIGNALS_RESET=$$ exec python3 -I -c '
import os, signal, sys
for name in ("SIGHUP", "SIGINT", "SIGTERM", "SIGPIPE", "SIGXFSZ"):
    if hasattr(signal, name):
        signal.signal(getattr(signal, name), signal.SIG_DFL)
os.execv(sys.argv[1], sys.argv[1:])
' /bin/bash "$0" ${1+"$@"}
    fi
    trap - "$sig"
  done
fi
unset TEST_RELEASE_SIGNALS_RESET

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/../.." && pwd)
script=$repo/deploy/release.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
unset TI_RELEASE_URL TI_RELEASE_API TI_PREFIX TI_LINK_DIR TI_SYSTEMCTL TI_GH TI_RELEASE_MAX_BYTES TI_RELEASE_SETTLE TI_REHEARSAL

export TI_UNIT_DIR=$work/no-units TI_PROC=$work/proc
failures=0
skipped=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }
expect() { # description expected actual
  if test "$2" != "$3"; then fail "$1: want '$2', got '$3'"; fi
}
sha() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }
str_sha() { printf '%s' "$1" | { if command -v sha256sum >/dev/null 2>&1; then sha256sum; else shasum -a 256; fi; } | cut -c1-40; }

# The programs a release carries: ti-release's own list (test-release-programs.sh).
programs=$("$script" --programs | awk '{ print $1 }' | tr '\n' ' ')
slug=richard-whittemore/TrendInvesting

# This machine's ELF e_machine as an octal byte, as release.sh expects it.
case $(uname -m) in
  x86_64) elf_byte='\076' other_byte='\267' ;;
  aarch64 | arm64) elf_byte='\267' other_byte='\076' ;;
  *) echo "test-release: no ELF machine for $(uname -m)" >&2; exit 1 ;;
esac
# fake_program FILE TEXT [BYTE]: an ELF header (e_machine BYTE, this machine's
# by default) followed by "TEXT" as the last line.
fake_program() { printf "\177ELF              ${3:-$elf_byte}\000\n#!/bin/sh\n%s\n" "$2" >"$1"; }

# reseal TAG: checksums.txt and the fake attestation bundle (the tag's commit,
# its ref, and the digest of each program and of the shadow-replay result) for
# the release folder as it is.
reseal() {
  local tag=$1 d=$work/rel/$1 p
  : >"$d/checksums.txt"
  for p in $programs; do printf '%s  %s\n' "$(sha "$d/$p")" "$p" >>"$d/checksums.txt"; done
  { printf 'commit %s\nref refs/tags/%s\n' "$(str_sha "commit-$tag")" "$tag"
    for p in $programs; do printf 'digest %s\n' "$(sha "$d/$p")"; done
    if test -f "$d/shadow-replay.txt"; then printf 'digest %s\n' "$(sha "$d/shadow-replay.txt")"; fi; } >"$d/attestation.sigstore.json"
}
# set_result TAG LAST: TAG's shadow-replay result, a report naming the tag and
# then LAST (printf escapes read), with its checksum, sealed into the bundle.
set_result() {
  local d=$work/rel/$1
  # shellcheck disable=SC2059  # LAST's escapes are read
  printf "report of $1\n$2" >"$d/shadow-replay.txt"
  printf '%s  shadow-replay.txt\n' "$(sha "$d/shadow-replay.txt")" >"$d/shadow-replay.sha256"
  reseal "$1"
}
# set_compare TAG BODY: the API's answer to "is the tag's commit on main".
main_sha=$(str_sha main-head)
set_compare() { printf '%s\n' "$2" >"$work/api/repos/$slug/compare/$main_sha...$(str_sha "commit-$1")"; }
# make_release TAG [DASHBOARD_BODY]: a fake release folder with correct
# checksums and bundle, and the API's record of its annotated tag (on main).
make_release() {
  local tag=$1 dash=${2:-} d=$work/rel/$1 p api=$work/api/repos/$slug/git
  mkdir -p "$d" "$api/ref/tags" "$api/ref/heads" "$api/tags" "$work/api/repos/$slug/compare"
  printf '{"ref":"refs/heads/main","object":{"sha":"%s","type":"commit"}}\n' "$main_sha" >"$api/ref/heads/main"
  set_compare "$tag" '{"status":"behind"}'
  for p in $programs; do fake_program "$d/$p" "echo $p $tag"; done
  if test -n "$dash"; then fake_program "$d/ti-dashboard" "echo $dash"; fi
  set_result "$tag" 'PASS\n'
  printf '{"ref":"refs/tags/%s","object":{"sha":"%s","type":"tag"}}\n' "$tag" "$(str_sha "tagobj-$tag")" >"$api/ref/tags/$tag"
  printf '{"sha":"%s","object":{"sha":"%s","type":"commit"}}\n' "$(str_sha "tagobj-$tag")" "$(str_sha "commit-$tag")" >"$api/tags/$(str_sha "tagobj-$tag")"
}
make_release v1.0.0
make_release v1.1.0
make_release v1.2.0 BAD
make_release v1.3.0
make_release v1.4.0 FLAP

# The stand-in systemctl. Engine units are listed as mid-restart from the
# FAKE_ENGINE_BUSY_FROM-th list-units call on (1 when FAKE_ENGINE_BUSY is
# set); list-units fails when FAKE_LIST_FAIL is set. The dashboard is active
# unless the installed dashboard program says BAD; one that says FLAP is
# active once after each restart and then stops.
mkdir -p "$work/stub"
cat >"$work/stub/systemctl" <<'STUB'
#!/bin/bash
echo "$*" >>"$FAKE_CTL_LOG"
case $1 in
  list-units)
    test -z "${FAKE_LIST_FAIL:-}" || { echo "Failed to connect to bus" >&2; exit 1; }
    if [[ "$*" == *active,* ]] && test -n "${FAKE_ENGINE_ACTIVE:-}"; then
      echo "$FAKE_ENGINE_ACTIVE.service loaded active running"; exit 0
    fi
    if [[ "$*" == *failed* ]] && test -n "${FAKE_ENGINE_FAILED:-}"; then
      echo "$FAKE_ENGINE_FAILED.service loaded failed failed"; exit 0
    fi
    n=$(($(cat "$FAKE_CTL_LOG.lists" 2>/dev/null || echo 0) + 1)); echo "$n" >"$FAKE_CTL_LOG.lists"
    from=${FAKE_ENGINE_BUSY_FROM:-}
    if test -n "${FAKE_ENGINE_BUSY:-}"; then from=1; fi
    if test -e "$FAKE_CTL_LOG.busy"; then from=1; fi
    if test -n "$from" && test "$n" -ge "$from" && [[ "$*" == *"${FAKE_ENGINE_STATE:-deactivating}"* ]]; then echo "ti-engine@boost.service loaded ${FAKE_ENGINE_STATE:-deactivating} stop"; fi ;;
  is-active)
    if grep -q BAD "$TI_PREFIX/bin/ti-dashboard"; then exit 3; fi
    if grep -q FLAP "$TI_PREFIX/bin/ti-dashboard"; then
      n=$(($(cat "$FAKE_CTL_LOG.active" 2>/dev/null || echo 0) + 1)); echo "$n" >"$FAKE_CTL_LOG.active"
      test "$n" -le 1
    fi ;;
  restart) rm -f "$FAKE_CTL_LOG.active" ;;
  daemon-reload) ;;
  *) echo "unexpected systemctl $*" >&2; exit 9 ;;
esac
STUB
# The stand-in gh: only `attestation verify FILE` with this repository's
# release workflow as the signer, the bundle, the tag's ref and commit, and no
# self-hosted runners; it passes when the bundle names that commit and ref and
# holds FILE's digest, as the real attestation does. Any other call fails.
cat >"$work/stub/gh" <<'STUB'
#!/bin/bash
echo "$*" >>"$FAKE_GH_LOG"
test -z "${FAKE_GH_FAIL:-}" || exit 1
test -z "${FAKE_GH_STDERR:-}" || { echo "$FAKE_GH_STDERR" >&2; exit 1; }
test "$1 $2" = "attestation verify" || { echo "unexpected gh $*" >&2; exit 9; }
file=$3; shift 3
repo= workflow= bundle= ref= digest= deny=
while test $# -gt 0; do
  case $1 in
    --repo) repo=$2; shift 2 ;;
    --signer-workflow) workflow=$2; shift 2 ;;
    --bundle) bundle=$2; shift 2 ;;
    --source-ref) ref=$2; shift 2 ;;
    --source-digest) digest=$2; shift 2 ;;
    --deny-self-hosted-runners) deny=1; shift ;;
    *) echo "unexpected gh flag $1" >&2; exit 9 ;;
  esac
done
slug=richard-whittemore/TrendInvesting
test "$repo" = "$slug" || { echo "gh: --repo is '$repo'" >&2; exit 8; }
test "$workflow" = "$slug/.github/workflows/release.yml" || { echo "gh: --signer-workflow is '$workflow'" >&2; exit 8; }
test -n "$deny" || { echo "gh: self-hosted runners not denied" >&2; exit 8; }
test -f "$bundle" || { echo "gh: no bundle" >&2; exit 8; }
grep -qx "commit $digest" "$bundle" || { echo "gh: source digest $digest does not match" >&2; exit 1; }
grep -qx "ref $ref" "$bundle" || { echo "gh: source ref $ref does not match" >&2; exit 1; }
if command -v sha256sum >/dev/null 2>&1; then d=$(sha256sum "$file" | cut -d' ' -f1); else d=$(shasum -a 256 "$file" | cut -d' ' -f1); fi
grep -qx "digest $d" "$bundle" || { echo "gh: $file is not attested" >&2; exit 1; }
echo "verify $(basename "$file")" >>"$FAKE_GH_LOG.verified"
STUB
# The stand-in curl and mv: each records its arguments and runs the real one;
# mv fails the first FAKE_MV_FAIL_N (default 1) times it would rename onto the
# path in FAKE_MV_FAIL; every rename onto a path starting with FAKE_MV_FAIL2
# fails.
real_curl=$(command -v curl)
real_mv=$(command -v mv)
mkdir -p "$work/path"
cat >"$work/path/curl" <<STUB
#!/bin/bash
echo "\$*" >>"\$FAKE_CURL_LOG"
exec "$real_curl" "\$@"
STUB
cat >"$work/path/mv" <<STUB
#!/bin/bash
last=\${*: -1}
if test -n "\${FAKE_MV_FAIL2:-}" && [[ "\$last" == "\$FAKE_MV_FAIL2"* ]]; then
  echo "mv: No space left on device" >&2
  exit 1
fi
if test -n "\${FAKE_MV_FAIL:-}" && test "\$last" = "\$FAKE_MV_FAIL" && test "\$(cat "\$FAKE_MV_FAIL.failed-once" 2>/dev/null || echo 0)" -lt "\${FAKE_MV_FAIL_N:-1}"; then
  echo \$((\$(cat "\$FAKE_MV_FAIL.failed-once" 2>/dev/null || echo 0) + 1)) >"\$FAKE_MV_FAIL.failed-once"
  echo "mv: No space left on device" >&2
  exit 1
fi
exec "$real_mv" "\$@"
STUB
# The stand-in rm fails for a path matching FAKE_RM_FAIL. For a path matching
# FAKE_RM_PLANT it plants a link to /dev/null where the removed entry was, as a
# link made just after the removal would be; with FAKE_RM_PLANT_KIND=hard it
# plants a hard link to releases/moved instead, a regular file that is a record.
# It tries each path once: it logs "tried <kind> <path>" before the ln and
# "<kind> <path>" after a successful one, so a later removal never plants a
# path whose first ln failed, and a test can tell a refused plant from a
# failed ln or none. A failed ln makes the stand-in rm fail.
real_rm=$(command -v rm)
cat >"$work/path/rm" <<STUB
#!/bin/bash
for a in "\$@"; do
  if test -n "\${FAKE_RM_FAIL:-}" && [[ "\$a" == \$FAKE_RM_FAIL ]]; then
    echo "rm: cannot remove: Operation not permitted" >&2
    exit 1
  fi
done
"$real_rm" "\$@" || exit
for a in "\$@"; do
  if test "\${TAKEOVER_AT:-}" = snapshot-removed && test "\$a" = "\$TI_PREFIX/releases/.engine-before/initial"; then
    "$work/paused/takeover"
  fi
  if test -n "\${FAKE_RM_PLANT:-}" && [[ "\$a" == \$FAKE_RM_PLANT ]]; then
    if grep -Fxq -e "tried link \$a" -e "tried hard \$a" "\$FAKE_RM_PLANT_LOG"; then continue; fi
    kind=\${FAKE_RM_PLANT_KIND:-link}
    echo "tried \$kind \$a" >>"\$FAKE_RM_PLANT_LOG" || exit 1
    if test "\$kind" = hard; then ln "\$TI_PREFIX/releases/moved" "\$a"; else ln -s /dev/null "\$a"; fi || exit 1
    echo "\$kind \$a" >>"\$FAKE_RM_PLANT_LOG" || exit 1
  fi
done
STUB
# The stand-in cp fails for a destination matching FAKE_CP_FAIL (a pattern),
# as a full disk would; otherwise it is the real one.
real_cp=$(command -v cp)
cat >"$work/path/cp" <<STUB
#!/bin/bash
last=\${*: -1}
if test -n "\${FAKE_CP_FAIL:-}" && [[ "\$last" == \$FAKE_CP_FAIL ]]; then
  echo "cp: No space left on device" >&2
  exit 1
fi
exec "$real_cp" "\$@"
STUB
# The stand-in sleep fails when FAKE_SLEEP_FAIL is set, as a sleep cut short
# by a signal does; otherwise it is the real one.
real_sleep=$(command -v sleep)
cat >"$work/path/sleep" <<STUB
#!/bin/bash
if test -n "\${FAKE_SLEEP_FAIL:-}"; then echo "sleep: interrupted" >&2; exit 1; fi
exec "$real_sleep" "\$@"
STUB
chmod +x "$work/stub/systemctl" "$work/stub/gh" "$work/path/curl" "$work/path/cp" "$work/path/mv" "$work/path/rm" "$work/path/sleep"
export PATH="$work/path:$PATH"
# The installers need flock(1); a machine without it (the Mac the tests run
# on) gets the stand-in beside this file.
if ! command -v flock >/dev/null 2>&1; then PATH=$here/stubs:$PATH; export PATH; fi

# fresh_server: a prefix with an earlier hand-installed build, like a server
# provisioned before the first release.
fresh_server() {
  export TI_PREFIX=$work/server TI_LINK_DIR=$work/server/usr-local-bin
  rm -rf "$TI_PREFIX"
  mkdir -p "$TI_PREFIX/bin" "$TI_LINK_DIR"
  local p
  for p in $programs; do fake_program "$TI_PREFIX/bin/$p" "echo $p hand"; chmod 0755 "$TI_PREFIX/bin/$p"; done
  printf 'hand-build\n' >"$TI_PREFIX/bin/BUILD"
  : >"$work/ctl.log"
  rm -f "$work/ctl.log.lists" "$work/ctl.log.active" "$work/ctl.log.maint" "$work/ctl.log.opencalls" "$work/ctl.log.other" "$work/ctl.log.start3" "$work/ctl.log.busy" "$work/ctl.log.hang"
  : >"$work/gh.log"
  : >"$work/gh.log.verified"
  : >"$work/curl.log"
  : >"$work/rm-plant.log"
}
export TI_RELEASE_URL=file://$work/rel TI_RELEASE_API=file://$work/api TI_RELEASE_NO_ROOT=1 TI_RELEASE_ANY_ARCH=1
export TI_SYSTEMCTL=$work/stub/systemctl TI_GH=$work/stub/gh TI_RELEASE_SETTLE=0
export FAKE_CTL_LOG=$work/ctl.log FAKE_GH_LOG=$work/gh.log FAKE_CURL_LOG=$work/curl.log
export FAKE_RM_PLANT_LOG=$work/rm-plant.log
# The maintenance window and the wait for a 5-minute mark: a stand-in
# ti-maintenance and sleep that log into the systemctl log, so the order of
# window, wait, install and close can be read from one file; the time is fixed
# (TI_RELEASE_NOW, seconds since the epoch; 0 is on a 5-minute mark).
cat >"$work/stub/ti-maintenance" <<'STUB'
#!/bin/bash
echo "MAINT $*" >>"$FAKE_CTL_LOG"
state=$FAKE_CTL_LOG.maint
case $1 in
  start)
    test -z "${FAKE_MAINT_FAIL:-}" || test "$1" != "${FAKE_MAINT_FAIL}" || { echo "ti-maintenance: refused" >&2; exit 1; }
    # FAKE_MAINT_START3=N: someone else's window, with N seconds left, appears
    # just before the first start, which is refused (status 3).
    if test -n "${FAKE_MAINT_START3:-}" && { test -n "${FAKE_MAINT_START3_ALWAYS:-}" || test ! -e "$FAKE_CTL_LOG.start3"; }; then
      echo "$FAKE_MAINT_START3" >"$FAKE_CTL_LOG.other"; : >"$FAKE_CTL_LOG.start3"
      echo "ti-maintenance: a window is already open" >&2; exit 3
    fi
    rm -f "$FAKE_CTL_LOG.other"
    echo open >"$state"
    echo "id 0123456789abcdef"
    echo "ti-maintenance: maintenance window open until later" ;;
  end)
    # FAKE_MAINT_TRACE: also say so on stderr, so the order of the close and
    # the final line can be read from the run's output. FAKE_MAINT_TAKEOVER:
    # during the close, another installer takes the lock (pid) or leaves a
    # file in it (stray). FAKE_MAINT_HANG: the close ignores TERM and stalls;
    # FAKE_MAINT_HANG=term: it stalls but a TERM it has not been told to
    # ignore ends it.
    test -z "${FAKE_MAINT_TRACE:-}" || echo "MAINT $*" >&2
    case ${FAKE_MAINT_TAKEOVER:-} in
      pid) echo 99999 >"$TI_PREFIX/releases/.lock/pid" ;;
      stray) : >"$TI_PREFIX/releases/.lock/stray" ;;
    esac
    test "${FAKE_MAINT_FAIL:-}" != end || { echo "ti-maintenance: refused" >&2; exit 1; }
    if test -n "${FAKE_MAINT_HANG:-}"; then
      date +%s >"$FAKE_CTL_LOG.hang"
      test "$FAKE_MAINT_HANG" = term || trap '' TERM
      exec sleep 20
    fi
    rm -f "$state" ;;
  status) echo "maintenance window open until later" ;;
  left)
    if test -e "$state"; then echo 300; elif test -e "$FAKE_CTL_LOG.other"; then cat "$FAKE_CTL_LOG.other"; else
      case ${FAKE_MAINT_OPEN:-} in 1) echo "${FAKE_MAINT_LEFT:-600}" ;; *) echo 0 ;; esac
    fi ;;
  is-open)
    test ! -e "$state" || exit 0
    test ! -e "$FAKE_CTL_LOG.other" || exit 0
    case ${FAKE_MAINT_OPEN:-} in
      1) exit 0 ;;
      first) n=$(($(cat "$FAKE_CTL_LOG.opencalls" 2>/dev/null || echo 0) + 1)); echo "$n" >"$FAKE_CTL_LOG.opencalls"; test "$n" -le 1; exit ;;
    esac
    exit 1 ;;
esac
STUB
cat >"$work/stub/sleep" <<'STUB'
#!/bin/bash
echo "SLEEP $*" >>"$FAKE_CTL_LOG"
# FAKE_BUSY_AFTER_SLEEP: an engine unit starts restarting while we wait.
test -z "${FAKE_BUSY_AFTER_SLEEP:-}" || : >"$FAKE_CTL_LOG.busy"
# FAKE_TOUCH_AFTER_SLEEP: a file that appears while we wait.
test -z "${FAKE_TOUCH_AFTER_SLEEP:-}" || : >"$FAKE_TOUCH_AFTER_SLEEP"
STUB
chmod +x "$work/stub/ti-maintenance" "$work/stub/sleep"
export TI_MAINTENANCE=$work/stub/ti-maintenance TI_RELEASE_SLEEP=$work/stub/sleep TI_RELEASE_NOW=120

# Simulate interruptions inside the release shell without signalling another
# process (docs/development.md, "Ending processes"). A power cut skips cleanup.
# An exit just after the rename runs the real trap before the TAG note is written
# (docs/manual/server.md, "Release state").
interrupted_release() {
  /bin/bash -c '
    mv() {
      local last=${*: -1}
      if test "$last" = "${FAKE_EXIT_AFTER_MV:-}"; then
        command mv "$@" || return 1
        exit 99
      fi
      if test "$last" = "${FAKE_MV_KILL:-}"; then
        # FAKE_MV_SIGNAL=TERM stands in for an orderly stop: instead of the
        # rename the release gets TERM, so its own exit trap runs.
        if test -z "${FAKE_MV_KILL_SECOND:-}" && test "${FAKE_MV_SIGNAL:-}" = TERM; then
          kill -TERM "$$"
          return 1
        fi
        if test -z "${FAKE_MV_KILL_SECOND:-}"; then trap - EXIT; exit 137; fi
        unset FAKE_MV_KILL_SECOND
      fi
      command mv "$@"
    }
    rm() {
      local arg sig
      for arg in "$@"; do
        if test "$arg" = "${FAKE_RM_KILL:-}"; then trap - EXIT; exit 137; fi
        if test "${FAKE_LOCK_STOP:-}" = 1 && test "$arg" = "$TI_PREFIX/releases/.lock/pid"; then
          # Only the release shell may signal itself. A subshell shares its $$.
          test "$BASH_SUBSHELL" -eq 0 || return 1
          for sig in HUP INT TERM; do
            kill -"$sig" "$$" || return 1
            echo "sent $sig during lock removal" >&2
          done
        fi
      done
      command rm "$@"
    }
    rmdir() {
      # Bash can defer INT. Check the shell itself after the pid is gone.
      if test "${FAKE_LOCK_STOP:-}" = 1 && test "${*: -1}" = "$TI_PREFIX/releases/.lock"; then
        trap -p HUP INT TERM >&2
      fi
      command rmdir "$@"
    }
    source "$0"
  ' "$script" "$@"
}

# run ARGS...: the script's status; its output is in $work/out.
run() {
  local s=0 release=$script
  rm -f "$work/ctl.log.lists"
  if test -n "${FAKE_EXIT_AFTER_MV:-}${FAKE_MV_KILL:-}${FAKE_RM_KILL:-}${FAKE_LOCK_STOP:-}"; then release=interrupted_release; fi
  if test -n "${RELEASE_TIMEOUT:-}"; then
    timeout -k 5 "$RELEASE_TIMEOUT" "$release" "$@" >"$work/out" 2>&1 || s=$?
  else
    "$release" "$@" >"$work/out" 2>&1 || s=$?
  fi
  echo "$s"
}
installed() { tail -1 "$TI_PREFIX/bin/$1"; }
state() { cat "$TI_PREFIX/releases/$1" 2>/dev/null || echo none; }
nonzero() { test "$1" -ne 0 && echo nonzero || echo "$1"; }
not_current() { if test "$(state current)" = "$2"; then fail "$1: current is $2"; fi; }
all_are() { # description build: every program in bin is that build's
  local p identity=$2
  if test "$identity" = hand; then identity=hand-build; fi
  expect "$1: BUILD" "$identity" "$(cat "$TI_PREFIX/bin/BUILD")"
  for p in $programs; do expect "$1: $p" "echo $p $2" "$(installed "$p")"; done
}

says() { grep -Fq -- "$2" "$work/out" || fail "$1 does not say '$2': $(cat "$work/out")"; }
# tree_sums DIR: each file under DIR with its digest, sorted.
tree_sums() { (cd "$1" && find . -type f | LC_ALL=C sort | while read -r f; do echo "$f $(sha "$f")"; done); }
# Compare names, modes, inodes and contents so even replacing a record
# with the same text shows up (docs/manual/server.md, "Release state").
server_files() {
  (cd "$TI_PREFIX" && { find . -exec ls -ldi {} + | awk '{print $1, $2, $NF}'; find . -type f -exec cksum {} +; } | sort)
}
# engine_set DIR: the engine-set record keep_engine writes last, for what DIR holds.
engine_set() {
  local f
  for f in ti-engine operator BUILD; do
    if test -f "$1/$f"; then printf '%s %s\n' "$f" "$(sha "$1/$f")"; else printf '%s absent\n' "$f"; fi
  done >"$1/engine-set"
}
# unfinished WHAT ROLE LIST: the run ended with a recovery that is not finished,
# and never says the build was put back (docs/manual/server.md, "If a release
# fails part way").
unfinished() {
  says "$1" "was not fully put back: recovery is unfinished: $3; the programs in $TI_PREFIX/bin may not all be the $2 build's. See the WARNING or ALERT above"
  if grep -Fq "was put back" "$work/out"; then fail "$1 says the build was put back: $(cat "$work/out")"; fi
}

# A build saved by the six-program ti-release (marker "six", no
# ti-gateway-heal or universe-rank: those were installed by provision.sh
# services) is a valid build to upgrade from, roll back to and put back; every
# program it lists is still checked (docs/manual/server.md, "Installing a
# release").
make_six() { # TAG: the saved build as the six-program ti-release kept it
  local d=$TI_PREFIX/releases/$1
  rm -f "$d/ti-gateway-heal" "$d/universe-rank"
  grep -v -e ti-gateway-heal -e universe-rank "$d/checksums.txt" >"$work/six" && mv "$work/six" "$d/checksums.txt"
  printf 'six\n' >"$d/.programs"
  rm -f "$d/.tags" "$d/shadow-replay.txt" "$d/shadow-replay.sha256"
}

# The six-program ti-release, installing a release built from the eight-name
# list, keeps that release's whole checksums.txt but only its own six
# programs: a listed ti-gateway-heal or universe-rank whose file is absent is
# not carried, so the build is still valid to upgrade from, roll back to and
# put back (docs/manual/server.md, "Installing a release").
make_six_full_sums() { # TAG: the saved build with all eight checksum lines
  local d=$TI_PREFIX/releases/$1
  rm -f "$d/ti-gateway-heal" "$d/universe-rank"
  printf 'six\n' >"$d/.programs"
  rm -f "$d/.tags" "$d/shadow-replay.txt" "$d/shadow-replay.sha256"
}

# Both engine sections start with the hand build and check failed recovery
# against the same release (docs/manual/server.md, "The engine snapshot").
engine_setup() {
  fresh_server
  before_dir=$TI_PREFIX/releases/.engine-before
  owner_check="Stop for the owner to check $before_dir against the installed engine before any retry"
  printf 'v1.2.0\n' >"$work/build-v1.2.0"
  WANT_ENGINE=$(sha "$work/rel/v1.2.0/ti-engine")
  WANT_OPERATOR=$(sha "$work/rel/v1.2.0/operator")
  WANT_BUILD=$(sha "$work/build-v1.2.0")
}

# keep_engine records what it kept in engine-set, last in the snapshot, and
# put_back trusts nothing in a snapshot that the record does not vouch for
# (docs/manual/server.md, "If a release fails part way").
# snap_setup: a completed --engine v1.0.0 (its snapshot holds the hand build
# and engine-set), marked pending as if that install had not finished.
snap_setup() {
  fresh_server
  if test "$(run --engine v1.0.0)" != 0; then
    fail "snap_setup: --engine v1.0.0 failed: $(cat "$work/out")"
    exit 1
  fi
  snap=$before_dir/initial
  test -f "$snap/engine-set" || { fail 'a completed --engine install kept no engine-set'; exit 1; }
  if test -e "$before_dir/pending" || test -L "$before_dir/pending"; then
    fail 'snap_setup: --engine v1.0.0 left pending'
    exit 1
  fi
  : >"$before_dir/pending"
}
# refused DESCRIPTION [ARGS...]: the run fails, says recovery failed, keeps
# pending and leaves the engine, operator and BUILD as the failed install left
# them (WANT_ENGINE, WANT_OPERATOR, WANT_BUILD: their digests).
refused() {
  local what=$1; shift
  test "$#" -gt 0 || set -- --engine v1.2.0
  expect "$what fails" nonzero "$(nonzero "$(run "$@")")"
  says "$what" 'could NOT be put back'
  test -e "$TI_PREFIX/releases/.engine-before/pending" || fail "$what dropped the pending marker"
  if grep -q 'there was no engine before this install' "$work/out"; then fail "$what reads as no engine before"; fi
  expect "$what leaves the engine" "$WANT_ENGINE" "$(sha "$TI_PREFIX/bin/ti-engine")"
  expect "$what leaves the operator" "$WANT_OPERATOR" "$(sha "$TI_PREFIX/bin/operator")"
  expect "$what leaves BUILD" "$WANT_BUILD" "$(test -f "$TI_PREFIX/bin/BUILD" && sha "$TI_PREFIX/bin/BUILD" || echo missing)"
}

if section engine-snapshots; then

# Engine installation is an explicit fresh-run step (ADR 0027 §6;
# docs/manual/server.md, Installing a release).
engine_setup
engine_before=$(sha "$TI_PREFIX/bin/ti-engine")
expect "plain release installs" 0 "$(FAKE_ENGINE_ACTIVE=ti-engine@boost run v1.0.0)"
expect "plain release preserves engine bytes" "$engine_before" "$(sha "$TI_PREFIX/bin/ti-engine")"
expect "plain release preserves engine BUILD" hand-build "$(cat "$TI_PREFIX/bin/BUILD")"
grep -q 'engine.*left.*current build' "$work/out" || fail 'plain release does not explain preserved engine'
expect "split status succeeds" 0 "$(run --status)"
grep -q '^current: v1.0.0' "$work/out" || fail 'status lacks programs build'
grep -q '^engine: hand-build' "$work/out" || fail 'status lacks engine build'
for unit in ti-engine@boost ti-engine@trad-ira; do
  expect "active $unit refuses engine release" nonzero "$(nonzero "$(FAKE_ENGINE_ACTIVE=$unit run --engine v1.1.0)")"
  grep -q "$unit" "$work/out" || fail 'active refusal lacks unit'
  grep -q 'fresh run' "$work/out" || fail 'active refusal lacks remedy'
  expect "active refusal preserves engine" "$engine_before" "$(sha "$TI_PREFIX/bin/ti-engine")"
done
# A copy of the installed engine that cannot be kept stops the install before
# anything is replaced: it is the only way back for a crashed run (ADR 0027 §6).
if test "$(id -u)" != 0; then
  mkdir -p "$TI_PREFIX/releases/.engine-before/initial"
  chmod 0500 "$TI_PREFIX/releases/.engine-before"
  expect "unkeepable engine copy refuses" nonzero "$(nonzero "$(run --engine v1.0.0)")"
  grep -q 'could not keep a copy of the installed engine; nothing installed' "$work/out" || fail 'unkeepable copy refusal lacks reason'
  expect "unkeepable copy preserves engine" "$engine_before" "$(sha "$TI_PREFIX/bin/ti-engine")"
  expect "unkeepable copy preserves BUILD" hand-build "$(cat "$TI_PREFIX/bin/BUILD")"
  chmod 0700 "$TI_PREFIX/releases/.engine-before"
  rm -rf "$TI_PREFIX/releases/.engine-before"
fi
expect "explicit engine catches up same tag" 0 "$(run --engine v1.0.0)"
expect "engine catch-up installs bytes" "$(sha "$work/rel/v1.0.0/ti-engine")" "$(sha "$TI_PREFIX/bin/ti-engine")"
test ! -e "$TI_PREFIX/releases/.engine-before/pending" || fail 'completed engine install leaves pending marker'
expect "completed engine install keeps snapshot" "$engine_before" "$(sha "$TI_PREFIX/releases/.engine-before/initial/ti-engine")"
expect "engine catch-up preserves previous" initial "$(state previous)"
expect "ordinary next release" 0 "$(run v1.1.0)"
expect "failed engine release" nonzero "$(nonzero "$(run --engine v1.2.0)")"
expect "failed engine release restores actual engine" 'echo ti-engine v1.0.0' "$(installed ti-engine)"
expect "failed engine release restores engine identity" v1.0.0 "$(cat "$TI_PREFIX/bin/BUILD")"
expect "ordinary rollback" 0 "$(run --rollback)"
expect "ordinary rollback keeps engine" 'echo ti-engine v1.0.0' "$(installed ti-engine)"
expect "explicit rollback" 0 "$(run --engine --rollback)"
expect "explicit rollback installs engine" 'echo ti-engine v1.1.0' "$(installed ti-engine)"
expect "plain rollback of split build" 0 "$(run --rollback)"
expect "plain rollback keeps differing engine" 'echo ti-engine v1.1.0' "$(installed ti-engine)"
expect "active rollback refused" nonzero "$(nonzero "$(FAKE_ENGINE_ACTIVE=ti-engine@trad-ira run --engine --rollback)")"
if grep -E '^(start|stop|restart).*ti-engine' "$work/ctl.log"; then fail 'release controlled engine service'; fi

fresh_server
engine_before=$(sha "$TI_PREFIX/bin/ti-engine")
build_before=$(sha "$TI_PREFIX/bin/BUILD")
expect "plain failed dashboard release" nonzero "$(nonzero "$(run v1.2.0)")"
expect "plain failure preserves engine bytes" "$engine_before" "$(sha "$TI_PREFIX/bin/ti-engine")"
expect "plain failure preserves BUILD bytes" "$build_before" "$(sha "$TI_PREFIX/bin/BUILD")"
for transition in activating deactivating reloading; do
  fresh_server
  expect "plain release refuses $transition engine" nonzero "$(nonzero "$(FAKE_ENGINE_BUSY=1 FAKE_ENGINE_STATE=$transition run v1.0.0)")"
  all_are "plain transition refusal preserves bin" hand
  if grep -q '^restart' "$work/ctl.log"; then fail "plain transition refusal restarted a service"; fi
done
fresh_server
expect "failed engine refuses engine release" nonzero "$(nonzero "$(FAKE_ENGINE_FAILED=ti-engine@boost run --engine v1.0.0)")"
for remedy in 'ti-engine@boost' 'docs/runbooks/durable-log.md' 'Resume after a crash' 'only once the owner has decided it is a fresh run' 'systemctl reset-failed ti-engine@<instance>'; do
  grep -Fq "$remedy" "$work/out" || fail "failed engine refusal lacks $remedy"
done
all_are "failed engine refusal preserves bin" hand
expect "plain release permits failed engine" 0 "$(FAKE_ENGINE_FAILED=ti-engine@boost run v1.0.0)"
expect "split engine rollback succeeds" 0 "$(run --engine --rollback)"
grep -q 'WARNING:.*hand-build.*v1.0.0' "$work/out" || fail 'engine rollback lacks both differing builds'
expect "engine backup status" 0 "$(run --status)"
grep -qx 'engine before last --engine: hand-build' "$work/out" || fail 'status lacks saved engine identity'
if grep -q '^programs:' "$work/out"; then fail 'status duplicates current as programs'; fi
for bad_identity in nul multiline overlong; do
  case $bad_identity in
    nul) printf 'v1.0.0\0\n' >"$TI_PREFIX/bin/BUILD" ;;
    multiline) printf 'v1.0.0\nv1.1.0\n' >"$TI_PREFIX/bin/BUILD" ;;
    overlong) printf '%066d\n' 0 >"$TI_PREFIX/bin/BUILD" ;;
  esac
  expect "status with $bad_identity identity" 0 "$(run --status)"
  grep -qx 'engine: invalid' "$work/out" || fail "status accepts $bad_identity identity"
done
# Failed-install recovery preserves the original engine across retries
# (docs/manual/server.md, "If a release fails part way").
fresh_server
run v1.0.0 >/dev/null
engine_before=$(sha "$TI_PREFIX/bin/ti-engine")
build_before=$(sha "$TI_PREFIX/bin/BUILD")
saved_engine=$TI_PREFIX/releases/.engine-before
mkdir -p "$saved_engine/initial"
cp "$TI_PREFIX/bin/ti-engine" "$TI_PREFIX/bin/BUILD" "$saved_engine/initial/"
printf '%s  ti-engine\n' "$engine_before" >"$saved_engine/initial/checksums.txt"
engine_set "$saved_engine/initial"
: >"$saved_engine/pending"
cp "$work/rel/v1.1.0/ti-engine" "$TI_PREFIX/bin/ti-engine"
expect "interrupted engine retry fails" nonzero "$(nonzero "$(run --engine v1.2.0)")"
expect "interrupted retry restores original engine bytes" "$engine_before" "$(sha "$TI_PREFIX/bin/ti-engine")"
expect "interrupted retry restores original BUILD bytes" "$build_before" "$(sha "$TI_PREFIX/bin/BUILD")"
expect "interrupted retry keeps original snapshot" "$engine_before" "$(sha "$saved_engine/initial/ti-engine")"
grep -q 'keeping.*pending.*engine snapshot' "$work/out" || fail 'retry does not explain pending snapshot preservation'
# No operator was kept with the engine put back, so the engine install stays
# unfinished until --engine completes (docs/manual/server.md, "If a release fails part way").
test -e "$saved_engine/pending" || fail 'engine recovery with no kept operator drops the pending marker'
grep -Fq 'pending is kept, so the engine install counts as unfinished' "$work/out" || fail 'engine recovery with no kept operator does not say the pending marker is kept'
expect "engine snapshot status after an unfinished recovery" 0 "$(run --status)"
grep -qx 'engine before last --engine: hand-build' "$work/out" || fail 'unfinished engine recovery loses saved engine identity'
# A pending snapshot whose checksums.txt records an engine that is gone is
# damaged, not a recorded absence: recovery keeps the mark and says it could
# NOT put the build back (docs/manual/server.md, "If a release fails part way").
fresh_server
run v1.0.0 >/dev/null
saved_engine=$TI_PREFIX/releases/.engine-before
mkdir -p "$saved_engine/initial"
cp "$TI_PREFIX/bin/ti-engine" "$TI_PREFIX/bin/BUILD" "$saved_engine/initial/"
printf '%s  ti-engine\n' "$(sha "$TI_PREFIX/bin/ti-engine")" >"$saved_engine/initial/checksums.txt"
engine_set "$saved_engine/initial"
: >"$saved_engine/pending"
rm "$saved_engine/initial/ti-engine"
expect "retry with a lost snapshot engine fails" nonzero "$(nonzero "$(run --engine v1.2.0)")"
test -e "$saved_engine/pending" || fail 'a lost snapshot engine dropped the pending marker'
if grep -q 'there was no engine before this install' "$work/out"; then fail 'a lost snapshot engine reads as no engine before'; fi
grep -Fq 'could NOT be put back' "$work/out" || fail 'a lost snapshot engine does not say recovery failed'
# The same for a snapshot whose checksums.txt is gone or does not
# list the engine it holds: each is damaged, says why, keeps the mark, and
# leaves the installed engine and BUILD as they are, even when the snapshot
# holds no BUILD (docs/manual/server.md, "Release state").
# A snapshot with no engine whose list is not empty, or that holds an operator,
# is damaged too: keep_engine keeps an operator, and lists anything, only beside
# an engine. So is one whose ti-engine or operator is a symbolic link, since
# keep_engine copies only regular files.
for damage in no-list unlisted-engine listed-operator stray-operator linked-engine linked-operator; do
  fresh_server
  run v1.0.0 >/dev/null
  saved_engine=$TI_PREFIX/releases/.engine-before
  mkdir -p "$saved_engine/initial"
  cp "$TI_PREFIX/bin/ti-engine" "$saved_engine/initial/"
  printf '%s  ti-engine\n' "$(sha "$TI_PREFIX/bin/ti-engine")" >"$work/engine-list"
  case $damage in
    no-list) why='has no readable checksums.txt' ;;
    unlisted-engine) : >"$saved_engine/initial/checksums.txt"; why='holds a ti-engine its checksums.txt does not list' ;;
    listed-operator | stray-operator)
      rm "$saved_engine/initial/ti-engine"
      cp "$TI_PREFIX/bin/operator" "$saved_engine/initial/"
      if test "$damage" = listed-operator; then
        printf '%s  operator\n' "$(sha "$saved_engine/initial/operator")" >"$saved_engine/initial/checksums.txt"
      else
        : >"$saved_engine/initial/checksums.txt"
      fi
      # An honest record of an operator with no engine, or one that hides
      # the operator, is refused by the record itself.
      if test "$damage" = listed-operator; then
        why='records an operator but no ti-engine'
      else
        why='holds an operator its engine-set records as not kept'
      fi
      ;;
    linked-engine)
      cp "$work/engine-list" "$saved_engine/initial/checksums.txt"
      mv "$saved_engine/initial/ti-engine" "$work/engine-target"
      ln -s "$work/engine-target" "$saved_engine/initial/ti-engine"
      why="its ti-engine is a symbolic link"
      ;;
    linked-operator)
      cp "$work/engine-list" "$saved_engine/initial/checksums.txt"
      cp "$TI_PREFIX/bin/operator" "$work/operator-target"
      ln -s "$work/operator-target" "$saved_engine/initial/operator"
      why="its operator is a symbolic link"
      ;;
  esac
  engine_set "$saved_engine/initial"
  if test "$damage" = stray-operator; then printf 'ti-engine absent\noperator absent\nBUILD absent\n' >"$saved_engine/initial/engine-set"; fi
  : >"$saved_engine/pending"
  expect "retry with a $damage snapshot fails" nonzero "$(nonzero "$(run --engine v1.2.0)")"
  test -e "$saved_engine/pending" || fail "a $damage snapshot dropped the pending marker"
  if grep -q 'there was no engine before this install' "$work/out"; then fail "a $damage snapshot reads as no engine before"; fi
  says "a $damage snapshot" "$why"
  says "a $damage snapshot" 'could NOT be put back'
  test -f "$TI_PREFIX/bin/BUILD" || fail "a $damage snapshot with no BUILD removed the installed BUILD"
  test -f "$TI_PREFIX/bin/ti-engine" || fail "a $damage snapshot removed the installed engine"
done

# Trap reads of the snapshot list and installed BUILD that would block on
# a FIFO (docs/manual/server.md, "If a release fails part way").
mkdir "$work/guard"
for reader in awk cat cmp sha256sum shasum cp; do
  command -v "$reader" >/dev/null || continue
  cat >"$work/guard/$reader" <<STUB
#!/bin/bash
for arg in "\$@"; do
  if test "\$arg" = "\$FORBIDDEN"; then echo "$reader" >>"$work/attempted"; exit 1; fi
done
exec "$(command -v "$reader")" "\$@"
STUB
  chmod +x "$work/guard/$reader"
done
# Even the first hand-installed build must be safe before the installer
# reads bin or records initial (server.md, "Release state").
for f in ti-engine operator BUILD; do
  fresh_server
  what="first engine install with a linked $f"
  mv "$TI_PREFIX/bin/$f" "$work/$f.hand"
  ln -s "$work/$f.hand" "$TI_PREFIX/bin/$f"
  : >"$work/attempted"
  expect "$what" 1 "$(PATH=$work/guard:$PATH FORBIDDEN=$TI_PREFIX/bin/$f run --engine v1.0.0)"
  says "$what" "$TI_PREFIX/bin/$f"
  test ! -s "$work/attempted" || fail "$what tried to read the link with $(cat "$work/attempted")"
  test ! -e "$TI_PREFIX/releases/initial" || fail "$what saved initial"
  test ! -e "$TI_PREFIX/releases/current" || fail "$what recorded current"
done
# Prove the guard sees the list on either side of the exact comparison
# before trying the FIFO (server.md, "If a release fails part way").
: >"$work/checksums.txt"
: >"$work/attempted"
for side in left right; do
  if test "$side" = left; then left=$work/checksums.txt right=/dev/null; else left=/dev/null right=$work/checksums.txt; fi
  if PATH=$work/guard:$PATH FORBIDDEN=$work/checksums.txt cmp -s "$left" "$right"; then
    fail "the guard let cmp read checksums.txt on the $side"
  fi
done
expect "both comparisons were intercepted" 2 "$(grep -cx cmp "$work/attempted")"
# An unreadable identity stops the retry before any program moves
# (docs/manual/server.md, "The engine snapshot").
for damage in fifo-list linked-list set-linked set-unreadable; do
  snap_setup
  case $damage in
    *-list) entry=$snap/checksums.txt ;;
    *) entry=$snap/engine-set ;;
  esac
  case $damage in
    fifo-list) rm "$entry"; mkfifo "$entry" ;;
    linked-list | set-linked) mv "$entry" "$entry.saved"; ln -s "$entry.saved" "$entry" ;;
    set-unreadable)
      # Root reads a mode-0000 file, so the case cannot be made as root.
      if test "$(id -u)" = 0; then echo "test-release: skipping the set-unreadable case: running as root"; continue; fi
      chmod 0000 "$entry" ;;
  esac
  what="retry with $damage"
  bin_was=$(tree_sums "$TI_PREFIX/bin")
  : >"$work/attempted"
  expect "$what" 1 "$(RELEASE_TIMEOUT=90 PATH=$work/guard:$PATH FORBIDDEN=$entry run --engine v1.2.0)"
  test ! -s "$work/attempted" || fail "$what opened $entry"
  says "$what" "$entry changed or could not be checked. Nothing installed. The engine install is still unfinished. Check the release state before retrying"
  test -f "$TI_PREFIX/releases/.engine-before/pending" || fail "$what removed pending"
  expect "$what leaves bin" "$bin_was" "$(tree_sums "$TI_PREFIX/bin")"
done
# Identity checks hash the list even without an engine-set. Recovery must
# reject the missing record before validating the inventory (server.md,
# "The engine snapshot"). Allow only the Python digest read of this list.
snap_setup
rm "$snap/engine-set"
cat >"$work/guard/python3" <<STUB
#!/bin/bash
if test "\${4:-}" = "$snap/checksums.txt" && test "\${6:-}" != digest; then
  echo python3 >>"$work/attempted"
  exit 1
fi
exec "$(command -v python3)" "\$@"
STUB
chmod +x "$work/guard/python3"
: >"$work/attempted"
RELEASE_TIMEOUT=90 PATH=$work/guard:$PATH FORBIDDEN=$snap/checksums.txt refused "recovery with bad-record"
says "recovery with bad-record" "has no whole, readable engine-set record"
test ! -s "$work/attempted" || fail "recovery with bad-record tried to validate the inventory with $(cat "$work/attempted")"
rm "$work/guard/python3"
fresh_server
expect "prepare engine rollback with a FIFO BUILD" 0 "$(run --engine v1.0.0)"
rm "$TI_PREFIX/bin/BUILD"
mkfifo "$TI_PREFIX/bin/BUILD"
bin_was=$(tree_sums "$TI_PREFIX/bin")
: >"$work/attempted"
what="engine rollback with a FIFO BUILD"
expect "$what" 1 "$(RELEASE_TIMEOUT=30 PATH=$work/guard:$PATH FORBIDDEN=$TI_PREFIX/bin/BUILD run --rollback --engine)"
test ! -s "$work/attempted" || fail "$what opened BUILD"
test -p "$TI_PREFIX/bin/BUILD" || fail "$what replaced BUILD"
expect "$what leaves bin" "$bin_was" "$(tree_sums "$TI_PREFIX/bin")"

# Status reads the program identities without the install lock. Both warnings
# must reflect a mark that appeared during hashing (server.md, "Release state").
fresh_server
expect "setup for a mark during status" 0 "$(run --engine v1.0.0)"
mkdir "$work/during-hash"
cat >"$work/during-hash/sha256sum" <<'STUB'
#!/bin/bash
if test "$1" = "$TI_PREFIX/bin/ti-engine"; then
  if test "${SWAP_INITIAL:-}" = yes; then
    d=$TI_PREFIX/releases/.engine-before/initial
    if test ! -e "$TI_PREFIX/original"; then mv "$d" "$TI_PREFIX/original" && cp -R "$TI_PREFIX/original" "$d"; fi
  elif test "${LINK_BUILD:-}" = yes; then
    mv "$TI_PREFIX/bin/BUILD" "$TI_PREFIX/original"
    ln -s "$TI_PREFIX/original" "$TI_PREFIX/bin/BUILD"
  else
    : >"$TI_PREFIX/releases/.engine-before/pending"
  fi
fi
PATH=${PATH#*:}
if command -v sha256sum >/dev/null 2>&1; then exec sha256sum "$@"; else exec shasum -a 256 "$@"; fi
STUB
chmod +x "$work/during-hash/sha256sum"
what="pending appeared while hashing the engine"
expect "$what" 0 "$(PATH=$work/during-hash:$PATH run --status)"
test -e "$TI_PREFIX/releases/.engine-before/pending" || fail "$what missed the injection"
says "$what" "engine install: UNFINISHED"
says "$what" "operator: WARNING: an --engine install did not finish"

# A same-tag engine install checks the entries again after hashing
# (server.md, "If a release fails part way").
what="BUILD became a link during the same-tag retry"
expect "$what" 1 "$(LINK_BUILD=yes PATH=$work/during-hash:$PATH run --engine v1.0.0)"
test -L "$TI_PREFIX/bin/BUILD" || fail "$what missed the injection"
test -f "$TI_PREFIX/releases/.engine-before/pending" || fail "$what dropped pending"
says "$what" "engine install is still unfinished"

# Even an identical copy in a new directory cannot finish a same-tag
# retry (docs/manual/server.md, "The engine snapshot").
snap_setup
what="initial replaced during the same-tag retry"
expect "$what" 1 "$(SWAP_INITIAL=yes PATH=$work/during-hash:$PATH run --engine v1.0.0)"
test -d "$TI_PREFIX/original" || fail "$what missed the swap"
says "$what" "$snap changed or could not be checked. Nothing installed. The engine install is still unfinished. $owner_check"
test -f "$TI_PREFIX/releases/.engine-before/pending" || fail "$what removed pending"

# A pending comparison must reach the operator warning and the lock even
# with a pipe or link on either side (server.md, "If a release fails part way").
snap_setup
cp "$snap/ti-engine" "$snap/operator" "$snap/BUILD" "$TI_PREFIX/bin/"
for side in "$snap" "$TI_PREFIX/bin"; do
  for f in ti-engine operator BUILD; do
    entry=$side/$f
    mv "$entry" "$work/regular"
    for kind in link fifo; do
      what="status with a $kind at $entry"
      if test "$kind" = link; then ln -s "$work/regular" "$entry"; else mkfifo "$entry"; fi
      : >"$work/attempted"
      expect "$what" 0 "$(RELEASE_TIMEOUT=10 PATH=$work/guard:$PATH FORBIDDEN=$entry run --status)"
      test ! -s "$work/attempted" || fail "$what tried to open the $kind"
      says "$what" "engine install: UNFINISHED"
      says "$what" "operator: WARNING: an --engine install did not finish"
      says "$what" "lock: none"
      rm "$entry"
    done
    mv "$work/regular" "$entry"
  done
done

# Recovery must use the same record and exact list it checked, even when
# the replacement is well formed (server.md, "If a release fails part way").
mkdir "$work/swap"
cat >"$work/swap/cmp" <<STUB
#!/bin/bash
"$(command -v cmp)" "\$@" || exit
d=\$TI_PREFIX/releases/.engine-before/initial
if test "\${*: -1}" = "\$d/checksums.txt" && test ! -e "$work/swapped"; then
  case \$SWAP in
    record) printf 'ti-engine absent\noperator absent\nBUILD absent\n' >"\$d/engine-set" ;;
    list) grep '  ti-reporter$' "$work/rel/v1.1.0/checksums.txt" >>"\$d/checksums.txt" ;;
  esac
  : >"$work/swapped"
fi
STUB
chmod +x "$work/swap/cmp"
for change in record list; do
  snap_setup
  rm -f "$work/swapped"
  cp "$work/rel/v1.1.0/ti-reporter" "$snap/"
  what="recovery after the validated $change changes"
  PATH=$work/swap:$PATH SWAP=$change refused "$what"
  test -e "$work/swapped" || fail "$what missed the swap"
  says "$what" 'engine-set or checksums.txt changed'
  expect "$what stops before installing any snapshot program" 'echo ti-reporter v1.2.0' "$(installed ti-reporter)"
done

# Replace a regular snapshot entry with a pipe between lstat and open.
# Unlocked status must finish without a writer (server.md, "Release state").
snap_setup
rm "$TI_PREFIX/releases/.engine-before/pending"
mkdir "$work/status-pipe"
cat >"$work/status-pipe/python3" <<'STUB'
#!/bin/bash
PATH=${PATH#*:}
if test "${4:-}" = "$SWAP" && test -f "$SWAP"; then
  exec python3 -I -c '
import os, sys
original = os.open
def swap(path, flags):
    os.rename(path, path + ".saved")
    os.mkfifo(path)
    return original(path, flags)
os.open = swap
exec(sys.argv.pop(1))
' "$3" "${@:4}"
fi
exec python3 "$@"
STUB
chmod +x "$work/status-pipe/python3"
for f in engine-set ti-engine operator checksums.txt; do
  what="status when $f becomes a pipe before open"
  expect "$what" 0 "$(RELEASE_TIMEOUT=10 PATH=$work/status-pipe:$PATH SWAP=$snap/$f run --status)"
  test -p "$snap/$f" || fail "$what missed the swap"
  says "$what" "engine before last --engine: invalid"
  says "$what" "lock: none"
  if test -f "$snap/$f.saved"; then mv "$snap/$f.saved" "$snap/$f"; fi
done

# Swap the snapshot just after reading the list. Status may print the
# checked identity or invalid, never the unchecked replacement (server.md,
# "If a release fails part way").
snap_setup
mkdir "$work/status-swap"
cat >"$work/status-swap/python3" <<STUB
#!/bin/bash
"$(command -v python3)" "\$@" || exit
if test "\${4:-}" = "$snap/checksums.txt"; then
  mv "$snap" "$work/checked"
  mkdir "$snap"
  echo unchecked >"$snap/BUILD"
fi
STUB
chmod +x "$work/status-swap/python3"
what="status during a snapshot swap"
expect "$what" 0 "$(PATH=$work/status-swap:$PATH run --status)"
test -d "$work/checked" || fail "$what missed the swap"
grep -Eq '^engine before last --engine: (hand-build|invalid)$' "$work/out" || fail "$what: $(cat "$work/out")"

# A status check must distinguish absence from any failed inspection.
# On a retry, fail only after preflight, when the snapshot might otherwise
# be replaced with a torn engine (docs/manual/server.md, "Release state").
mkdir "$work/inspect"
cat >"$work/inspect/python3" <<STUB
#!/bin/bash
if test "\${4:-}" = "\$FAIL_ENTRY"; then
  echo lookup >>"$work/lookups"
  if test "\${FAIL_LATE:-}" != yes || test -s "\$FAKE_CURL_LOG"; then exit 1; fi
fi
exec "$(command -v python3)" "\$@"
STUB
chmod +x "$work/inspect/python3"
fresh_server
expect "prepare engine mark checks after a wait" 0 "$(FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=30 run --engine v1.0.0)"
grep -qx 'SLEEP 31' "$work/ctl.log" || fail "the engine install did not wait for the short window to end"
for bad in parent-file parent-stat mark-stat directory fifo dangling; do
  entry=$before_dir/pending
  case $bad in
    parent-file) mv "$before_dir" "$work/parent"; : >"$before_dir" ;;
    parent-stat) entry=$before_dir ;;
    mark-stat) ;;
    directory) mkdir "$entry" ;;
    fifo) mkfifo "$entry" ;;
    dangling) ln -s missing "$entry" ;;
  esac
  what="status with an uninspectable engine mark ($bad)"
  case $bad in
    *-stat) expect "$what" 0 "$(PATH=$work/inspect:$PATH FAIL_ENTRY=$entry run --status)" ;;
    *) expect "$what" 0 "$(RELEASE_TIMEOUT=10 run --status)" ;;
  esac
  says "$what" "engine install: UNFINISHED"
  says "$what" "operator: WARNING: an --engine install did not finish"
  case $bad in
    parent-file) rm "$before_dir"; mv "$work/parent" "$before_dir" ;;
    *-stat) ;;
    directory) rmdir "$entry" ;;
    *) rm "$entry" ;;
  esac
done
: >"$before_dir/pending"
fake_program "$TI_PREFIX/bin/ti-engine" torn
snap_sums=$(tree_sums "$before_dir")
bin_was=$(tree_sums "$TI_PREFIX/bin")
for entry in "$before_dir" "$before_dir/initial" "$before_dir/pending"; do
  : >"$work/lookups"
  : >"$work/curl.log"
  what="failed $entry lookup after download"
  expect "$what" 1 "$(PATH=$work/inspect:$PATH FAIL_ENTRY=$entry FAIL_LATE=yes run --engine v1.1.0)"
  test "$(wc -l <"$work/lookups")" -ge 2 || fail "$what skipped the second lookup"
  says "$what" "$entry changed or could not be checked. Nothing installed. The engine install is still unfinished. $owner_check"
  expect "$what keeps the snapshot and mark" "$snap_sums" "$(tree_sums "$before_dir")"
  expect "$what leaves bin" "$bin_was" "$(tree_sums "$TI_PREFIX/bin")"
done

# Reject a changed snapshot or mark before keeping or using a recovery
# copy (docs/manual/server.md, "The engine snapshot").
foreign_snapshot() {
  mkdir "$1"
  cp "$work/rel/v1.3.0/ti-engine" "$work/rel/v1.3.0/operator" "$1/"
  echo v1.3.0 >"$1/BUILD"
  grep -E '  (ti-engine|operator)$' "$work/rel/v1.3.0/checksums.txt" >"$1/checksums.txt"
  engine_set "$1"
}
cat >"$work/stub/swap-snapshot" <<'STUB'
#!/bin/bash
set -eu
cd "$TI_PREFIX/releases"
case $SWAP in
  delete-initial) rm -r .engine-before/initial ;;
  delete-pending) rm .engine-before/pending ;;
  create-parent) mkdir .engine-before; echo other >.engine-before/pending ;;
  parent-link) mv .engine-before ../original; ln -s ../foreign .engine-before ;;
  initial-link) mv .engine-before/initial ../original; ln -s ../../foreign .engine-before/initial ;;
  initial-dir) mv .engine-before/initial ../original; cp -R ../foreign .engine-before/initial ;;
  contents) cp ../foreign/* .engine-before/initial/ ;;
  engine-set | checksums.txt) cp "../foreign/$SWAP" .engine-before/initial/ ;;
  pending-file) mv .engine-before/pending ../original; : >.engine-before/pending ;;
  pending-content) echo other >.engine-before/pending ;;
  parent-dir)
    mv .engine-before ../original
    mkdir .engine-before
    mv ../original/pending ../original/initial .engine-before/
    ;;
esac
echo "swapped $SWAP during the wait"
STUB
chmod +x "$work/stub/swap-snapshot"
for swap in parent-link initial-link parent-dir initial-dir contents engine-set checksums.txt pending-file pending-content \
  delete-initial delete-pending create-parent; do
  snap_setup
  what="snapshot swap during the wait ($swap)"
  target=v1.1.0
  if test "$swap" = contents; then target=--rollback; fi
  foreign=$TI_PREFIX/foreign
  expected=$snap
  case $swap in
    create-parent) rm -r "$before_dir"; expected= ;;
    delete-initial) expected= ;;
    parent-link) rm "$before_dir/pending"; cp -R "$before_dir" "$foreign" ;;
    initial-* | contents) foreign_snapshot "$foreign"; expected=$foreign ;;
    engine-set | checksums.txt)
      foreign_snapshot "$foreign"
      expected=$TI_PREFIX/expected
      cp -R "$snap" "$expected"
      cp "$foreign/$swap" "$expected/"
      ;;
  esac
  if test -n "$expected"; then snap_sums=$(tree_sums "$expected"); fi
  bin_was=$(tree_sums "$TI_PREFIX/bin")
  expect "$what" 1 "$(TI_RELEASE_SLEEP=$work/stub/swap-snapshot SWAP=$swap FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=30 run --engine "$target")"
  says "$what" "swapped $swap during the wait"
  says "$what" "Nothing installed"
  says "$what" "$owner_check"
  if test -n "$expected"; then
    expect "$what keeps the snapshot" "$snap_sums" "$(tree_sums "$snap")"
  else
    test ! -e "$snap" || fail "$what created initial"
  fi
  test "$bin_was" = "$(tree_sums "$TI_PREFIX/bin")" || fail "$what changed bin"
  case $swap in
    parent-link | delete-pending) test ! -e "$before_dir/pending" || fail "$what created pending" ;;
    create-parent) expect "$what keeps the new mark" other "$(state .engine-before/pending)" ;;
    *)
      says "$what" "The engine install is still unfinished"
      test -f "$before_dir/pending" || fail "$what removed pending" ;;
  esac
done

# A foreign snapshot blocks engine recovery after the dashboard fails.
# The kept build's other programs still come back (server.md, "The engine snapshot").
snap_setup
rm "$before_dir/pending"
foreign_snapshot "$TI_PREFIX/foreign"
cat >"$work/stub/swap-on-restart" <<'STUB'
#!/bin/bash
if test "$1" = restart; then
  echo restart >>"$TI_PREFIX/restarts"
  if test "$SWAP" = pending-recovery; then
    # The install's restart fails; recovery's restart changes the mark.
    n=$(wc -l <"$TI_PREFIX/restarts")
    if test "$((n))" = 1; then echo "dashboard failed" >&2; exit 1; fi
    echo other >"$TI_PREFIX/releases/.engine-before/pending" || exit 1
  elif test "$SWAP" = pending; then
    echo other >"$TI_PREFIX/releases/.engine-before/pending" || exit 1
  else
    cp "$TI_PREFIX/foreign/"* "$TI_PREFIX/releases/.engine-before/initial/" || exit 1
    echo "swapped before recovery" >&2
    exit 1
  fi
fi
exec "$(dirname "$0")/systemctl" "$@"
STUB
chmod +x "$work/stub/swap-on-restart"
what="snapshot changed before recovery"
TI_SYSTEMCTL=$work/stub/swap-on-restart SWAP=contents refused "$what"
says "$what" "swapped before recovery"
says "$what" "ALERT: the engine snapshot could NOT be put back"
says "$what" "The engine install is still unfinished"
for p in $programs; do
  case $p in ti-engine | operator) continue ;; esac
  expect "$what restores $p" "echo $p v1.0.0" "$(installed "$p")"
done
expect "$what restarts the dashboard once" 1 "$(wc -l <"$TI_PREFIX/restarts" | tr -d ' ')"
# The run that saw the change never names a retry that would adopt it.
if grep -Fq 'ti-release --engine <a good tag>' "$work/out"; then fail "$what names a retry: $(cat "$work/out")"; fi
expect "$what names the original failure and stops for the owner" \
  "ti-release: release v1.2.0 not installed; the previous build (v1.0.0) could NOT be put back; the programs in $TI_PREFIX/bin may be a mix of builds, and $snap/engine-set changed or could not be checked. See the ALERT above. Do not retry: stop for the owner to check $before_dir against the installed engine" \
  "$(tail -1 "$work/out")"

# A mark changed during recovery's own dashboard restart is kept, and the
# final line still names the original failure (server.md, "The engine snapshot").
fresh_server
expect "pending changed during recovery setup" 0 "$(run --engine v1.0.0)"
what="pending changed during recovery"
expect "$what" 1 "$(TI_SYSTEMCTL=$work/stub/swap-on-restart SWAP=pending-recovery run --engine v1.1.0)"
says "$what" "dashboard failed"
expect "$what restarts the dashboard twice" 2 "$(wc -l <"$TI_PREFIX/restarts" | tr -d ' ')"
all_are "$what" v1.0.0
expect "$what keeps the changed mark" other "$(state .engine-before/pending)"
if grep -Fq 'ti-release --engine <a good tag>' "$work/out"; then fail "$what names a retry: $(cat "$work/out")"; fi
expect "$what names the original failure" \
  "ti-release: release v1.1.0 not installed; the previous build (v1.0.0) was not fully put back: recovery is unfinished: $TI_PREFIX/releases/.engine-before/pending changed or could not be checked, so the pending mark was kept; the programs in $TI_PREFIX/bin may not all be the previous build's. See the WARNING or ALERT above" \
  "$(tail -1 "$work/out")"

# A successful swap cannot clear a changed mark, and says what is installed
# (server.md, "The engine snapshot").
fresh_server
what="pending changed during a successful install"
expect "$what" 1 "$(TI_SYSTEMCTL=$work/stub/swap-on-restart SWAP=pending run --engine v1.1.0)"
all_are "$what" v1.1.0
expect "$what records the build" v1.1.0 "$(state current)"
says "$what" "the engine build and its operator were installed"
expect "$what keeps the changed mark" other "$(state .engine-before/pending)"
expect "$what says the build is installed" \
  "ti-release: release v1.1.0 is installed and recorded, but $TI_PREFIX/releases/.engine-before/pending changed or could not be checked, so the pending mark was kept and the engine install counts as unfinished. Stop for the owner to check $TI_PREFIX/releases/.engine-before against the installed engine before any retry" \
  "$(tail -1 "$work/out")"

# A window that will not close is named before the owner line, which stays
# last (docs/manual/server.md, "If a release fails part way").
fresh_server
what="pending changed during a successful install, close fails"
expect "$what" 1 "$(FAKE_MAINT_FAIL=end TI_SYSTEMCTL=$work/stub/swap-on-restart SWAP=pending run --engine v1.1.0)"
says "$what" "ALERT: the maintenance window could not be closed; it ends by itself"
test ! -e "$TI_PREFIX/releases/.lock" || fail "$what left the lock"
expect "$what ends with the owner line" \
  "ti-release: release v1.1.0 is installed and recorded, but $before_dir/pending changed or could not be checked, so the pending mark was kept and the engine install counts as unfinished. ALERT: the maintenance window could not be closed. $owner_check" \
  "$(tail -1 "$work/out")"

fresh_server
expect "pending changed during a successful rollback setup" 0 "$(run --engine v1.0.0)"
expect "pending changed during a successful rollback setup" 0 "$(run --engine v1.1.0)"
what="pending changed during a successful rollback"
expect "$what" 1 "$(TI_SYSTEMCTL=$work/stub/swap-on-restart SWAP=pending run --engine --rollback)"
all_are "$what" v1.0.0
expect "$what records the build" v1.0.0 "$(state current)"
says "$what" "the engine build and its operator were installed"
expect "$what keeps the changed mark" other "$(state .engine-before/pending)"
expect "$what says the build is installed" \
  "ti-release: the rollback to v1.0.0 is installed and recorded, but $TI_PREFIX/releases/.engine-before/pending changed or could not be checked, so the pending mark was kept and the engine install counts as unfinished. Stop for the owner to check $TI_PREFIX/releases/.engine-before against the installed engine before any retry" \
  "$(tail -1 "$work/out")"

fresh_server
expect "pending changed during a successful rollback, close fails setup" 0 "$(run --engine v1.0.0)"
expect "pending changed during a successful rollback, close fails setup" 0 "$(run --engine v1.1.0)"
what="pending changed during a successful rollback, close fails"
expect "$what" 1 "$(FAKE_MAINT_FAIL=end TI_SYSTEMCTL=$work/stub/swap-on-restart SWAP=pending run --engine --rollback)"
says "$what" "ALERT: the maintenance window could not be closed; it ends by itself"
test ! -e "$TI_PREFIX/releases/.lock" || fail "$what left the lock"
expect "$what ends with the owner line" \
  "ti-release: the rollback to v1.0.0 is installed and recorded, but $before_dir/pending changed or could not be checked, so the pending mark was kept and the engine install counts as unfinished. ALERT: the maintenance window could not be closed. $owner_check" \
  "$(tail -1 "$work/out")"

# The failed flush cannot give the old holder permission to remove the
# new holder's mark (docs/manual/server.md, "Installing a build").
fresh_server
what="takeover during a failed engine mark flush"
expect "$what setup" 0 "$(run --engine v1.0.0)"
mkdir "$work/mark-flush"
cat >"$work/mark-flush/sync" <<'STUB'
#!/bin/bash
if test "$1" = --help; then echo 'Usage: sync [FILE]...'; exit 0; fi
if test "$1" = "$TI_PREFIX/releases/.engine-before" && test -f "$1/pending"; then
  if test "${SWAP:-}" = pending; then
    echo other >"$1/pending"
  else
    echo 999999 >"$TI_PREFIX/releases/.lock/pid"
  fi
  exit 1
fi
STUB
chmod +x "$work/mark-flush/sync"
bin_was=$(tree_sums "$TI_PREFIX/bin")
expect "$what" 1 "$(PATH=$work/mark-flush:$PATH run --engine v1.1.0)"
says "$what" "lost the install lock before publishing"
expect "$what leaves bin" "$bin_was" "$(tree_sums "$TI_PREFIX/bin")"
expect "$what keeps the new holder" 999999 "$(state .lock/pid)"
test -f "$before_dir/pending" || fail "$what removed pending"

# A failed flush must also keep a changed mark while we still hold the
# lock. The refusal stops the run there, and a window that will not close
# is named before the owner line, which stays last (docs/manual/server.md,
# "The engine snapshot").
fresh_server
what="pending changed during a failed engine mark flush"
expect "$what setup" 0 "$(run --engine v1.0.0)"
bin_was=$(tree_sums "$TI_PREFIX/bin")
expect "$what" 1 "$(FAKE_MAINT_FAIL=end SWAP=pending PATH=$work/mark-flush:$PATH run --engine v1.1.0)"
expect "$what ends with the owner line" \
  "ti-release: $before_dir/pending changed or could not be checked. Refusing to clear pending. The engine install is still unfinished. ALERT: the maintenance window could not be closed. $owner_check" \
  "$(tail -1 "$work/out")"
says "$what" "ALERT: the maintenance window could not be closed; it ends by itself"
if grep -Fq "could not mark the engine copy" "$work/out"; then fail "$what ran on past the refusal"; fi
test ! -e "$TI_PREFIX/releases/.lock" || fail "$what left the lock"
expect "$what leaves bin" "$bin_was" "$(tree_sums "$TI_PREFIX/bin")"
expect "$what keeps the changed mark" other "$(state .engine-before/pending)"

for damage in operator-deleted operator-changed set-deleted set-short set-malformed set-extra \
  build-deleted build-retagged build-unrecorded build-linked engine-gone-no-operator operator-unlisted engine-unlisted \
  operator-listed-absent extra-program; do
  snap_setup
  case $damage in
    operator-deleted) rm "$snap/operator" ;;
    operator-changed) fake_program "$snap/operator" "echo operator other" ;;
    set-deleted) rm "$snap/engine-set" ;;
    set-short) sed -i.bak '3d' "$snap/engine-set"; rm -f "$snap/engine-set.bak" ;;
    set-malformed) sed -i.bak '1s/ .*/ 1234/' "$snap/engine-set"; rm -f "$snap/engine-set.bak" ;;
    set-extra) echo 'ti-engine absent' >>"$snap/engine-set" ;;
    build-deleted) rm "$snap/BUILD" ;;
    build-retagged) printf 'v1.1.0\n' >"$snap/BUILD" ;;
    build-unrecorded) sed -i.bak '3s/ .*/ absent/' "$snap/engine-set"; rm -f "$snap/engine-set.bak" ;;
    build-linked) mv "$snap/BUILD" "$work/build-target"; ln -s "$work/build-target" "$snap/BUILD" ;;
    engine-gone-no-operator) rm "$snap/ti-engine" "$snap/operator"; : >"$snap/checksums.txt" ;;
    # The record and the list disagree: the record names a kept operator or
    # engine that the list does not.
    operator-unlisted | engine-unlisted)
      if test "$damage" = operator-unlisted; then f=operator; else f=ti-engine; fi
      awk -v f="$f" '$2 != f' "$snap/checksums.txt" >"$work/list" && cat "$work/list" >"$snap/checksums.txt"
      ;;
    # The list names an operator the record calls absent.
    operator-listed-absent) rm "$snap/operator"; sed -i.bak '2s/ .*/ absent/' "$snap/engine-set"; rm -f "$snap/engine-set.bak" ;;
    extra-program)
      cp "$work/rel/v1.1.0/ti-reporter" "$snap/"
      printf '%s  ti-reporter\n' "$(sha "$snap/ti-reporter")" >>"$snap/checksums.txt"
      ;;
  esac
  refused "a retry over a snapshot with $damage"
  case $damage in
    operator-unlisted | operator-listed-absent) says "a retry over a snapshot with $damage" 'its engine-set and checksums.txt disagree about its operator' ;;
    engine-unlisted) says "a retry over a snapshot with $damage" 'holds a ti-engine its checksums.txt does not list' ;;
    extra-program) says "a retry over a snapshot with $damage" 'has a missing or damaged checksums.txt' ;;
  esac
done

fi

if section engine-recovery; then

engine_setup
# A pending snapshot from an older ti-release has no engine-set: recovery
# refuses and names the roll-forward, which clears pending without restoring it.
snap_setup
rm "$snap/engine-set"
refused "a retry over a snapshot with no engine-set"
says "a retry over a snapshot with no engine-set" 'roll forward with sudo ti-release --engine <tag> at the approved fresh run'
expect "the roll-forward over a snapshot with no engine-set" 0 "$(run --engine v1.1.0)"
test ! -e "$TI_PREFIX/releases/.engine-before/pending" || fail 'the roll-forward kept the pending marker'
# The same refusal through --engine --rollback: its install fails at BUILD.
fresh_server
run --engine v1.0.0 >/dev/null
run --engine v1.1.0 >/dev/null
snap=$TI_PREFIX/releases/.engine-before/initial
: >"$TI_PREFIX/releases/.engine-before/pending"
rm "$snap/BUILD"
printf 'v1.1.0\n' >"$work/build-v1.1.0"
WANT_ENGINE=$(sha "$work/rel/v1.0.0/ti-engine") WANT_OPERATOR=$(sha "$work/rel/v1.0.0/operator") WANT_BUILD=$(sha "$work/build-v1.1.0") \
  FAKE_MV_FAIL=$TI_PREFIX/bin/BUILD refused "an --engine --rollback over a snapshot with no BUILD" --engine --rollback
# An installed BUILD that is not a valid identity is kept by digest and put
# back as its exact bytes; --engine is what replaces it.
fresh_server
printf 'not a tag\001' >"$TI_PREFIX/bin/BUILD"
build_before=$(sha "$TI_PREFIX/bin/BUILD")
expect "a failed install over an invalid BUILD" nonzero "$(nonzero "$(run --engine v1.2.0)")"
says "a failed install over an invalid BUILD" 'the engine and BUILD from before this install were put back'
expect "an invalid BUILD put back as it was" "$build_before" "$(sha "$TI_PREFIX/bin/BUILD")"
expect "the engine put back beside an invalid BUILD" 'echo ti-engine hand' "$(installed ti-engine)"
grep -qx "BUILD $build_before" "$TI_PREFIX/releases/.engine-before/initial/engine-set" || fail 'engine-set does not record the invalid BUILD by digest'
# A surviving BUILD must not mask a partly removed snapshot in --status
# (docs/manual/server.md, "If a release fails part way").
for damage in none set-deleted build-retagged engine-deleted operator-unlisted; do
  snap_setup
  rm "$TI_PREFIX/releases/.engine-before/pending"
  case $damage in
    set-deleted) rm "$snap/engine-set" ;;
    build-retagged) printf 'v1.1.0\n' >"$snap/BUILD" ;;
    engine-deleted) rm "$snap/ti-engine" ;;
    operator-unlisted) grep -v operator "$snap/checksums.txt" >"$work/list" && mv "$work/list" "$snap/checksums.txt" ;;
  esac
  expect "status with a snapshot ($damage)" 0 "$(run --status)"
  if test "$damage" = none; then want=hand-build; else want=invalid; fi
  grep -qx "engine before last --engine: $want" "$work/out" || fail "status with a snapshot ($damage) does not say $want: $(cat "$work/out")"
done

# keep_engine builds its new copy in initial.new and swaps it in only when it
# is whole, so a copy that fails leaves the snapshot from before as it was
# (docs/manual/server.md, "If a release fails part way").
# bin_sums: the digests of the engine, its operator and BUILD.
bin_sums() { for f in ti-engine operator BUILD; do echo "$f $(sha "$TI_PREFIX/bin/$f")"; done; }
for path in install rollback; do
  fresh_server
  run --engine v1.0.0 >/dev/null
  if test "$path" = install; then args=(--engine v1.1.0); else run --engine v1.1.0 >/dev/null; args=(--engine --rollback); fi
  snap_sums=$(tree_sums "$before_dir/initial")
  bin_was=$(bin_sums)
  expect "a failed copy ($path)" nonzero "$(nonzero "$(FAKE_CP_FAIL='*/.engine-before/initial*/operator' run "${args[@]}")")"
  says "a failed copy ($path)" 'could not keep a copy of the installed engine; nothing installed'
  expect "a failed copy ($path) keeps the snapshot from before" "$snap_sums" "$(tree_sums "$before_dir/initial")"
  expect "a failed copy ($path) leaves bin" "$bin_was" "$(bin_sums)"
  test ! -e "$before_dir/pending" || fail "a failed copy ($path) left pending"
done
# A leftover initial.new is ignored by --status and removed by the next run.
mkdir -p "$before_dir/initial.new"
printf 'stray\n' >"$before_dir/initial.new/stray"
expect "status beside initial.new" 0 "$(run --status)"
grep -qx 'engine before last --engine: v1.0.0' "$work/out" || fail "status beside initial.new does not name the snapshot: $(cat "$work/out")"
expect "an install over a leftover initial.new" 0 "$(run --engine v1.0.0)"
test ! -e "$before_dir/initial.new" || fail 'an install left initial.new behind'
test ! -e "$before_dir/initial/stray" || fail 'an install kept a stray from initial.new'
expect "the snapshot after a leftover initial.new" "$(sha "$work/rel/v1.1.0/ti-engine")" "$(sha "$before_dir/initial/ti-engine")"
# Fail only the first digest of the staged engine, or truncate the list
# after engine-set is written. Neither snapshot is fit for recovery
# (docs/manual/server.md, "If a release fails part way").
mkdir "$work/digest"
cat >"$work/digest/sha256sum" <<'STUB'
#!/bin/bash
d=$TI_PREFIX/releases/.engine-before/initial.new
if test "$1" = "$d/ti-engine"; then
  if test "$FAULT" = digest && test ! -e "$FAKE_CTL_LOG.digest"; then
    : >"$FAKE_CTL_LOG.digest"
    exit 1
  fi
  if test "$FAULT" = list && test -f "$d/engine-set"; then : >"$d/checksums.txt"; fi
  # Hash the staged engine once, then hide it until BUILD is hashed: a lookup
  # of the staged engine in between then fails.
  if test "$FAULT" = hide && test ! -e "$FAKE_CTL_LOG.hide"; then
    : >"$FAKE_CTL_LOG.hide"
    out=$(PATH=${PATH#*:} sha256sum "$1" 2>/dev/null || PATH=${PATH#*:} shasum -a 256 "$1") || exit 1
    mv "$d/ti-engine" "$d/.hidden-engine" || exit 1
    printf '%s\n' "$out"
    exit 0
  fi
fi
if test "$FAULT" = hide && test "$1" = "$d/BUILD" && test -e "$d/.hidden-engine"; then mv "$d/.hidden-engine" "$d/ti-engine"; fi
PATH=${PATH#*:}
if command -v sha256sum >/dev/null 2>&1; then exec sha256sum "$@"; else exec shasum -a 256 "$@"; fi
STUB
chmod +x "$work/digest/sha256sum"
for fault in digest list removal build-directory; do
  fresh_server
  expect "setup for a failed snapshot $fault" 0 "$(run --engine v1.0.0)"
  snap_sums=$(tree_sums "$before_dir/initial")
  if test "$fault" = build-directory; then
    rm "$TI_PREFIX/bin/BUILD"
    mkdir "$TI_PREFIX/bin/BUILD"
  fi
  bin_was=$(tree_sums "$TI_PREFIX/bin")
  what="a failed snapshot $fault"
  if test "$fault" = removal; then
    expect "$what" 1 "$(FAKE_RM_FAIL=$before_dir/initial run --engine v1.1.0)"
  else
    expect "$what" 1 "$(PATH=$work/digest:$PATH FAULT=$fault run --engine v1.1.0)"
  fi
  says "$what" 'could not keep a copy of the installed engine; nothing installed'
  if test "$fault" = list; then
    says "$what" 'nothing installed. The staged engine snapshot has a missing or damaged checksums.txt'
  elif test "$fault" = build-directory; then
    test -d "$TI_PREFIX/bin/BUILD" || fail "$what removed the BUILD directory"
  fi
  expect "$what keeps the snapshot from before" "$snap_sums" "$(tree_sums "$before_dir/initial")"
  expect "$what leaves bin" "$bin_was" "$(tree_sums "$TI_PREFIX/bin")"
  test ! -e "$before_dir/pending" || fail "$what left pending"
  test ! -e "$before_dir/initial/initial.new" || fail "$what nested the new copy in the old snapshot"
done
# The operator is kept whenever its engine was copied and hashed, never
# decided by a second lookup of the staged engine (docs/manual/server.md,
# "If a release fails part way").
fresh_server
run --engine v1.0.0 >/dev/null
operator_was=$(sha "$TI_PREFIX/bin/operator")
expect "a staged engine lookup that fails" 0 "$(PATH=$work/digest:$PATH FAULT=hide run --engine v1.1.0)"
grep -qx "operator $operator_was" "$before_dir/initial/engine-set" || fail "a failed staged engine lookup dropped the operator: $(cat "$before_dir/initial/engine-set")"
expect "the operator kept after a failed staged engine lookup" "$operator_was" "$(sha "$before_dir/initial/operator")"
# On a retry of an unfinished install the installed engine, operator and
# BUILD are still checked as regular files: a BUILD directory stops the run
# and the pending snapshot and its mark stay as they were (AGENTS.md rule 5).
fresh_server
run --engine v1.0.0 >/dev/null
: >"$before_dir/pending"
snap_sums=$(tree_sums "$before_dir/initial")
rm "$TI_PREFIX/bin/BUILD"
mkdir "$TI_PREFIX/bin/BUILD"
bin_was=$(tree_sums "$TI_PREFIX/bin")
what="a retry beside a BUILD directory"
expect "$what" 1 "$(run --engine v1.1.0)"
says "$what" "$TI_PREFIX/bin/BUILD"
says "$what" "engine install is still unfinished"
test -d "$TI_PREFIX/bin/BUILD" || fail "$what removed the BUILD directory"
expect "$what keeps the pending snapshot" "$snap_sums" "$(tree_sums "$before_dir/initial")"
expect "$what leaves bin" "$bin_was" "$(tree_sums "$TI_PREFIX/bin")"
test -e "$before_dir/pending" || fail "$what removed pending"
# A failure between the removal of the old snapshot and the rename of the new
# one leaves no pending, so nothing trusts either name, and bin unchanged; the
# next run rebuilds the snapshot from bin.
fresh_server
run --engine v1.0.0 >/dev/null
bin_was=$(bin_sums)
expect "a failed snapshot rename" nonzero "$(nonzero "$(FAKE_MV_FAIL=$before_dir/initial run --engine v1.1.0)")"
says "a failed snapshot rename" 'could not keep a copy of the installed engine; nothing installed'
expect "a failed snapshot rename leaves bin" "$bin_was" "$(bin_sums)"
test ! -e "$before_dir/pending" || fail 'a failed snapshot rename left pending'
test ! -e "$before_dir/initial" || fail 'a failed snapshot rename left a snapshot'
expect "status after a failed snapshot rename" 0 "$(run --status)"
grep -qx 'engine before last --engine: invalid' "$work/out" || fail "status after a failed snapshot rename does not say invalid: $(cat "$work/out")"
rm -f "$before_dir/initial.failed-once"
expect "a retry after a failed snapshot rename" 0 "$(run --engine v1.1.0)"
test ! -e "$before_dir/initial.new" || fail 'a retry after a failed snapshot rename left initial.new'
expect "the snapshot rebuilt from bin" "$(sha "$work/rel/v1.0.0/ti-engine")" "$(sha "$before_dir/initial/ti-engine")"

fresh_server
expect "engine install and recovery both fail" nonzero "$(nonzero "$(FAKE_MV_FAIL=$TI_PREFIX/bin/ti-engine FAKE_MV_FAIL_N=2 run --engine v1.0.0)")"
test -f "$TI_PREFIX/releases/.engine-before/pending" || fail 'failed engine recovery loses pending marker'

fresh_server
run v1.0.0 >/dev/null
engine_before=$(sha "$TI_PREFIX/bin/ti-engine")
build_before=$(sha "$TI_PREFIX/bin/BUILD")
expect "same-tag engine save and programs restore fail" nonzero "$(nonzero "$(FAKE_MV_FAIL=$TI_PREFIX/releases/v1.0.0 FAKE_MV_FAIL_N=2 run --engine v1.0.0)")"
expect "same-tag save failure restores engine independently" "$engine_before" "$(sha "$TI_PREFIX/bin/ti-engine")"
expect "same-tag save failure restores BUILD independently" "$build_before" "$(sha "$TI_PREFIX/bin/BUILD")"
grep -q 'engine and BUILD.*put back' "$work/out" || fail 'double save failure lacks engine recovery outcome'
grep -q 'kept build v1.0.0.*NOT put back' "$work/out" || fail 'double save failure lacks programs recovery outcome'
test ! -e "$TI_PREFIX/releases/.engine-before/pending" || fail 'programs recovery failure leaves completed engine recovery pending'
grep -Fq 'sudo ti-release --engine <a good tag>' "$work/out" || fail 'engine restore ALERT lacks engine remedy'
# With no engine to restore, a failed operator rename can leave half of
# the new pair (server.md, "If a release fails part way").
for old_operator in hand missing; do
  fresh_server
  rm "$TI_PREFIX/bin/ti-engine"
  if test "$old_operator" = missing; then rm "$TI_PREFIX/bin/operator"; fi
  what="first engine with $old_operator operator and a failed operator rename"
  expect "$what" 1 "$(FAKE_MV_FAIL=$TI_PREFIX/bin/operator run --engine v1.0.0)"
  expect "$what moved ti-engine" "echo ti-engine v1.0.0" "$(installed ti-engine)"
  test -f "$TI_PREFIX/releases/.engine-before/pending" || fail "$what dropped pending"
  unfinished "$what" previous "the operator may not match the installed engine"
  says "$what" "do not approve a fresh run"
  expect "$what status" 0 "$(run --status)"
  says "$what" "engine install: UNFINISHED"
done
# With no saved engine, the new pair alone cannot vouch for the restored
# BUILD (server.md, "If a release fails part way").
for missing in engine build both; do
  fresh_server
  case $missing in engine) rm "$TI_PREFIX/bin/ti-engine" ;; build) rm "$TI_PREFIX/bin/BUILD" ;; both) rm "$TI_PREFIX/bin/ti-engine" "$TI_PREFIX/bin/BUILD" ;; esac
  expect "failed engine release with missing $missing" nonzero "$(nonzero "$(run --engine v1.2.0)")"
  if test "$missing" != build; then
    grep -q 'there was no engine before this install' "$work/out" || fail 'missing engine recovery lacks explanation'
    what="new pair with missing $missing before recovery"
    for f in ti-engine operator; do expect "$what: $f" "echo $f v1.2.0" "$(installed "$f")"; done
    test -f "$TI_PREFIX/releases/.engine-before/pending" || fail "$what dropped pending"
    unfinished "$what" previous "BUILD does not name the installed engine"
    expect "$what status" 0 "$(run --status)"
    says "$what" "engine install: UNFINISHED"
    says "$what" "operator: WARNING: an --engine install did not finish"
  else
    expect "engine restored without prior BUILD" 'echo ti-engine hand' "$(installed ti-engine)"
  fi
  if test "$missing" != engine; then
    test ! -e "$TI_PREFIX/bin/BUILD" || fail 'recovery invented a prior BUILD'
  else
    expect "prior BUILD restored" hand-build "$(cat "$TI_PREFIX/bin/BUILD")"
  fi
done
fresh_server
rm "$TI_PREFIX/bin/ti-engine"
echo v1.2.0 >"$TI_PREFIX/bin/BUILD"
expect "new pair with a matching BUILD" 1 "$(run --engine v1.2.0)"
says "new pair with a matching BUILD" "there was no engine before this install"
test ! -e "$TI_PREFIX/releases/.engine-before/pending" || fail 'a matching new pair and BUILD stayed pending'

# operator writes the fresh-run approval the engine reads (ADR 0027 §6), so it
# moves only with the engine's build (docs/manual/server.md, "Installing a
# release"). pair DESCRIPTION ENGINE OPERATOR: the installed pair.
pair() {
  expect "$1: the engine" "echo ti-engine $2" "$(installed ti-engine)"
  expect "$1: operator" "echo operator $3" "$(installed operator)"
}
fresh_server
expect "a plain release over another engine build" 0 "$(run v1.0.0)"
pair "a plain release over another engine build" hand hand
expect "a plain release installs the others" "echo journal-query v1.0.0" "$(installed journal-query)"
# Nothing shows which build a hand-installed operator came from.
by_hand="installed by hand beside the engine (hand-build), UNPROVED"
says "a plain release" "operator was held back, not v1.0.0's: $by_hand"
expect "status with operator held back" 0 "$(run --status)"
says "status" "operator: held back, not v1.0.0's: $by_hand"
expect "the same tag again" 0 "$(run v1.0.0)"
says "the same tag again" "already installed"
says "the same tag again" "operator was held back, not v1.0.0's: $by_hand"
pair "the same tag again" hand hand
expect "a second plain release" 0 "$(run v1.1.0)"
pair "a second plain release" hand hand
expect "status once no kept build has the engine" 0 "$(run --status)"
says "status once no kept build has the engine" "operator: WARNING: UNPROVED: no kept build holds this operator with the engine (hand-build)"
expect "a plain rollback" 0 "$(run --rollback)"
pair "a plain rollback" hand hand
says "a plain rollback" "operator: WARNING: UNPROVED"
expect "--engine of the tag already installed" 0 "$(run --engine v1.0.0)"
says "--engine of the tag already installed" "the engine build and its operator were installed"
pair "--engine of the tag already installed" v1.0.0 v1.0.0
expect "status with the pair on the current build" 0 "$(run --status)"
says "status with the pair on the current build" "operator: v1.0.0, in step with the engine"
expect "--engine --rollback" 0 "$(run --engine --rollback)"
pair "--engine --rollback" v1.1.0 v1.1.0
expect "a plain rollback of a moved pair" 0 "$(run --rollback)"
pair "a plain rollback of a moved pair" v1.1.0 v1.1.0
says "a plain rollback of a moved pair" "operator was held back on the engine's build (v1.1.0), not v1.0.0's"
fresh_server
expect "status before any release" 0 "$(run --status)"
says "status before any release" "operator: $by_hand"
fresh_server
run --engine v1.0.0 >/dev/null
expect "--engine --rollback to the hand-installed build" 0 "$(run --engine --rollback)"
expect "status on the hand-installed build put back" 0 "$(run --status)"
says "status on the hand-installed build put back" "operator: $by_hand"

# The release whose engine build is the installed one brings its operator.
same_engine_server() {
  fresh_server
  cp "$work/rel/v1.0.0/ti-engine" "$TI_PREFIX/bin/ti-engine"
  printf 'v1.0.0\n' >"$TI_PREFIX/bin/BUILD"
}
same_engine_server
expect "a plain release of the installed engine build" 0 "$(run v1.0.0)"
pair "a plain release of the installed engine build" v1.0.0 v1.0.0
# The identity and the bytes must both match, or operator stays.
for wrong in missing invalid other bytes; do
  same_engine_server
  case $wrong in
    missing) rm "$TI_PREFIX/bin/BUILD" ;;
    invalid) printf 'v1.0.0\nv1.0.0\n' >"$TI_PREFIX/bin/BUILD" ;;
    other) printf 'v0.0.1\n' >"$TI_PREFIX/bin/BUILD" ;;
    bytes) printf 'x\n' >>"$TI_PREFIX/bin/ti-engine" ;;
  esac
  expect "a plain release with $wrong engine identity" 0 "$(run v1.0.0)"
  expect "operator with $wrong engine identity" "echo operator hand" "$(installed operator)"
  says "a plain release with $wrong engine identity" "UNPROVED"
done
fresh_server
rm "$TI_PREFIX/bin/ti-engine" "$TI_PREFIX/bin/operator" "$TI_PREFIX/bin/BUILD"
expect "a plain release with no engine and no operator" 0 "$(run v1.0.0)"
test ! -e "$TI_PREFIX/bin/operator" || fail "operator was installed with no engine to match"
says "a plain release with no engine and no operator" "no operator is installed"
expect "--engine onto no engine" 0 "$(run --engine v1.0.0)"
all_are "--engine onto no engine" v1.0.0
test "$(readlink "$TI_LINK_DIR/operator")" = "$TI_PREFIX/bin/operator" || fail "operator is not linked after --engine"

# A failed install leaves the pair of the engine that stays.
fresh_server
run v1.0.0 >/dev/null
expect "a failed --engine release" nonzero "$(nonzero "$(run --engine v1.2.0)")"
pair "a failed --engine release" hand hand
expect "a failed plain release" nonzero "$(nonzero "$(run v1.2.0)")"
pair "a failed plain release" hand hand
run --engine v1.1.0 >/dev/null
expect "--engine cut short at operator" nonzero "$(nonzero "$(FAKE_MV_FAIL=$TI_PREFIX/bin/operator run --engine v1.3.0)")"
all_are "--engine cut short at operator" v1.1.0
# Reinstalling the engine also replaces a mismatched operator (ADR 0027 §6).
printf 'x\n' >>"$TI_PREFIX/bin/operator"
expect "--engine of a tag whose operator alone differs" 0 "$(run --engine v1.1.0)"
all_are "--engine of a tag whose operator alone differs" v1.1.0

# An older ti-release moved operator with every release. A kept build with the
# installed engine puts the right one back; without one, it is said.
# stamped PROGRAM TEXT STAMP...: PROGRAM in bin, with each STAMP embedded the
# way the Go linker flag leaves it in a real build.
stamped() {
  local p=$1 text=$2 s body=
  shift 2
  for s in "$@"; do body+="buildinfo.Version=$s"$'\n'; done
  fake_program "$TI_PREFIX/bin/$p" "${body}echo $p $text"
}
older_install() { # TAG: what the older script left: TAG's operator on the hand engine
  fresh_server
  stamped ti-engine hand hand-build
  stamped operator hand hand-build
  run v1.0.0 >/dev/null
  if test "$1" != v1.0.0; then run "$1" >/dev/null; fi
  cp "$work/rel/$1/operator" "$TI_PREFIX/bin/operator"
}
# Fail one inspection even when it emitted the expected value. Only a
# proven mismatch rules out a source (server.md, "Installing by class").
mkdir -p "$work/shim-source"
cat >"$work/shim-source/cat" <<'SHIM'
#!/bin/bash
PATH=${PATH#*:}
if test "$FAIL_SOURCE" = BUILD && test "$1" = "$TI_PREFIX/bin/BUILD" && test ! -e "$FAKE_CTL_LOG.failed"; then
  : >"$FAKE_CTL_LOG.failed"
  exit 1
fi
exec cat "$@"
SHIM
cat >"$work/shim-source/tr" <<'SHIM'
#!/bin/bash
PATH=${PATH#*:}
if test "$FAIL_SOURCE" = stamp && [[ $1 = '\000'* ]] && test ! -e "$FAKE_CTL_LOG.failed"; then
  : >"$FAKE_CTL_LOG.failed"
  exit 1
fi
exec tr "$@"
SHIM
cat >"$work/shim-source/awk" <<'SHIM'
#!/bin/bash
PATH=${PATH#*:}
if [[ $1 = *'== "operator"'* ]] && test "$2" = "$TI_PREFIX/releases/initial/checksums.txt" && test ! -e "$FAKE_CTL_LOG.failed"; then
  if test "$FAIL_SOURCE" = second && test ! -e "$FAKE_CTL_LOG.first"; then
    : >"$FAKE_CTL_LOG.first"
  elif [[ $FAIL_SOURCE = checksum || $FAIL_SOURCE = after-checksum || $FAIL_SOURCE = second ]]; then
    if test "$FAIL_SOURCE" != checksum; then awk "$@" || exit 1; fi
    : >"$FAKE_CTL_LOG.failed"
    exit 2
  fi
fi
exec awk "$@"
SHIM
chmod +x "$work/shim-source/"*
for fault in BUILD stamp checksum; do
  what="same tag after a failed $fault inspection"
  if test "$fault" = BUILD; then
    fresh_server
    expect "$what setup" 0 "$(run --engine v1.0.0)"
  else
    older_install v1.0.0
  fi
  rm -f "$FAKE_CTL_LOG.failed"
  expect "$what" 0 "$(FAIL_SOURCE=$fault PATH=$work/shim-source:$PATH run v1.0.0)"
  test -f "$FAKE_CTL_LOG.failed" || fail "$what missed the inspection"
  says "$what" "fetching v1.0.0"
  if grep -Fq "nothing to do" "$work/out"; then fail "$what skipped the install"; fi
done

# Matching stamps cannot replace a failed byte check (server.md, "Installing a release").
what="status with a failed operator checksum lookup and matching stamps"
stamped operator altered hand-build
rm -f "$FAKE_CTL_LOG.failed"
expect "$what" 0 "$(FAIL_SOURCE=after-checksum PATH=$work/shim-source:$PATH run --status)"
test -f "$FAKE_CTL_LOG.failed" || fail "$what missed the lookup"
says "$what" "operator: WARNING: UNPROVED"

older_install v1.0.0
expect "status with operator out of step" 0 "$(run --status)"
says "status with operator out of step" "operator: WARNING: v1.0.0's, but the engine is hand-build"
expect "the same tag over an operator out of step" 0 "$(run v1.0.0)"
says "the same tag over an operator out of step" "operator: changed"
pair "the same tag over an operator out of step" hand hand
# The previous build still supplies operator even once the pair matches
# (docs/manual/server.md, "Installing by class").
what="same tag with a matching operator from the previous build"
: >"$work/ctl.log"
expect "$what" 0 "$(run v1.0.0)"
says "$what" "fetching v1.0.0"
says "$what" "operator: unchanged"
if grep -Fq "nothing to do" "$work/out"; then fail "$what skipped the install"; fi
grep -q '^restart ti-dashboard' "$work/ctl.log" || fail "$what skipped the dashboard restart"
pair "$what" hand hand
older_install v1.0.0
expect "a plain release over an operator out of step" 0 "$(run v1.1.0)"
pair "a plain release over an operator out of step" hand hand
older_install v1.0.0
expect "a plain rollback over an operator out of step" 0 "$(run --rollback)"
pair "a plain rollback over an operator out of step" hand hand
older_install v1.1.0
expect "a plain release with no operator for the engine" 0 "$(run v1.1.0)"
says "a plain release with no operator for the engine" "WARNING: v1.1.0's, but the engine is hand-build"
run v1.3.0 >/dev/null
run v1.0.0 >/dev/null
expect "status once the build of an operator out of step is pruned" 0 "$(run --status)"
says "status once the build of an operator out of step is pruned" "operator: WARNING: UNPROVED"
# The unfinished --engine install of an older script kept no operator: a kept
# build with the engine gives it back, else the install says it may not match.
older_pending() {
  older_install "$1"
  mkdir -p "$TI_PREFIX/releases/.engine-before/initial"
  cp "$TI_PREFIX/bin/ti-engine" "$TI_PREFIX/bin/BUILD" "$TI_PREFIX/releases/.engine-before/initial/"
  printf '%s  ti-engine\n' "$(sha "$TI_PREFIX/bin/ti-engine")" >"$TI_PREFIX/releases/.engine-before/initial/checksums.txt"
  engine_set "$TI_PREFIX/releases/.engine-before/initial"
  : >"$TI_PREFIX/releases/.engine-before/pending"
}
what="recovery loses the operator source on the second lookup"
older_pending v1.0.0
rm -f "$FAKE_CTL_LOG.first" "$FAKE_CTL_LOG.failed"
expect "$what" 1 "$(FAIL_SOURCE=second PATH=$work/shim-source:$PATH run --engine v1.2.0)"
test -f "$FAKE_CTL_LOG.first" && test -f "$FAKE_CTL_LOG.failed" || fail "$what missed the second lookup"
test -f "$TI_PREFIX/releases/.engine-before/pending" || fail "$what cleared pending"
says "$what" "ALERT: the engine, operator and BUILD could not be put back"

for tag in v1.0.0 v1.1.0; do
  older_pending "$tag"
  expect "a failed retry of an older unfinished install over $tag" nonzero "$(nonzero "$(run --engine v1.2.0)")"
  if test "$tag" = v1.0.0; then
    pair "a failed retry with the engine's build kept" hand hand
  else
    expect "a failed retry restores the engine" "echo ti-engine hand" "$(installed ti-engine)"
    says "a failed retry without the engine's build" "ALERT: no operator was kept"
    unfinished "a failed retry without the engine's build" previous "the operator may not match the engine put back"
    expect "a failed retry leaves the newer operator" "echo operator v1.2.0" "$(installed operator)"
    # The operator may not match, so the engine install stays unfinished.
    test -e "$TI_PREFIX/releases/.engine-before/pending" || fail "a failed retry without the engine's build dropped the engine's mark"
    expect "status after a failed retry without the engine's build" 0 "$(run --status)"
    says "status after a failed retry without the engine's build" "operator: WARNING: an --engine install did not finish"
  fi
done

# An --engine install killed partway says so until --engine completes, and the
# remedy works (docs/manual/server.md, "If a release fails part way").
for at in ti-engine operator BUILD; do
  for remedy in v1.1.0 v1.0.0 v1.3.0; do
    fresh_server
    run --engine v1.0.0 >/dev/null
    expect "--engine killed at $at" 137 "$(FAKE_MV_KILL=$TI_PREFIX/bin/$at run --engine v1.1.0 2>/dev/null)"
    expect "status after a kill at $at" 0 "$(run --status)"
    says "status after a kill at $at" "engine install: UNFINISHED"
    if test "$at" = ti-engine; then mixed="v1.0.0, in step with the engine"; else mixed="WARNING: an --engine install did not finish"; fi
    says "status after a kill at $at" "operator: $mixed"
    rm -r "$TI_PREFIX/releases/.lock"
    expect "the same tag after a kill at $at" 0 "$(run v1.0.0)"
    says "the same tag after a kill at $at" "operator: $mixed"
    expect "--engine $remedy after a kill at $at" 0 "$(run --engine "$remedy")"
    pair "--engine $remedy after a kill at $at" "$remedy" "$remedy"
    expect "BUILD of --engine $remedy after a kill at $at" "$remedy" "$(cat "$TI_PREFIX/bin/BUILD")"
    expect "status once --engine $remedy completes" 0 "$(run --status)"
    says "status once --engine $remedy completes" "operator: $remedy, in step with the engine"
    if grep -q UNFINISHED "$work/out"; then fail "status says UNFINISHED after --engine $remedy completed"; fi
  done
done

# An operator put right by hand is never replaced by the hand-installed copy
# of another build's, and equal build stamps prove the match even once no kept
# build has the engine (docs/manual/server.md, "Installing a release").
for next in v1.0.0 v1.3.0 --rollback; do
  fresh_server
  stamped ti-engine hand hand-build
  stamped operator v1.1.0 v1.1.0
  run v1.0.0 >/dev/null
  says "a plain release over a mismatched hand build" "UNPROVED"
  stamped operator hand hand-build
  expect "$next after the owner put operator right" 0 "$(run "$next")"
  pair "$next after the owner put operator right" hand hand
done
run v1.0.0 >/dev/null
run v1.3.0 >/dev/null
expect "status with equal stamps and no kept build of the engine" 0 "$(run --status)"
says "status with equal stamps and no kept build of the engine" "operator: held back on the engine's build (hand-build), not v1.3.0's"
# Two copies of one stamp count as one (server.md, "Installing a build").
stamped operator hand hand-build
printf 'github.com/richard-whittemore/TrendInvesting/internal/buildinfo.Version=hand-build\000' >>"$TI_PREFIX/bin/operator"
expect "status with repeated identical stamps" 0 "$(run --status)"
says "status with repeated identical stamps" "operator: held back on the engine's build (hand-build), not v1.3.0's"
# Two distinct stamps, a missing or mismatched stamp, or a malformed one
# cannot prove a match (server.md, "Installing a release").
stamped operator hand
printf 'otherbuildinfo.Version=hand-build\n' >>"$TI_PREFIX/bin/operator"
run --status >/dev/null
says "status with a prefixed symbol" "operator: WARNING: UNPROVED"
for earlier in no yes; do
  stamped operator hand
  if test "$earlier" = yes; then printf 'buildinfo.Version=hand-build\n' >>"$TI_PREFIX/bin/operator"; fi
  printf 'buildinfo.Version=hand-build' >>"$TI_PREFIX/bin/operator"
  run --status >/dev/null
  says "status with an unterminated stamp at EOF (earlier stamp: $earlier)" "operator: WARNING: UNPROVED"
done
mkdir "$work/sort-error"
cat >"$work/sort-error/sort" <<'STUB'
#!/bin/bash
if test "$1" != -u; then exec "$REAL_SORT" "$@"; fi
head -n 1
exit 2
STUB
chmod +x "$work/sort-error/sort"
stamped operator hand hand-build v1.1.0
expect "status after sort failed" 0 "$(REAL_SORT=$(command -v sort) PATH="$work/sort-error:$PATH" run --status)"
says "status after sort emitted only the matching stamp and failed" "operator: WARNING: UNPROVED"
for stamps in "" "v1.1.0" "hand-build v1.1.0" "hand-build+x" "hand-build/x"; do
  # shellcheck disable=SC2086  # one argument per stamp
  stamped operator hand $stamps
  run --status >/dev/null
  says "status with operator stamps '$stamps'" "operator: WARNING: UNPROVED"
done
stamped ti-engine hand
stamped operator hand
run --status >/dev/null
says "status with no stamps" "operator: WARNING: UNPROVED"
stamped ti-engine hand v1.1.0
stamped operator hand v1.1.0
run --status >/dev/null
says "status with stamps that are not BUILD's" "operator: WARNING: UNPROVED"

# A hand-installed build without both programs cannot move the pair back.
for lacks in ti-engine operator; do
  fresh_server
  rm "$TI_PREFIX/bin/$lacks"
  run --engine v1.0.0 >/dev/null
  expect "--engine --rollback to a build without $lacks" nonzero "$(nonzero "$(run --engine --rollback)")"
  says "--engine --rollback to a build without $lacks" "does not hold both ti-engine and operator"
  all_are "--engine --rollback to a build without $lacks" v1.0.0
done

fresh_server
expect "no argument is refused" nonzero "$(nonzero "$(run)")"
grep -q "usage: ti-release" "$work/out" || fail "empty arguments lack usage"
for bad in ../x main v1/../../x "v1 0" "" --unverified; do
  expect "tag '$bad' is refused" nonzero "$(nonzero "$(run "$bad")")"
done
expect "nothing downloaded for a bad tag" none "$(state current)"

# Release tags must fit the installed BUILD identity (server manual,
# Installing a build); the boundary is checked before any download.
long_tag=v$(printf '%064d' 0)
make_release "$long_tag"
expect "a 65-character tag is refused" nonzero "$(nonzero "$(run --engine "$long_tag")")"
grep -q 'is not a release tag' "$work/out" || fail 'overlong tag bypassed tag validation'
test ! -s "$work/curl.log" || fail 'overlong tag reached downloads'
all_are "overlong tag leaves bin untouched" hand
expect "overlong tag leaves release state untouched" none "$(state current)"
fresh_server
boundary_tag=v$(printf '%063d' 0)
make_release "$boundary_tag"
expect "a 64-character tag installs" 0 "$(run --engine "$boundary_tag")"
all_are "maximum-length release identity" "$boundary_tag"
fresh_server

# An engine unit mid-restart: refused, nothing installed or restarted.
expect "an engine mid-restart is refused" nonzero "$(nonzero "$(FAKE_ENGINE_BUSY=1 run --engine v1.0.0)")"
grep -qi "mid-restart" "$work/out" || fail "the refusal does not say why: $(cat "$work/out")"
grep -q "ti-engine@boost" "$work/out" || fail "the refusal does not name the unit"
expect "no program installed" "echo ti-dashboard hand" "$(installed ti-dashboard)"
if grep -q '^restart' "$work/ctl.log"; then fail "something was restarted despite the refusal"; fi

# systemd that cannot be asked counts as busy (fail closed).
expect "a failing systemctl list-units is refused" nonzero "$(nonzero "$(FAKE_LIST_FAIL=1 run --engine v1.0.0)")"
expect "nothing installed when systemd cannot be asked" "echo ti-dashboard hand" "$(installed ti-dashboard)"
expect "no release recorded when systemd cannot be asked" none "$(state current)"

# An engine that starts restarting during the download is caught by the check
# just before the swap.
expect "an engine that goes mid-restart during the download is refused" nonzero "$(nonzero "$(FAKE_ENGINE_BUSY_FROM=2 run --engine v1.0.0)")"
grep -qi "mid-restart" "$work/out" || fail "the late refusal does not say why: $(cat "$work/out")"
expect "nothing installed after the late refusal" "echo ti-dashboard hand" "$(installed ti-dashboard)"
not_current "no release recorded after the late refusal" v1.0.0
if grep -q '^restart' "$work/ctl.log"; then fail "something was restarted despite the late refusal"; fi

# A corrupted program: checksum mismatch, bin untouched.
make_release v0.9.0
printf 'tampered\n' >>"$work/rel/v0.9.0/operator"
expect "a checksum mismatch is refused" nonzero "$(nonzero "$(run --engine v0.9.0)")"
grep -q "operator" "$work/out" || fail "the mismatch does not name the program"
expect "bin untouched after a mismatch" "echo operator hand" "$(installed operator)"
not_current "no release recorded after a mismatch" v0.9.0

# A program missing from checksums.txt.
make_release v0.9.1
grep -v journal-query "$work/rel/v0.9.1/checksums.txt" >"$work/c" && mv "$work/c" "$work/rel/v0.9.1/checksums.txt"
expect "an unlisted program is refused" nonzero "$(nonzero "$(run --engine v0.9.1)")"

# A program that is not a Linux program for this machine, with matching
# checksums and attestation: refused the way provision.sh services refuses it.
make_release v0.9.2
fake_program "$work/rel/v0.9.2/ti-engine" "echo ti-engine other-arch" "$other_byte"
reseal v0.9.2
expect "a program for another machine is refused" nonzero "$(nonzero "$(run --engine v0.9.2)")"
grep -q "ti-engine" "$work/out" || fail "the architecture refusal does not name the program: $(cat "$work/out")"
expect "bin untouched after an architecture refusal" "echo ti-engine hand" "$(installed ti-engine)"
make_release v0.9.3
printf '#!/bin/sh\necho not elf\n' >"$work/rel/v0.9.3/operator"
reseal v0.9.3
expect "a program that is not ELF is refused" nonzero "$(nonzero "$(run --engine v0.9.3)")"
expect "bin untouched after a non-ELF refusal" "echo operator hand" "$(installed operator)"
grep -q 'elf_machine()' "$script" || fail "release.sh has no elf_machine check"
expect "release.sh's ELF check is provision.sh's" \
  "$(sed -n '/^elf_machine() {/,/^}/p' "$repo/deploy/provision.sh")" \
  "$(sed -n '/^elf_machine() {/,/^}/p' "$script")"

# An attestation that does not verify.
expect "a failed attestation is refused" nonzero "$(nonzero "$(FAKE_GH_FAIL=1 run --engine v1.0.0)")"
expect "bin untouched after a failed attestation" "echo ti-dashboard hand" "$(installed ti-dashboard)"

# A consistent tamper: a program and its checksum line both replaced. The
# checksums pass; the attestation does not hold its digest.
make_release v0.9.4
fake_program "$work/rel/v0.9.4/operator" "echo operator evil"
awk -v s="$(sha "$work/rel/v0.9.4/operator")" '$2 == "operator" { $1 = s } { print $1 "  " $2 }' "$work/rel/v0.9.4/checksums.txt" >"$work/c" && mv "$work/c" "$work/rel/v0.9.4/checksums.txt"
expect "a consistent tamper is refused" nonzero "$(nonzero "$(run --engine v0.9.4)")"
expect "bin untouched after a consistent tamper" "echo operator hand" "$(installed operator)"

# An older release's programs and bundle served under a newer tag: the
# attestation names the older tag's commit, not this tag's, so it is refused.
make_release v0.9.5
cp "$work/rel/v1.0.0/"* "$work/rel/v0.9.5/"
expect "an older release substituted under a newer tag is refused" nonzero "$(nonzero "$(run --engine v0.9.5)")"
expect "bin untouched after a substitution" "echo ti-engine hand" "$(installed ti-engine)"
not_current "no release recorded after a substitution" v0.9.5

# Without gh: refused, nothing installed, saying how to install it.
expect "without gh the install is refused" nonzero "$(nonzero "$(TI_GH=$work/stub/no-such-gh run --engine v1.0.0)")"
grep -q "gh" "$work/out" || fail "the refusal without gh does not name gh: $(cat "$work/out")"
expect "bin untouched without gh" "echo ti-engine hand" "$(installed ti-engine)"
not_current "no release recorded without gh" v1.0.0

fi

if section verification; then

# The release shell and both removal commands must ignore stops while
# dropping the lock (docs/manual/server.md, "Installing a build"). Bash
# cannot set a trap for a signal already ignored on entry.
if ignored=$(/bin/bash -c '
  for sig in HUP INT TERM; do
    trap : "$sig" || exit 1
    [[ $(trap -p "$sig") == *:* ]] || { echo "$sig"; exit 2; }
  done
'); then
  fresh_server
  expect "rollback interrupted at lock pid removal" 1 "$(FAKE_LOCK_STOP=1 run --rollback)"
  says "interrupted rollback" "no previous build to roll back to"
  for sig in HUP INT TERM; do
    says "release shell at pid removal" "sent $sig during lock removal"
    # POSIX mode prints the name without SIG.
    grep -Eq "^trap -- '' (SIG)?$sig\$" "$work/out" \
      || fail "release shell between lock removals does not ignore $sig: $(cat "$work/out")"
  done
  test ! -e "$TI_PREFIX/releases/.lock" || fail "stops at pid removal left the release lock behind"

  mkdir "$work/stop-cleanup"
  cat >"$work/stop-cleanup/rm" <<'STUB'
#!/bin/bash
cmd=${0##*/}
target=$TI_PREFIX/releases/.lock
if test "$cmd" = rm; then target=$target/pid; fi
if test "${*: -1}" = "$target"; then
  # Bash 3.2 can print nothing for an inherited ignore. Try the same
  # harmless trap as the entry probe and check that it did not take.
  for sig in HUP INT TERM; do
    trap : "$sig" || exit 1
    disposition=$(trap -p "$sig") || exit 1
    if [[ $disposition != *:* ]]; then echo "$cmd inherited $sig ignored" >&2; fi
  done
fi
exec "/bin/$cmd" "$@"
STUB
  chmod +x "$work/stop-cleanup/rm"
  ln "$work/stop-cleanup/rm" "$work/stop-cleanup/rmdir"
  fresh_server
  expect "rollback without a previous release" 1 "$(PATH=$work/stop-cleanup:$PATH run --rollback)"
  for cmd in rm rmdir; do
    for sig in HUP INT TERM; do
      says "lock removal" "$cmd inherited $sig ignored"
    done
  done
  test ! -e "$TI_PREFIX/releases/.lock" || fail "lock removal left the release lock behind"
elif test "$?" -eq 2; then
  echo "SKIP: release shell and removal command stop checks ($ignored ignored on entry; the section will exit 1)" >&2
  skipped=$((skipped + 2))
else
  fail "could not probe the release shell's entry signal dispositions"
fi

# Losing the shared lock must leave the new owner's pid in place, both
# before and after the .replaced check (server.md, Installing a build).
mkdir "$work/takeover"
cat >"$work/takeover/cat" <<'STUB'
#!/bin/bash
lock=$TI_PREFIX/releases/.lock
if test "${1:-}" = "$TI_PREFIX/releases/$TAKEOVER_AT" && test -f "$lock/pid"; then
  echo 999999 >"$lock/pid"
fi
exec /bin/cat "$@"
STUB
cat >"$work/takeover/rm" <<'STUB'
#!/bin/bash
if test "$TAKEOVER_AT" = cleanup && test "${*: -1}" = "$TI_PREFIX/releases/.staging"; then
  echo 999999 >"$TI_PREFIX/releases/.lock/pid"
  cp -R "$TI_PREFIX/bin" "$TI_PREFIX/releases/.replaced"
fi
exec /bin/rm "$@"
STUB
# The release records are read through python3, so take over there too.
cat >"$work/takeover/python3" <<STUB
#!/bin/bash
lock=\$TI_PREFIX/releases/.lock
for arg in "\$@"; do
  if test "\$arg" = "\$TI_PREFIX/releases/\$TAKEOVER_AT" && test -f "\$lock/pid"; then
    echo 999999 >"\$lock/pid"
  fi
done
exec "$(command -v python3)" "\$@"
STUB
chmod +x "$work/takeover/cat" "$work/takeover/rm" "$work/takeover/python3"
for takeover in .replaced/TAG current cleanup; do
  fresh_server
  if test "$takeover" = .replaced/TAG; then mkdir -p "$TI_PREFIX/releases/.replaced"; fi
  expect "rollback without a previous release" nonzero "$(nonzero "$(PATH=$work/takeover:$PATH TAKEOVER_AT=$takeover run --rollback)")"
  grep -qx 999999 "$TI_PREFIX/releases/.lock/pid" || fail "release cleanup removed another installer's lock at $takeover"
  if test "$takeover" = cleanup; then
    diff -qr "$TI_PREFIX/bin" "$TI_PREFIX/releases/.replaced" || fail "release cleanup lost the new owner's saved build"
  fi
done

# A takeover while a release is paused: the runbook removes the pid folder, a
# second installer is refused by the kernel lock the paused run still holds,
# and another holder's pid is recorded. The paused command then returns, and
# the run changes nothing more in bin or the release state, leaving every
# marker as it is (server.md, Installing a build). TAKEOVER_AT names the pause:
# the flush of the staged or renamed engine snapshot, removal of the old
# snapshot, the staging of a
# program or BUILD (just before its rename), the wait for a
# maintenance window (before any release record is written), or the
# dashboard's first settle check (after the last rename, before the release
# state is written); PAUSE_FAIL=1 then fails that check, as a dashboard that
# did not stay up does. The tree is listed, inode and checksum, at the takeover
# and again at the end.
mkdir "$work/paused"
cat >"$work/paused/takeover" <<STUB
#!/bin/bash
/bin/rm -r "\$TI_PREFIX/releases/.lock"
if TAKEOVER_AT= "$script" --auto-only v1.0.0 >"$work/paused-second" 2>&1; then echo ran >"$work/paused-ran"; fi
/bin/mkdir "\$TI_PREFIX/releases/.lock"
echo 999999 >"\$TI_PREFIX/releases/.lock/pid"
"$work/paused/tree" >"$work/paused-tree"
STUB
cat >"$work/paused/tree" <<'STUB'
#!/bin/bash
find "$TI_PREFIX/bin" "$TI_PREFIX/releases" -print0 | xargs -0 ls -di | sort
find "$TI_PREFIX/bin" "$TI_PREFIX/releases" -type f -print0 | xargs -0 cksum | sort
STUB
cat >"$work/paused/install" <<STUB
#!/bin/bash
"$(command -v install)" "\$@" || exit
if test -n "\${TAKEOVER_AT:-}" && test "\${*: -1}" = "\$TI_PREFIX/bin/\$TAKEOVER_AT"; then "$work/paused/takeover"; fi
STUB
cat >"$work/paused/sleep" <<STUB
#!/bin/bash
if test "\${TAKEOVER_AT:-}" = window; then
  test -e "$work/paused-tree" || "$work/paused/takeover"
  exit 0
fi
if test "\${TAKEOVER_AT:-}" = settle && test ! -e "$work/paused-tree"; then
  "$work/paused/takeover"
  if test "\${PAUSE_FAIL:-0}" = 1; then exit 1; fi
fi
exec "$real_sleep" "\$@"
STUB
# TAKEOVER_AT=last-program pauses just after the last program's rename (an
# --engine release installs them all, in ti-release's order), before BUILD's.
last_program=${programs% }
last_program=${last_program##* }
cat >"$work/paused/mv" <<STUB
#!/bin/bash
"$work/path/mv" "\$@" || exit
if test "\${TAKEOVER_AT:-}" = last-program && test "\${*: -1}" = "\$TI_PREFIX/bin/$last_program"; then "$work/paused/takeover"; fi
STUB
cat >"$work/paused/sync" <<STUB
#!/bin/bash
if test "\${1:-}" = --help; then echo 'Usage: sync [FILE]...'; exit 0; fi
if test "\${*: -1}" = "\$TI_PREFIX/releases/\${TAKEOVER_AT:-}"; then "$work/paused/takeover"; fi
STUB
chmod +x "$work/paused/takeover" "$work/paused/tree" "$work/paused/install" "$work/paused/sleep" "$work/paused/mv" "$work/paused/sync"
# paused_release DESCRIPTION NAME ARGS...: a takeover at the pause named by
# TAKEOVER_AT changed nothing after it, and the run said NAME is unchanged.
paused_release() {
  local what=$1 name=$2
  shift 2
  rm -f "$work/paused-ran" "$work/paused-tree"
  expect "$what" nonzero "$(nonzero "$(PATH=$work/paused:$PATH run "$@")")"
  test -e "$work/paused-tree" || fail "$what: the pause was never reached: $(cat "$work/out")"
  test ! -e "$work/paused-ran" || fail "$what: a second release ran while the paused one held the kernel lock: $(cat "$work/paused-second")"
  grep -Fq "$TI_PREFIX/releases/.install.flock" "$work/paused-second" || fail "$what: the second release did not name the kernel lock: $(cat "$work/paused-second")"
  if test -n "$name"; then says "$what" "lost the install lock before publishing $name; $name unchanged"; else says "$what" "lost the install lock before publishing"; fi
  says "$what" "nothing further was changed"
  if test "${PAUSE_FAIL:-0}" != 1 && grep -Fq 'putting' "$work/out"; then fail "$what: the run went on to put a build back: $(cat "$work/out")"; fi
  "$work/paused/tree" >"$work/paused-after"
  diff "$work/paused-tree" "$work/paused-after" >"$work/paused-diff" || fail "$what: the run changed the tree after the takeover: $(cat "$work/paused-diff")"
  grep -qx 999999 "$TI_PREFIX/releases/.lock/pid" || fail "$what: the paused release disturbed the new holder's lock"
}
for pause in .engine-before/initial.new snapshot-removed .engine-before; do
  fresh_server
  expect "setup for takeover at $pause" 0 "$(run --engine v1.0.0)"
  before_dir=$TI_PREFIX/releases/.engine-before
  snap_sums=$(tree_sums "$before_dir/initial")
  bin_was=$(tree_sums "$TI_PREFIX/bin")
  # A takeover at .engine-before lands at the flush after the swap, so the next
  # step the run refuses is the mark (server.md, Installing a build).
  published=releases/.engine-before
  if test "$pause" = .engine-before; then published=releases/.engine-before/pending; fi
  TAKEOVER_AT=$pause paused_release "lost the lock at $pause" "$published" --engine v1.1.0
  if test "$pause" = .engine-before/initial.new; then
    expect "takeover before the swap keeps the old snapshot" "$snap_sums" "$(tree_sums "$before_dir/initial")"
  elif test "$pause" = snapshot-removed; then
    test -f "$before_dir/initial.new/engine-set" || fail "takeover after removal lost the staged snapshot"
    test ! -e "$before_dir/initial" || fail "takeover after removal published the staged snapshot"
  fi
  expect "takeover at $pause leaves bin" "$bin_was" "$(tree_sums "$TI_PREFIX/bin")"
  test ! -e "$before_dir/pending" || fail "takeover at $pause left pending"
done
fresh_server
TAKEOVER_AT=.ti-reporter.new paused_release "a release that lost the lock before a program" ti-reporter --auto-only v1.0.0
all_are "a release that lost the lock before a program" hand
fresh_server
TAKEOVER_AT=last-program paused_release "an engine release that lost the lock before BUILD" BUILD --engine v1.0.0
expect "an engine release that lost the lock before BUILD: BUILD" hand-build "$(cat "$TI_PREFIX/bin/BUILD")"
fresh_server
FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=30 TI_RELEASE_SLEEP=$work/paused/sleep TAKEOVER_AT=window paused_release "a release that lost the lock waiting for a window" releases/installing --auto-only v1.0.0
all_are "a release that lost the lock waiting for a window" hand
fresh_server
FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=30 TI_RELEASE_SLEEP=$work/paused/sleep TAKEOVER_AT=window paused_release "an engine release that lost the lock waiting for a window" releases/.engine-before --engine v1.0.0
all_are "an engine release that lost the lock waiting for a window" hand
fresh_server
TAKEOVER_AT=settle paused_release "a release that lost the lock before its records" "" --auto-only v1.0.0
fresh_server
rm "$TI_PREFIX/bin/BUILD"
TAKEOVER_AT=settle PAUSE_FAIL=1 paused_release "a failed engine release with no BUILD that lost the lock" "" --engine v1.0.0
test -e "$TI_PREFIX/bin/BUILD" || fail 'a failed engine release that lost the lock removed BUILD'

# A lock file that is not a regular file is refused before it is opened, so a
# FIFO cannot block the run; the reader held here keeps a wrong open from
# blocking this test. A flock failure other than contention is reported as
# such (server.md, Installing a build).
fresh_server
mkdir -p "$TI_PREFIX/releases"
mkfifo "$TI_PREFIX/releases/.install.flock"
python3 -c 'import os, subprocess, sys
fd = os.open(sys.argv[1], os.O_RDONLY | os.O_NONBLOCK)
code = subprocess.run(sys.argv[3:], stdout=open(sys.argv[2], "w"), stderr=subprocess.STDOUT).returncode
os.close(fd)
sys.exit(code)' "$TI_PREFIX/releases/.install.flock" "$work/out" "$script" --auto-only v1.0.0 && fail 'a release ran with a FIFO for its lock file'
says "a FIFO lock file" "$TI_PREFIX/releases/.install.flock exists but is not a regular file"
fresh_server
mkdir -p "$work/flock-error"
printf '#!/bin/sh\nexit 71\n' >"$work/flock-error/flock"
chmod +x "$work/flock-error/flock"
expect "a release whose flock failed" nonzero "$(nonzero "$(PATH=$work/flock-error:$PATH run --auto-only v1.0.0)")"
says "a release whose flock failed" "cannot take the kernel lock on $TI_PREFIX/releases/.install.flock (flock exit 71); nothing installed"
if grep -Fq 'another installer holds' "$work/out"; then fail "a flock error was reported as another installer: $(cat "$work/out")"; fi
all_are "a release whose flock failed" hand

# TERM while completing the same tag must leave the only saved build intact
# (server.md, If a release fails part way).
fresh_server
expect "save an auto-only release" 0 "$(run --auto-only v1.0.0)"
cp "$TI_PREFIX/releases/v1.0.0/.tags" "$work/auto-tags"
expect "TERM between saved build renames" 143 "$(FAKE_MV_KILL=$TI_PREFIX/releases/v1.0.0 FAKE_MV_SIGNAL=TERM run v1.0.0 2>/dev/null)"
cmp -s "$work/auto-tags" "$TI_PREFIX/releases/.replaced/.tags" || fail "TERM lost the saved auto-only build"
test ! -e "$TI_PREFIX/releases/.lock" || fail "TERM skipped release cleanup"

# The shadow-replay result blocks the engine and nothing else
# (docs/manual/shadow-replay.md, "In the release and nightly on main"): --engine
# installs only when the release's result is there, matches its checksum, is
# attested for this tag's commit and ends in the line PASS. Without --engine it
# is kept, never judged, so whatever is wrong with it, the other programs
# install; --engine --rollback makes the same check on the previous build.
fresh_server
make_release v0.8.0
expect "a PASS result installs the engine" 0 "$(run --engine v0.8.0)"
all_are "a PASS result" v0.8.0
grep -qx 'verify shadow-replay.txt' "$work/gh.log.verified" || fail "the result's attestation was not checked"
# result_kept TAG: the server's kept build holds TAG's result files as released.
result_kept() {
  local f
  for f in shadow-replay.txt shadow-replay.sha256; do
    cmp -s "$work/rel/$1/$f" "$TI_PREFIX/releases/$1/$f" || fail "$1: $f was not kept as released"
  done
}
# A repeat with the engine's own operator still installs. A failed
# comparison cannot rule that source out (server.md, Installing by class).
what="same tag with a failed engine comparison"
mkdir -p "$work/shim-cmp"
cat >"$work/shim-cmp/cmp" <<'SHIM'
#!/bin/bash
if test "${2:-}" = "$TI_PREFIX/bin/ti-engine" && test "${3:-}" = "$TI_PREFIX/releases/v0.8.0/ti-engine" && test ! -e "$FAKE_CTL_LOG.cmp"; then
  : >"$FAKE_CTL_LOG.cmp"
  exit 2
fi
PATH=${PATH#*:}
exec cmp "$@"
SHIM
chmod +x "$work/shim-cmp/cmp"
cp "$work/rel/v1.0.0/operator" "$TI_PREFIX/bin/operator"
expect "$what" 0 "$(PATH=$work/shim-cmp:$PATH run v0.8.0)"
test -f "$work/ctl.log.cmp" || fail "$what missed the comparison"
says "$what" "fetching v0.8.0"
says "$what" "operator: changed"
all_are "$what" v0.8.0

# A partial download must not cost the current build its kept result
# (docs/manual/server.md, "Installing a release").
what="--auto-only repeat with an operator source and a failed replay download"
mv "$work/rel/v0.8.0/shadow-replay.sha256" "$work/replay-sum"
: >"$work/ctl.log"
expect "$what" 0 "$(run --auto-only v0.8.0)"
mv "$work/replay-sum" "$work/rel/v0.8.0/shadow-replay.sha256"
says "$what" "fetching v0.8.0"
says "$what" "operator: unchanged"
if grep -Fq "nothing to do" "$work/out"; then fail "$what skipped the install"; fi
grep -q '^restart ti-dashboard' "$work/ctl.log" || fail "$what skipped the dashboard restart"
result_kept v0.8.0
# refused_rollback WHAT REASON: --engine --rollback refuses for REASON with no
# program, recorded build, window or service changed.
refused_rollback() {
  local before after
  before=$(for p in $programs BUILD; do sha "$TI_PREFIX/bin/$p"; done; state current; state previous)
  : >"$work/ctl.log"
  expect "--engine --rollback to $1 is refused" nonzero "$(nonzero "$(run --engine --rollback)")"
  grep -q "$2" "$work/out" || fail "the rollback refusal for $1 does not say '$2': $(cat "$work/out")"
  grep -q 'nothing changed' "$work/out" || fail "the rollback refusal for $1 does not say nothing changed"
  after=$(for p in $programs BUILD; do sha "$TI_PREFIX/bin/$p"; done; state current; state previous)
  expect "the refused rollback to $1 changes nothing" "$before" "$after"
  if grep -qE '^(restart|MAINT start)' "$work/ctl.log"; then fail "the refused rollback to $1 opened a window or restarted a service"; fi
}
# result_blocks_engine WHAT TAG REASON: --engine refuses TAG for REASON with
# nothing changed, the same tag installs without --engine and keeps its result
# files, and once it is the previous build --engine --rollback refuses it for
# REASON while a plain --rollback works.
result_blocks_engine() {
  fresh_server
  expect "--engine with $1 is refused" nonzero "$(nonzero "$(run --engine "$2")")"
  grep -q "$3" "$work/out" || fail "the refusal for $1 does not say '$3': $(cat "$work/out")"
  grep -q 'nothing installed' "$work/out" || fail "the refusal for $1 does not say nothing was installed"
  all_are "bin after $1" hand
  expect "no release recorded after $1" none "$(state current)"
  if grep -qE '^(restart|MAINT start)' "$work/ctl.log"; then fail "$1 opened a window or restarted a service"; fi
  expect "without --engine, $1 does not block the other programs" 0 "$(run "$2")"
  expect "without --engine, $1: the dashboard" "echo ti-dashboard $2" "$(installed ti-dashboard)"
  expect "without --engine, $1: the engine" "echo ti-engine hand" "$(installed ti-engine)"
  if test -f "$work/rel/$2/shadow-replay.txt" && test -f "$work/rel/$2/shadow-replay.sha256"; then
    result_kept "$2"
    if grep -q 'shadow-replay' "$work/out"; then fail "without --engine, $1 is mentioned: $(cat "$work/out")"; fi
  else
    grep -q 'no shadow-replay result' "$work/out" || fail "without --engine, $1 is not mentioned: $(cat "$work/out")"
    if ls "$TI_PREFIX/releases/$2"/shadow-replay.* >/dev/null 2>&1; then fail "without --engine, half of $1 was kept"; fi
  fi
  expect "a release after $1" 0 "$(run v1.0.0)"
  refused_rollback "$1" "$3"
  expect "a plain rollback to $1" 0 "$(run --rollback)"
  expect "a plain rollback to $1: the dashboard" "echo ti-dashboard $2" "$(installed ti-dashboard)"
  expect "a plain rollback to $1: the engine" "echo ti-engine hand" "$(installed ti-engine)"
}
make_release v0.8.1
set_result v0.8.1 'FAIL\n'
result_blocks_engine 'a FAIL result' v0.8.1 'does not end in PASS'
# Only the exact last line PASS passes.
n=0
for last in '' 'PASS' 'PASS\n\n' 'PASS\nFAIL\n' 'PASS \n' ' PASS\n' 'pass\n' 'PASS: every decision matched\n' 'PASS\r\n' 'PA\000SS\n'; do
  n=$((n + 1))
  make_release "v0.8.2-$n"
  set_result "v0.8.2-$n" "$last"
  result_blocks_engine "a malformed verdict '$last'" "v0.8.2-$n" 'does not end in PASS'
done
make_release v0.8.2-empty
: >"$work/rel/v0.8.2-empty/shadow-replay.txt"
printf '%s  shadow-replay.txt\n' "$(sha "$work/rel/v0.8.2-empty/shadow-replay.txt")" >"$work/rel/v0.8.2-empty/shadow-replay.sha256"
reseal v0.8.2-empty
result_blocks_engine 'an empty result' v0.8.2-empty 'does not end in PASS'
# A release made before the result existed, or with either file missing.
make_release v0.8.3
rm "$work/rel/v0.8.3/shadow-replay.txt" "$work/rel/v0.8.3/shadow-replay.sha256"
result_blocks_engine 'no result' v0.8.3 'shadow-replay result'
make_release v0.8.4
rm "$work/rel/v0.8.4/shadow-replay.sha256"
result_blocks_engine 'no result checksum' v0.8.4 'shadow-replay result'
# A FAIL edited to PASS: with its old checksum, then with a new one.
make_release v0.8.5
set_result v0.8.5 'FAIL\n'
printf 'report of v0.8.5\nPASS\n' >"$work/rel/v0.8.5/shadow-replay.txt"
result_blocks_engine 'a result that does not match its checksum' v0.8.5 'does not match its checksum'
printf '%s  shadow-replay.txt\n' "$(sha "$work/rel/v0.8.5/shadow-replay.txt")" >"$work/rel/v0.8.5/shadow-replay.sha256"
result_blocks_engine 'an edited result that is not attested' v0.8.5 'shadow-replay.txt failed its build attestation'
# The checksum file must hold the one line, for this file.
for sums in '' 'not a checksum\n' 'SHA  ti-engine\n' 'SHA  shadow-replay.txt\nSHA  shadow-replay.txt\n'; do
  make_release v0.8.6
  # shellcheck disable=SC2059  # the escapes in the case are read
  printf "${sums//SHA/$(sha "$work/rel/v0.8.6/shadow-replay.txt")}" >"$work/rel/v0.8.6/shadow-replay.sha256"
  result_blocks_engine "the result checksum file '$sums'" v0.8.6 'does not match its checksum'
done
# Another release's PASS, with its own checksum: attested for that release's
# commit, not for this tag's.
make_release v0.8.7
set_result v0.8.7 'FAIL\n'
cp "$work/rel/v0.8.0/shadow-replay.txt" "$work/rel/v0.8.0/shadow-replay.sha256" "$work/rel/v0.8.7/"
result_blocks_engine "another commit's attested PASS" v0.8.7 'shadow-replay.txt failed its build attestation'
# A rollback to a build whose kept result is a PASS that verifies installs its
# engine. What the check needs missing or failing is a refusal, and so is a
# result changed or removed on the server.
fresh_server
expect "a PASS release installs without --engine" 0 "$(run v0.8.0)"
result_kept v0.8.0
expect "a release after the PASS one" 0 "$(run v1.0.0)"
TI_GH=$work/stub/no-such-gh refused_rollback 'a PASS build without gh' 'gh is not installed'
FAKE_GH_FAIL=1 refused_rollback 'a PASS build whose attestation fails' 'shadow-replay.txt failed its build attestation'
TI_RELEASE_API=file://$work/no-api refused_rollback 'a PASS build whose commit cannot be read' 'could not read the commit v0.8.0 names'
kept=$TI_PREFIX/releases/v0.8.0
cp "$kept/shadow-replay.txt" "$work/kept-result"
echo PASS >>"$kept/shadow-replay.txt"
refused_rollback 'a build whose kept result was edited' 'does not match its checksum'
rm "$kept/shadow-replay.txt"
refused_rollback 'a build whose kept result is gone' 'no shadow-replay result'
cp "$work/kept-result" "$kept/shadow-replay.txt"
: >"$work/gh.log.verified"
expect "--engine --rollback to a verified PASS" 0 "$(run --engine --rollback)"
all_are "--engine --rollback to a verified PASS" v0.8.0
grep -qx 'verify shadow-replay.txt' "$work/gh.log.verified" || fail "the rollback did not check the result's attestation"
# The hand-installed build was never a release, so it has no result to check.
fresh_server
expect "a first release over the hand-installed build" 0 "$(run --engine v0.8.0)"
expect "--engine --rollback to the hand-installed build" 0 "$(TI_GH=$work/stub/no-such-gh TI_RELEASE_API=file://$work/no-api run --engine --rollback)"
all_are "--engine --rollback to the hand-installed build" hand
fresh_server

# A tag moved to a commit that is not on main (the workflow at that commit is
# the attacker's, so only the server can check): refused unless the API says
# the commit is identical to or behind main, and on any answer it cannot read.
make_release v0.9.6
for st in ahead diverged; do
  set_compare v0.9.6 "{\"status\":\"$st\"}"
  expect "a tag whose commit is $st of main is refused" nonzero "$(nonzero "$(run --engine v0.9.6)")"
  grep -q "main" "$work/out" || fail "the $st refusal does not say main: $(cat "$work/out")"
  expect "bin untouched when the commit is $st of main" "echo ti-engine hand" "$(installed ti-engine)"
  not_current "no release recorded when the commit is $st of main" v0.9.6
done
set_compare v0.9.6 '{"status":"identical"}'
expect "a tag at main's head installs" 0 "$(run --engine v0.9.6)"
fresh_server
for body in 'not json' '[]' '{}' '{"status":["behind"]}' '{"status":"behindish"}' ''; do
  set_compare v0.9.6 "$body"
  expect "a compare answer '$body' is refused" nonzero "$(nonzero "$(run --engine v0.9.6)")"
  expect "bin untouched after the compare answer '$body'" "echo ti-engine hand" "$(installed ti-engine)"
done
# The branch lookup is checked as strictly: a tag object, a short or non-hex
# sha, missing fields and a non-JSON answer are all refused as unreadable.
good_main=$(cat "$work/api/repos/$slug/git/ref/heads/main")
set_compare v0.9.6 '{"status":"identical"}'
for body in 'not json' '{}' '[]' '' '{"object":{"sha":"'"$main_sha"'","type":"tag"}}' '{"object":{"sha":"abc123","type":"commit"}}' '{"object":{"sha":"'"$main_sha"'0","type":"commit"}}' '{"object":{"sha":"'"${main_sha:0:39}"'","type":"commit"}}' '{"object":{"sha":"'"$(echo "$main_sha" | tr a-f A-F)"'","type":"commit"}}' '{"object":{"type":"commit"}}' '{"object":{"sha":"'"$main_sha"'"}}' '{"object":"x"}'; do
  printf '%s\n' "$body" >"$work/api/repos/$slug/git/ref/heads/main"
  expect "a main lookup answer '$body' is refused" nonzero "$(nonzero "$(run --engine v0.9.6)")"
  grep -q "whether .* is on main.*try again later" "$work/out" || fail "the main lookup answer '$body' does not say to try again later: $(cat "$work/out")"
  expect "bin untouched after the main lookup answer '$body'" "echo ti-engine hand" "$(installed ti-engine)"
done
printf '%s\n' "$good_main" >"$work/api/repos/$slug/git/ref/heads/main"
rm -f "$work/api/repos/$slug/compare/$main_sha...$(str_sha commit-v0.9.6)"
expect "no compare answer is refused" nonzero "$(nonzero "$(run --engine v0.9.6)")"
not_current "no release recorded without a compare answer" v0.9.6

# A tag named main must not stand in for the branch: the comparison is made
# against the branch's own commit, so a tag called main that makes the bare
# name compare as behind does not let an off-main commit through.
make_release v0.9.8
set_compare v0.9.8 '{"status":"diverged"}'
printf '{"status":"behind"}\n' >"$work/api/repos/$slug/compare/main...$(str_sha commit-v0.9.8)"
fresh_server
expect "a tag called main does not vouch for an off-main commit" nonzero "$(nonzero "$(run --engine v0.9.8)")"
expect "bin untouched under a shadowing main tag" "echo ti-engine hand" "$(installed ti-engine)"
rm -f "$work/api/repos/$slug/compare/main...$(str_sha commit-v0.9.8)"

# A rate-limited or unreachable API is told apart from a commit that is not on
# main: the first says to try again later, the second says what the status is.
make_release v0.9.9
set_compare v0.9.9 '{"status":"diverged"}'
fresh_server
expect "a commit off main is refused" nonzero "$(nonzero "$(run --engine v0.9.9)")"
grep -q "not on main" "$work/out" || fail "the off-main refusal does not say so: $(cat "$work/out")"
if grep -qi "try again" "$work/out"; then fail "the off-main refusal suggests retrying: $(cat "$work/out")"; fi
rm -f "$work/api/repos/$slug/compare/$main_sha...$(str_sha commit-v0.9.9)"
expect "an unreadable compare answer is refused" nonzero "$(nonzero "$(run --engine v0.9.9)")"
grep -qi "try again later" "$work/out" || fail "the unreachable-API refusal has no retry hint: $(cat "$work/out")"
if grep -q "not on main" "$work/out"; then fail "the unreachable-API refusal claims the commit is off main: $(cat "$work/out")"; fi
set_compare v0.9.9 '{"status":"behind"}'

# A malformed tag answer never reaches gh as a source digest.
api=$work/api/repos/$slug/git
make_release v0.9.7
for body in '[]' 'not json' '{"object":{"type":"commit","sha":"../../x"}}' '{"object":{"type":"commit","sha":"abc123"}}' \
  "{\"object\":{\"type\":\"tag\",\"sha\":\"$(str_sha tagself)\"}}"; do
  printf '%s\n' "$body" >"$api/ref/tags/v0.9.7"
  printf '%s\n' "$body" >"$api/tags/$(str_sha tagself)"
  : >"$work/gh.log"
  expect "a malformed tag answer '$body' is refused" nonzero "$(nonzero "$(run --engine v0.9.7)")"
  expect "gh not called for the tag answer '$body'" 0 "$(wc -l <"$work/gh.log" | tr -d ' ')"
  expect "bin untouched after the tag answer '$body'" "echo ti-engine hand" "$(installed ti-engine)"
  not_current "no release recorded after the tag answer '$body'" v0.9.7
done

# gh's own message reaches the operator (an old gh, a login prompt, no trust
# root) so a tooling fault is not reported as a tampered release; a token in
# it never does.
expect "a gh that fails with a message is refused" nonzero "$(nonzero "$(FAKE_GH_STDERR='unknown flag: --source-ref token ghp_abcdefghijklmnopqrstuvwxyz0123456789ab' run --engine v1.0.0)")"
grep -q "unknown flag: --source-ref" "$work/out" || fail "gh's message is not shown: $(cat "$work/out")"
if grep -q "ghp_abcdefghijklmnop" "$work/out"; then fail "a token in gh's message was printed"; fi
expect "bin untouched after a gh failure" "echo ti-engine hand" "$(installed ti-engine)"

: >"$work/curl.log"
expect "a download over the size cap is refused" nonzero "$(nonzero "$(TI_RELEASE_MAX_BYTES=20 run --engine v1.0.0)")"
expect "bin untouched after an oversized download" "echo ti-engine hand" "$(installed ti-engine)"
test -s "$work/curl.log" || fail "curl was not called"
if grep -v -- '--max-time' "$work/curl.log"; then fail "a download has no --max-time"; fi
if grep -v -- '--max-filesize' "$work/curl.log"; then fail "a download has no --max-filesize"; fi

# An install step that fails partway (a rename onto bin/ti-reporter): the
# install stops, what was swapped is put back, the release is not recorded.
expect "an install whose rename fails is nonzero" nonzero "$(nonzero "$(FAKE_MV_FAIL=$TI_PREFIX/bin/ti-reporter run --engine v1.0.0)")"
all_are "a failed rename puts the hand build back" hand
not_current "no release recorded after a failed rename" v1.0.0
rm -f "$TI_PREFIX/bin/ti-reporter.failed-once"

# The save step after a successful install fails (a rename onto the kept
# build's folder): the old build is put back and the release is not recorded,
# so asking for the tag again installs it.
fresh_server
expect "a release whose save fails is nonzero" nonzero "$(nonzero "$(FAKE_MV_FAIL=$TI_PREFIX/releases/v1.0.0 run --engine v1.0.0)")"
all_are "a failed save puts the hand build back" hand
not_current "no release recorded after a failed save" v1.0.0
rm -f "$TI_PREFIX/releases/v1.0.0.failed-once"
expect "the tag installs when asked again" 0 "$(run --engine v1.0.0)"
all_are "the tag after a failed save" v1.0.0

# A save that fails, with the kept build moved back: the TAG note beside it is
# removed from its new place, and a failing removal never decides the outcome.
fresh_server
expect "v1.0.0 installs for the TAG case" 0 "$(run --engine v1.0.0)"
expect "v1.1.0 installs for the TAG case" 0 "$(run --engine v1.1.0)"
expect "a failed save is nonzero (TAG removed)" nonzero "$(nonzero "$(FAKE_MV_FAIL=$TI_PREFIX/releases/v1.0.0 run --engine v1.0.0)")"
test -f "$TI_PREFIX/releases/v1.0.0/checksums.txt" || fail "the kept build was not moved back"
test ! -e "$TI_PREFIX/releases/v1.0.0/TAG" || fail "a stray TAG is left in the moved-back build"
rm -f "$TI_PREFIX/releases/v1.0.0.failed-once"
fresh_server
expect "v1.0.0 installs for the TAG rm case" 0 "$(run --engine v1.0.0)"
expect "v1.1.0 installs for the TAG rm case" 0 "$(run --engine v1.1.0)"
expect "a failed save with a failing TAG removal is nonzero" nonzero "$(nonzero "$(FAKE_RM_FAIL="$TI_PREFIX/releases/*/TAG" FAKE_MV_FAIL=$TI_PREFIX/releases/v1.0.0 run --engine v1.0.0)")"
test -f "$TI_PREFIX/releases/v1.0.0/checksums.txt" || fail "a failing TAG removal lost the only copy of the build: $(cat "$work/out")"
test ! -e "$TI_PREFIX/releases/.replaced" || fail "the build is still at .replaced after a successful move back"
rm -f "$TI_PREFIX/releases/v1.0.0.failed-once"

# The save fails and the kept build cannot be moved back either (the folder of
# the tag being released again held the previous build): that build is kept
# under a .rescue name, an ALERT names it, and the exit is non-zero.
fresh_server
expect "v1.0.0 installs" 0 "$(run --engine v1.0.0)"
expect "v1.1.0 installs" 0 "$(run --engine v1.1.0)"
expect "previous is v1.0.0" v1.0.0 "$(state previous)"
expect "a failed save with a failed restore is nonzero" nonzero "$(nonzero "$(FAKE_MV_FAIL=$TI_PREFIX/releases/v1.0.0 FAKE_MV_FAIL_N=2 run --engine v1.0.0)")"
grep -q "ALERT" "$work/out" || fail "no ALERT for the lost build: $(cat "$work/out")"
grep -q "$TI_PREFIX/releases/.rescue-v1.0.0" "$work/out" || fail "the ALERT does not name the rescued build: $(cat "$work/out")"
test -f "$TI_PREFIX/releases/.rescue-v1.0.0/checksums.txt" || fail "the kept build was deleted"
rm -f "$TI_PREFIX/releases/v1.0.0.failed-once"

# An earlier incident left a .rescue folder for the tag: the rescue goes to a
# new name, never inside the old folder.
fresh_server
expect "v1.0.0 installs again" 0 "$(run --engine v1.0.0)"
expect "v1.1.0 installs again" 0 "$(run --engine v1.1.0)"
mkdir -p "$TI_PREFIX/releases/.rescue-v1.0.0"
echo old >"$TI_PREFIX/releases/.rescue-v1.0.0/marker"
expect "a failed save beside an old rescue is nonzero" nonzero "$(nonzero "$(FAKE_MV_FAIL=$TI_PREFIX/releases/v1.0.0 FAKE_MV_FAIL_N=2 run --engine v1.0.0)")"
test -f "$TI_PREFIX/releases/.rescue-v1.0.0/marker" || fail "the old rescue folder was disturbed"
test ! -e "$TI_PREFIX/releases/.rescue-v1.0.0/.replaced" || fail "the kept build was moved inside the old rescue folder"
rescued=$(find "$TI_PREFIX/releases" -maxdepth 1 -name ".rescue-v1.0.0.*" | head -1)
test -n "$rescued" && test -f "$rescued/checksums.txt" || fail "the kept build is not under a new rescue name"
grep -q "$rescued" "$work/out" || fail "the ALERT does not name $rescued: $(cat "$work/out")"
rm -f "$TI_PREFIX/releases/v1.0.0.failed-once"
rm -rf "$TI_PREFIX"/releases/.rescue-v1.0.0*

# The rescue rename fails too: the kept build stays at .replaced, the ALERT
# names it, and the next release refuses to start until it is moved aside.
fresh_server
expect "v1.0.0 installs a third time" 0 "$(run --engine v1.0.0)"
expect "v1.1.0 installs a third time" 0 "$(run --engine v1.1.0)"
expect "a failed save with no rescue is nonzero" nonzero "$(nonzero "$(FAKE_MV_FAIL=$TI_PREFIX/releases/v1.0.0 FAKE_MV_FAIL_N=2 FAKE_MV_FAIL2=$TI_PREFIX/releases/.rescue run --engine v1.0.0)")"
grep -q "ALERT" "$work/out" || fail "no ALERT when the rescue also failed: $(cat "$work/out")"
grep -q "$TI_PREFIX/releases/.replaced" "$work/out" || fail "the ALERT does not name .replaced: $(cat "$work/out")"
test -f "$TI_PREFIX/releases/.replaced/checksums.txt" || fail "the kept build did not survive the exit trap"
rm -f "$TI_PREFIX/releases/v1.0.0.failed-once"
expect "a later release refuses while .replaced exists" nonzero "$(nonzero "$(run --engine v1.3.0)")"
if ! grep -q "ALERT" "$work/out" || ! grep -q "$TI_PREFIX/releases/.replaced" "$work/out"; then fail "the refusal does not name .replaced: $(cat "$work/out")"; fi
test -f "$TI_PREFIX/releases/.replaced/checksums.txt" || fail "a later release deleted the kept build"
expect "bin untouched by the refused release" "echo ti-engine v1.1.0" "$(installed ti-engine)"
# The tag of the kept build is recorded beside it, and the refusal names it.
expect "the kept build's tag is recorded beside it" v1.0.0 "$(cat "$TI_PREFIX/releases/.replaced/TAG" 2>/dev/null || echo none)"
grep -q "(tag v1.0.0)" "$work/out" || fail "the refusal does not name the kept build's tag: $(cat "$work/out")"
says "the kept build's folder is missing" "Stop and ask the owner to check it"

# --status is read-only: it prints the tags and what is kept, takes no lock
# and works while an engine unit is mid-restart.
expect "--status succeeds with a kept build" 0 "$(FAKE_ENGINE_BUSY=1 run --status)"
grep -q "current: v1.1.0" "$work/out" || fail "--status does not print the current tag: $(cat "$work/out")"
grep -q "previous: v1.0.0" "$work/out" || fail "--status does not print the previous tag: $(cat "$work/out")"
grep -q "\.replaced: kept build v1.0.0" "$work/out" || fail "--status does not report .replaced and its tag: $(cat "$work/out")"
mkdir -p "$TI_PREFIX/releases/.rescue-v9.9.9"
expect "--status succeeds with a rescue" 0 "$(run --status)"
grep -q "\.rescue-v9.9.9" "$work/out" || fail "--status does not list the rescue folder: $(cat "$work/out")"
mkdir -p "$TI_PREFIX/releases/.aside-v9.9.8"
expect "--status succeeds with a parked copy" 0 "$(run --status)"
grep -q "\.aside-v9.9.8" "$work/out" || fail "--status does not list the parked copy: $(cat "$work/out")"
rmdir "$TI_PREFIX/releases/.aside-v9.9.8"
mkdir "$TI_PREFIX/releases/.lock"
echo 999999 >"$TI_PREFIX/releases/.lock/pid"
# A stand-in /proc: a plain user cannot signal a root release, so liveness is
# the pid's entry here and what its command line is.
rm -rf "$TI_PROC"; mkdir -p "$TI_PROC"
expect "--status with a lock held" 0 "$(run --status)"
grep -q "lock: held at $TI_PREFIX/releases/.lock" "$work/out" || fail "--status does not report the lock: $(cat "$work/out")"
grep -q "pid 999999" "$work/out" || fail "--status does not name the lock's pid: $(cat "$work/out")"
grep -q "not running" "$work/out" || fail "--status does not say the lock is stale: $(cat "$work/out")"
if grep -q "belongs to the running release" "$work/out"; then fail "--status calls .replaced a running release's when the lock is stale: $(cat "$work/out")"; fi
grep -q "left by a run that died" "$work/out" || fail "--status does not say .replaced was left by a dead run when the pid is absent: $(cat "$work/out")"
# A live release owned by another user (a pid we cannot signal) is running.
mkdir -p "$TI_PROC/999999"
printf '/bin/bash\0/usr/local/sbin/ti-release\0v1.2.3\0' >"$TI_PROC/999999/cmdline"
expect "--status with a live lock" 0 "$(run --status)"
grep -q "pid 999999 is running" "$work/out" || fail "--status does not say a live release is running: $(cat "$work/out")"
if grep -q "stale" "$work/out"; then fail "--status calls a live lock stale: $(cat "$work/out")"; fi
expect "--status with a live lock and .replaced" 0 "$(run --status)"
grep -q "belongs to the running release" "$work/out" || fail "--status does not say .replaced belongs to the running release: $(cat "$work/out")"
# A reused pid (some other program) is a stale lock.
printf 'sleep\0100\0' >"$TI_PROC/999999/cmdline"
expect "--status with a reused pid" 0 "$(run --status)"
grep -q "pid reused; the lock is stale" "$work/out" || fail "--status does not report a reused pid: $(cat "$work/out")"
expect "--status with a stale lock and .replaced" 0 "$(run --status)"
grep -q "left by a run that died" "$work/out" || fail "--status does not say .replaced was left by a dead run: $(cat "$work/out")"
# A reused pid whose command line merely contains the script's name in an
# argument (an editor opened on it) is not the release.
for words in 'vim\0/usr/local/sbin/ti-release\0' 'less\0deploy/release.sh\0' 'journalctl\0-t\0ti-release\0'; do
  printf '%b' "$words" >"$TI_PROC/999999/cmdline"
  expect "--status with a pid reused by a program naming the script" 0 "$(run --status)"
  grep -q "pid reused; the lock is stale" "$work/out" || fail "--status takes a program that only names the script for the release ($words): $(cat "$work/out")"
done
# bash running the script, with the script as argv[1], is the release.
printf '/bin/bash\0deploy/release.sh\0v1.2.3\0' >"$TI_PROC/999999/cmdline"
expect "--status with the script as argv[1]" 0 "$(run --status)"
grep -q "pid 999999 is running" "$work/out" || fail "--status misses a release run as bash release.sh: $(cat "$work/out")"
# A shell option before the script (bash -x) does not hide the release.
printf '/bin/bash\0-x\0/usr/local/sbin/ti-release\0v1.2.3\0' >"$TI_PROC/999999/cmdline"
expect "--status with a shell option before the script" 0 "$(run --status)"
grep -q "pid 999999 is running" "$work/out" || fail "--status misses a release run as bash -x ti-release: $(cat "$work/out")"
printf '/bin/bash\0-e\0-x\0deploy/release.sh\0v1.2.3\0' >"$TI_PROC/999999/cmdline"
expect "--status with two shell options before the script" 0 "$(run --status)"
grep -q "pid 999999 is running" "$work/out" || fail "--status misses a release run as bash -e -x release.sh: $(cat "$work/out")"
# A shell option that takes an argument (bash -o pipefail) does not make that
# argument the script: the release is the word after it.
printf '/bin/bash\0-o\0pipefail\0/usr/local/sbin/ti-release\0v1\0' >"$TI_PROC/999999/cmdline"
expect "--status with a shell option that takes an argument" 0 "$(run --status)"
grep -q "pid 999999 is running" "$work/out" || fail "--status misses a release run as bash -o pipefail ti-release: $(cat "$work/out")"
# A short-option cluster ending in o or O, and the +o/+O forms, take the next
# word as their argument exactly as bare -o/-O do; a cluster not ending in o
# does not.
for words in '/bin/bash\0-euo\0pipefail\0/usr/local/sbin/ti-release\0v1\0' \
  '/bin/bash\0+o\0errexit\0/usr/local/sbin/ti-release\0' \
  '/bin/bash\0-xO\0extglob\0/usr/local/sbin/ti-release\0' \
  '/bin/bash\0-eu\0/usr/local/sbin/ti-release\0'; do
  printf '%b' "$words" >"$TI_PROC/999999/cmdline"
  expect "--status with an option cluster before the script" 0 "$(run --status)"
  grep -q "pid 999999 is running" "$work/out" || fail "--status misses a release run as a shell with options ($words): $(cat "$work/out")"
done
# A shell with only options and no script is another program; the option-only
# command line must not trip set -u.
printf '/bin/bash\0-x\0' >"$TI_PROC/999999/cmdline"
expect "--status with a shell that has only options" 0 "$(run --status)"
grep -q "pid reused; the lock is stale" "$work/out" || fail "--status takes an option-only shell for the release: $(cat "$work/out")"
# A -- word before the script does not hide the release.
printf '/bin/bash\0--\0/usr/local/sbin/ti-release\0v1\0' >"$TI_PROC/999999/cmdline"
expect "--status with -- before the script" 0 "$(run --status)"
grep -q "pid 999999 is running" "$work/out" || fail "--status misses a release run as bash -- ti-release: $(cat "$work/out")"
# A shell running some other script is another program, not the release.
printf '/bin/bash\0/tmp/other.sh\0' >"$TI_PROC/999999/cmdline"
expect "--status with a shell running another script" 0 "$(run --status)"
grep -q "pid reused; the lock is stale" "$work/out" || fail "--status takes a shell running another script for the release: $(cat "$work/out")"
# A command line whose last word has no trailing NUL (a process that rewrote
# its argv) still names the release: the final word is read, not dropped.
printf '/bin/bash\0/usr/local/sbin/ti-release' >"$TI_PROC/999999/cmdline"
expect "--status with a final word that has no trailing NUL" 0 "$(run --status)"
grep -q "pid 999999 is running" "$work/out" || fail "--status drops a final cmdline word with no trailing NUL: $(cat "$work/out")"
# Only the first word after the shell's options is the script; a later word
# that names the release does not make another script the release, and -c
# runs a command string, not a script.
for words in '/bin/bash\0/tmp/check.sh\0/usr/local/sbin/ti-release\0' '/bin/bash\0-c\0ti-release\0' '/bin/bash\0-o\0pipefail\0/tmp/check.sh\0ti-release\0'; do
  printf '%b' "$words" >"$TI_PROC/999999/cmdline"
  expect "--status with a shell whose later argument names the script" 0 "$(run --status)"
  grep -q "pid reused; the lock is stale" "$work/out" || fail "--status takes a later argument for the release ($words): $(cat "$work/out")"
done
# An empty command line (not readable under hidepid) is a running lock.
: >"$TI_PROC/999999/cmdline"
expect "--status with an unreadable command line" 0 "$(run --status)"
grep -q "its command line cannot be read" "$work/out" || fail "--status does not say the command line cannot be read: $(cat "$work/out")"
grep -q "belongs to the running release" "$work/out" || fail "--status calls a lock with an unreadable command line stale: $(cat "$work/out")"
rm -rf "$TI_PREFIX/releases/.lock"
expect "--status with no lock" 0 "$(run --status)"
grep -q "lock: none" "$work/out" || fail "--status does not say the lock is clear: $(cat "$work/out")"
expect "--status refuses extra arguments" nonzero "$(nonzero "$(run --status v1.0.0)")"
test ! -e "$TI_PREFIX/releases/.lock" || fail "--status left a lock"

# A .replaced without its TAG note (the run died between the rename and the
# write, so releases/installing names the tag it was installing): the tag is
# worked out as the previous build whose folder is missing. With no such record
# a missing folder is not evidence of what .replaced holds, so no tag is
# guessed (docs/manual/server.md, "If a release fails part way").
mv "$TI_PREFIX/releases/.replaced" "$TI_PREFIX/releases/aside"
mkdir -p "$TI_PREFIX/releases/.replaced"
echo "v1.0.0" >"$TI_PREFIX/releases/previous"
rm -rf "$TI_PREFIX/releases/v1.0.0"
expect "a release refuses over a .replaced with no TAG" nonzero "$(nonzero "$(run --engine v1.3.0)")"
grep -q "a kept build (tag not recorded)" "$work/out" || fail "the refusal with no installing record does not say the tag is not recorded: $(cat "$work/out")"
if grep -q "probably" "$work/out"; then fail "the refusal guesses a tag with no installing record: $(cat "$work/out")"; fi
printf 'v0.9.9 v1.0.0 1\nti-reporter\n' >"$TI_PREFIX/releases/installing"
expect "--status with a .replaced with no TAG" 0 "$(run --status)"
grep -q "probably v1.0.0, whose folder is missing" "$work/out" || fail "--status does not name the probable tag: $(cat "$work/out")"
rm -f "$TI_PREFIX/releases/installing"
# A TERM between moving the current release aside (its tag released again)
# and writing the TAG note: the current build's folder is the missing one, so
# the probable tag is the current build's. Both folders missing is ambiguous
# and stays unknown (docs/manual/server.md, "If a release fails part way").
was_previous=$(cat "$TI_PREFIX/releases/previous")
was_current=$(cat "$TI_PREFIX/releases/current")
mkdir -p "$TI_PREFIX/releases/v0.9.0"
echo "v0.9.0" >"$TI_PREFIX/releases/previous"
mv "$TI_PREFIX/releases/$was_current" "$work/current-aside"
expect "a release refuses over a .replaced with no TAG and current's folder missing" nonzero "$(nonzero "$(run --engine v1.3.0)")"
if grep -q "probably" "$work/out"; then fail "the refusal guesses the current build with no installing record: $(cat "$work/out")"; fi
expect "--status with a .replaced with no TAG and current's folder missing" 0 "$(run --status)"
if grep -q "probably" "$work/out"; then fail "--status guesses the current build with no installing record: $(cat "$work/out")"; fi
ln -s "$work/no-such-installing" "$TI_PREFIX/releases/installing"
expect "--status with no TAG and a dangling installing link" 0 "$(run --status)"
if grep -q "probably" "$work/out"; then fail "--status guesses a tag through a dangling installing link: $(cat "$work/out")"; fi
rm -f "$TI_PREFIX/releases/installing"
# A link to a readable file that names the missing tag is still not the run's
# own record, so no tag is guessed through it.
printf 'v0.9.0 %s 1\nti-reporter\n' "$was_current" >"$work/linked-installing"
ln -s "$work/linked-installing" "$TI_PREFIX/releases/installing"
expect "--status with no TAG and an installing link naming the missing tag" 0 "$(run --status)"
if grep -q "probably" "$work/out"; then fail "--status guesses a tag through an installing link: $(cat "$work/out")"; fi
grep -q "\.replaced: kept build not recorded" "$work/out" || fail "--status does not call the kept build unknown through an installing link: $(cat "$work/out")"
rm -f "$TI_PREFIX/releases/installing" "$work/linked-installing"
# The unfinished install's record names the tag it was installing: a missing
# folder of another tag is not the one in .replaced, so no tag is guessed; the
# install's own tag missing is still named.
printf 'v0.9.0 v1.4.0 1\nti-reporter\n' >"$TI_PREFIX/releases/installing"
expect "--status with no TAG, current's folder missing and another tag installing" 0 "$(run --status)"
if grep -q "probably" "$work/out"; then fail "--status guesses a tag the unfinished install does not name: $(cat "$work/out")"; fi
grep -q "\.replaced: kept build not recorded" "$work/out" || fail "--status does not call a kept build that contradicts installing unknown: $(cat "$work/out")"
printf 'v0.9.0 %s 1\nti-reporter\n' "$was_current" >"$TI_PREFIX/releases/installing"
expect "--status with no TAG, current's folder missing and current installing" 0 "$(run --status)"
grep -q "probably $was_current, whose folder is missing" "$work/out" || fail "--status does not name the installing tag as the probable tag: $(cat "$work/out")"
rm -f "$TI_PREFIX/releases/installing"
rmdir "$TI_PREFIX/releases/v0.9.0"
expect "--status with a .replaced with no TAG and both folders missing" 0 "$(run --status)"
grep -q "\.replaced: kept build not recorded (current $was_current and previous v0.9.0 are both missing)" "$work/out" || fail "--status does not call two missing folders unknown: $(cat "$work/out")"
if grep -q "probably" "$work/out"; then fail "--status guesses a tag when two folders are missing: $(cat "$work/out")"; fi
mv "$work/current-aside" "$TI_PREFIX/releases/$was_current"
echo "$was_previous" >"$TI_PREFIX/releases/previous"
rmdir "$TI_PREFIX/releases/.replaced"
mv "$TI_PREFIX/releases/aside" "$TI_PREFIX/releases/.replaced"

# A rescue folder never blocks a run; only .replaced does.
mv "$TI_PREFIX/releases/.replaced" "$TI_PREFIX/releases/aside"
expect "the release goes ahead once .replaced is moved aside, a rescue present" 0 "$(run --engine v1.3.0)"
test -d "$TI_PREFIX/releases/.rescue-v9.9.9" || fail "a release removed the rescue folder"
expect "--status with nothing kept" 0 "$(run --status)"
grep -q "\.replaced: none" "$work/out" || fail "--status does not say .replaced is clear: $(cat "$work/out")"
rm -rf "$TI_PREFIX/releases/.rescue-v9.9.9"

# A second run during a legitimate swap (the lock is held and .replaced is
# there) says another release is running, not a false ALERT, and touches
# neither.
mkdir -p "$TI_PREFIX/releases/.lock" "$TI_PREFIX/releases/.replaced"
expect "a run while another holds the lock is refused" nonzero "$(nonzero "$(run --engine v1.4.0)")"
grep -q "another ti-release is running" "$work/out" || fail "the lock message is missing: $(cat "$work/out")"
if grep -q "ALERT" "$work/out"; then fail "a false ALERT during a legitimate swap: $(cat "$work/out")"; fi
test -d "$TI_PREFIX/releases/.replaced" && test -d "$TI_PREFIX/releases/.lock" || fail "the refused run disturbed the lock or .replaced"
rm -rf "$TI_PREFIX/releases/.lock" "$TI_PREFIX/releases/.replaced"

fi

if section rollback; then

# A failed inspection of a valid identity cannot substitute initial
# (docs/manual/server.md, "Installing a build").
mkdir -p "$work/shim-identity"
cat >"$work/shim-identity/tr" <<'SHIM'
#!/bin/bash
PATH=${PATH#*:}
if test "$1" = -d && test "$2" = 'A-Za-z0-9._\n-' && test ! -e "$FAKE_CTL_LOG.identity"; then
  tr "$@" || exit 1
  : >"$FAKE_CTL_LOG.identity"
  exit "$FAIL_TR"
fi
exec tr "$@"
SHIM
chmod +x "$work/shim-identity/tr"
for code in 1 2; do
  what="engine rollback after tr exited $code validating the hand build"
  fresh_server
  expect "$what setup" 0 "$(run --engine v1.0.0)"
  rm -f "$FAKE_CTL_LOG.identity"
  expect "$what" 1 "$(FAIL_TR=$code PATH=$work/shim-identity:$PATH run --engine --rollback)"
  test -f "$FAKE_CTL_LOG.identity" || fail "$what missed the validation"
  says "$what" "could not inspect $TI_PREFIX/releases/initial/BUILD for engine rollback"
  expect "$what keeps current" v1.0.0 "$(state current)"
  all_are "$what" v1.0.0
done

# Initial snapshots restore only valid one-line BUILD identities
# (docs/manual/server.md, Installing a build).
for identity in missing empty slash overlong nul trailing-nul extra-newline embedded-newline non-ascii valid no-newline boundary; do
  fresh_server
  expected=initial
  case $identity in
    missing) rm "$TI_PREFIX/bin/BUILD" ;;
    empty) : >"$TI_PREFIX/bin/BUILD" ;;
    slash) printf 'bad/build\n' >"$TI_PREFIX/bin/BUILD" ;;
    overlong) printf '%065d\n' 0 >"$TI_PREFIX/bin/BUILD" ;;
    nul) printf 'valid\000suffix\n' >"$TI_PREFIX/bin/BUILD" ;;
    trailing-nul) printf 'valid\000' >"$TI_PREFIX/bin/BUILD" ;;
    extra-newline) printf 'valid\n\n' >"$TI_PREFIX/bin/BUILD" ;;
    embedded-newline) printf 'valid\nother' >"$TI_PREFIX/bin/BUILD" ;;
    non-ascii) printf 'valid\377\n' >"$TI_PREFIX/bin/BUILD" ;;
    valid) expected=Build_1.2-3; printf '%s\n' "$expected" >"$TI_PREFIX/bin/BUILD" ;;
    no-newline) expected=Build_1.2-3; printf '%s' "$expected" >"$TI_PREFIX/bin/BUILD" ;;
    boundary) expected=$(printf '%064d' 0); printf '%s\n' "$expected" >"$TI_PREFIX/bin/BUILD" ;;
  esac
  cp -R "$TI_PREFIX/bin" "$work/initial-$identity"
  expect "release snapshots $identity BUILD" 0 "$(run --engine v1.0.0)"
  expect "rollback with $identity BUILD succeeds" 0 "$(run --engine --rollback)"
  printf '%s\n' "$expected" >"$work/expected-BUILD"
  cmp -s "$work/expected-BUILD" "$TI_PREFIX/bin/BUILD" || fail "rollback with $identity BUILD did not restore $expected"
  for p in $programs; do
    expect "rollback with $identity BUILD restores $p" "echo $p hand" "$(installed "$p")"
  done
  if test "$identity" != missing; then
    cmp -s "$work/initial-$identity/BUILD" "$TI_PREFIX/releases/initial/BUILD" || fail "saved $identity BUILD was changed"
  fi
done

# The first release.
fresh_server
expect "the first release installs" 0 "$(run --engine v1.0.0)"
all_are "the first release" v1.0.0
test -x "$TI_PREFIX/bin/ti-engine" || fail "ti-engine is not executable"
expect "current is v1.0.0" v1.0.0 "$(state current)"
expect "the hand-installed build is the previous" initial "$(state previous)"
expect "the hand-installed build is kept" "echo ti-dashboard hand" "$(tail -1 "$TI_PREFIX/releases/initial/ti-dashboard")"
test -L "$TI_LINK_DIR/operator" && test -L "$TI_LINK_DIR/journal-query" || fail "operator and journal-query are not linked"
grep -q '^restart ti-dashboard' "$work/ctl.log" || fail "the dashboard was not restarted"
if grep -E '^(restart|stop|start|kill).*ti-engine' "$work/ctl.log"; then fail "the engine was touched"; fi
if grep -E '^(restart|stop|start).*ti-reporter' "$work/ctl.log"; then fail "the reporter was restarted"; fi
expect "gh verified each program and the shadow-replay result once" "$(for p in $programs shadow-replay.txt; do echo "verify $p"; done | sort)" "$(sort "$work/gh.log.verified")"
expect "gh was called once per program and once for the result" "$(wc -w <<<"$programs shadow-replay.txt" | tr -d " ")" "$(grep -c '^attestation verify' "$work/gh.log")"
grep -q "approved fresh run" "$work/out" || fail "the output does not require an approved fresh run"
grep -q "v1.0.0" "$work/out" || fail "the output does not name the new tag"
grep -qi "changed" "$work/out" || fail "the output does not say what changed"

# Even a matching engine needs the full install and shadow-replay check
# (docs/manual/server.md, "Installing by class").
what="same tag with --engine and a matching pair"
: >"$work/ctl.log"
: >"$work/gh.log.verified"
expect "$what" 0 "$(run --engine v1.0.0)"
if grep -Fq "nothing to do" "$work/out"; then fail "$what skipped the install"; fi
says "$what" "the engine build and its operator were installed"
grep -qx 'verify shadow-replay.txt' "$work/gh.log.verified" || fail "$what skipped verification of the replay result"
grep -q '^restart ti-dashboard' "$work/ctl.log" || fail "$what skipped the dashboard restart"
all_are "$what" v1.0.0
expect "$what keeps the previous build" initial "$(state previous)"

# --unverified (the rehearsal container only): installs without gh, warning
# loudly that the attestation was not checked.
fresh_server
expect "--unverified is refused on a server (no rehearsal marker)" nonzero "$(nonzero "$(TI_GH=$work/stub/no-such-gh run --unverified --engine v1.0.0)")"
grep -q "rehearsal" "$work/out" || fail "the --unverified refusal does not say why: $(cat "$work/out")"
expect "bin untouched by a refused --unverified" "echo ti-engine hand" "$(installed ti-engine)"
not_current "no release recorded by a refused --unverified" v1.0.0
if "$script" 2>&1 | grep -q -- '--unverified'; then fail "the usage line advertises --unverified"; fi
expect "--unverified installs without gh in the rehearsal" 0 "$(TI_REHEARSAL=1 TI_GH=$work/stub/no-such-gh run --unverified --engine v1.0.0)"
grep -q "WARNING" "$work/out" || fail "--unverified does not warn: $(cat "$work/out")"
grep -qi "attestation not verified" "$work/out" || fail "--unverified does not say the attestation was not verified"
all_are "--unverified" v1.0.0

# A second release keeps the first as the previous build; the hand-installed
# one is dropped.
expect "the second release installs" 0 "$(run --engine v1.1.0)"
expect "current is v1.1.0" v1.1.0 "$(state current)"
expect "previous is v1.0.0" v1.0.0 "$(state previous)"
test ! -e "$TI_PREFIX/releases/initial" || fail "the older build was not pruned"

# A release whose dashboard does not come back: reported, and the previous
# build is put back, so nothing is left half-installed.
: >"$work/ctl.log"
expect "a failed verify is nonzero" nonzero "$(nonzero "$(run --engine v1.2.0)")"
grep -qi "dashboard" "$work/out" || fail "the verify failure does not name the dashboard"
all_are "a failed dashboard puts v1.1.0 back" v1.1.0
expect "current is still v1.1.0" v1.1.0 "$(state current)"
expect "previous is still v1.0.0" v1.0.0 "$(state previous)"
expect "the dashboard was restarted twice" 2 "$(grep -c '^restart ti-dashboard' "$work/ctl.log")"

# A dashboard that comes up and then stops within the settle is a failure.
expect "a dashboard that does not stay active is nonzero" nonzero "$(nonzero "$(run --engine v1.4.0)")"
all_are "a flapping dashboard puts v1.1.0 back" v1.1.0
expect "current is still v1.1.0 after a flap" v1.1.0 "$(state current)"

# The kept copy of the current build is checked before a release starts: if
# it is damaged it could not be put back, so nothing is installed.
cp "$TI_PREFIX/releases/v1.1.0/ti-reporter" "$work/keep"
printf 'x\n' >>"$TI_PREFIX/releases/v1.1.0/ti-reporter"
expect "a release over a damaged kept build is refused" nonzero "$(nonzero "$(run --engine v1.3.0)")"
all_are "bin untouched over a damaged kept build" v1.1.0
mv "$work/keep" "$TI_PREFIX/releases/v1.1.0/ti-reporter"

# Rollback.
: >"$work/ctl.log"
expect "rollback succeeds" 0 "$(run --engine --rollback)"
all_are "rollback" v1.0.0
expect "current is v1.0.0 after rollback" v1.0.0 "$(state current)"
expect "previous is v1.1.0 after rollback" v1.1.0 "$(state previous)"
grep -q '^restart ti-dashboard' "$work/ctl.log" || fail "rollback did not restart the dashboard"
if grep -E '^(restart|stop|start|kill).*ti-engine' "$work/ctl.log"; then fail "rollback touched the engine"; fi
grep -q "approved fresh run" "$work/out" || fail "rollback does not require an approved fresh run"

# Rollback refuses a damaged previous build, and while an engine is mid-restart.
printf 'x\n' >>"$TI_PREFIX/releases/v1.1.0/ti-reporter"
expect "rollback to a damaged build is refused" nonzero "$(nonzero "$(run --engine --rollback)")"
expect "bin untouched after the refused rollback" "echo ti-reporter v1.0.0" "$(installed ti-reporter)"
expect "an engine mid-restart blocks rollback" nonzero "$(nonzero "$(FAKE_ENGINE_BUSY=1 run --engine --rollback)")"
expect "a late engine restart blocks rollback" nonzero "$(nonzero "$(FAKE_ENGINE_BUSY_FROM=2 run --engine --rollback)")"

# A saved tagged build must list every release program: only the hand-installed
# build may lack one, so a lost checksum line cannot mix two builds.
fresh_server
run --engine v1.0.0 >/dev/null
run --engine v1.1.0 >/dev/null
cp "$TI_PREFIX/releases/v1.0.0/checksums.txt" "$work/keep"
grep -v journal-query "$work/keep" >"$TI_PREFIX/releases/v1.0.0/checksums.txt"
expect "rollback to a build missing a checksum line is refused" nonzero "$(nonzero "$(run --engine --rollback)")"
all_are "bin untouched after a refusal for a missing checksum line" v1.1.0
mv "$work/keep" "$TI_PREFIX/releases/v1.0.0/checksums.txt"

# Rollback checks the kept copy of the current build first, like a release:
# if it is damaged it could not be put back, so nothing changes.
printf 'x\n' >>"$TI_PREFIX/releases/v1.1.0/ti-reporter"
: >"$work/ctl.log"
expect "rollback over a damaged current build is refused" nonzero "$(nonzero "$(run --engine --rollback)")"
all_are "bin untouched over a damaged current build" v1.1.0
if grep -q '^restart' "$work/ctl.log"; then fail "rollback restarted the dashboard over a damaged current build"; fi
grep -q "v1.1.0" "$work/out" || fail "the refusal does not name the current build: $(cat "$work/out")"

# A tagged build cannot claim the older releases' missing-program exceptions
# (server.md, Installing a release).
fresh_server
expect "install a tagged build" 0 "$(run v1.0.0)"
saved=$TI_PREFIX/releases/v1.0.0
initial=$TI_PREFIX/releases/initial
expect "inventory accepts the hand-installed build" 0 "$(run --programs "$initial")"
rm "$saved/universe-rank"
mv "$saved/.tags" "$saved/shadow-replay.txt" "$saved/shadow-replay.sha256" "$work/"
for record in .tags shadow-replay.txt shadow-replay.sha256; do
  mv "$work/$record" "$saved/"
  rm "$saved/.programs"
  expect "inventory refuses $record without a marker" nonzero "$(nonzero "$(run --programs "$saved")")"
  echo six >"$saved/.programs"
  expect "inventory refuses $record with a six marker" nonzero "$(nonzero "$(run --programs "$saved")")"
  mv "$saved/$record" "$initial/"
  expect "inventory refuses $record in initial" nonzero "$(nonzero "$(run --programs "$initial")")"
  rm "$initial/$record"
done

# A build saved before ti-gateway-start joined the release (five programs, no
# marker) is still valid for an upgrade, but it is not rolled back to: its
# ti-reporter does not know the flags the installed reporter unit passes. A
# build saved with the sixth program carries a marker, so one that loses the
# starter's checksum line is damaged, not old.
make_five() { # TAG: the saved build as an older ti-release kept it
  local d=$TI_PREFIX/releases/$1
  rm -f "$d/ti-gateway-start" "$d/.programs" "$d/.tags" "$d/shadow-replay.txt" "$d/shadow-replay.sha256"
  grep -v ti-gateway-start "$TI_PREFIX/releases/$1/checksums.txt" >"$work/five" && mv "$work/five" "$TI_PREFIX/releases/$1/checksums.txt"
}
fresh_server
run --engine v1.0.0 >/dev/null
make_five v1.0.0
expect "an upgrade from a saved five-program release succeeds" 0 "$(run --engine v1.1.0)"
expect "rollback to a saved five-program release is refused" nonzero "$(nonzero "$(run --engine --rollback)")"
grep -qi "roll forward" "$work/out" || fail "the refusal does not tell the owner to roll forward: $(cat "$work/out")"
grep -q "v1.1.0" "$work/out" || fail "the refusal does not name the tag to roll forward to: $(cat "$work/out")"
all_are "bin untouched by the refused rollback" v1.1.0

# A failed upgrade from a five-program release puts the previous starter back.
fresh_server
run --engine v1.0.0 >/dev/null
make_five v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-start" "echo ti-gateway-start previous"
expect "an upgrade whose dashboard fails is refused" nonzero "$(nonzero "$(run --engine v1.2.0)")"
expect "the previous starter is put back after the failed upgrade" "echo ti-gateway-start previous" "$(installed ti-gateway-start)"

# A starter copy kept with the build, with its recorded checksum, but no
# unfinished-run mark: begin_moves writes the mark before keep_uncarried makes
# any copy, so the copy was left by a run that could not remove it, and an
# install that later failed would put that old copy back over the starter
# installed since. The next install is refused with nothing installed, and the
# copy is left for the owner to remove by hand (fail closed,
# docs/manual/server.md, "If a release fails part way").
fresh_server
run --engine v1.0.0 >/dev/null
make_five v1.0.0
fake_program "$TI_PREFIX/releases/v1.0.0/.starter-installed" "echo ti-gateway-start original"
sha "$TI_PREFIX/releases/v1.0.0/.starter-installed" >"$TI_PREFIX/releases/v1.0.0/.starter-installed.sha256"
fake_program "$TI_PREFIX/bin/ti-gateway-start" "echo ti-gateway-start installed-since"
expect "an upgrade over a starter copy left with its checksum is refused" nonzero "$(nonzero "$(run --engine v1.2.0)")"
grep -q "was left by a run that could not remove it" "$work/out" || fail "the refusal does not say the kept starter copy was left: $(cat "$work/out")"
grep -q "nothing installed" "$work/out" || fail "the refusal does not say nothing was installed: $(cat "$work/out")"
expect "the starter installed since is left in place" "echo ti-gateway-start installed-since" "$(installed ti-gateway-start)"
test -f "$TI_PREFIX/releases/v1.0.0/.starter-installed" || fail "the refused upgrade removed the left starter copy"

# A copy of the starter that is cut short is not the original: a cp that fails
# after writing part of the file leaves nothing a retry would trust.
fresh_server
run --engine v1.0.0 >/dev/null
make_five v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-start" "echo ti-gateway-start installed"
mkdir -p "$work/shim"
cat >"$work/shim/cp" <<SHIM
#!/bin/sh
for a; do last=\$a; done
case \$last in *.starter-installed*) if [ ! -e "$work/shim/once" ]; then touch "$work/shim/once"; printf partial >"\$last"; exit 1; fi ;; esac
exec /bin/cp "\$@"
SHIM
chmod +x "$work/shim/cp"
rm -f "$work/shim/once"
s=0; PATH="$work/shim:$PATH" "$script" v1.2.0 >"$work/out" 2>&1 || s=$?
expect "an upgrade whose starter copy is cut short is refused" nonzero "$(nonzero "$s")"
expect "nothing was installed over the starter" "echo ti-gateway-start installed" "$(installed ti-gateway-start)"
expect "the retry whose dashboard fails is refused" nonzero "$(nonzero "$(PATH="$work/shim:$PATH" run --engine v1.2.0)")"
expect "the installed starter, not a partial copy, is put back" "echo ti-gateway-start installed" "$(installed ti-gateway-start)"

# A copy kept in place whose folder then cannot be flushed is removed with its
# checksum, so the refused run leaves neither behind and a retry proceeds.
fresh_server
run --engine v1.0.0 >/dev/null
make_five v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-start" "echo ti-gateway-start installed"
mkdir -p "$work/shim2"
cat >"$work/shim2/sync" <<SHIM
#!/bin/sh
if [ "\$1" = --help ]; then echo 'Usage: sync [FILE]...'; exit 0; fi
case \$1 in */releases/v1.0.0) if [ -d "\$1" ] && [ ! -e "$work/shim2/once" ]; then touch "$work/shim2/once"; exit 1; fi ;; esac
exit 0
SHIM
chmod +x "$work/shim2/sync"
rm -f "$work/shim2/once"
s=0; PATH="$work/shim2:$PATH" "$script" --engine v1.1.0 >"$work/out" 2>&1 || s=$?
expect "an upgrade whose kept copy's folder cannot be flushed is refused" nonzero "$(nonzero "$s")"
test ! -e "$TI_PREFIX/releases/v1.0.0/.starter-installed" || fail "the refused run left the kept starter copy behind"
test ! -e "$TI_PREFIX/releases/v1.0.0/.starter-installed.sha256" || fail "the refused run left the kept starter's checksum behind"
expect "nothing was installed over the starter after the failed flush" "echo ti-gateway-start installed" "$(installed ti-gateway-start)"
expect "the retry after the failed flush succeeds" 0 "$(PATH="$work/shim2:$PATH" run --engine v1.1.0)"

# The ti-release before the release program list kept the starter with a
# five-program build with no checksum, and left it there after a failed (put
# back) or refused upgrade. Such a copy that equals the installed starter is
# dropped and kept again from it with a checksum; one that differs cannot be
# told from damage and still refuses (docs/manual/server.md, "Upgrading from
# the six-program ti-release").
fresh_server
run --engine v1.0.0 >/dev/null
make_five v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-start" "echo ti-gateway-start installed"
cp -p "$TI_PREFIX/bin/ti-gateway-start" "$TI_PREFIX/releases/v1.0.0/.starter-installed"
expect "a retried upgrade whose dashboard fails over a legacy starter copy is refused" nonzero "$(nonzero "$(run --engine v1.2.0)")"
grep -q "failed its check" "$work/out" && fail "a legacy starter copy equal to the installed one was refused: $(cat "$work/out")"
expect "the installed starter is put back over a legacy copy" "echo ti-gateway-start installed" "$(installed ti-gateway-start)"
cp -p "$TI_PREFIX/bin/ti-gateway-start" "$TI_PREFIX/releases/v1.0.0/.starter-installed"
rm -f "$TI_PREFIX/releases/v1.0.0/.starter-installed.sha256"
expect "an upgrade over a legacy starter copy equal to the installed one succeeds" 0 "$(run --engine v1.1.0)"
fresh_server
run --engine v1.0.0 >/dev/null
make_five v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-start" "echo ti-gateway-start installed"
fake_program "$TI_PREFIX/releases/v1.0.0/.starter-installed" "echo ti-gateway-start other"
expect "an upgrade over a legacy starter copy that differs from the installed one is refused" nonzero "$(nonzero "$(run --engine v1.1.0)")"
grep -q "releases/v1.0.0/.starter-installed has no recorded checksum" "$work/out" || fail "the refusal does not name the legacy copy: $(cat "$work/out")"
expect "bin untouched by the refusal over a differing legacy copy" "echo ti-reporter v1.0.0" "$(installed ti-reporter)"

# A hand-installed build (initial) without the starter is refused as a rollback target too.
fresh_server
rm "$TI_PREFIX/bin/ti-gateway-start"
run --engine v1.0.0 >/dev/null
expect "rollback to a hand build without the starter is refused" nonzero "$(nonzero "$(run --engine --rollback)")"

# A saved build that carries the marker but lost the starter's line is damaged.
fresh_server
run --engine v1.0.0 >/dev/null
run --engine v1.1.0 >/dev/null
grep -v ti-gateway-start "$TI_PREFIX/releases/v1.0.0/checksums.txt" >"$work/five" && mv "$work/five" "$TI_PREFIX/releases/v1.0.0/checksums.txt"
expect "rollback to a six-program build missing its starter line is refused" nonzero "$(nonzero "$(run --engine --rollback)")"
grep -q "is not listed in checksums.txt" "$work/out" || fail "the refusal does not say the build is damaged: $(cat "$work/out")"
if grep -qi "roll forward" "$work/out"; then fail "a damaged six-program build was treated as an old five-program one: $(cat "$work/out")"; fi
all_are "bin untouched by a refusal for a damaged six-program build" v1.1.0

fresh_server
rm "$work/rel/v1.3.0/ti-gateway-start"
grep -v ti-gateway-start "$work/rel/v1.3.0/checksums.txt" >"$work/five" && mv "$work/five" "$work/rel/v1.3.0/checksums.txt"
expect "a freshly fetched release without the sixth program is refused" nonzero "$(nonzero "$(run --engine v1.3.0)")"
make_release v1.3.0

# A rollback to it puts back the ti-gateway-heal and universe-rank that were
# installed before the upgrade, and drops the kept copies once put back.
fresh_server
run --engine v1.0.0 >/dev/null
make_six v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
fake_program "$TI_PREFIX/bin/universe-rank" "echo universe-rank previous"
expect "an upgrade from a saved six-program release succeeds" 0 "$(run --engine v1.1.0)"
all_are "the upgrade from a six-program release installed every program" v1.1.0
expect "rollback to a saved six-program release succeeds" 0 "$(run --rollback)"
expect "rollback to a six-program release puts its reporter back" "echo ti-reporter v1.0.0" "$(installed ti-reporter)"
expect "rollback to a six-program release puts the previous ti-gateway-heal back" "echo ti-gateway-heal previous" "$(installed ti-gateway-heal)"
expect "rollback to a six-program release puts the previous universe-rank back" "echo universe-rank previous" "$(installed universe-rank)"
test ! -e "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed" || fail "the kept healer copy was left after a rollback put it back"
expect "a roll forward from the rolled-back six-program release succeeds" 0 "$(run v1.1.0)"

# A failed rollback from a six-program current build puts back the
# ti-gateway-heal and universe-rank installed when it started (provision.sh
# services installs those while the current build does not carry them).
fresh_server
run --engine v1.0.0 >/dev/null
run --engine v1.1.0 >/dev/null
make_six v1.0.0
expect "rollback to a six-program build before the failed rollback succeeds" 0 "$(run --rollback)"
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal provisioned"
fake_program "$TI_PREFIX/bin/universe-rank" "echo universe-rank provisioned"
saved=$TI_PREFIX/releases/v1.1.0
fake_program "$saved/ti-dashboard" "echo BAD"
digest=$(sha "$saved/ti-dashboard")
awk -v digest="$digest" '$2 == "ti-dashboard" { $1 = digest } { print }' "$saved/checksums.txt" >"$work/sums"
mv "$work/sums" "$saved/checksums.txt"
awk -v digest="$digest" '$1 == "ti-dashboard" { $3 = digest } { print }' "$saved/.tags" >"$work/tags"
mv "$work/tags" "$saved/.tags"
: >"$work/ctl.log"
expect "a rollback from a six-program build whose dashboard fails is refused" nonzero "$(nonzero "$(run --rollback)")"
expect "the rollback checks both the failing and restored dashboards" 2 \
  "$(awk '/^restart ti-dashboard$/ { starts++ } /^is-active --quiet ti-dashboard$/ { checked[starts] = 1 } END { print length(checked) }' "$work/ctl.log")"
says "the failed rollback" "the programs from the kept build v1.0.0 were put back"
expect "the failed rollback puts the installed ti-gateway-heal back" "echo ti-gateway-heal provisioned" "$(installed ti-gateway-heal)"
expect "the failed rollback puts the installed universe-rank back" "echo universe-rank provisioned" "$(installed universe-rank)"
expect "the failed rollback puts the six-program reporter back" "echo ti-reporter v1.0.0" "$(installed ti-reporter)"
expect "current is still v1.0.0 after the failed rollback" v1.0.0 "$(state current)"
test ! -e "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed" || fail "the kept healer copy was left after the failed rollback put it back"
test ! -e "$TI_PREFIX/releases/v1.0.0/.universe-rank-installed" || fail "the kept ranker copy was left after the failed rollback put it back"

# A failed rollback to a six-program build puts the current build's healer
# and ranker back, and the copies kept with the six-program build stay with
# it, so a later rollback still puts them back.
fresh_server
run --engine v1.0.0 >/dev/null
make_six v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
fake_program "$TI_PREFIX/bin/universe-rank" "echo universe-rank previous"
expect "an upgrade from a six-program build before the failed rollback to it succeeds" 0 "$(run --engine v1.1.0)"
fake_program "$TI_PREFIX/releases/v1.0.0/ti-dashboard" "echo BAD"
(cd "$TI_PREFIX/releases/v1.0.0" && : >checksums.txt && for p in $programs; do test -f "$p" || continue; printf '%s  %s\n' "$(sha "$p")" "$p" >>checksums.txt; done)
expect "a rollback to a six-program build whose dashboard fails is refused" nonzero "$(nonzero "$(run --rollback)")"
all_are "the failed rollback to a six-program build puts the current build back" v1.1.0
expect "current is still v1.1.0 after the failed rollback to a six-program build" v1.1.0 "$(state current)"
test -f "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed" || fail "the kept healer copy was lost by the failed rollback to the six-program build"
test -f "$TI_PREFIX/releases/v1.0.0/.universe-rank-installed" || fail "the kept ranker copy was lost by the failed rollback to the six-program build"
fake_program "$TI_PREFIX/releases/v1.0.0/ti-dashboard" "echo ti-dashboard v1.0.0"
(cd "$TI_PREFIX/releases/v1.0.0" && : >checksums.txt && for p in $programs; do test -f "$p" || continue; printf '%s  %s\n' "$(sha "$p")" "$p" >>checksums.txt; done)
expect "a later rollback to the six-program build succeeds" 0 "$(run --rollback)"
expect "the later rollback puts the kept healer back" "echo ti-gateway-heal previous" "$(installed ti-gateway-heal)"
expect "the later rollback puts the kept ranker back" "echo universe-rank previous" "$(installed universe-rank)"

# A run refused after its first look at the window keeps nothing: the
# installed healer and ranker are kept only just before the install, so a
# later failed upgrade puts back what is installed then, not what was
# installed at a refused run.
fresh_server
run --engine v1.0.0 >/dev/null
make_six v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
fake_program "$TI_PREFIX/bin/universe-rank" "echo universe-rank previous"
expect "an upgrade refused when an engine goes mid-restart during the wait" nonzero "$(nonzero "$(FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=30 FAKE_BUSY_AFTER_SLEEP=1 run v1.1.0)")"
rm -f "$work/ctl.log.busy"
test ! -e "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed" || fail "a refused upgrade left a kept healer copy"
test ! -e "$TI_PREFIX/releases/v1.0.0/.universe-rank-installed" || fail "a refused upgrade left a kept ranker copy"
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal provisioned"
fake_program "$TI_PREFIX/bin/universe-rank" "echo universe-rank provisioned"
expect "a failed upgrade after the refused one is refused" nonzero "$(nonzero "$(run v1.2.0)")"
expect "the failed upgrade after a refused one puts the healer installed then back" "echo ti-gateway-heal provisioned" "$(installed ti-gateway-heal)"
expect "the failed upgrade after a refused one puts the ranker installed then back" "echo universe-rank provisioned" "$(installed universe-rank)"
# The same for a refused rollback from a six-program build.
fresh_server
run --engine v1.0.0 >/dev/null
run --engine v1.1.0 >/dev/null
make_six v1.0.0
expect "rollback to a six-program build before the refused rollback succeeds" 0 "$(run --rollback)"
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal provisioned"
expect "a rollback refused when an engine goes mid-restart during the wait" nonzero "$(nonzero "$(FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=30 FAKE_BUSY_AFTER_SLEEP=1 run --rollback)")"
rm -f "$work/ctl.log.busy"
test ! -e "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed" || fail "a refused rollback left a kept healer copy"

# A kept copy is checked against the checksum recorded when it was kept
# before it is installed: a damaged copy, or one with no recorded checksum,
# refuses the run with nothing installed (docs/manual/server.md, "Upgrading
# from the six-program ti-release").
for damage in changed unrecorded; do
  fresh_server
  run --engine v1.0.0 >/dev/null
  make_six v1.0.0
  fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
  expect "an upgrade from a six-program build before a $damage kept copy succeeds" 0 "$(run --engine v1.1.0)"
  test -f "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed.sha256" || fail "no checksum was recorded for the kept healer copy"
  case $damage in
    changed) fake_program "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed" "echo ti-gateway-heal TAMPERED" ;;
    unrecorded) rm -f "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed.sha256" ;;
  esac
  expect "a rollback to a six-program build with a $damage kept copy is refused" nonzero "$(nonzero "$(run --rollback)")"
  grep -q "\.ti-gateway-heal-installed" "$work/out" || fail "the refusal for a $damage kept copy does not name it: $(cat "$work/out")"
  grep -q "nothing changed" "$work/out" || fail "the refusal for a $damage kept copy does not say nothing changed: $(cat "$work/out")"
  all_are "bin untouched by a rollback refused for a $damage kept copy" v1.1.0
  expect "current is still v1.1.0 after a refusal for a $damage kept copy" v1.1.0 "$(state current)"
done
# A copy damaged after the checks is not installed: restore_kept checks it
# again and says which one failed.
fresh_server
run --engine v1.0.0 >/dev/null
make_six v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
expect "an upgrade before a kept copy damaged mid-run succeeds" 0 "$(run --engine v1.1.0)"
cat >"$work/stub/ti-maintenance-damage" <<STUB
#!/bin/bash
if test "\$1" = left; then printf 'x\n' >>"$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed"; fi
exec "$work/stub/ti-maintenance" "\$@"
STUB
chmod +x "$work/stub/ti-maintenance-damage"
expect "a rollback whose kept copy is damaged during the run is refused" nonzero "$(nonzero "$(TI_MAINTENANCE=$work/stub/ti-maintenance-damage run --rollback)")"
grep -q "does not match the checksum recorded" "$work/out" || fail "the failed rollback does not say the kept copy is damaged: $(cat "$work/out")"
expect "the damaged kept healer copy is not installed" "echo ti-gateway-heal v1.1.0" "$(installed ti-gateway-heal)"
expect "current is still v1.1.0 after a kept copy damaged mid-run" v1.1.0 "$(state current)"

# A failed upgrade from a six-program release puts back the ti-gateway-heal
# and universe-rank that were installed before it.
fresh_server
run --engine v1.0.0 >/dev/null
make_six v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
fake_program "$TI_PREFIX/bin/universe-rank" "echo universe-rank previous"
expect "an upgrade from a six-program release whose dashboard fails is refused" nonzero "$(nonzero "$(run v1.2.0)")"
expect "the previous ti-gateway-heal is put back after the failed upgrade" "echo ti-gateway-heal previous" "$(installed ti-gateway-heal)"
expect "the previous universe-rank is put back after the failed upgrade" "echo universe-rank previous" "$(installed universe-rank)"
expect "the six-program reporter is put back after the failed upgrade" "echo ti-reporter v1.0.0" "$(installed ti-reporter)"
# A kept copy that is gone by the time a failed upgrade is put back fails
# recovery: its recorded checksum says the copy is needed, so the mark and the
# checksum stay and the run says it could NOT put the build back
# (docs/manual/server.md, "If a release fails part way").
fresh_server
run --engine v1.0.0 >/dev/null
make_six v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
cat >"$work/stub/systemctl-lose" <<STUB
#!/bin/bash
if test "\$1" = restart; then rm -f "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed"; fi
exec "$work/stub/systemctl" "\$@"
STUB
chmod +x "$work/stub/systemctl-lose"
expect "a failed upgrade whose kept copy is lost is refused" nonzero "$(nonzero "$(TI_SYSTEMCTL=$work/stub/systemctl-lose run v1.2.0)")"
grep -Fq 'could NOT be put back' "$work/out" || fail "a lost kept copy does not say recovery failed: $(cat "$work/out")"
grep -q '\.ti-gateway-heal-installed' "$work/out" || fail "a lost kept copy is not named: $(cat "$work/out")"
test -e "$TI_PREFIX/releases/installing" || fail 'a lost kept copy dropped the unfinished-run mark'
test -f "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed.sha256" || fail 'a lost kept copy dropped its recorded checksum'
# Every kept copy is checked before any is put back, so a lost one leaves the
# others uninstalled too rather than half the kept set put back
# (docs/manual/server.md, "Upgrading from the six-program ti-release").
fresh_server
run --engine v1.0.0 >/dev/null
make_six v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
fake_program "$TI_PREFIX/bin/universe-rank" "echo universe-rank previous"
expect "a failed upgrade with one of two kept copies lost is refused" nonzero "$(nonzero "$(TI_SYSTEMCTL=$work/stub/systemctl-lose run v1.2.0)")"
says "a failed upgrade with one of two kept copies lost" 'could NOT be put back'
expect "an intact kept copy is not put back while another is lost" "echo universe-rank v1.2.0" "$(installed universe-rank)"
test -f "$TI_PREFIX/releases/v1.0.0/.universe-rank-installed" || fail 'the intact kept ranker copy was dropped'
# A rollback to a build holding a checksum whose kept copy is gone is refused
# before anything is installed (docs/manual/server.md, "Upgrading from the
# six-program ti-release").
fresh_server
run --engine v1.0.0 >/dev/null
make_six v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
fake_program "$TI_PREFIX/bin/universe-rank" "echo universe-rank previous"
expect "an upgrade before a rollback to a lone kept checksum succeeds" 0 "$(run --engine v1.1.0)"
rm "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed"
expect "a rollback to a build with a lone kept checksum is refused" nonzero "$(nonzero "$(run --rollback)")"
says "the rollback to a lone kept checksum" 'nothing changed'
says "the rollback to a lone kept checksum" '.ti-gateway-heal-installed is missing'
all_are "a rollback refused for a lone kept checksum installs nothing" v1.1.0
expect "current is still v1.1.0 after a rollback refused for a lone kept checksum" v1.1.0 "$(state current)"
# A run killed between recording a kept copy's checksum and renaming the copy
# into place leaves a checksum with no copy though nothing was replaced: the
# next run is still refused (fail closed), and the refusal says that if the
# installed program has the recorded checksum no copy was lost, and exactly
# what to remove by hand; once that is removed the install goes on
# (docs/manual/server.md, "If a release fails part way").
fresh_server
run --engine v1.0.0 >/dev/null
make_six v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
fake_program "$TI_PREFIX/bin/universe-rank" "echo universe-rank previous"
heal_kept=$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed
expect "an upgrade killed as it keeps a copy" 137 "$(FAKE_MV_KILL=$heal_kept run --engine v1.1.0 2>/dev/null)"
rm -rf "$TI_PREFIX/releases/.lock"
test -f "$heal_kept.sha256" && test ! -e "$heal_kept" || fail "the kill did not leave a checksum with no copy"
expect "the run after a kill as it keeps a copy is refused" nonzero "$(nonzero "$(run --engine v1.1.0)")"
says "the run after a kill as it keeps a copy" 'nothing installed'
says "the run after a kill as it keeps a copy" 'no copy was lost'
says "the run after a kill as it keeps a copy" "remove $heal_kept.sha256, and $heal_kept.tmp if it is there, by hand"
expect "a run refused after a kill as it keeps a copy leaves the heal" "echo ti-gateway-heal previous" "$(installed ti-gateway-heal)"
rm -f "$heal_kept.sha256" "$heal_kept.tmp"
expect "the run after the checksum is removed by hand succeeds" 0 "$(run --engine v1.1.0)"
all_are "the run after the checksum is removed by hand installs every program" v1.1.0
expect "the run after the checksum is removed by hand keeps the heal again" "$(sha "$heal_kept")" "$(head -n 1 "$heal_kept.sha256")"

fresh_server
run --engine v1.0.0 >/dev/null
make_six_full_sums v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
fake_program "$TI_PREFIX/bin/universe-rank" "echo universe-rank previous"
expect "an upgrade from a six-program build with eight checksum lines succeeds" 0 "$(run --engine v1.1.0)"
all_are "the upgrade from a six-program build with eight lines installed every program" v1.1.0
expect "rollback to a six-program build with eight checksum lines succeeds" 0 "$(run --rollback)"
expect "rollback to it puts its reporter back" "echo ti-reporter v1.0.0" "$(installed ti-reporter)"
expect "rollback to it puts the previous ti-gateway-heal back" "echo ti-gateway-heal previous" "$(installed ti-gateway-heal)"
expect "rollback to it puts the previous universe-rank back" "echo universe-rank previous" "$(installed universe-rank)"
fresh_server
run --engine v1.0.0 >/dev/null
make_six_full_sums v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
fake_program "$TI_PREFIX/bin/universe-rank" "echo universe-rank previous"
expect "a failed upgrade from a six-program build with eight lines is refused" nonzero "$(nonzero "$(run v1.2.0)")"
grep -q "were put back" "$work/out" || fail "the failed upgrade did not put the six-program build back: $(cat "$work/out")"
expect "its previous ti-gateway-heal is put back" "echo ti-gateway-heal previous" "$(installed ti-gateway-heal)"
expect "its previous universe-rank is put back" "echo universe-rank previous" "$(installed universe-rank)"
expect "its reporter is put back" "echo ti-reporter v1.0.0" "$(installed ti-reporter)"

# A copy kept for a failed upgrade is removed once it is put back, so a
# program provision.sh services installs later is the one a second failed
# upgrade keeps and puts back, not the stale copy.
fresh_server
run --engine v1.0.0 >/dev/null
make_six v1.0.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
expect "the first failed upgrade from a six-program build is refused" nonzero "$(nonzero "$(run v1.2.0)")"
expect "the first failed upgrade puts the previous healer back" "echo ti-gateway-heal previous" "$(installed ti-gateway-heal)"
test ! -e "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed" || fail "the kept healer copy was left after it was put back"
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal provisioned"
expect "the second failed upgrade from a six-program build is refused" nonzero "$(nonzero "$(run v1.2.0)")"
expect "the second failed upgrade puts the healer installed since back" "echo ti-gateway-heal provisioned" "$(installed ti-gateway-heal)"

# A six-program build is still checked: a listed program that does not match,
# or a name the list does not know, refuses it.
fresh_server
run --engine v1.0.0 >/dev/null
run --engine v1.1.0 >/dev/null
make_six v1.0.0
printf 'x\n' >>"$TI_PREFIX/releases/v1.0.0/ti-reporter"
expect "rollback to a six-program build with a damaged program is refused" nonzero "$(nonzero "$(run --rollback)")"
all_are "bin untouched by a refusal for a damaged six-program build" v1.1.0
fresh_server
run --engine v1.0.0 >/dev/null
run --engine v1.1.0 >/dev/null
make_six v1.0.0
printf '%s  ti-surprise\n' "$(str_sha surprise)" >>"$TI_PREFIX/releases/v1.0.0/checksums.txt"
expect "rollback to a build listing an unknown program is refused" nonzero "$(nonzero "$(run --rollback)")"
grep -q "ti-surprise" "$work/out" || fail "the refusal does not name the unknown program: $(cat "$work/out")"
all_are "bin untouched by a refusal for an unknown program" v1.1.0
# A build saved with every program (marker "eight") that loses a line is damaged.
fresh_server
run --engine v1.0.0 >/dev/null
run --engine v1.1.0 >/dev/null
grep -v universe-rank "$TI_PREFIX/releases/v1.0.0/checksums.txt" >"$work/six" && mv "$work/six" "$TI_PREFIX/releases/v1.0.0/checksums.txt"
expect "rollback to a full build missing its universe-rank line is refused" nonzero "$(nonzero "$(run --rollback)")"
grep -q "universe-rank is not listed in checksums.txt" "$work/out" || fail "the refusal does not say the build is damaged: $(cat "$work/out")"
# An unknown marker is not trusted as an older build.
fresh_server
run --engine v1.0.0 >/dev/null
run --engine v1.1.0 >/dev/null
make_six v1.0.0
printf 'seven\n' >"$TI_PREFIX/releases/v1.0.0/.programs"
expect "rollback to a build with an unknown marker is refused" nonzero "$(nonzero "$(run --rollback)")"

# The install class is read at run time from the one list: a program of the
# engine class is installed only with --engine, and a class the list does not
# know refuses the run before anything is installed.
sed 's/^ti-reporter auto$/ti-reporter engine/' "$script" >"$work/release-engine-class.sh"
chmod +x "$work/release-engine-class.sh"
grep -qx 'ti-reporter engine' "$work/release-engine-class.sh" || fail "could not give ti-reporter the engine class in a copy"
fresh_server
s=0; "$work/release-engine-class.sh" v1.0.0 >"$work/out" 2>&1 || s=$?
expect "a release with a second engine-class program installs" 0 "$s"
expect "a second engine-class program is not installed without --engine" "echo ti-reporter hand" "$(installed ti-reporter)"
expect "an auto program is installed beside it" "echo ti-dashboard v1.0.0" "$(installed ti-dashboard)"
s=0; "$work/release-engine-class.sh" --engine v1.1.0 >"$work/out" 2>&1 || s=$?
expect "an engine release with a second engine-class program installs" 0 "$s"
expect "a second engine-class program is installed with --engine" "echo ti-reporter v1.1.0" "$(installed ti-reporter)"
sed 's/^ti-reporter auto$/ti-reporter autoo/' "$script" >"$work/release-bad-class.sh"
chmod +x "$work/release-bad-class.sh"
fresh_server
s=0; "$work/release-bad-class.sh" v1.0.0 >"$work/out" 2>&1 || s=$?
expect "a program with an unknown install class refuses the release" nonzero "$(nonzero "$s")"
grep -q "autoo" "$work/out" || fail "the refusal does not name the unknown class: $(cat "$work/out")"
all_are "nothing installed when a class is unknown" hand
s=0; "$work/release-bad-class.sh" --programs >"$work/out" 2>&1 || s=$?
expect "--programs refuses a list with an unknown class" nonzero "$(nonzero "$s")"

# Rollback with no previous build.
fresh_server
expect "rollback with nothing to roll back to is refused" nonzero "$(nonzero "$(run --engine --rollback)")"

# Rollback to a hand-installed build that lacked a program: the programs it
# had are put back, and the one it lacked is left as it is (nothing removed).
fresh_server
rm "$TI_PREFIX/bin/journal-query"
expect "a release over a hand build lacking a program installs" 0 "$(run --engine v1.0.0)"
expect "rollback to a hand build lacking a program succeeds" 0 "$(run --engine --rollback)"
for p in ti-engine ti-reporter ti-dashboard operator; do expect "$p back to the hand build" "echo $p hand" "$(installed "$p")"; done
expect "the program the hand build lacked is left" "echo journal-query v1.0.0" "$(installed journal-query)"

# A rollback whose dashboard does not come back puts the current build back
# and records nothing, so the server still holds the build state names.
fresh_server
run --engine v1.2.0 >/dev/null || true
run --engine v1.1.0 >/dev/null
run --engine v1.2.0 >/dev/null || true
# current is v1.1.0, previous is the hand build; make the previous bad.
fake_program "$TI_PREFIX/releases/initial/ti-dashboard" "echo BAD"
(cd "$TI_PREFIX/releases/initial" && : >checksums.txt && for p in $programs; do printf '%s  %s\n' "$(sha "$p")" "$p" >>checksums.txt; done)
expect "a rollback whose dashboard does not return fails" nonzero "$(nonzero "$(run --engine --rollback)")"
grep -qi "dashboard" "$work/out" || fail "the rollback failure does not name the dashboard"
all_are "a failed rollback puts the current build back" v1.1.0
expect "current is still v1.1.0 after a failed rollback" v1.1.0 "$(state current)"
expect "previous is still initial after a failed rollback" initial "$(state previous)"

# Releasing the previous build's tag again, when its dashboard then fails,
# keeps that build's folder, so --rollback still works.
fresh_server
run --engine v1.3.0 >/dev/null
run --engine v1.1.0 >/dev/null
expect "previous is v1.3.0" v1.3.0 "$(state previous)"
fake_program "$work/rel/v1.3.0/ti-dashboard" "echo BAD"
reseal v1.3.0
expect "re-releasing the previous tag with a bad dashboard fails" nonzero "$(nonzero "$(run --engine v1.3.0)")"
all_are "the failed re-release puts v1.1.0 back" v1.1.0
test -d "$TI_PREFIX/releases/v1.3.0" || fail "the previous build's folder was removed by a failed release"
expect "rollback after the failed re-release succeeds" 0 "$(run --engine --rollback)"
all_are "rollback to the kept v1.3.0" v1.3.0
make_release v1.3.0

# gh is installed pinned, like every other download the server trusts: one file
# at a fixed address, by its SHA-256, both in versions.env. GitHub's apt
# repository offers only its newest version, so a version pinned there stops
# being installable at gh's next release.
book=$repo/docs/runbooks/lightsail-deployment.md
# shellcheck source=/dev/null
( . "$repo/deploy/versions.env"
  [[ ${GH_VERSION:-} =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || exit 1
  [[ ${GH_DEB_SHA256:-} =~ ^[0-9a-f]{64}$ ]] || exit 1
  test "${GH_DEB_URL:-}" = "https://github.com/cli/cli/releases/download/v$GH_VERSION/gh_${GH_VERSION}_linux_amd64.deb" ) ||
  fail "versions.env does not pin gh's version, address and SHA-256"
grep -Fq 'sudo rm -f /etc/apt/sources.list.d/github-cli.list /etc/apt/keyrings/githubcli-archive-keyring.gpg' "$book" ||
  fail "the runbook does not remove the gh package repository an earlier set-up added"
if grep -Eq 'apt install gh|cli\.github\.com/packages' "$book"; then fail "the runbook installs gh from a package repository, not the pinned file"; fi
# The runbook's own command, run in a fake checkout with stand-ins for wget
# and sudo: the pinned file is installed and held, and any other
# file installs nothing.
# shellcheck disable=SC2016  # the backticks are the runbook's
gh_command=$(grep -oE '`\. deploy/versions\.env && [^`]*GH_DEB_SHA256[^`]*`' "$book" | tr -d '`' || true)
test -n "$gh_command" || fail "the runbook has no command that installs gh from the pinned file"
mkdir -p "$work/ghbin" "$work/ghbook/deploy"
# shellcheck disable=SC2016  # the stand-ins expand these, not this script
printf '%s\n' '#!/bin/sh' 'while [ "$1" != -O ]; do shift; done' 'cp "$GH_FAKE_FILE" "$2"' >"$work/ghbin/wget"
# shellcheck disable=SC2016  # as above
printf '%s\n' '#!/bin/sh' 'echo "$*" >>"$GH_SUDO_LOG"' >"$work/ghbin/sudo"
if ! command -v sha256sum >/dev/null 2>&1; then printf '%s\n' '#!/bin/sh' 'exec shasum -a 256 "$@"' >"$work/ghbin/sha256sum"; fi
chmod 755 "$work/ghbin"/*
echo "the pinned package" >"$work/gh-good"
echo "another package" >"$work/gh-other"
printf 'GH_DEB_URL=https://example.invalid/gh.deb\nGH_DEB_SHA256=%s\n' "$(sha "$work/gh-good")" >"$work/ghbook/deploy/versions.env"
run_gh_command() { # FILE that wget delivers
  : >"$work/gh-sudo"
  ( cd "$work/ghbook" && PATH="$work/ghbin:$PATH" TMPDIR="$work" GH_FAKE_FILE=$1 GH_SUDO_LOG=$work/gh-sudo bash -c "$gh_command" ) >/dev/null 2>&1
}
run_gh_command "$work/gh-good" || fail "the runbook's gh command fails on the pinned file"
grep -Eq '^apt install .*/gh\.deb$' "$work/gh-sudo" || fail "the runbook's gh command does not install the checked file"
expect "the runbook's gh command lifts an earlier hold first, so it can also upgrade" "apt-mark unhold gh" "$(head -1 "$work/gh-sudo")"
expect "the runbook's gh command holds gh last" "apt-mark hold gh" "$(tail -1 "$work/gh-sudo")"
if run_gh_command "$work/gh-other"; then fail "the runbook's gh command succeeds on a file that is not the pinned one"; fi
test ! -s "$work/gh-sudo" || fail "the runbook's gh command runs '$(head -1 "$work/gh-sudo")' on a file that is not the pinned one"
server_manual=$repo/docs/manual/server.md
for doc in "$book" "$server_manual"; do
  grep -Fq 'ti-release --status' "$doc" || fail "$doc does not point to ti-release --status"
  if grep -Fq 'ti-release <tag>` for the tag you expect' "$doc"; then fail "$doc still probes the installed build with ti-release <tag>"; fi
  grep -Fq '.rescue-<tag>.1' "$doc" || [ "$doc" = "$server_manual" ] || fail "$doc names the wrong first extra rescue folder"
done
# shellcheck disable=SC2016  # the runbook holds a literal backtick
if grep -Fq '(or `.rescue-<tag>.2`' "$book"; then fail "the runbook names .rescue-<tag>.2 as the first extra rescue"; fi
if grep -Fq 'rename the copy to something else' "$book"; then fail "the runbook advises a rename that a later release deletes"; fi
grep -Fq '.aside-<tag>' "$book" || fail "the runbook does not name a dot-prefixed place to move the copy aside"
if grep -Fq 'refuses to start until that copy is dealt with' "$book" "$server_manual"; then fail "a doc says a rescue folder blocks a run"; fi
if grep -Fq -- '--unverified' "$book" && grep -F -- '--unverified' "$book" | grep -Fq 'sudo ti-release'; then fail "the runbook offers --unverified on the server"; fi

# The release workflow: tags only (no deploy on a merge), every action pinned
# by commit SHA, the attestation step present, no build cache (the attested
# programs are built from source), and valid to actionlint when installed.
wf=$repo/.github/workflows/release.yml
grep -Eq '^on:' "$wf" || fail "the release workflow has no trigger"
if grep -Eq 'branches:|pull_request|workflow_call|schedule:' "$wf"; then fail "the release workflow runs on more than a version tag"; fi
grep -q 'run: scripts/release-tag/check-release-tag.sh$' "$wf" || fail "the release workflow does not check its tag"
grep -q 'refs/tags/v\*) ;;' "$repo/scripts/release-tag/check-release-tag.sh" || fail "a started release run does not refuse a ref other than a v* tag"
grep -Eq 'tags: \["v\*"\]' "$wf" || fail "the release workflow is not triggered by a v* tag"
grep -q 'actions/attest-build-provenance@' "$wf" || fail "the release workflow does not attest the build"
if grep -E '^\s*(- )?uses:' "$wf" | grep -Ev '@[0-9a-f]{40} #'; then fail "an action in the release workflow is not pinned by SHA"; fi
grep -Eq '^\s+cache: false' "$wf" || fail "the release workflow's setup-go does not turn its cache off"
if grep -Eq 'cache: true|actions/cache@' "$wf"; then fail "the release workflow uses a build cache"; fi
if command -v actionlint >/dev/null 2>&1; then
  (cd "$repo" && actionlint .github/workflows/release.yml) || fail "actionlint rejects the release workflow"
fi
# The tag workflow (docs/manual/server.md, "Tagging a release"): actions
# pinned by SHA, write access only where it tags or starts the release, and
# never a forced push, a tag deletion or a personal token.
tw=$repo/.github/workflows/release-tag.yml
if grep -E '^\s*(- )?uses:' "$tw" | grep -Ev '@[0-9a-f]{40} #'; then fail "an action in the tag workflow is not pinned by SHA"; fi
if grep -Eq -- '--force|-f |--delete|:refs/tags|tag -d|secrets\.' "$tw"; then fail "the tag workflow could move or delete a tag, or uses a secret"; fi
test "$(grep -c 'contents: write' "$tw")" = 1 || fail "the tag workflow grants contents: write outside its tag job"
test "$(grep -c 'actions: write' "$tw")" = 1 || fail "the tag workflow grants actions: write outside its release job"
if grep -Eq 'id-token: write|attestations: write|workflow_call' "$tw"; then fail "the tag workflow calls the release workflow instead of starting it on the tag"; fi
grep -q 'gh workflow run release.yml .*--ref "refs/tags/' "$tw" || fail "the tag workflow does not start the release on the tag"
grep -q 'workflow_dispatch:' "$wf" || fail "the release workflow cannot be started by the tag workflow"
test "$(grep -c 'timeout-minutes:' "$tw")" = 2 || fail "a tag workflow job has no timeout"
grep -q "gh release view \"\$TAG\"" "$tw" || fail "the tag workflow could start a second release for a tag that has one"
grep -q 'gh run list --workflow release.yml' "$tw" || fail "the tag workflow could start a release run twice for a tag"
# A merge that needs no tag still has the last version tag's release checked,
# so a release run that failed is started again by the next merge's run.
# shellcheck disable=SC2016  # the workflow holds a literal $action
grep -Fq 'test "$action" = check' "$tw" || fail "the tag workflow does not check the last version tag's release on a merge that needs no tag"
if command -v actionlint >/dev/null 2>&1; then
  (cd "$repo" && actionlint .github/workflows/release-tag.yml) || fail "actionlint rejects the tag workflow"
fi

fi

if section maintenance; then

# The maintenance window (docs/manual/server.md, "Installing a release"): a
# release opens a window sized to its own worst case, waits for the 1-to-3
# minutes after a 5-minute mark so no reporter firing lands on a program being
# replaced, installs, verifies and closes the window; a release that fails
# closes it too, so what is still broken pages at the reporter's next firing.
lines_of() { grep -E "$1" "$work/ctl.log" | tr '\n' ';'; }
line_no() { grep -n -m1 -E "$1" "$work/ctl.log" | cut -d: -f1; }
fresh_server
expect "a release installs inside a window" 0 "$(TI_RELEASE_NOW=120 run --engine v1.0.0)"
expect "the window is the wait (none at 2 minutes past) plus five minutes, opened once" "MAINT start 300s;" "$(lines_of '^MAINT start')"
expect "the window is closed once" "MAINT end --id 0123456789abcdef;" "$(lines_of '^MAINT end')"
if test "$(line_no '^MAINT start')" -ge "$(line_no '^restart ti-dashboard')"; then fail "the window opened after the install began"; fi
if test "$(line_no '^MAINT end')" -le "$(line_no '^restart ti-dashboard')"; then fail "the window closed before the install was verified"; fi
expect "no wait when it is already 2 minutes past a mark" "" "$(lines_of '^SLEEP')"
# Seconds past the 5-minute mark -> seconds to wait for the :01 point, and the
# window that wait makes: 0 -> 60; 30 -> 30; 60..239 -> none; 240 -> 120; 299 -> 61.
n=0
for pair in "0 60" "30 30" "59 1" "60 0" "239 0" "240 120" "299 61"; do
  read -r past want <<<"$pair"
  fresh_server
  n=$((n + 1))
  expect "release at $past s past a mark installs" 0 "$(TI_RELEASE_NOW=$((1000 * 300 + past)) run --engine v1.0.0)"
  if test "$want" -eq 0; then
    expect "no wait at $past s past a mark" "" "$(lines_of '^SLEEP')"
  else
    expect "wait at $past s past a mark" "SLEEP $want;" "$(lines_of '^SLEEP')"
  fi
  expect "window at $past s past a mark" "MAINT start $((want + 300))s;" "$(lines_of '^MAINT start')"
  asked=$(grep -E '^MAINT start' "$work/ctl.log" | sed 's/^MAINT start \([0-9]*\)s$/\1/')
  if ! test "$asked" -le 1800 2>/dev/null || ! test "$asked" -ge 1; then fail "the window ti-release asked for at $past s past a mark is '$asked' seconds, outside 1 to 1800"; fi
  if test "$(line_no '^SLEEP')" != "" && test "$(line_no '^SLEEP')" -ge "$(line_no '^restart ti-dashboard')"; then fail "the install began before the wait at $past s"; fi
done
# A release that fails verification (the dashboard does not stay up) closes
# the window as well.
fresh_server
expect "a failed release is nonzero" nonzero "$(nonzero "$(run --engine v1.2.0)")"
expect "a failed release closes the window" "MAINT end --id 0123456789abcdef;" "$(lines_of '^MAINT end')"
# The put-back path: the final line comes after the window's close and the
# lock's removal, and names a close or a removal that failed
# (docs/manual/server.md, "If a release fails part way").
out_line="ti-release: release v1.2.0 not installed; the previous build (initial) was put back"
w_alert="; ALERT: the maintenance window could not be closed"
k_alert="; ALERT: the release lock could not be removed"
lockd() { test -e "$TI_PREFIX/releases/.lock" && echo kept || echo removed; }
last_is() { # description want file
  expect "$1: the last line" "$2" "$(tail -1 "$3")"
}
no_owner_alert() { if grep -Fq "cannot confirm ownership" "$1"; then fail "$2 gives a false ownership ALERT: $(cat "$1")"; fi; }
fresh_server
expect "put-back outcome follows the window close" 1 "$(FAKE_MAINT_TRACE=1 run --engine v1.2.0)"
last_is "put-back outcome follows the window close" "$out_line" "$work/out"
end_at=$(grep -n -m1 '^MAINT end' "$work/out" | cut -d: -f1)
out_at=$(grep -n -Fx -m1 "$out_line" "$work/out" | cut -d: -f1)
if test -z "$end_at" || test -z "$out_at" || test "$end_at" -ge "$out_at"; then fail "the outcome came before the window close: $(cat "$work/out")"; fi
expect "put-back outcome follows the window close: the lock" removed "$(lockd)"
no_owner_alert "$work/out" "a plain put-back"
# after_close WHAT: the window's close is logged before the last line.
after_close() {
  local end_at last_at
  end_at=$(grep -n -m1 '^MAINT end' "$work/out" | cut -d: -f1)
  last_at=$(wc -l <"$work/out" | tr -d ' ')
  if test -z "$end_at" || test "$end_at" -ge "$last_at"; then fail "$1: the outcome came before the window close: $(cat "$work/out")"; fi
}
# An unfinished recovery and a failed one also end on the outcome, after the
# close and the lock's removal.
fresh_server
fake_program "$TI_PREFIX/bin/ti-dashboard" "echo BAD"
expect "put-back outcome (unfinished) follows cleanup" 1 "$(FAKE_MAINT_TRACE=1 run v1.2.0)"
last_is "put-back outcome (unfinished) follows cleanup" "ti-release: release v1.2.0 not installed; the previous build (initial) was not fully put back: recovery is unfinished: the dashboard could not be confirmed active; the programs in $TI_PREFIX/bin may not all be the previous build's. See the WARNING or ALERT above" "$work/out"
after_close "put-back outcome (unfinished) follows cleanup"
expect "put-back outcome (unfinished) follows cleanup: the lock" removed "$(lockd)"
# lose_setup: a six-program build whose kept healer copy is lost during the
# run, so the put-back fails (docs/manual/server.md, "Upgrading from the
# six-program ti-release").
lose_setup() {
  fresh_server
  run --engine v1.0.0 >/dev/null
  make_six v1.0.0
  fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal previous"
  cat >"$work/stub/systemctl-lose" <<STUB
#!/bin/bash
if test "\$1" = restart; then rm -f "$TI_PREFIX/releases/v1.0.0/.ti-gateway-heal-installed"; fi
exec "$work/stub/systemctl" "\$@"
STUB
  chmod +x "$work/stub/systemctl-lose"
}
lose_line="ti-release: release v1.2.0 not installed; the previous build (v1.0.0) could NOT be put back"
lose_setup
expect "put-back outcome (could NOT) follows cleanup" 1 "$(FAKE_MAINT_TRACE=1 TI_SYSTEMCTL=$work/stub/systemctl-lose run v1.2.0)"
case $(tail -1 "$work/out") in
  "$lose_line; the programs in $TI_PREFIX/bin may be a mix of builds. See the ALERT above and run sudo ti-release"*"<a good tag>") ;;
  *) fail "put-back outcome (could NOT) follows cleanup: the last line is not the outcome: $(cat "$work/out")" ;;
esac
after_close "put-back outcome (could NOT) follows cleanup"
expect "put-back outcome (could NOT) follows cleanup: the lock" removed "$(lockd)"
lose_setup
expect "could NOT with stalled close and stuck lock: both named" 1 "$(TI_RELEASE_CLOSE_WAIT=1 FAKE_MAINT_HANG=1 FAKE_RM_FAIL=$TI_PREFIX/releases/.lock/pid TI_SYSTEMCTL=$work/stub/systemctl-lose run v1.2.0)"
if test $(($(date +%s) - $(cat "$work/ctl.log.hang"))) -ge 15; then fail "could NOT with a stalled close: not stopped within 15 seconds"; fi
case $(tail -1 "$work/out") in
  "$lose_line; "*"<a good tag>$w_alert$k_alert") ;;
  *) fail "could NOT with stalled close and stuck lock: both are not named last: $(cat "$work/out")" ;;
esac
expect "could NOT with stalled close and stuck lock: the lock" kept "$(lockd)"
# The kept-build note comes before the window ALERT.
fresh_server
expect "note: v1.0.0 installs" 0 "$(run --engine v1.0.0)"
expect "note: v1.1.0 installs" 0 "$(run --engine v1.1.0)"
expect "put-back outcome keeps the kept-build note first" 1 "$(FAKE_MAINT_FAIL=end FAKE_MV_FAIL=$TI_PREFIX/releases/v1.0.0 FAKE_MV_FAIL_N=2 run --engine v1.0.0)"
last_is "put-back outcome keeps the kept-build note first" "ti-release: release v1.0.0 not recorded; the previous build (v1.1.0) was put back; ALERT: the kept build is at $TI_PREFIX/releases/.rescue-v1.0.0$w_alert" "$work/out"
test -f "$TI_PREFIX/releases/.rescue-v1.0.0/checksums.txt" || fail "the kept build was deleted"
rm -f "$TI_PREFIX/releases/v1.0.0.failed-once"
# A borrowed window is not closed and names no close.
fresh_server
expect "put-back in a borrowed window names no close" 1 "$(FAKE_MAINT_OPEN=1 run --engine v1.2.0)"
last_is "put-back in a borrowed window names no close" "$out_line" "$work/out"
expect "put-back in a borrowed window: no close" 0 "$(grep -c '^MAINT end' "$work/ctl.log" || true)"
fresh_server
expect "maintenance end fails: the outcome names it" 1 "$(FAKE_MAINT_FAIL=end run --engine v1.2.0)"
last_is "maintenance end fails: the outcome names it" "$out_line$w_alert" "$work/out"
expect "maintenance end fails: tried once" 1 "$(grep -c '^MAINT end' "$work/ctl.log" || true)"
expect "maintenance end fails: the lock" removed "$(lockd)"
fresh_server
expect "stalled close is stopped and counts as failed" 1 "$(TI_RELEASE_CLOSE_WAIT=1 FAKE_MAINT_HANG=1 run --engine v1.2.0)"
if test $(($(date +%s) - $(cat "$work/ctl.log.hang"))) -ge 15; then fail "a stalled close was not stopped within 15 seconds"; fi
last_is "stalled close is stopped and counts as failed" "$out_line$w_alert" "$work/out"
expect "stalled close: tried once" 1 "$(grep -c '^MAINT end' "$work/ctl.log" || true)"
fresh_server
expect "lock removal fails (stuck lock): the outcome names it" 1 "$(FAKE_RM_FAIL=$TI_PREFIX/releases/.lock/pid run --engine v1.2.0)"
last_is "lock removal fails (stuck lock): the outcome names it" "$out_line$k_alert" "$work/out"
test -f "$TI_PREFIX/releases/.lock/pid" || fail "the stuck lock's pid file is gone"
no_owner_alert "$work/out" "a stuck lock"
fresh_server
expect "scratch removal fails: prepare" 0 "$(run v1.0.0)"
expect "scratch removal fails: lock kept and named" 1 "$(FAKE_MV_FAIL=$TI_PREFIX/bin/ti-dashboard FAKE_RM_FAIL=$TI_PREFIX/releases/.staging run --rollback)"
last_is "scratch removal fails: lock kept and named" "ti-release: not rolled back: initial did not install or the dashboard did not come back (check journalctl -u ti-dashboard); the current build (v1.0.0) was put back$k_alert" "$work/out"
expect "scratch removal fails: the lock" kept "$(lockd)"
rm -f "$TI_PREFIX/bin/ti-dashboard.failed-once"
fresh_server
expect "ownership unconfirmed at cleanup: named once" 1 "$(FAKE_MAINT_TAKEOVER=pid run --engine v1.2.0)"
last_is "ownership unconfirmed at cleanup: named once" "$out_line$k_alert" "$work/out"
expect "ownership unconfirmed at cleanup: one ALERT" 1 "$(grep -c 'ALERT: cannot confirm ownership' "$work/out" || true)"
expect "ownership unconfirmed at cleanup: the lock left as found" 99999 "$(cat "$TI_PREFIX/releases/.lock/pid")"
fresh_server
expect "close fails and scratch removal fails" 1 "$(FAKE_MAINT_FAIL=end FAKE_RM_FAIL=$TI_PREFIX/releases/.replaced run --engine v1.2.0)"
last_is "close fails and scratch removal fails" "$out_line$w_alert$k_alert" "$work/out"
expect "close fails and scratch removal fails: the lock" kept "$(lockd)"
fresh_server
expect "lock folder cannot be removed: the outcome names it" 1 "$(FAKE_MAINT_TAKEOVER=stray run --engine v1.2.0)"
last_is "lock folder cannot be removed: the outcome names it" "$out_line$k_alert" "$work/out"
test ! -e "$TI_PREFIX/releases/.lock/pid" || fail "the pid file of a lock folder that cannot be removed is still there"
no_owner_alert "$work/out" "a lock folder that cannot be removed"
expect "a lock folder left behind refuses the next run" 1 "$(run --engine v1.0.0)"
says "a lock folder left behind refuses the next run" "another ti-release is running"
expect "a lock folder left behind: nothing installed" "echo ti-dashboard hand" "$(installed ti-dashboard)"
# Break output on entry, after the first application rename, or when the exit
# trap is cleared (docs/manual/server.md, "If a release fails part way").
# A pipe with no reader is fd 7 of a launcher that first checks SIGPIPE is not
# ignored (a canary), so the case cannot pass vacuously.
cat >"$work/stream-release" <<'WRAP'
#!/bin/bash
exec /bin/bash -c '
  case $FAKE_STREAM in
    start-closed) exec 1>&- ;;
    start-readonly) exec 1</dev/null ;;
    start-nopipe) exec 1>&7 ;;
    swap-nopipe|put-back-nopipe)
      mv() {
        command mv "$@" || return 1
        if test "${*: -1}" = "$TI_PREFIX/bin/ti-reporter"; then
          unset -f mv
          echo "STREAM $FAKE_STREAM" >>"$FAKE_CTL_LOG"
          exec 1>&7
          # A log as the last command must leave the rename successful.
          if test "$FAKE_STREAM" = swap-nopipe; then log "reporter installed"; fi
        fi
      } ;;
  esac
  trap() {
    if test "$#" = 2 && test "$1" = - && test "$2" = EXIT && [[ $FAKE_STREAM == std* ]]; then
      echo "STREAM $FAKE_STREAM" >>"$FAKE_CTL_LOG"
      case $FAKE_STREAM in
        stdout-closed) exec 1>&- ;;
        stderr-closed) exec 2>&- ;;
        stdout-nopipe) exec 1>&7 ;;
        stderr-nopipe) exec 2>&7 ;;
      esac
    fi
    builtin trap "$@"
  }
  source "$0"
' "$@"
WRAP
chmod +x "$work/stream-release"
stream_run() { # MODE ARGS...: the status; stdout in out.1, stderr in out.2
  local mode=$1 s=0
  shift
  case $mode in
    *nopipe) FAKE_STREAM=$mode timeout --foreground -k 5 60 python3 -I -c '
import os, signal, subprocess, sys
r, w = os.pipe()
os.close(r)
os.dup2(w, 7)
os.close(w)
signal.signal(signal.SIGPIPE, signal.SIG_DFL)
c = subprocess.run(["/bin/bash", "-c", "printf x >&7"], pass_fds=(7,), restore_signals=False, stdout=subprocess.DEVNULL)
if c.returncode != -13:
    sys.exit("SIGPIPE is ignored here; the case would pass vacuously")
os.execv(sys.argv[1], sys.argv[1:])
' "$work/stream-release" "$script" "$@" >"$work/out.1" 2>"$work/out.2" || s=$? ;;
    *) FAKE_STREAM=$mode timeout --foreground -k 5 60 "$work/stream-release" "$script" "$@" >"$work/out.1" 2>"$work/out.2" || s=$? ;;
  esac
  if grep -Fq "SIGPIPE is ignored here" "$work/out.2"; then fail "SIGPIPE is ignored here; the case would pass vacuously"; fi
  echo "$s"
}
streamed() { grep -Fxq "STREAM $1" "$work/ctl.log" || fail "$2: the case did not break the stream"; }
# A real rollback target, even at a quiet mark when there is no wait to log.
# Each copy starts without the persistent flock file so even a lock taken
# and released before the refusal is visible.
fresh_server
expect "stdout setup" 0 "$(run --engine v1.0.0)"
mv "$TI_PREFIX" "$work/baseline"
rm "$work/baseline/releases/.install.flock"
stdout_refused() {
  local stream=$1 s what="$1 at ${TI_RELEASE_NOW}s: ${*:2}"
  shift
  fresh_server
  cp -R "$work/baseline/." "$TI_PREFIX/"
  s=$(stream_run "$stream" "$@")
  expect "$what" 1 "$s"
  grep -Fq "nothing replaced" "$work/out.2" || fail "$what: missing refusal: $(cat "$work/out.2")"
  diff -r "$work/baseline/releases" "$TI_PREFIX/releases" || fail "$what: changed locks, marks or records"
  diff -r "$work/baseline/bin" "$TI_PREFIX/bin" || fail "$what: replaced programs"
  if grep -q '^MAINT' "$work/ctl.log"; then fail "$what: reached maintenance"; fi
}
for past in 0 120; do
  for stream in start-closed start-nopipe; do
    TI_RELEASE_NOW=$past stdout_refused "$stream" v1.1.0
    TI_RELEASE_NOW=$past stdout_refused "$stream" --engine v1.1.0
    TI_RELEASE_NOW=$past stdout_refused "$stream" --auto-only v1.1.0
    TI_RELEASE_NOW=$past stdout_refused "$stream" --confirm "$work/stub/sleep" v1.1.0
    TI_RELEASE_NOW=$past stdout_refused "$stream" --auto-only --confirm "$work/stub/sleep" v1.1.0
    TI_RELEASE_NOW=$past stdout_refused "$stream" --rollback
    TI_RELEASE_NOW=$past stdout_refused "$stream" --engine --rollback
  done
done
stdout_refused start-readonly --engine v1.1.0

fresh_server
expect "reader lost before put-back" 1 "$(TI_RELEASE_WAIT=1 stream_run put-back-nopipe --engine v1.2.0)"
streamed put-back-nopipe "reader lost before put-back"
last_is "reader lost before put-back" "$out_line" "$work/out.2"
all_are "reader lost before put-back" hand
test ! -e "$TI_PREFIX/releases/.engine-before/pending" || fail "put-back left pending"
test ! -e "$TI_PREFIX/releases/installing" || fail "put-back left installing"
expect "put-back: lock" removed "$(lockd)"
expect "put-back: closed" "MAINT end --id 0123456789abcdef;" "$(lines_of '^MAINT end')"

fresh_server
cp -R "$work/baseline/." "$TI_PREFIX/"
fake_program "$TI_PREFIX/bin/operator" "echo wrong"
expect "reader lost before match_operator" 0 "$(stream_run swap-nopipe v1.1.0)"
streamed swap-nopipe "reader lost before match_operator"
expect "operator repaired" "echo operator v1.0.0" "$(installed operator)"
expect "reporter installed" "echo ti-reporter v1.1.0" "$(installed ti-reporter)"
expect "swap: current" v1.1.0 "$(state current)"
expect "swap: previous" v1.0.0 "$(state previous)"
test ! -e "$TI_PREFIX/releases/installing" || fail "swap left installing"
expect "swap: lock" removed "$(lockd)"
expect "swap: closed" "MAINT end --id 0123456789abcdef;" "$(lines_of '^MAINT end')"

# After reader loss the operator still needs the close ALERT on success and
# the names of retained copies on failure (server.md, "If a release fails part way").
fresh_server
expect "reader lost before failed close" 0 "$(FAKE_MAINT_FAIL=end stream_run swap-nopipe --engine v1.0.0)"
streamed swap-nopipe "reader lost before failed close"
grep -Fq "ALERT: the maintenance window could not be closed; it ends" "$work/out.2" || fail "reader lost: no close ALERT on stderr"
if grep -Fq "reporter installed" "$work/out.2"; then fail "reader lost: progress went to stderr"; fi
expect "reader lost before failed close: lock" removed "$(lockd)"

fresh_server
cp -R "$work/baseline/." "$TI_PREFIX/"
expect "prepare kept copies" 0 "$(run --auto-only v1.1.0)"
kept=$TI_PREFIX/releases/v1.1.0/.starter-installed
expect "reader lost before unfinished recovery" 1 "$(TI_RELEASE_WAIT=1 FAKE_RM_FAIL="@($TI_PREFIX/releases/installing|$kept?(.sha256))" stream_run put-back-nopipe v1.2.0)"
streamed put-back-nopipe "reader lost before unfinished recovery"
test -f "$kept" && test -f "$kept.sha256" && test -f "$TI_PREFIX/releases/installing" || fail "reader lost: missing retained copy, checksum or mark"
grep -Fq "WARNING: could not remove $TI_PREFIX/releases/installing" "$work/out.2" || fail "reader lost: no mark WARNING on stderr"
grep -Fq "ALERT: these copies kept with v1.1.0 could not be removed, nor their checksums: $kept;" "$work/out.2" || fail "reader lost: no retained copy ALERT on stderr"
tail -1 "$work/out.2" | grep -Fq "recovery is unfinished" || fail "reader lost: missing final recovery outcome"
expect "reader lost before unfinished recovery: lock" removed "$(lockd)"

fresh_server
expect "closed stdout: cleanup still runs and the outcome names the close" 1 "$(FAKE_MAINT_FAIL=end stream_run stdout-closed --engine v1.2.0)"
streamed stdout-closed "closed stdout"
last_is "closed stdout" "$out_line$w_alert" "$work/out.2"
expect "closed stdout: the lock" removed "$(lockd)"
if grep -Fq "maintenance window could not be closed; it ends" "$work/out.1"; then fail "the close ALERT reached a closed stdout"; fi
no_owner_alert "$work/out.2" "closed stdout"
fresh_server
expect "closed stderr: lock still removed, exit 1" 1 "$(stream_run stderr-closed --engine v1.2.0)"
streamed stderr-closed "closed stderr"
expect "closed stderr: the lock" removed "$(lockd)"
expect "closed stderr: one close" 1 "$(grep -c '^MAINT end' "$work/ctl.log" || true)"
if grep -Fq "$out_line" "$work/out.2"; then fail "the outcome reached a closed stderr"; fi
fresh_server
expect "closed stderr with a stuck lock: lock kept, exit 1" 1 "$(FAKE_RM_FAIL=$TI_PREFIX/releases/.lock/pid stream_run stderr-closed --engine v1.2.0)"
streamed stderr-closed "closed stderr with a stuck lock"
test -f "$TI_PREFIX/releases/.lock/pid" || fail "closed stderr with a stuck lock: the pid file is gone"
test ! -e "$TI_PREFIX/releases/.staging" || fail "closed stderr with a stuck lock: cleanup was skipped"
fresh_server
expect "stdout with no reader during the close: lock still removed" 1 "$(FAKE_MAINT_FAIL=end stream_run stdout-nopipe --engine v1.2.0)"
streamed stdout-nopipe "stdout with no reader during the close"
last_is "stdout with no reader during the close" "$out_line$w_alert" "$work/out.2"
expect "stdout with no reader during the close: the lock" removed "$(lockd)"
no_owner_alert "$work/out.2" "stdout with no reader during the close"
fresh_server
expect "stdout with no reader during the lock check: outcome still printed" 1 "$(FAKE_MAINT_TAKEOVER=pid stream_run stdout-nopipe --engine v1.2.0)"
streamed stdout-nopipe "stdout with no reader during the lock check"
last_is "stdout with no reader during the lock check" "$out_line$k_alert" "$work/out.2"
expect "stdout with no reader during the lock check: the lock left as found" 99999 "$(cat "$TI_PREFIX/releases/.lock/pid")"
fresh_server
expect "stderr with no reader: outcome attempted once, exit 1" 1 "$(FAKE_MAINT_FAIL=end FAKE_RM_FAIL=$TI_PREFIX/releases/.lock/pid stream_run stderr-nopipe --engine v1.2.0)"
streamed stderr-nopipe "stderr with no reader"
grep -Fq "ALERT: the maintenance window could not be closed; it ends" "$work/out.1" || fail "stderr with no reader: no close ALERT on stdout: $(cat "$work/out.1")"
test -f "$TI_PREFIX/releases/.lock/pid" || fail "stderr with no reader: the stuck pid file is gone"
# A stalled close that honours TERM is stopped at TI_RELEASE_CLOSE_WAIT, not
# 5 seconds later by KILL, although the put-back path ignores TERM: timeout
# gives the close it runs its own TERM back.
fresh_server
expect "a close that honours TERM is stopped at the wait" 1 "$(TI_RELEASE_CLOSE_WAIT=1 FAKE_MAINT_HANG=term run --engine v1.2.0)"
if test $(($(date +%s) - $(cat "$work/ctl.log.hang"))) -ge 4; then fail "a close that honours TERM ran past TI_RELEASE_CLOSE_WAIT=1 to the KILL"; fi
last_is "a close that honours TERM" "$out_line$w_alert" "$work/out"
# Start in a separate session with the signal enabled, including INT, which
# a background shell job can inherit ignored. Signal only the child we hold.
for sig in TERM HUP INT; do
  fresh_server
  s=0
  TI_RELEASE_CLOSE_WAIT=3 FAKE_MAINT_HANG=1 python3 -I -c '
import os, signal, subprocess, sys, time
sig = getattr(signal, "SIG" + sys.argv[1])
signal.signal(sig, signal.SIG_DFL)
run = subprocess.Popen(sys.argv[3:], start_new_session=True)
try:
    for _ in range(200):
        if os.path.exists(sys.argv[2]):
            run.send_signal(sig)
            break
        if run.poll() is not None:
            break
        time.sleep(0.1)
    else:
        sys.exit("the close never stalled")
    sys.exit(run.wait(timeout=20))
finally:
    if run.poll() is None:
        run.kill()
        run.wait()
' "$sig" "$work/ctl.log.hang" /bin/bash -s "$sig" "$script" --engine v1.2.0 >"$work/out" 2>&1 <<'WRAP' || s=$?
# Bash cannot set a trap for a signal ignored on entry.
trap : "$1"
[[ $(trap -p "$1") == *:* ]] || { echo "$1 ignored on entry"; exit 2; }
trap - "$1"
# Bash can defer INT while waiting for timeout. Record the release shell's
# disposition at the close (server.md, "If a release fails part way").
sig=$1
timeout() {
  trap -p "$sig" >>"$FAKE_CTL_LOG"
  command timeout "$@"
}
source "$2" "${@:3}"
WRAP
  test -e "$work/ctl.log.hang" || fail "$sig during a stalled close: the close never stalled"
  grep -Fxq "trap -- '' SIG$sig" "$work/ctl.log" || fail "$sig is not ignored at the start of the close"
  expect "$sig during a stalled close: exit 1" 1 "$s"
  last_is "$sig during a stalled close" "$out_line$w_alert" "$work/out"
  expect "$sig during a stalled close: the lock" removed "$(lockd)"
done
# The normal exit trap: a failed or stalled close still removes the lock.
fresh_server
expect "success with a failed close still removes the lock" 0 "$(FAKE_MAINT_FAIL=end run --engine v1.0.0)"
expect "success with a failed close: the lock" removed "$(lockd)"
fresh_server
expect "success with a stalled close still removes the lock" 0 "$(TI_RELEASE_CLOSE_WAIT=1 FAKE_MAINT_HANG=1 run --engine v1.0.0)"
if test $(($(date +%s) - $(cat "$work/ctl.log.hang"))) -ge 15; then fail "a stalled close after a success was not stopped within 15 seconds"; fi
says "success with a stalled close" "ALERT: the maintenance window could not be closed"
expect "success with a stalled close: the lock" removed "$(lockd)"
# The close's deadline is checked before anything is locked or opened.
for bad in 0 26 01 -1 --help 1x 1.5 ""; do
  fresh_server
  expect "TI_RELEASE_CLOSE_WAIT out of range refuses before anything is installed ('$bad')" 1 "$(TI_RELEASE_CLOSE_WAIT=$bad run --engine v1.0.0)"
  says "TI_RELEASE_CLOSE_WAIT='$bad'" "TI_RELEASE_CLOSE_WAIT must be 1 to 25 seconds in decimal without leading zeros; nothing installed"
  expect "TI_RELEASE_CLOSE_WAIT='$bad': no window" "" "$(lines_of '^MAINT start')"
  expect "TI_RELEASE_CLOSE_WAIT='$bad': no lock" removed "$(lockd)"
  expect "TI_RELEASE_CLOSE_WAIT='$bad': nothing installed" "echo ti-dashboard hand" "$(installed ti-dashboard)"
done
for good in 1 25; do
  fresh_server
  expect "TI_RELEASE_CLOSE_WAIT=$good is accepted" 0 "$(TI_RELEASE_CLOSE_WAIT=$good run --engine v1.0.0)"
done
# Without timeout(1) nothing is installed: PATH in its order, but each folder
# that holds a timeout is replaced by links to everything else in it.
fresh_server
farm_path='' i=0
IFS=: read -r -a dirs <<<"$PATH"
for d in "${dirs[@]}"; do
  if test -e "$d/timeout"; then
    i=$((i + 1))
    rm -rf "$work/farm$i"
    mkdir "$work/farm$i"
    for f in "$d"/*; do test "${f##*/}" = timeout || ln -s "$f" "$work/farm$i/${f##*/}"; done
    d=$work/farm$i
  fi
  farm_path+="${farm_path:+:}$d"
done
expect "no timeout, no install" 1 "$(PATH=$farm_path run --engine v1.0.0)"
says "no timeout" "timeout is required to bound the maintenance window's close and is not installed; nothing installed"
expect "no timeout: no lock" removed "$(lockd)"
expect "no timeout: no window" "" "$(lines_of '^MAINT start')"
expect "no timeout: nothing installed" "echo ti-dashboard hand" "$(installed ti-dashboard)"
# A refusal after the window opened closes it too (an engine goes mid-restart
# just before the swap).
fresh_server
expect "a late refusal is nonzero" nonzero "$(nonzero "$(FAKE_ENGINE_BUSY_FROM=2 run --engine v1.0.0)")"
expect "a late refusal closes the window it opened" "MAINT start 300s;MAINT end --id 0123456789abcdef;" "$(lines_of '^MAINT (start|end)')"
# A window that cannot be opened stops the install before it begins.
fresh_server
expect "no window, no install" nonzero "$(nonzero "$(FAKE_MAINT_FAIL=start run --engine v1.0.0)")"
expect "nothing installed without a window" "echo ti-dashboard hand" "$(installed ti-dashboard)"
if grep -q '^restart' "$work/ctl.log"; then fail "something was restarted without a window"; fi
# Without the script beside it, ti-release says how to install it.
fresh_server
expect "no ti-maintenance, no install" nonzero "$(nonzero "$(TI_MAINTENANCE=$work/stub/no-such-maintenance run --engine v1.0.0)")"
grep -q "ti-maintenance" "$work/out" || fail "the refusal does not name ti-maintenance: $(cat "$work/out")"
expect "nothing installed without ti-maintenance" "echo ti-dashboard hand" "$(installed ti-dashboard)"
# A window the owner opened by hand is used, not replaced, extended or ended.
fresh_server
expect "a release inside a hand-opened window installs" 0 "$(FAKE_MAINT_OPEN=1 run --engine v1.0.0)"
expect "it opens no window of its own" "" "$(lines_of '^MAINT (start|end)')"
expect "and no maintenance end of any form ran" 0 "$(grep -c '^MAINT end' "$work/ctl.log" || true)"
grep -q "already open" "$work/out" || fail "ti-release does not say it is using the open window: $(cat "$work/out")"
fresh_server
expect "a failed release inside a hand-opened window is nonzero" nonzero "$(nonzero "$(FAKE_MAINT_OPEN=1 run --engine v1.2.0)")"
expect "a failed release leaves the hand-opened window alone" "" "$(lines_of '^MAINT (start|end)')"
# A hand-opened window that ends before the swap is not relied on: ti-release
# opens a window of its own right before it installs, and ends only that one.
fresh_server
expect "a release whose borrowed window expired still installs" 0 "$(FAKE_MAINT_OPEN=first run --engine v1.0.0)"
expect "it opens a window of its own once the borrowed one is gone" "MAINT start 300s;" "$(lines_of '^MAINT start')"
expect "it ends only its own window, by id" "MAINT end --id 0123456789abcdef;" "$(lines_of '^MAINT end')"
if test "$(line_no '^MAINT start')" -ge "$(line_no '^restart ti-dashboard')"; then fail "the window of its own was opened after the install began"; fi
# A borrowed window with little left is waited out, not relied on: ti-release
# needs 120 seconds of window before it swaps, waits for a shorter one to end,
# then opens a window of its own; never two at once.
fresh_server
expect "a release in a window with 30 seconds left installs" 0 "$(FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=30 run --engine v1.0.0)"
expect "it waited for the short window to end" "SLEEP 31;" "$(lines_of '^SLEEP')"
expect "then opened one of its own" "MAINT start 300s;" "$(lines_of '^MAINT start')"
if test "$(line_no '^SLEEP')" -ge "$(line_no '^MAINT start')"; then fail "its own window was opened before the short one ended"; fi
fresh_server
expect "a release in a window with 120 seconds left installs" 0 "$(FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=120 run --engine v1.0.0)"
expect "120 seconds is enough" "" "$(lines_of '^MAINT (start|end)')"
# A window that appears between the check and the start (start is refused,
# status 3) is checked again: with enough left it is used, with too little it
# is waited out and replaced by one of our own.
fresh_server
expect "a release when a window appears with 600 seconds left" 0 "$(FAKE_MAINT_START3=600 run --engine v1.0.0)"
expect "the window that appeared is checked, used and no maintenance end of any form ran" 0 "$(grep -c '^MAINT end' "$work/ctl.log" || true)"
expect "it asked how long was left" 1 "$(grep -c '^MAINT left' "$work/ctl.log")"
fresh_server
expect "a release when a window appears with 30 seconds left" 0 "$(FAKE_MAINT_START3=30 run --engine v1.0.0)"
expect "it waited the short one out" "SLEEP 31;" "$(lines_of '^SLEEP')"
expect "it then started its own, ending only that one" "MAINT end --id 0123456789abcdef;" "$(lines_of '^MAINT end')"
# The same when it is the start after the wait that is refused: the short
# window that appeared is not enough either, so it is waited out in turn.
fresh_server
expect "a release when a short window appears during the wait" 0 "$(FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=30 FAKE_MAINT_START3=40 run --engine v1.0.0)"
expect "both short windows were waited out" "SLEEP 31;SLEEP 41;" "$(lines_of '^SLEEP')"
fresh_server
expect "windows that keep appearing short stop the release" nonzero "$(nonzero "$(FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=30 FAKE_MAINT_START3=40 FAKE_MAINT_START3_ALWAYS=1 run --engine v1.0.0)")"
expect "nothing installed" "echo ti-dashboard hand" "$(installed ti-dashboard)"
# An engine that starts restarting during the wait is caught: the guard is
# asked again after the wait, right before the swap.
fresh_server
expect "an engine that goes mid-restart during the wait is refused" nonzero "$(nonzero "$(FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=30 FAKE_BUSY_AFTER_SLEEP=1 run --engine v1.0.0)")"
expect "nothing installed after the wait" "echo ti-dashboard hand" "$(installed ti-dashboard)"
# A window this run did not open is never ended, however the run goes.
fresh_server
expect "a failed release in a borrowed window is nonzero" nonzero "$(nonzero "$(FAKE_MAINT_OPEN=1 run --engine v1.2.0)")"
expect "a borrowed window is not ended: no maintenance end of any form ran" 0 "$(grep -c '^MAINT end' "$work/ctl.log" || true)"
# A rollback is an install too.
fresh_server
expect "a first release" 0 "$(run --engine v1.0.0)"
expect "a second release" 0 "$(run --engine v1.1.0)"
: >"$work/ctl.log"
expect "a rollback" 0 "$(run --engine --rollback)"
expect "a rollback opens a window" "MAINT start 300s;" "$(lines_of '^MAINT start')"
expect "a rollback closes it" "MAINT end --id 0123456789abcdef;" "$(lines_of '^MAINT end')"
# --install puts ti-maintenance beside ti-release.
grep -Fq 'ti-maintenance' "$script" || fail "release.sh does not mention ti-maintenance"
# shellcheck disable=SC2016  # the script holds a literal $here
grep -Fq 'install -m 0755 "$here/maintenance.sh" /usr/local/sbin/ti-maintenance' "$script" || fail "--install does not install ti-maintenance"

# The installed reporter unit names the host watch units; a previous build
# whose reporter refuses those names is not rolled back to, and one whose
# reporter knows them is (docs/manual/server.md, "The network watchdog").
watch_units='ti-cpu-steal.service,ti-network-watchdog.service'
mkdir -p "$work/units"
export TI_UNIT_DIR=$work/units
for known in none ti-cpu-steal ti-network-watchdog both; do
  rm -f "$work/units/ti-reporter@.service"
  fresh_server
  text=$known
  if test "$known" = both; then text="ti-cpu-steal|ti-network-watchdog"; fi
  fake_program "$work/rel/v1.0.0/ti-reporter" "echo ti-reporter v1.0.0 $text"
  reseal v1.0.0
  expect "a first release" 0 "$(run --engine v1.0.0)"
  expect "a second release" 0 "$(run --engine v1.1.0)"
  printf '[Service]\nExecStart=/x/ti-reporter -resolve-units ti-memory.service,%s\n' "$watch_units" >"$work/units/ti-reporter@.service"
  if test "$known" = both; then
    expect "a rollback to a reporter that knows the watch units" 0 "$(run --rollback)"
    continue
  fi
  expect "a rollback to a reporter that knows $known of the watch units" 1 "$(run --rollback)"
  grep -q 'its ti-reporter does not know' "$work/out" || fail "the watch-unit refusal does not say why: $(cat "$work/out")"
  expect "the refused rollback changed nothing" "echo ti-reporter v1.1.0" "$(installed ti-reporter)"
  # Without current, previous alone stops rollback before anything changes
  # (docs/manual/server.md, "Release state").
  rm "$TI_PREFIX/releases/current"
  expect "a rollback with no current build" 1 "$(run --rollback)"
  says "a rollback with no current build" "current is missing but previous exists"
done
make_release v1.0.0
# Installing a tag by name has the same check, made before anything changes: an
# older tag is refused, also as a server's first release, and a newer one that
# knows the names installs.
printf '[Service]\nExecStart=/x/ti-reporter -resolve-units ti-memory.service,%s\n' "$watch_units" >"$work/units/ti-reporter@.service"
make_release v1.5.0
fake_program "$work/rel/v1.5.0/ti-reporter" "echo ti-reporter v1.5.0 ti-cpu-steal|ti-network-watchdog"
make_release v1.4.1
fake_program "$work/rel/v1.4.1/ti-reporter" "echo ti-reporter v1.4.1 ti-network-watchdog"
reseal v1.4.1
reseal v1.5.0
fresh_server
expect "a first release that does not know the watch units" 1 "$(run v1.0.0)"
grep -q 'its ti-reporter does not know' "$work/out" || fail "the first release's refusal does not say why: $(cat "$work/out")"
expect "the refused first release recorded nothing" none "$(state current)"
all_are "the refused first release" hand
expect "a newer tag that knows the watch units" 0 "$(run v1.5.0)"
expect "the newer tag's reporter" "echo ti-reporter v1.5.0 ti-cpu-steal|ti-network-watchdog" "$(installed ti-reporter)"
# v1.0.0 knows neither name, v1.4.1 only the network watchdog's.
for older in v1.0.0 v1.4.1; do
  : >"$work/ctl.log"
  expect "the older tag $older" 1 "$(run "$older")"
  grep -q 'its ti-reporter does not know ti-cpu-steal' "$work/out" || fail "the refusal of $older does not say why: $(cat "$work/out")"
  expect "the refused $older changed nothing" "echo ti-reporter v1.5.0 ti-cpu-steal|ti-network-watchdog" "$(installed ti-reporter)"
  expect "the refused $older is not recorded" v1.5.0 "$(state current)"
  if grep -qE '^(restart|MAINT start)' "$work/ctl.log"; then fail "the refused $older opened a window or restarted the dashboard"; fi
done
# A server whose reporter unit does not name them rolls back as before.
printf '[Service]\nExecStart=/x/ti-reporter -resolve-units ti-memory.service\n' >"$work/units/ti-reporter@.service"
fresh_server
expect "a first release" 0 "$(run --engine v1.0.0)"
expect "a second release" 0 "$(run --engine v1.1.0)"
expect "a rollback with the older reporter unit" 0 "$(run --rollback)"
export TI_UNIT_DIR=$work/no-units

fi

# Installing by class and the tag each program is on (docs/manual/server.md,
# "Installing by class").
class_programs() { "$script" --programs | awk -v c="$1" '$2 == c { print $1 }'; }
auto=$(class_programs auto) weekend=$(class_programs weekend)
# on DESCRIPTION AUTO WEEKEND [ENGINE]: the build each class's programs hold.
on() {
  local p
  for p in $auto; do expect "$1: $p" "echo $p $2" "$(installed "$p")"; done
  for p in $weekend; do expect "$1: $p" "echo $p $3" "$(installed "$p")"; done
  for p in ti-engine operator; do expect "$1: $p" "echo $p ${4:-hand}" "$(installed "$p")"; done
}
# tags DESCRIPTION AUTO WEEKEND [ENGINE]: what --installed says, as each class's tag.
tags() {
  local want='' p c
  while read -r p c; do
    case $c in auto) c=$2 ;; weekend) c=$3 ;; *) c=${4:-unknown} ;; esac
    want="$want$p $c"$'\n'
  done < <("$script" --programs)
  expect "$1: --installed succeeds" 0 "$(run --installed)"
  expect "$1: --installed" "${want%$'\n'}" "$(cat "$work/out")"
}
# asks DESCRIPTION NOW NEWEST CODE NAMES: the automatic-install decision, given
# --installed's own output (docs/manual/server.md, "Automatic installs").
asks() {
  local s=0
  "$script" --programs >"$work/programs.txt"
  "$script" --installed >"$work/installed.txt"
  python3 "$repo/deploy/auto_install.py" --now "$2" --newest "$3" --installed "$work/installed.txt" --programs "$work/programs.txt" \
    --calendar "$repo/adapter/marketdata/nyse_calendar.py" --kill-switch "$work/no-kill-switch" >"$work/answer" 2>"$work/reason" || s=$?
  expect "$1: the decision ($(cat "$work/reason"))" "$4" "$s"
  expect "$1: the programs" "$5" "$(xargs <"$work/answer")"
}
wednesday=2026-12-16T16:00:00Z saturday=2026-12-19T16:00:00Z
auto_names=$(xargs <<<"$auto") weekend_names=$(xargs <<<"$weekend")

old_state() { rm -f "$TI_PREFIX"/releases/*/.tags "$TI_PREFIX/releases/moved"; }

if section classes; then

# Refusal before a download preserves even earlier scratch and pending
# (docs/manual/server.md, "Installing by class").
refuse_repeat() {
  local label=$1 reason=$2
  shift 2
  mkdir -p "$TI_PREFIX/releases/.staging"
  echo partial >"$TI_PREFIX/releases/.staging/ti-reporter"
  server_files >"$work/before"
  : >"$work/curl.log"
  : >"$work/ctl.log"
  expect "$label" 1 "$(RELEASE_TIMEOUT=90 run "$@")"
  says "$label" "$reason"
  if grep -Fq "nothing to do" "$work/out"; then fail "$label skipped the install"; fi
  test ! -s "$work/curl.log" || fail "$label fetched the release"
  if grep -Eq '^(MAINT start|restart)' "$work/ctl.log"; then fail "$label started the install"; fi
  server_files >"$work/after"
  cmp -s "$work/before" "$work/after" || fail "$label changed the server"
}

fresh_server
expect "prepare a tag without an operator source" 0 "$(run v1.0.0)"
mkdir -p "$TI_PREFIX/releases/.engine-before"
: >"$TI_PREFIX/releases/.engine-before/pending"
for p in ti-reporter ti-gateway-heal; do
  file=$TI_PREFIX/bin/$p
  for damage in link 0644 directory-link directory fifo changed-0644; do
    if test "$p" = ti-gateway-heal && test "$damage" != link && test "$damage" != 0644; then continue; fi
    mv "$file" "$file.target"
    why="is not a regular file or could not be read"
    case $damage in
      link) ln -s "$file.target" "$file"; why="is a symbolic link" ;;
      directory-link) ln -s "$work" "$file"; why="is a symbolic link" ;;
      directory) mkdir "$file" ;;
      fifo) mkfifo "$file" ;;
      0644|changed-0644)
        cp "$file.target" "$file"
        if test "$damage" = changed-0644; then echo changed >>"$file"; fi
        chmod 0644 "$file"; why="has mode 0644, not 0755" ;;
    esac
    what="same tag over $p with $damage"
    refuse_repeat "$what" "$file $why" v1.0.0
    case $damage in
      directory|fifo) says "$what" "Check the entry" ;;
      *) says "$what" "install -T -m 0755 $TI_PREFIX/releases/v1.0.0/$p $file" ;;
    esac
    if test "$p" = ti-gateway-heal; then
      expect "--auto-only leaves $p with $damage" 0 "$(run --auto-only v1.0.0)"
      says "--auto-only leaves $p with $damage" "already installed; nothing to do"
    fi
    if test "$damage" = directory; then rmdir "$file"; else rm "$file"; fi
    mv "$file.target" "$file"
  done
done

# A failed read cannot authorize the shortcut even when it printed the
# expected digest or tag. Allow check_dir's first checksum read to succeed
# (docs/manual/server.md, "Installing by class").
mkdir -p "$work/shim-read"
cat >"$work/shim-read/awk" <<'SHIM'
#!/bin/bash
PATH=${PATH#*:}
awk "$@" || exit 1
if test "${2:-}" = f=ti-reporter && test "${4:-}" = "$TI_PREFIX/releases/v1.0.0/$FAIL_READ"; then
  test "$FAIL_READ" = checksums.txt && test ! -e "$FAKE_CTL_LOG.first-read" || exit 2
  : >"$FAKE_CTL_LOG.first-read"
fi
SHIM
cat >"$work/shim-read/python3" <<'SHIM'
#!/bin/bash
PATH=${PATH#*:}
if test "${4:-}" = "$TI_PREFIX/bin/ti-reporter" && test "${6:-}" = program; then
  case $FAIL_READ in
    program) exit 2 ;;
    after-digest) python3 "$@"; exit 2 ;;
  esac
fi
# Allow preflight and check_tags, then fail the shortcut's lookup.
if test "$FAIL_READ" = presence && test "${4:-}" = "$TI_PREFIX/releases/v1.0.0/.tags"; then
  echo lookup >>"$FAKE_CTL_LOG.lookups"
  if test "$(wc -l <"$FAKE_CTL_LOG.lookups")" -gt 2; then exit 2; fi
fi
exec python3 "$@"
SHIM
chmod +x "$work/shim-read/"*
for record in checksums.txt .tags program after-digest presence; do
  what="same tag with a failed read of $record"
  case $record in
    program|after-digest) why="$TI_PREFIX/bin/ti-reporter is not a regular file or could not be read" ;;
    presence)
      # The held-back tag differs even though the installed bytes match.
      saved=$TI_PREFIX/releases/v1.0.0/.tags
      cp "$saved" "$work/original-tags"
      awk '$1 == "ti-gateway-heal" { $2 = "v0.9.0" } { print }' "$work/original-tags" >"$saved"
      why="could not inspect $saved" ;;
    *) why="of ti-reporter could not be read from $TI_PREFIX/releases/v1.0.0/$record" ;;
  esac
  FAIL_READ=$record PATH=$work/shim-read:$PATH refuse_repeat "$what" "$why" v1.0.0
  test -f "$TI_PREFIX/releases/.engine-before/pending" || fail "$what removed pending"
  if test "$record" = presence; then mv "$work/original-tags" "$saved"; fi
done

fake_program "$TI_PREFIX/bin/journal-query" "echo journal-query by hand"
expect "same tag over different bytes" 0 "$(run v1.0.0)"
says "same tag over different bytes" "journal-query: changed"
on "same tag over different bytes" v1.0.0 v1.0.0
expect "same tag after replacing different bytes" 0 "$(run v1.0.0)"
says "same tag after replacing different bytes" "already installed; nothing to do"

# A held-back program cannot claim the incoming tag with its older digest
# (server.md, Installing by class).
fresh_server
expect "install the weekend programs" 0 "$(run v1.0.0)"
expect "hold back the weekend programs" 0 "$(run --auto-only v1.1.0)"
saved=$TI_PREFIX/releases/v1.1.0
awk '$1 == "ti-gateway-heal" { $2 = "v1.3.0" } { print }' "$saved/.tags" >"$work/relabelled"
mv "$work/relabelled" "$saved/.tags"
expect "held-back program claims the incoming tag" 1 "$(run --auto-only v1.3.0)"
says "held-back program claims the incoming tag" "the tag list $TI_PREFIX/releases/.staging/.tags is damaged"
test ! -e "$TI_PREFIX/releases/v1.3.0" || fail "published a build with contradictory tags"
expect "current after refusing contradictory tags" v1.1.0 "$(state current)"
expect "previous after refusing contradictory tags" v1.0.0 "$(state previous)"
on "after refusing contradictory tags" v1.1.0 v1.0.0

# A weekday install moves the auto class and leaves the rest; the weekend
# programs stay due until Saturday's install of the same tag.
fresh_server
tags "no release yet" unknown unknown
run v1.0.0 >/dev/null
tags "a whole release" v1.0.0 v1.0.0
expect "--auto-only installs" 0 "$(FAKE_ENGINE_ACTIVE=ti-engine@boost run --auto-only v1.1.0)"
says "--auto-only" "ti-gateway-start was left on v1.0.0"
on "--auto-only" v1.1.0 v1.0.0
tags "--auto-only" v1.1.0 v1.0.0
expect "--auto-only leaves BUILD" hand-build "$(cat "$TI_PREFIX/bin/BUILD")"
asks "weekday after --auto-only" "$wednesday" v1.1.0 11 ""
asks "Saturday after --auto-only" "$saturday" v1.1.0 10 "$weekend_names"
asks "weekday with a newer release" "$wednesday" v1.3.0 10 "$auto_names"
expect "status after --auto-only" 0 "$(run --status)"
says "status after --auto-only" "  ti-reporter: v1.1.0"
says "status after --auto-only" "  ti-gateway-heal: v1.0.0"
says "status after --auto-only" "  ti-engine: unknown"
expect "--auto-only again" 0 "$(run --auto-only v1.1.0)"
says "--auto-only again" "already installed; nothing to do"
expect "the whole tag on Saturday" 0 "$(run v1.1.0)"
on "the whole tag on Saturday" v1.1.0 v1.1.0
tags "the whole tag on Saturday" v1.1.0 v1.1.0
asks "nothing left on Saturday" "$saturday" v1.1.0 0 ""
expect "previous after both halves" v1.0.0 "$(state previous)"
expect "rollback after both halves" 0 "$(run --rollback)"
on "rollback after both halves" v1.0.0 v1.0.0
tags "rollback after both halves" v1.0.0 v1.0.0
expect "the whole tag again" 0 "$(run v1.1.0)"
expect "the whole tag when nothing is held" 0 "$(run v1.1.0)"
says "the whole tag when nothing is held" "already installed; nothing to do"

# Two weekday installs, then a whole one: each rollback puts back exactly the
# programs its install moved, with their tags, though the weekend programs'
# own build folder is gone.
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run --auto-only v1.3.0 >/dev/null
test ! -d "$TI_PREFIX/releases/v1.0.0" || fail "v1.0.0's folder was kept"
on "two weekday installs" v1.3.0 v1.0.0
tags "two weekday installs" v1.3.0 v1.0.0
for p in $weekend; do fake_program "$TI_PREFIX/bin/$p" "echo $p own"; done
expect "rollback of a weekday install" 0 "$(run --rollback)"
on "rollback never moves what the install left" v1.1.0 own
tags "a hand-changed program" v1.1.0 unknown
asks "a hand-changed program" "$saturday" v1.3.0 1 ""
for p in $weekend; do cp "$work/rel/v1.0.0/$p" "$TI_PREFIX/bin/$p"; done
tags "the program put right" v1.1.0 v1.0.0
expect "forward again" 0 "$(run --rollback)"
on "forward again" v1.3.0 v1.0.0
tags "forward again" v1.3.0 v1.0.0
expect "the same tag whole" 0 "$(run v1.3.0)"
on "the same tag whole" v1.3.0 v1.3.0
expect "rollback to a weekday build" 0 "$(run --rollback)"
on "rollback to a weekday build" v1.1.0 v1.0.0
tags "rollback to a weekday build" v1.1.0 v1.0.0
expect "forward to the whole build" 0 "$(run --rollback)"
on "forward to the whole build" v1.3.0 v1.3.0
tags "forward to the whole build" v1.3.0 v1.3.0

# A failed install puts back what it moved, and only that.
for how in --auto-only whole; do
  fresh_server
  run v1.0.0 >/dev/null
  run --auto-only v1.1.0 >/dev/null
  if test "$how" = whole; then s=$(run v1.2.0); else s=$(run "$how" v1.2.0); fi
  expect "a failed $how install" 1 "$s"
  on "a failed $how install" v1.1.0 v1.0.0
  tags "a failed $how install" v1.1.0 v1.0.0
  expect "a failed $how install records nothing" v1.1.0 "$(state current)"
done

# A server from before the tags: the release's own programs are known by their
# checksums, and the hand-built engine and operator are unknown. A program that
# is not the recorded build's is unknown too, so the decision refuses.
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
old_state
tags "the old state" v1.1.0 v1.1.0
asks "the old state" "$wednesday" v1.3.0 10 "$auto_names"
test -z "$(find "$TI_PREFIX/releases" -name .tags)" || fail "--installed wrote to the server"
expect "--auto-only over the old state" 0 "$(run --auto-only v1.3.0)"
on "--auto-only over the old state" v1.3.0 v1.1.0
tags "--auto-only over the old state" v1.3.0 v1.1.0
expect "rollback to the old state" 0 "$(run --rollback)"
on "rollback to the old state" v1.1.0 v1.1.0
tags "rollback to the old state" v1.1.0 v1.1.0
old_state
expect "rollback with no tags at all" 0 "$(run --rollback)"
on "rollback with no tags moves every class but the engine's" v1.3.0 v1.3.0
fake_program "$TI_PREFIX/bin/ti-gateway-heal" "echo ti-gateway-heal other"
asks "an old state with another program" "$saturday" v1.4.0 1 ""
fresh_server
expect "--auto-only as the first release" 0 "$(run --auto-only v1.0.0)"
on "--auto-only as the first release" v1.0.0 hand
tags "--auto-only as the first release" v1.0.0 unknown

# A current build with no record of a program can't show the installed one is
# its own, so installing its tag again puts that program in, once
# (docs/manual/server.md, "Installing by class").
unrecorded() { # MAKE_SIX: v1.1.0 as that ti-release saved it, the other two by hand
  local p
  fresh_server
  run v1.0.0 >/dev/null
  run v1.1.0 >/dev/null
  "$1" v1.1.0
  old_state
  for p in ti-gateway-heal universe-rank; do fake_program "$TI_PREFIX/bin/$p" "echo $p own"; done
}
# A program held back on an earlier tag has no repair source in the current
# build: its verified copy there is the newer tag's, not the recorded one
# (docs/manual/server.md, "Installing by class").
what="same tag over a held-back program with the wrong mode"
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
expect "$what setup" 0 "$(run --auto-only v1.3.0)"
on "$what setup" v1.3.0 v1.1.0
file=$TI_PREFIX/bin/ti-gateway-start
chmod 0644 "$file"
refuse_repeat "$what" "$file has mode 0644, not 0755" v1.3.0
says "$what" "is recorded on another tag"
if grep -Fq "sudo install" "$work/out"; then fail "$what offered the newer tag's copy"; fi
chmod 0755 "$file"
for saved in make_six make_six_full_sums; do
  unrecorded "$saved"
  run --installed >/dev/null
  for p in ti-gateway-heal universe-rank; do says "$saved: no record of $p" "$p unknown"; done
  # Even an entry this build never carried must be safe before a
  # repeat can fetch anything (docs/manual/server.md, "Installing by class").
  file=$TI_PREFIX/bin/universe-rank
  mv "$file" "$file.target"
  ln -s "$file.target" "$file"
  refuse_repeat "$saved: same tag over linked universe-rank" "$file is a symbolic link" --auto-only v1.1.0
  rm "$file"
  mv "$file.target" "$file"
  chmod 0644 "$file"
  refuse_repeat "$saved: same tag over mode-0644 universe-rank" "$file has mode 0644, not 0755" --auto-only v1.1.0
  if grep -Fq "install -T -m 0755 $TI_PREFIX/releases/v1.1.0/universe-rank" "$work/out"; then fail "$saved offered a missing repair source"; fi
  if test "$saved" = make_six; then
    what="same tag with an unlisted regular repair source"
    kept=$TI_PREFIX/releases/v1.1.0/universe-rank
    fake_program "$kept" "echo unverified"
    refuse_repeat "$what" "$file has mode 0644, not 0755" --auto-only v1.1.0
    says "$what" "restore a verified regular file with mode 0755 by hand"
    if grep -Fq "sudo install" "$work/out"; then fail "$what offered unverified bytes"; fi
    rm "$kept"
  fi
  chmod 0755 "$file"
  expect "$saved: the same tag" 0 "$(run v1.1.0)"
  on "$saved: the same tag" v1.1.0 v1.1.0
  tags "$saved: the same tag" v1.1.0 v1.1.0
  expect "$saved: the same tag once more" 0 "$(run v1.1.0)"
  says "$saved: the same tag once more" "already installed; nothing to do"
  expect "$saved: the rollback after it" 0 "$(run --rollback)"
  on "$saved: the rollback after it" v1.0.0 v1.0.0

  unrecorded "$saved"
  expect "$saved: the same tag fails" 1 "$(FAKE_MV_FAIL=$TI_PREFIX/bin/ti-dashboard run v1.1.0)"
  for p in ti-gateway-heal universe-rank; do expect "$saved: $p is put back" "echo $p own" "$(installed "$p")"; done

  # --auto-only still leaves the weekend program, and does not repeat itself.
  unrecorded "$saved"
  expect "$saved: --auto-only" 0 "$(run --auto-only v1.1.0)"
  expect "$saved: --auto-only moves universe-rank" "echo universe-rank v1.1.0" "$(installed universe-rank)"
  expect "$saved: --auto-only leaves ti-gateway-heal" "echo ti-gateway-heal own" "$(installed ti-gateway-heal)"
  expect "$saved: --auto-only once more" 0 "$(run --auto-only v1.1.0)"
  says "$saved: --auto-only once more" "already installed; nothing to do"
  expect "$saved: the whole tag after --auto-only" 0 "$(run v1.1.0)"
  on "$saved: the whole tag after --auto-only" v1.1.0 v1.1.0
done
# With the build's own records gone nothing can be checked or put back, so the
# run refuses.
for gone in records folder; do
  fresh_server
  run v1.0.0 >/dev/null
  run v1.1.0 >/dev/null
  fake_program "$TI_PREFIX/bin/ti-reporter" "echo ti-reporter own"
  d=$TI_PREFIX/releases/v1.1.0
  if test "$gone" = records; then rm "$d/checksums.txt" "$d/.tags"; why="failed its checksums"; else rm -r "$d"; why="is missing"; fi
  before_hash=$(cat "$TI_PREFIX"/bin/* | shasum -a 256)
  for how in "v1.1.0" "--auto-only v1.1.0"; do
    # shellcheck disable=SC2086  # the arguments are split on purpose
    expect "$how with the build's $gone gone" 1 "$(run $how)"
    says "$how with the build's $gone gone" "$why"
    says "$how with the build's $gone gone" "nothing installed"
  done
  expect "programs with the build's $gone gone" "$before_hash" "$(cat "$TI_PREFIX"/bin/* | shasum -a 256)"
  expect "current with the build's $gone gone" v1.1.0 "$(state current)"
done

# An install killed partway: no program is said to be on a build it is not on,
# at every point, and the next install recovers.
for how in --auto-only whole; do
  for at in bin/ti-dashboard bin/ti-gateway-heal releases/previous releases/current; do
    if test "$how$at" = --auto-onlybin/ti-gateway-heal; then continue; fi
    fresh_server
    run v1.0.0 >/dev/null
    run --auto-only v1.1.0 >/dev/null
    if test "$how" = whole; then cmd=(v1.3.0); else cmd=("$how" v1.3.0); fi
    expect "$how killed at $at" 137 "$(FAKE_MV_KILL=$TI_PREFIX/$at run "${cmd[@]}" 2>/dev/null)"
    expect "--installed after $how killed at $at" 0 "$(run --installed)"
    while read -r p t; do
      if test "$t" != unknown; then expect "$how killed at $at: $p's tag is its build" "echo $p $t" "$(installed "$p")"; fi
    done <"$work/out"
    grep -q '^ti-reporter unknown$' "$work/out" || fail "$how killed at $at: ti-reporter is not unknown"
    asks "$how killed at $at" "$saturday" v1.3.0 1 ""
    rm -r "$TI_PREFIX/releases/.lock"
    expect "$how again after a kill at $at" 0 "$(run "${cmd[@]}")"
    if test "$how" = whole; then w=v1.3.0; else w=v1.0.0; fi
    on "$how again after a kill at $at" v1.3.0 "$w"
    tags "$how again after a kill at $at" v1.3.0 "$w"
    expect "rollback after a kill at $at" 0 "$(run --rollback)"
    on "rollback after a kill at $at" v1.1.0 v1.0.0
    tags "rollback after a kill at $at" v1.1.0 v1.0.0
  done
done
# A whole install killed partway is not finished by --auto-only, which would
# leave the weekend programs it had replaced.
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
expect "a whole install killed after its swaps" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/previous run v1.3.0 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
expect "--auto-only after it" 1 "$(run --auto-only v1.3.0)"
says "--auto-only after it" "nothing installed"
expect "the whole tag after it" 0 "$(run v1.3.0)"
expect "rollback after it" 0 "$(run --rollback)"
on "rollback after it" v1.1.0 v1.0.0
tags "rollback after it" v1.1.0 v1.0.0
# A failed retry of a whole install killed after it replaced the starter puts
# back the starter the killed run kept with the current build, not the one the
# retry found installed (docs/manual/server.md, "If a release fails part way").
# The starter kept is one installed by hand, so it differs from every release's
# and only the kept copy can be the one put back.
what="a failed retry of an install killed after the starter"
fresh_server
run v1.0.0 >/dev/null
fake_program "$TI_PREFIX/bin/ti-gateway-start" "echo ti-gateway-start own"
run --auto-only v1.1.0 >/dev/null
expect "$what: killed" 137 "$(FAKE_MV_KILL=$TI_PREFIX/bin/ti-gateway-heal run v1.3.0 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
test -e "$TI_PREFIX/releases/installing" || fail "$what: the killed run left no mark"
expect "$what: the starter installed" "echo ti-gateway-start v1.3.0" "$(installed ti-gateway-start)"
expect "$what: the starter kept" "echo ti-gateway-start own" "$(tail -1 "$TI_PREFIX/releases/v1.1.0/.starter-installed")"
expect "$what" nonzero "$(nonzero "$(run v1.2.0)")"
says "$what" "was put back"
for p in $auto; do expect "$what: $p" "echo $p v1.1.0" "$(installed "$p")"; done
for p in $weekend; do
  if test "$p" = ti-gateway-start; then want=own; else want=v1.0.0; fi
  expect "$what: $p" "echo $p $want" "$(installed "$p")"
done
test ! -e "$TI_PREFIX/releases/installing" || fail "$what: the mark was kept"

# A rollback undoes exactly what the last install moved, whatever was replaced
# by hand before or after it (docs/manual/server.md, "Installing by class").
hand_weekend() { local p; for p in $weekend; do fake_program "$TI_PREFIX/bin/$p" "echo $p own"; done; }
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
hand_weekend
run --auto-only v1.3.0 >/dev/null
for build in v1.1.0 v1.3.0 v1.1.0; do
  expect "rollback to $build over programs replaced before the install" 0 "$(run --rollback)"
  on "rollback to $build over programs replaced before the install" "$build" own
done
# A copy kept for an earlier install is never put over what was installed since.
for next in "v1.2.0" "--auto-only v1.3.0"; do
  fresh_server
  run v1.0.0 >/dev/null
  run --auto-only v1.1.0 >/dev/null
  run --auto-only v1.3.0 >/dev/null
  hand_weekend
  run --rollback >/dev/null
  # shellcheck disable=SC2086  # the arguments are split on purpose
  s=$(run $next)
  if test "$next" = v1.2.0; then
    expect "a failed whole install over programs replaced by hand" 1 "$s"
  else
    expect "$next over programs replaced by hand" 0 "$s"
    expect "the rollback of $next" 0 "$(run --rollback)"
  fi
  on "after $next and back" v1.1.0 own
done
# After an install or a rollback that died, nothing is rolled back, and only a
# run that replaces all the dead one could have moved goes on.
for dead in v1.3.0 --rollback; do
  for at in bin/ti-gateway-heal releases/previous releases/current releases/moved; do
    fresh_server
    run v1.0.0 >/dev/null
    run --auto-only v1.1.0 >/dev/null
    if test "$dead" = --rollback; then run v1.3.0 >/dev/null; run v1.0.0 >/dev/null; fi
    expect "$dead killed at $at" 137 "$(FAKE_MV_KILL=$TI_PREFIX/$at run "$dead" 2>/dev/null)"
    rm -r "$TI_PREFIX/releases/.lock"
    before_hash=$(cat "$TI_PREFIX"/bin/* | shasum -a 256)
    for refused in --rollback "--auto-only v1.3.0"; do
      # shellcheck disable=SC2086  # the arguments are split on purpose
      expect "$refused after $dead killed at $at" 1 "$(run $refused)"
      says "$refused after $dead killed at $at" "did not finish"
      expect "$refused after $dead killed at $at moves nothing" "$before_hash" "$(cat "$TI_PREFIX"/bin/* | shasum -a 256)"
    done
    expect "status after $dead killed at $at" 0 "$(run --status)"
    says "status after $dead killed at $at" "programs install: UNFINISHED"
    now=$(state current)
    expect "the current tag after $dead killed at $at" 0 "$(run "$now")"
    on "the current tag after $dead killed at $at" "$now" "$now"
    test ! -e "$TI_PREFIX/releases/installing" || fail "the mark of $dead killed at $at was left"
  done
done
# A list of moved programs that is cut short or damaged below its first line is
# refused: following it would leave programs behind and report success.
for damage in header short twice stranger; do
  for list in moved installing; do
    fresh_server
    run v1.0.0 >/dev/null
    run v1.1.0 >/dev/null
    moved=$TI_PREFIX/releases/moved
    case $damage in
      header) head -n 1 "$moved" ;;
      short) sed '$d' "$moved" ;;
      twice) sed '$d' "$moved"; sed -n 2p "$moved" ;;
      stranger) sed '$d' "$moved"; echo ti-stranger ;;
    esac >"$work/list"
    cp "$work/list" "$TI_PREFIX/releases/$list"
    if test "$list" = moved; then refused=--rollback; else refused="--auto-only v1.3.0"; fi
    # shellcheck disable=SC2086  # the arguments are split on purpose
    expect "$refused with the list '$list' damaged ($damage)" 1 "$(run $refused)"
    on "$refused with the list '$list' damaged ($damage)" v1.1.0 v1.1.0
    expect "a newer tag with the list '$list' damaged ($damage)" 0 "$(run v1.3.0)"
    on "a newer tag with the list '$list' damaged ($damage)" v1.3.0 v1.3.0
    expect "the rollback after it ($list, $damage)" 0 "$(run --rollback)"
    on "the rollback after it ($list, $damage)" v1.1.0 v1.1.0
  done
done
# A rollback drops the copies it installed before it makes their build the
# current one, so one that dies leaves none for a later failed install to use.
for at in current moved; do
  fresh_server
  run v1.0.0 >/dev/null
  run --auto-only v1.1.0 >/dev/null
  run v1.3.0 >/dev/null
  for kept in .starter-installed .ti-gateway-heal-installed; do
    test -e "$TI_PREFIX/releases/v1.1.0/$kept" || fail "no copy $kept was kept for the rollback"
  done
  expect "a rollback killed as it writes $at" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/$at run --rollback 2>/dev/null)"
  test -e "$TI_PREFIX/releases/installing" || fail "a rollback killed as it writes $at left no mark"
  for kept in .starter-installed .ti-gateway-heal-installed; do
    test ! -e "$TI_PREFIX/releases/v1.1.0/$kept" || fail "a rollback writes $at with the used copy $kept still there"
  done
done

fi

# The mark is on disk before the first program is replaced, and everything a
# finished run leaves is on disk before the mark goes, so a power cut never
# leaves replaced programs without it (docs/manual/server.md, "Installing by
# class"). The stand-in sync logs, for each path, "PATH REPORTER MARK CURRENT":
# the installed reporter's build, whether the mark is there, and the current
# build at that moment. A flush of .engine-before adds "pending" when the
# engine mark is present. It fails for a line matching FAKE_SYNC_FAIL, and, when
# FAKE_SYNC_GONE names a file, only once that file is gone, and, when
# FAKE_SYNC_PREVIOUS names a build, only while releases/previous names it.
mkdir -p "$work/shim3"
cat >"$work/shim3/sync" <<'SHIM'
#!/bin/bash
if test "${1:-}" = --help; then echo 'Usage: sync [OPTION] [FILE]...'; exit 0; fi
test $# -gt 0 || { echo "sync with no path" >>"$FAKE_SYNC_LOG"; exit 0; }
s=0
for a in "$@"; do
  test -e "$a" || { echo "sync: no $a" >&2; s=1; }
  now=$(tail -1 "$TI_PREFIX/bin/ti-reporter"); mark=unmarked
  if test -e "$TI_PREFIX/releases/installing"; then mark=marked; fi
  line="${a#"$TI_PREFIX"/} ${now##* } $mark $(cat "$TI_PREFIX/releases/current" 2>/dev/null)"
  if test "$a" = "$TI_PREFIX/releases/.engine-before" && test -e "$a/pending"; then line+=" pending"; fi
  echo "$line" >>"$FAKE_SYNC_LOG"
  if test "${TAKE_BIN_LOCK:-}" = yes && test "$a" = "$TI_PREFIX/bin"; then
    echo 999999 >"$TI_PREFIX/releases/.lock/pid"
  fi
  if test -n "${FAIL_CLEAR_AFTER:-}" && test "$a" = "$TI_PREFIX/releases/.engine-before" &&
    test ! -e "$a/pending" && grep -qE "$FAIL_CLEAR_AFTER" "$FAKE_SYNC_LOG"; then
    echo "failed flush after unlink" >&2
    s=1
  fi
  if test "$a" = "$TI_PREFIX/releases/.engine-before" && test ! -e "$a/pending"; then
    case ${PLANT_PENDING:-} in
      file) echo other >"$a/pending" ;;
      link) ln -s "$TI_PREFIX/target" "$a/pending" ;;
      fifo) mkfifo "$a/pending" ;;
    esac
  fi
  # shellcheck disable=SC2053  # FAKE_SYNC_FAIL is a pattern
  if test -n "${FAKE_SYNC_FAIL:-}" && [[ $line == $FAKE_SYNC_FAIL ]] && { test -z "${FAKE_SYNC_GONE:-}" || test ! -e "$FAKE_SYNC_GONE"; } &&
    { test -z "${FAKE_SYNC_PREVIOUS:-}" || test "$(cat "$TI_PREFIX/releases/previous" 2>/dev/null)" = "$FAKE_SYNC_PREVIOUS"; }; then echo "sync: error syncing $a" >&2; s=1; fi
done
exit "$s"
SHIM
chmod +x "$work/shim3/sync"
export FAKE_SYNC_LOG=$work/sync.log
synced() { : >"$FAKE_SYNC_LOG"; PATH="$work/shim3:$PATH" run "$@"; }
flushed() { grep -qxF -- "$2" "$FAKE_SYNC_LOG" || fail "$1: never flushed as '$2'"; }
marked() { test -e "$TI_PREFIX/releases/installing" && echo marked || echo unmarked; }

if section state; then

# A failed first snapshot leaves evidence that blocks a blind retry
# (docs/manual/server.md, "Release state").
fresh_server
release_dir=$TI_PREFIX/releases
expect "first snapshot flush" 1 "$(FAKE_SYNC_FAIL='releases/initial *' synced v1.0.0)"
says "first snapshot flush" "$release_dir/initial was left"
says "first snapshot flush" "sudo ti-release --status before retrying"
test -d "$release_dir/initial" || fail "first snapshot was lost"
expect "retry after failed snapshot" 1 "$(run v1.0.0)"
says "retry after failed snapshot" "current and previous are missing but a saved build exists"
all_are "failed first snapshot" hand

fresh_server
expect "snapshot directory flush after rename" 1 "$(FAKE_SYNC_FAIL='releases hand unmarked initial' synced v1.0.0)"
expect "snapshot already published" initial "$(state current)"
says "snapshot directory flush after rename" "current may already name initial"
says "snapshot directory flush after rename" "sudo ti-release --status before retrying"
if grep -q 'retries are refused' "$work/out"; then fail "snapshot promises refusal after rename"; fi
all_are "snapshot directory flush after rename" hand

# Reinstalling the previous tag as a whole release must preserve its original
# split across classes if recording the move fails (docs/manual/server.md,
# "Installing by class" and "Release state").
fresh_server
expect "prepare weekend programs" 0 "$(run v1.0.0)"
expect "prepare split build" 0 "$(run --auto-only v1.1.0)"
expect "keep split build for rollback" 0 "$(run v1.3.0)"
cp -R "$release_dir/v1.1.0" "$work/split"
cp -R "$TI_PREFIX" "$work/before-reinstall"
expect "previous.new flush on reinstall" 1 "$(FAKE_SYNC_FAIL='releases/previous.new *' synced v1.1.0)"
says "previous.new flush on reinstall" "could not record"
says "previous.new flush on reinstall" "$release_dir/.replaced"
expect "current after failed flush" v1.3.0 "$(state current)"
expect "previous after failed flush" v1.1.0 "$(state previous)"
expect "unfinished after failed flush" marked "$(marked)"
expect "rollback tag kept" v1.1.0 "$(cat "$release_dir/.replaced/TAG")"
for f in .tags .starter-installed .ti-gateway-heal-installed .starter-installed.sha256 .ti-gateway-heal-installed.sha256; do
  cmp -s "$work/split/$f" "$release_dir/.replaced/$f" || fail "previous.new flush lost $f"
done
expect "kept rollback build blocks retry" 1 "$(run v1.3.0)"
says "kept rollback build blocks retry" "$release_dir/.replaced"
says "kept rollback build blocks retry" "Do not move .replaced onto"
says "kept rollback build blocks retry" "Keep both"
test -f "$release_dir/v1.1.0/.tags" || fail "retry lost the new build"

# Only after confirming previous still names the split build, park the
# replacement out of the way and restore the original to the vacant name.
mv "$release_dir/v1.1.0" "$release_dir/.aside-new-v1.1.0"
mv "$release_dir/.replaced" "$release_dir/v1.1.0"
expect "finish current after restoring split previous" 0 "$(run v1.3.0)"
expect "rollback to restored split previous" 0 "$(run --rollback)"
on "restored split previous" v1.1.0 v1.0.0
test -f "$release_dir/.aside-new-v1.1.0/.tags" || fail "parked replacement was lost"

for at in rename final-flush; do
  fresh_server
  cp -R "$work/before-reinstall/." "$TI_PREFIX"
  if test "$at" = rename; then
    expect "exit after replacement rename" 99 "$(FAKE_EXIT_AFTER_MV=$release_dir/.replaced run v1.1.0)"
    expect "exit before recording" v1.3.0 "$(state current)"
    expect "exit preserves previous" v1.1.0 "$(state previous)"
    test ! -e "$release_dir/.replaced/TAG" || fail "exit came after writing TAG"
    test ! -e "$release_dir/.lock" || fail "exit did not run the exit trap"
  else
    expect "replacement final flush" 1 "$(FAKE_SYNC_FAIL='releases/v1.1.0/ti-reporter v1.1.0 marked v1.1.0' synced v1.1.0)"
    says "replacement final flush" "$release_dir/.replaced"
    expect "replacement recorded before final flush" v1.1.0 "$(state current)"
    test -f "$release_dir/v1.1.0/.tags" || fail "final flush lost replacement"
  fi
  expect "$at unfinished" marked "$(marked)"
  for f in .tags .starter-installed .ti-gateway-heal-installed; do
    cmp -s "$work/split/$f" "$release_dir/.replaced/$f" || fail "$at lost original $f"
  done
done

# A temporary name left as a link must never redirect a state write: like
# any link directly in releases it is refused (docs/manual/server.md,
# "Release state").
fresh_server
expect "install before linked temporary records" 0 "$(run v1.0.0)"
for name in current previous; do
  echo preserve >"$work/$name.target"
  ln -s "$work/$name.target" "$release_dir/$name.new"
done
expect "install over linked temporary records" 1 "$(run v1.1.0)"
says "install over linked temporary records" "malformed $release_dir/current.new"
says "install over linked temporary records" "nothing changed"
for name in current previous; do
  expect "$name target" preserve "$(cat "$work/$name.target")"
  test -f "$release_dir/$name" && test ! -L "$release_dir/$name" || fail "published a link as $name"
done

# A bad record must never turn an upgrade into a first install or cost a
# rollback build (docs/manual/server.md, "Release state").
fresh_server
expect "prepare release state" 0 "$(run v1.0.0)"
rm -r "$release_dir/v1.0.0"
server_files >"$work/before"
expect "rollback without the current folder" 1 "$(run --rollback)"
says "rollback without the current folder" "the current build's folder is missing"
server_files >"$work/after"
cmp -s "$work/before" "$work/after" || fail "rollback without the current folder changed the server"

fresh_server
expect "prepare saved releases" 0 "$(run v1.0.0)"
cp -R "$work/rel/v1.1.0" "$release_dir/v1.1.0"
mkdir "$release_dir/.staging"
echo unfinished >"$release_dir/.staging/note"
cp -R "$TI_PREFIX" "$work/saved-server"
# Inject I/O errors even when the test runs as root
# (docs/manual/server.md, "Release state").
export REAL_PYTHON
REAL_PYTHON=$(command -v python3)
cat >"$work/path/python3" <<'STUB'
#!/bin/bash
if test -n "${FAIL_RECORD:-}" && test "${4:-}" = "$FAIL_RECORD"; then
  code=$(printf '%s\n' "$3" | sed "s/$FAIL_AT(/fail_io(/g")
  exec "$REAL_PYTHON" "$1" "$2" "def fail_io(*args, **kwargs): raise OSError('disk error')
$code" "${@:4}"
fi
exec "$REAL_PYTHON" "$@"
STUB
chmod +x "$work/path/python3"
# An early snapshot read failure may release only this run's lock, even
# with keep_replaced inherited (docs/manual/server.md, "Release state").
for inherited in 0 1; do
  fresh_server
  cp -R "$work/saved-server/." "$TI_PREFIX"
  mv "$release_dir/v1.1.0" "$release_dir/.replaced"
  snap=$release_dir/.engine-before/initial
  mkdir -p "$snap"
  engine_set "$snap"
  : >"$snap/checksums.txt"
  what="snapshot read failure with inherited keep_replaced=$inherited"
  server_files >"$work/before"
  expect "$what" 1 "$(keep_replaced=$inherited FAIL_RECORD=$snap/checksums.txt FAIL_AT=f.read run --engine v1.3.0)"
  says "$what" "$snap/checksums.txt changed or could not be checked. Nothing installed."
  if grep -Eq 'release lock|maintenance window' "$work/out"; then fail "$what reported cleanup: $(cat "$work/out")"; fi
  test -d "$release_dir/.replaced" || fail "$what deleted the kept build at .replaced"
  server_files >"$work/after"
  cmp -s "$work/before" "$work/after" || fail "$what changed the saved release state"
done
# Fail a read instead of blocking the rehearsal on a FIFO.
real_awk=$(command -v awk)
cat >"$work/path/awk" <<STUB
#!/bin/bash
if [[ \${*: -1} == */.tags ]] && test -p "\${*: -1}"; then
  echo "read FIFO" >>"$work/fifo-read"
  exit 1
fi
exec "$real_awk" "\$@"
STUB
chmod +x "$work/path/awk"
for bad in linked-current linked-previous stat-current stat-previous orphan-moved moved-stat linked-moved linked-moved-rollback linked-moved-next linked-moved-next-rollback moved-read moved-next-read installing-read linked-entry newline-entry engine-pending-stat engine-snapshot-link engine-snapshot-file engine-before-link open-current-tags read-current-tags tags-open tags-read \
    installing-link neither linked-build damaged-build dangling-auto dangling-rollback linked-mark mark-stat \
    listing build-stat releases-file releases-dangling releases-linked orphan-marker \
    replaced-stat replaced-file replaced-link replaced-dangling tags-stat tags-link tags-dangling tags-fifo current-fifo \
    from to truncated header-nul directory garbage two-lines extra-newline empty symlink dangling dots overlong nul previous rollback missing saved initial \
    open-current read-current open-previous read-previous read-alone; do
  fresh_server
  cp -R "$work/saved-server/." "$TI_PREFIX"
  what="release state: $bad"
  args=(v1.3.0)
  reason="malformed $release_dir/current"
  export FAIL_RECORD='' FAIL_AT=''
  case $bad in
    linked-current | linked-previous | stat-current | stat-previous)
      name=${bad#*-}
      folder=$release_dir/$(state "$name")
      if [[ $bad == linked-* ]]; then
        mv "$folder" "$TI_PREFIX/outside"
        ln -s "$TI_PREFIX/outside" "$folder"
      else
        FAIL_RECORD=$folder FAIL_AT=os.lstat
      fi
      if test "$name" = previous; then args=(--rollback); fi
      reason="malformed $folder" ;;
    from | to | truncated | header-nul | installing-link | neither | linked-build | damaged-build | tags-*)
      cp "$release_dir/current" "$release_dir/previous"
      echo preserve >"$TI_PREFIX/.starter-installed"
      case $bad in
        from) header='.. v1.0.0 1' ;;
        to) header='v1.0.0 .. 1' ;;
        truncated) header='v1.0.0 1' ;;
        header-nul) header='v1.0.0 v1.1.0\000 1' ;;
        neither) header='v1.1.0 v1.3.0 1' ;;
        *) header='v1.0.0 v1.1.0 1' ;;
      esac
      printf '%b\nti-reporter\n' "$header" >"$release_dir/installing"
      case $bad in
        installing-link)
          mv "$release_dir/installing" "$TI_PREFIX/list"
          ln -s "$TI_PREFIX/list" "$release_dir/installing" ;;
        tags-*)
          cp -R "$work/split/." "$release_dir/v1.1.0"
          metadata=$release_dir/v1.1.0/.tags
          case $bad in
            tags-open) FAIL_RECORD=$metadata FAIL_AT=os.open ;;
            tags-read) FAIL_RECORD=$metadata FAIL_AT=f.read ;;
            tags-stat) FAIL_RECORD=$metadata FAIL_AT=os.lstat ;;
            tags-link) mv "$metadata" "$TI_PREFIX/list"; ln -s "$TI_PREFIX/list" "$metadata" ;;
            tags-dangling) rm "$metadata"; ln -s missing "$metadata" ;;
            tags-fifo) rm "$metadata"; mkfifo "$metadata" ;;
          esac ;;
        linked-build | damaged-build)
          echo preserve >"$release_dir/v1.1.0/.starter-installed"
          echo preserve >"$release_dir/v1.1.0/.starter-installed.sha256"
          if test "$bad" = linked-build; then
            mv "$release_dir/v1.1.0" "$TI_PREFIX/outside"
            ln -s "$TI_PREFIX/outside" "$release_dir/v1.1.0"
          else
            echo damaged >"$release_dir/v1.1.0/ti-reporter"
          fi ;;
      esac
      reason="malformed $release_dir/installing"
      if test "$bad" = linked-build; then reason="malformed $release_dir/v1.1.0"; fi ;;
    current-fifo)
      reason="malformed $release_dir/v1.0.0/.tags"
      rm "$release_dir/v1.0.0/.tags"
      mkfifo "$release_dir/v1.0.0/.tags"
      args=(v1.0.0) ;;
    replaced-*)
      reason="malformed $release_dir/.replaced"
      case $bad in
        replaced-stat) cp -R "$work/split" "$release_dir/.replaced"; FAIL_RECORD=$release_dir/.replaced FAIL_AT=os.lstat ;;
        replaced-file) echo preserve >"$release_dir/.replaced" ;;
        replaced-link) ln -s v1.0.0 "$release_dir/.replaced" ;;
        replaced-dangling) ln -s missing "$release_dir/.replaced" ;;
      esac ;;
    orphan-marker | orphan-moved | moved-stat)
      rm "$release_dir/current" "$release_dir/previous"
      rm -r "$release_dir/initial" "$release_dir"/v*
      case $bad in
        orphan-marker)
          printf 'v1.0.0 v1.1.0 1\nti-reporter\n' >"$release_dir/installing"
          cp "$work/rel/v1.1.0/ti-reporter" "$TI_PREFIX/bin/ti-reporter"
          reason="current and previous are missing but installing exists" ;;
        orphan-moved) reason="current and previous are missing but moved exists" ;;
        moved-stat)
          FAIL_RECORD=$release_dir/moved FAIL_AT=os.lstat
          reason="malformed $FAIL_RECORD" ;;
      esac ;;
    linked-moved | linked-moved-rollback)
      # A well-formed list reached through a link is still refused: it may
      # name other programs than the move between these two builds.
      mv "$release_dir/moved" "$TI_PREFIX/list"
      ln -s "$TI_PREFIX/list" "$release_dir/moved"
      if test "$bad" = linked-moved-rollback; then args=(--rollback); fi
      reason="malformed $release_dir/moved" ;;
    linked-moved-next | linked-moved-next-rollback)
      # Recovery would read the next list through the link and rename it
      # into moved, in any mode (docs/manual/server.md, "Release state").
      cp "$release_dir/moved" "$TI_PREFIX/list"
      ln -s "$TI_PREFIX/list" "$release_dir/moved.next"
      if test "$bad" = linked-moved-next-rollback; then args=(--rollback); fi
      reason="malformed $release_dir/moved.next" ;;
    moved-read | moved-next-read)
      # A list that cannot be read must not read as absent.
      FAIL_RECORD=$release_dir/moved FAIL_AT=f.read
      if test "$bad" = moved-next-read; then
        cp "$release_dir/moved" "$release_dir/moved.next"
        FAIL_RECORD=$release_dir/moved.next
      fi
      reason="malformed $FAIL_RECORD" ;;
    dangling-auto | dangling-rollback | linked-mark | mark-stat)
      case $bad in
        dangling-auto) args=(--auto-only v1.3.0) ;;
        dangling-rollback) args=(--rollback) ;;
        linked-mark) ln -s moved "$release_dir/installing" ;;
        mark-stat) FAIL_RECORD=$release_dir/installing FAIL_AT=os.lstat ;;
      esac
      if [[ $bad == dangling-* ]]; then ln -s missing "$release_dir/installing"; fi
      reason="malformed $release_dir/installing" ;;
    listing | build-stat)
      rm "$release_dir/current" "$release_dir/previous" "$release_dir/moved"
      rm -r "$release_dir/initial"
      FAIL_RECORD=$release_dir
      if test "$bad" = listing; then FAIL_AT=os.scandir; else FAIL_AT=entry.stat; fi
      reason="cannot check saved builds in $release_dir" ;;
    releases-file | releases-dangling | releases-linked)
      mv "$release_dir" "$TI_PREFIX/saved"
      reason="$release_dir is a symbolic link"
      case $bad in
        releases-file) echo preserve >"$release_dir"; reason="$release_dir is not a directory" ;;
        releases-dangling) ln -s missing "$release_dir" ;;
        releases-linked)
          mkdir "$TI_PREFIX/saved/unrelated"
          echo preserve >"$TI_PREFIX/saved/unrelated/note"
          ln -s saved "$release_dir" ;;
      esac ;;
    directory) rm "$release_dir/current"; mkdir "$release_dir/current" ;;
    garbage) chmod 0700 "$release_dir"; echo nonsense >"$release_dir/current" ;;
    two-lines) printf 'v1.0.0\nv1.1.0\n' >"$release_dir/current" ;;
    extra-newline) printf 'v1.0.0\n\n' >"$release_dir/current" ;;
    empty) : >"$release_dir/current" ;;
    symlink) mv "$release_dir/current" "$release_dir/tag"; ln -s tag "$release_dir/current" ;;
    dangling) rm "$release_dir/current"; ln -s missing "$release_dir/current" ;;
    dots) echo v1..0 >"$release_dir/current" ;;
    overlong) printf 'v%064d\n' 1 >"$release_dir/current" ;;
    nul) printf 'v1.0.0\000\n' >"$release_dir/current" ;;
    previous | rollback)
      reason="malformed $release_dir/previous"
      printf 'initial\n\n' >"$release_dir/previous"
      if test "$bad" = rollback; then args=(--rollback); fi ;;
    missing) rm "$release_dir/current"; reason="current is missing but previous exists" ;;
    saved | initial)
      rm "$release_dir/current" "$release_dir/previous" "$release_dir/moved"
      if test "$bad" = saved; then rm -r "$release_dir/initial"; else rm -r "$release_dir"/v*; fi
      reason="current and previous are missing but a saved build exists" ;;
    open-* | read-*)
      name=${bad#*-}
      if test "$name" = alone; then name=current; rm "$release_dir/previous"; fi
      if test "$name" = current-tags; then name=v1.0.0/.tags; fi
      FAIL_RECORD=$release_dir/$name
      if [[ $bad == open-* ]]; then FAIL_AT=os.open; else FAIL_AT=f.read; fi
      reason="malformed $FAIL_RECORD" ;;
    installing-read)
      # A mark that cannot be read to the end must not read as no list
      # (docs/manual/server.md, "Release state").
      printf 'v1.0.0 v1.1.0 1\nti-reporter\n' >"$release_dir/installing"
      FAIL_RECORD=$release_dir/installing FAIL_AT=f.read
      reason="malformed $FAIL_RECORD" ;;
    linked-entry)
      # A stray link beside the builds would be followed by the prune's
      # rm -rf, so any link directly in releases is refused.
      mkdir "$TI_PREFIX/elsewhere"
      echo preserve >"$TI_PREFIX/elsewhere/note"
      ln -s "$TI_PREFIX/elsewhere" "$release_dir/v0.9.0"
      reason="malformed $release_dir/v0.9.0" ;;
    newline-entry)
      # A link whose name is only a newline is refused like any other.
      mkdir "$TI_PREFIX/elsewhere"
      echo preserve >"$TI_PREFIX/elsewhere/note"
      ln -s "$TI_PREFIX/elsewhere" "$release_dir/"$'\n'
      reason="malformed $release_dir/\\n" ;;
    engine-snapshot-link | engine-snapshot-file | engine-before-link)
      # The engine snapshot put back after an unfinished install is never
      # reached through a link, nor taken from a file in its place.
      mkdir -p "$TI_PREFIX/foreign/initial"
      cp "$TI_PREFIX/bin/ti-engine" "$TI_PREFIX/foreign/initial/"
      echo foreign-build >"$TI_PREFIX/foreign/initial/BUILD"
      printf '%s  ti-engine\n' "$(sha "$TI_PREFIX/bin/ti-engine")" >"$TI_PREFIX/foreign/initial/checksums.txt"
      engine_set "$TI_PREFIX/foreign/initial"
      : >"$TI_PREFIX/foreign/pending"
      reason="malformed $release_dir/.engine-before/initial"
      case $bad in
        engine-snapshot-link)
          mkdir "$release_dir/.engine-before"
          : >"$release_dir/.engine-before/pending"
          ln -s "$TI_PREFIX/foreign/initial" "$release_dir/.engine-before/initial" ;;
        engine-snapshot-file)
          mkdir "$release_dir/.engine-before"
          : >"$release_dir/.engine-before/pending"
          echo preserve >"$release_dir/.engine-before/initial" ;;
        engine-before-link)
          ln -s "$TI_PREFIX/foreign" "$release_dir/.engine-before"
          reason="malformed $release_dir/.engine-before" ;;
      esac ;;
    engine-pending-stat)
      # The engine snapshot's pending mark is never taken as absent.
      mkdir -p "$release_dir/.engine-before"
      FAIL_RECORD=$release_dir/.engine-before/pending FAIL_AT=os.lstat
      reason="malformed $FAIL_RECORD" ;;
  esac
  server_files >"$work/before"
  expect "$what: refusal" nonzero "$(nonzero "$(run "${args[@]}")")"
  says "$what" "$reason"
  if grep -q 'another ti-release is running' "$work/out"; then fail "$what: reported a stale lock"; fi
  says "$what" "nothing changed"
  says "$what" "Check"
  expect "$what: --status" 0 "$(run --status)"
  says "$what: --status" "$reason"
  if test "$bad" = engine-snapshot-link || test "$bad" = engine-before-link; then
    expect "$what: saved engine" 'engine before last --engine: invalid' "$(grep '^engine before last --engine:' "$work/out")"
    if grep -Fq foreign-build "$work/out"; then fail "$what: --status showed the linked engine identity"; fi
    # A mark that cannot be inspected is never read as a finished install.
    grep -q '^engine install: UNFINISHED' "$work/out" || fail "$what: --status did not report the engine install as unfinished: $(cat "$work/out")"
    grep -q '^operator: WARNING: an --engine install did not finish' "$work/out" || fail "$what: --status did not warn on the operator line: $(cat "$work/out")"
  fi
  if [[ $bad == *-previous ]] && grep -q 'operator: held back, not .*installed by hand' "$work/out"; then
    fail "$what: --status used the rejected initial folder"
  fi
  "$script" --installed >"$work/out" 2>"$work/err" || fail "$what: --installed failed"
  grep -Fq "$reason" "$work/err" || fail "$what: --installed did not explain '$reason' on stderr"
  expect "$what: program tags" "$(for p in $programs; do echo "$p unknown"; done)" "$(cat "$work/out")"
  server_files >"$work/after"
  cmp -s "$work/before" "$work/after" || fail "$what: installed programs, kept builds or records changed"
  if test -e "$work/fifo-read"; then fail "$what: attempted to read a FIFO"; rm "$work/fifo-read"; fi
  test ! -s "$work/curl.log" || fail "$what: started a download"
  if grep -Eq '^(restart|MAINT)' "$work/ctl.log"; then fail "$what: restarted a unit or used maintenance"; fi
done
unset FAIL_RECORD FAIL_AT
rm "$work/path/python3" "$work/path/awk"

# A plain rollback whose move list names no program it puts back (only the
# engine pair, say) is refused, not reported as a rollback that changed
# nothing (docs/manual/server.md, "Release state").
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
printf 'v1.0.0 v1.1.0 1\nti-engine\n' >"$release_dir/moved"
server_files >"$work/before"
expect "rollback of an engine-only list" 1 "$(run --rollback)"
says "rollback of an engine-only list" "names no auto or weekend program"
says "rollback of an engine-only list" "nothing changed"
server_files >"$work/after"
cmp -s "$work/before" "$work/after" || fail "rollback of an engine-only list changed the server"
# With --engine too: the records would swap while every application program
# stayed on the current build.
expect "engine rollback of an engine-only list" 1 "$(run --engine --rollback)"
says "engine rollback of an engine-only list" "names no auto or weekend program"
says "engine rollback of an engine-only list" "nothing changed"
server_files >"$work/after"
cmp -s "$work/before" "$work/after" || fail "engine rollback of an engine-only list changed the server"

# A destination tag that is a link, or not a directory, or a build folder
# whose TAG note is a link, is refused before any write: the note written
# when the folder is replaced would follow the link (docs/manual/server.md,
# "Release state").
for dest in linked-tag file-tag linked-note; do
  fresh_server
  rm -rf "$TI_PREFIX/outside"
  mkdir "$TI_PREFIX/outside"
  case $dest in
    linked-tag) run v1.0.0 >/dev/null; ln -s "$TI_PREFIX/outside" "$release_dir/v1.1.0"; args=(v1.1.0) entry=$release_dir/v1.1.0 ;;
    file-tag) run v1.0.0 >/dev/null; echo preserve >"$release_dir/v1.1.0"; args=(v1.1.0) entry=$release_dir/v1.1.0 ;;
    linked-note) run --auto-only v1.0.0 >/dev/null; ln -s ../previous "$release_dir/v1.0.0/TAG"; args=(v1.0.0) entry=$release_dir/v1.0.0/TAG ;;
  esac
  server_files >"$work/before"
  expect "destination $dest" 1 "$(run "${args[@]}")"
  says "destination $dest" "$entry"
  # A link directly in releases is refused with the other bad state.
  if test "$dest" = linked-tag; then says "destination $dest" "nothing changed"; else says "destination $dest" "nothing installed"; fi
  server_files >"$work/after"
  cmp -s "$work/before" "$work/after" || fail "destination $dest changed the server"
  test -z "$(ls -A "$TI_PREFIX/outside")" || fail "destination $dest wrote outside the release store"
done

# The read-only modes warn when the current build's .tags fails its check
# (docs/manual/server.md, "Installing by class").
fresh_server
run v1.0.0 >/dev/null
echo "ti-reporter v1.0.0" >>"$release_dir/v1.0.0/.tags"
expect "--status with damaged tags" 0 "$(run --status)"
says "--status with damaged tags" "WARNING: the tag list $release_dir/v1.0.0/.tags is damaged"
"$script" --installed >"$work/out" 2>"$work/err" || fail "--installed with damaged tags failed"
grep -Fq "WARNING: the tag list $release_dir/v1.0.0/.tags is damaged" "$work/err" || fail "--installed did not warn of damaged tags: $(cat "$work/err")"
# --installed, which deploy/auto_install.py reads, then says nothing it
# cannot prove: every tag is unknown, as for any other bad state.
expect "--installed with damaged tags" "$(for p in $programs; do echo "$p unknown"; done)" "$(cat "$work/out")"

# A run killed at any of its state writes never leaves current naming a build
# that is not the one installed once the next run has looked: --status says
# which build is in, and either build installs whole and rolls back to the other
# (docs/manual/server.md, "Installing by class").
state_is() { # DESCRIPTION CURRENT PREVIOUS: what --status says
  expect "$1: --status" 0 "$(run --status)"
  expect "$1: the state" "current: $2 previous: $3" "$(head -n 2 "$work/out" | xargs)"
}
for dead in --rollback v1.1.0; do
  if test "$dead" = --rollback; then was=v1.1.0 now=v1.0.0; else was=v1.0.0 now=v1.1.0; fi
  for at in previous current moved installing; do
    nexts=("$was")
    if test "$at" = current; then nexts+=("$now" v1.3.0 v1.2.0 --rollback); fi
    for next in "${nexts[@]}"; do
      what="$dead killed at $at, then $next"
      fresh_server
      run v1.0.0 >/dev/null
      if test "$dead" = --rollback; then run v1.1.0 >/dev/null; fi
      if test "$at" = installing; then kill_at=FAKE_RM_KILL; else kill_at=FAKE_MV_KILL; fi
      expect "$what: killed" 137 "$(export "$kill_at=$TI_PREFIX/releases/$at"; run "$dead" 2>/dev/null)"
      rm -r "$TI_PREFIX/releases/.lock"
      on "$what: what is installed" "$now" "$now"
      # Before the first state write the old build is still named, and the mark
      # says not to rely on it.
      cur=$now prev=$was
      if test "$at" = previous; then cur=$was prev=$now; fi
      if test "$at$dead" = previousv1.1.0; then prev=initial; fi
      state_is "$what" "$cur" "$prev"
      says "$what" "programs install: UNFINISHED"
      case $next in
        --rollback)
          expect "$what" 1 "$(run --rollback)"
          says "$what" "did not finish"
          on "$what" "$now" "$now"
          state_is "$what, after the refusal" "$cur" "$prev"
          continue ;;
        v1.2.0)
          expect "$what: a failed install" 1 "$(run v1.2.0)"
          on "$what" "$cur" "$cur"
          state_is "$what" "$cur" "$prev"
          build=$cur back=$prev ;;
        *)
          expect "$what" 0 "$(run "$next")"
          if grep -q 'nothing to do' "$work/out"; then fail "$what: nothing to do"; fi
          on "$what" "$next" "$next"
          build=$next back=$cur
          if test "$next" = "$cur"; then back=$prev; fi
          state_is "$what" "$build" "$back" ;;
      esac
      test ! -e "$TI_PREFIX/releases/installing" || fail "$what: the mark was left"
      if test "$back" = initial; then back=hand; fi
      expect "$what: the rollback after it" 0 "$(run --rollback)"
      on "$what: the rollback after it" "$back" "$back"
    done
  done
done
# One killed between the state writes, before it dropped the copies it had
# installed: once the programs they stand for are shown to be installed, they
# go before their build is current, so a later failed install puts back what
# is installed then.
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run v1.3.0 >/dev/null
expect "a rollback killed before it drops its copies" 137 "$(FAKE_RM_KILL=$TI_PREFIX/releases/v1.1.0/.starter-installed run --rollback 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
test -e "$TI_PREFIX/releases/v1.1.0/.starter-installed" || fail "no used copy was left for the next run"
expect "the next run after it settles the records" 1 "$(run --rollback)"
says "the next run after it settles the records" "now recorded as the current build"
test ! -e "$TI_PREFIX/releases/v1.1.0/.starter-installed" || fail "the settled run left a used copy"
for p in $weekend; do fake_program "$TI_PREFIX/bin/$p" "echo $p own"; done
expect "a failed install after it" 1 "$(run v1.2.0)"
on "a failed install after it" v1.1.0 own
state_is "a failed install after it" v1.1.0 v1.3.0
# The same kill, but a program those copies were put back as is not that copy
# now (lost, removed or replaced), or its copy has no recorded checksum, or
# its recorded checksum has no copy: the
# next run keeps the copies, their checksums, the records and the mark, says
# which and why, and stops for a person (docs/manual/server.md, "After an
# install or rollback that died"). When the copy is gone but the installed
# program has the bytes its checksum records, the stop says so and names the
# way out: remove that checksum, and the copy's .tmp, by hand.
kept_v110() { (cd "$TI_PREFIX/releases/v1.1.0" && for f in .*-installed .*-installed.sha256; do printf '%s %s\n' "$f" "$(sha "$f")"; done); }
for case in "ti-gateway-start differs" "ti-gateway-heal differs" "ti-gateway-start missing" "ti-gateway-start unsummed" "ti-gateway-start copyless" "ti-gateway-start copyless-differs"; do
  lost=${case%% *} how=${case#* }
  what="a run after the rollback killed, with $lost $how"
  fresh_server
  run v1.0.0 >/dev/null
  run --auto-only v1.1.0 >/dev/null
  run v1.3.0 >/dev/null
  expect "$what: killed" 137 "$(FAKE_RM_KILL=$TI_PREFIX/releases/v1.1.0/.starter-installed run --rollback 2>/dev/null)"
  rm -r "$TI_PREFIX/releases/.lock"
  case $how in
    differs) fake_program "$TI_PREFIX/bin/$lost" "echo $lost lost" && why="its bytes differ from that copy" ;;
    missing) rm "$TI_PREFIX/bin/$lost" && why="it is not in $TI_PREFIX/bin" ;;
    unsummed) rm "$TI_PREFIX/releases/v1.1.0/.starter-installed.sha256" && why="no checksum was recorded for that copy" ;;
    copyless) rm "$TI_PREFIX/releases/v1.1.0/.starter-installed" && : >"$TI_PREFIX/releases/v1.1.0/.starter-installed.tmp" && why="its copy is missing, though its checksum was recorded" ;;
    copyless-differs)
      rm "$TI_PREFIX/releases/v1.1.0/.starter-installed" && fake_program "$TI_PREFIX/bin/$lost" "echo $lost lost"
      why="its copy is missing, though its checksum was recorded"
      ;;
  esac
  kept_v110 >"$work/kept-before"
  expect "$what" 1 "$(run v1.3.0)"
  says "$what" "ALERT: the last run died as it recorded v1.1.0"
  says "$what" "$why"
  if test "$how" = copyless; then
    copy=$TI_PREFIX/releases/v1.1.0/.starter-installed
    says "$what" "the installed $lost has the bytes recorded for the copy kept with v1.1.0 ($copy), so it is the recorded copy"
    says "$what" "remove $copy.sha256, and $copy.tmp if it is there, by hand, then run ti-release again"
    if grep -Fq "is not the copy kept" "$work/out"; then fail "$what says the installed $lost is not the copy kept: $(cat "$work/out")"; fi
    test -e "$copy.tmp" || fail "$what: the copy's .tmp was removed"
  else
    says "$what" "the installed $lost is not the copy kept with v1.1.0"
    says "$what" "it may have been lost, removed or replaced since"
    says "$what" "Stop and ask the owner to decide which $lost should be installed"
  fi
  expect "$what: the kept copies" "$(cat "$work/kept-before")" "$(kept_v110)"
  expect "$what: current" v1.3.0 "$(state current)"
  expect "$what: previous" v1.3.0 "$(state previous)"
  test -e "$TI_PREFIX/releases/installing" || fail "$what: the mark was dropped"
  case $how in *differs) expect "$what: $lost left as it is" "echo $lost lost" "$(installed "$lost")" ;; esac
done
# The same kill, but bin cannot be forced to disk as the next run settles: the
# programs put back may be the only copies, so the copies, the records and the
# mark stay as they are, and the run after it settles them.
what="a run after the rollback killed, whose settled programs cannot be flushed"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run v1.3.0 >/dev/null
expect "$what: killed" 137 "$(FAKE_RM_KILL=$TI_PREFIX/releases/v1.1.0/.starter-installed run --rollback 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
kept_v110 >"$work/kept-before"
expect "$what" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.3.0" synced v1.3.0)"
says "$what" "could not be forced to disk"
says "$what" "the copies kept with v1.1.0 were left"
expect "$what: the kept copies" "$(cat "$work/kept-before")" "$(kept_v110)"
expect "$what: current" v1.3.0 "$(state current)"
expect "$what: the mark" marked "$(marked)"
expect "$what: the next run" 1 "$(run --rollback)"
says "$what: the next run" "now recorded as the current build"
test ! -e "$TI_PREFIX/releases/v1.1.0/.starter-installed" || fail "$what: the next run left a used copy"
# The same kill, but the settled build's folder cannot be forced to disk once
# the copies kept with it are gone: a power cut could bring them back while
# current names that build, so it is not recorded and the mark stays; the run
# after it settles it.
what="a run after the rollback killed, whose settled folder cannot be flushed"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run v1.3.0 >/dev/null
expect "$what: killed" 137 "$(FAKE_RM_KILL=$TI_PREFIX/releases/v1.1.0/.starter-installed run --rollback 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
expect "$what" 1 "$(FAKE_SYNC_GONE=$TI_PREFIX/releases/v1.1.0/.starter-installed FAKE_SYNC_FAIL="releases/v1.1.0 v1.1.0 marked v1.3.0" synced v1.3.0)"
says "$what" "ALERT: the last run died as it recorded v1.1.0, and the folder $TI_PREFIX/releases/v1.1.0 could not be forced to disk after the copies kept with it were removed"
expect "$what: current" v1.3.0 "$(state current)"
expect "$what: the mark" marked "$(marked)"
test ! -e "$TI_PREFIX/releases/v1.1.0/.starter-installed" || fail "$what: a used copy was left"
expect "$what: the next run" 1 "$(run --rollback)"
says "$what: the next run" "now recorded as the current build"
expect "$what: current after the next run" v1.1.0 "$(state current)"
# A killed rollback of an --auto-only install names no weekend program, so the
# next run checks only the programs it names: a weekend program that differs
# from the copy kept with the build does not stop it.
what="a run after a killed rollback that moved no weekend program"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run --auto-only v1.3.0 >/dev/null
expect "$what: killed" 137 "$(FAKE_RM_KILL=$TI_PREFIX/releases/v1.1.0/.starter-installed run --rollback 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
test -e "$TI_PREFIX/releases/v1.1.0/.starter-installed" || fail "$what: no copy was left"
fake_program "$TI_PREFIX/bin/ti-gateway-start" "echo ti-gateway-start other"
expect "$what" 1 "$(run --rollback)"
says "$what" "now recorded as the current build"
expect "$what: current" v1.1.0 "$(state current)"
# Both names alike and no mark, as an older ti-release could leave them: nothing
# says what is installed, so the tag is installed again, with nothing to roll
# back to.
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
run --rollback >/dev/null
for name in current previous; do echo v1.1.0 >"$TI_PREFIX/releases/$name"; done
expect "both names alike and no mark" 0 "$(run v1.1.0)"
on "both names alike and no mark" v1.1.0 v1.1.0
expect "both names alike and no mark: previous" none "$(state previous)"
expect "the rollback after both names alike" 1 "$(run --rollback)"
says "the rollback after both names alike" "no previous build to roll back to"
expect "the tag after both names alike" 0 "$(run v1.1.0)"
says "the tag after both names alike" "already installed; nothing to do"
# The same when every installed program is that tag's: the names alone stop it
# from being skipped.
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
echo v1.1.0 >"$TI_PREFIX/releases/previous"
expect "both names alike over the whole tag" 0 "$(run v1.1.0)"
if grep -q 'nothing to do' "$work/out"; then fail "both names alike over the whole tag: nothing to do"; fi
on "both names alike over the whole tag" v1.1.0 v1.1.0
expect "both names alike over the whole tag: previous" none "$(state previous)"

# Names alike before the run say nothing about where it got to, so a mark it
# leaves is not read as a run that died between its two writes.
alike() { # v1.1.0 in both names, no mark, v1.0.0 installed and kept
  fresh_server
  run v1.0.0 >/dev/null
  run v1.1.0 >/dev/null
  run --rollback >/dev/null
  for name in current previous; do echo v1.1.0 >"$TI_PREFIX/releases/$name"; done
}
alike
FAKE_MV_FAIL=$TI_PREFIX/releases/v1.0.0 FAKE_RM_KILL=$TI_PREFIX/releases/installing run v1.0.0 >/dev/null 2>&1
rm -rf "$TI_PREFIX/releases/.lock"
on "names alike, then an install put back" v1.1.0 v1.1.0
run --status >/dev/null
says "names alike, then an install put back" "current: v1.1.0"
says "names alike, then an install put back" "programs install: UNFINISHED"
expect "a failed install after that" 1 "$(run v1.2.0)"
on "a failed install after that" v1.1.0 v1.1.0
# Killed at each step before the first program is replaced, it never reads as
# installed, and the tag installs.
for at in mv:moved.next mv:installing rm:previous second:installing; do
  alike
  case $at in
    mv:*) vars=("FAKE_MV_KILL=$TI_PREFIX/releases/${at#*:}") ;;
    rm:*) vars=("FAKE_RM_KILL=$TI_PREFIX/releases/${at#*:}") ;;
    second:*) vars=("FAKE_MV_KILL=$TI_PREFIX/releases/${at#*:}" FAKE_MV_KILL_SECOND=1) ;;
  esac
  expect "names alike, killed at $at" 137 "$(export "${vars[@]}"; run v1.0.0 2>/dev/null)"
  rm -rf "$TI_PREFIX/releases/.lock"
  run --status >/dev/null
  says "names alike, killed at $at" "current: v1.1.0"
  expect "the tag after names alike, killed at $at" 0 "$(run v1.1.0)"
  if grep -q 'nothing to do' "$work/out"; then fail "names alike, killed at $at: nothing to do"; fi
  on "the tag after names alike, killed at $at" v1.1.0 v1.1.0
done
# With no previous build the mark is still whole, so --auto-only is finished by
# --auto-only, however often it fails.
alike
auto_again() { # DESCRIPTION: --auto-only v1.1.0, killed as it ends, names itself
  expect "$1" 137 "$(FAKE_RM_KILL=$TI_PREFIX/releases/installing run --auto-only v1.1.0 2>/dev/null)"
  # The same tag's older copy, which the kill left, is cleared by hand too.
  rm -rf "$TI_PREFIX/releases/.lock" "$TI_PREFIX/releases/.replaced"
  run --status >/dev/null
  says "$1" "until sudo ti-release --auto-only <tag> completes"
}
auto_again "--auto-only over names alike"
auto_again "--auto-only with no previous build"
auto_again "--auto-only with no previous build again"
expect "--auto-only with no previous build finishes" 0 "$(run --auto-only v1.1.0)"
on "--auto-only with no previous build finishes" v1.1.0 v1.0.0
# A run that moves only the auto programs leaves the weekend ones where they
# were, which the records can't say, so the installed bytes decide whether the
# tag is all there.
alike
expect "a failed --auto-only over names alike" 1 "$(run --auto-only v1.2.0)"
on "a failed --auto-only over names alike" v1.1.0 v1.0.0
expect "the tag after a failed --auto-only over names alike" 0 "$(run v1.1.0)"
on "the tag after a failed --auto-only over names alike" v1.1.0 v1.1.0
expect "that tag once it is all in" 0 "$(run v1.1.0)"
says "that tag once it is all in" "already installed; nothing to do"
alike
run --auto-only v1.3.0 >/dev/null
expect "the rollback of --auto-only over names alike" 0 "$(run --rollback)"
on "the rollback of --auto-only over names alike" v1.1.0 v1.0.0
expect "the tag after that rollback" 0 "$(run v1.1.0)"
on "the tag after that rollback" v1.1.0 v1.1.0
# The operator line goes by the same current build as the current line.
fresh_server
run --engine v1.0.0 >/dev/null
FAKE_MV_KILL=$TI_PREFIX/releases/current run v1.1.0 >/dev/null 2>&1
run --status >/dev/null
says "operator after an install killed at current" "operator: held back on the engine's build (v1.0.0), not v1.1.0's"
fresh_server
run v1.0.0 >/dev/null
run --engine v1.1.0 >/dev/null
run --rollback >/dev/null
FAKE_MV_KILL=$TI_PREFIX/releases/current run --rollback >/dev/null 2>&1
run --status >/dev/null
says "operator after a rollback killed at current" "operator: v1.1.0, in step with the engine"
# A build with no kept folder is never named as current.
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
FAKE_MV_KILL=$TI_PREFIX/releases/current run --rollback >/dev/null 2>&1
rm -rf "$TI_PREFIX/releases/.lock" "$TI_PREFIX/releases/v1.0.0"
run --status >/dev/null
says "the other build's folder gone" "current: v1.1.0"
expect "the tag with the other build's folder gone" 0 "$(run v1.1.0)"
on "the tag with the other build's folder gone" v1.1.0 v1.1.0

# The hand-installed build has no tag to finish with, so none is named.
fresh_server
run v1.0.0 >/dev/null
expect "a rollback to the hand-installed build killed" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/moved run --rollback 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
expect "a second rollback after it" 1 "$(run --rollback)"
says "a second rollback after it" "Finish it first: sudo ti-release <tag>"
# The dead install's current build, put back whole, rolls back as before it.
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
FAKE_MV_KILL=$TI_PREFIX/releases/previous run v1.3.0 >/dev/null 2>&1
rm -r "$TI_PREFIX/releases/.lock"
run v1.1.0 >/dev/null
expect "rollback once the current tag is back" 0 "$(run --rollback)"
on "rollback once the current tag is back" v1.0.0 v1.0.0

fi

# own_weekend [BUILD]: the weekend programs put in by hand, with BUILD's bytes when given.
own_weekend() { local p; for p in $weekend; do fake_program "$TI_PREFIX/bin/$p" "echo $p ${1:-own}"; done; }
# These failures occur after both records name the intended builds. Stand
# in for the owner verifying the replacement and parking the original
# before continuing (docs/manual/server.md, "Release state").
park_original() {
  parked=$((parked + 1))
  says "$1" "$TI_PREFIX/releases/.replaced"
  expect "$1: replacement is current" v1.1.0 "$(state current)"
  expect "$1: original tag" v1.1.0 "$(state .replaced/TAG)"
  mv "$TI_PREFIX/releases/.replaced" "$TI_PREFIX/releases/.aside-original-$parked"
}
still_auto() { # DESCRIPTION: --auto-only v1.1.0, not flushed, names itself
  expect "$1" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced --auto-only v1.1.0)"
  park_original "$1"
  run --status >/dev/null
  says "status after $1" "until sudo ti-release --auto-only <tag> completes"
}

if section durability-records; then
parked=0

# A successful flush of bin can outlive ownership of the mark (server.md,
# "Installing a build"). Neither completion may remove the new holder's mark.
for path in same-tag put-back; do
  fresh_server
  what="lock lost while flushing bin on $path"
  expect "$what setup" 0 "$(synced --engine v1.0.0)"
  case $path in
    same-tag) : >"$TI_PREFIX/releases/.engine-before/pending"; arg=v1.0.0 ;;
    put-back) arg=v1.2.0 ;;
  esac
  expect "$what" 1 "$(TAKE_BIN_LOCK=yes synced --engine "$arg")"
  if test "$path" = put-back; then
    says "$what" "lost the install lock before publishing ti-reporter"
    expect "$what stops before restoring programs" "echo ti-reporter v1.2.0" "$(installed ti-reporter)"
  else
    says "$what" "lost the install lock before publishing releases/moved"
    expect "$what leaves the programs unfinished" marked "$(marked)"
  fi
  expect "$what leaves the holder" 999999 "$(state .lock/pid)"
  test -f "$TI_PREFIX/releases/.engine-before/pending" || fail "$what removed pending"
done

# Removal must reach disk after the engine flush, even on a retry or a
# failed install (server.md, "If a release fails part way").
fresh_server
what="pending removal refused on put-back"
expect "$what setup" 0 "$(synced --engine v1.0.0)"
entry=$TI_PREFIX/releases/.engine-before/pending
expect "$what" 1 "$(FAKE_RM_FAIL=$entry synced --engine v1.2.0)"
says "$what" "could not remove $entry, so the engine install counts as unfinished"
test -f "$entry" || fail "$what dropped pending"
all_are "$what" v1.0.0

for path in same-tag put-back install rollback cleanup; do
  fresh_server
  what="pending removal not flushed on $path"
  expect "$what setup" 0 "$(synced --engine v1.0.0)"
  mark_failure=
  after='^bin/BUILD '
  case $path in
    same-tag) : >"$TI_PREFIX/releases/.engine-before/pending"; arg=v1.0.0 ;;
    put-back) arg=v1.2.0 ;;
    install) arg=v1.1.0 ;;
    rollback) arg=--rollback ;;
    cleanup) arg=v1.1.0; mark_failure='releases/.engine-before * pending'; after=' pending$' ;;
  esac
  expect "$what" 1 "$(FAKE_SYNC_FAIL="$mark_failure" FAIL_CLEAR_AFTER="$after" synced --engine "$arg")"
  says "$what" "failed flush after unlink"
  says "$what" "the engine install counts as unfinished"
  test ! -e "$TI_PREFIX/releases/.engine-before/pending" || fail "$what missed the removal"
  if test "$path" = put-back; then
    all_are "$what" v1.0.0
    expect "$what checks the restored dashboard" 4 \
      "$(awk '/^restart ti-dashboard$/ { checks = 0 } /^is-active --quiet ti-dashboard$/ { checks++ } END { print checks }' "$work/ctl.log")"
  fi
done

# A mark appearing during snapshot publication belongs to someone else
# (server.md, "If a release fails part way").
for kind in file link fifo; do
  fresh_server
  what="pending $kind appeared after the snapshot rename"
  echo original >"$TI_PREFIX/target"
  entry=$TI_PREFIX/releases/.engine-before/pending
  expect "$what" 1 "$(RELEASE_TIMEOUT=30 PLANT_PENDING=$kind synced --engine v1.0.0)"
  says "$what" "could not create $entry"
  case $kind in
    file) expect "$what leaves the mark" other "$(cat "$entry")" ;;
    link) test -L "$entry" || fail "$what lost the link" ;;
    fifo) test -p "$entry" || fail "$what lost the pipe" ;;
  esac
  expect "$what leaves the target" original "$(cat "$TI_PREFIX/target")"
  all_are "$what" hand
done

# A retry must force even an inherited mark to disk before replacing any
# program. A crash could have left the mark visible but not durable (ADR 0027 §6).
for line in 'releases/.engine-before v1.0.0 unmarked v1.0.0 pending' 'releases v1.0.0 unmarked v1.0.0'; do
  fresh_server
  what="an inherited mark with ${line%% *} not flushed"
  expect "$what setup" 0 "$(synced --engine v1.0.0)"
  before_dir=$TI_PREFIX/releases/.engine-before
  : >"$before_dir/pending"
  fake_program "$TI_PREFIX/bin/ti-engine" torn
  bin_was=$(tree_sums "$TI_PREFIX/bin")
  snap_sums=$(tree_sums "$before_dir")
  expect "$what" 1 "$(FAKE_SYNC_FAIL="$line" synced --engine v1.1.0)"
  flushed "$what" "$line"
  says "$what" "pending"
  says "$what" "could not be forced to disk"
  expect "$what leaves bin" "$bin_was" "$(tree_sums "$TI_PREFIX/bin")"
  expect "$what keeps the snapshot and mark" "$snap_sums" "$(tree_sums "$before_dir")"
  expect "$what leaves the programs unmarked" unmarked "$(marked)"
done

# Matching bytes through a link cannot finish a pending engine install
# (docs/manual/server.md, "If a release fails part way").
for f in ti-engine operator BUILD; do
  fresh_server
  what="same-tag engine retry with a linked $f"
  expect "$what setup" 0 "$(run --engine v1.0.0)"
  before_dir=$TI_PREFIX/releases/.engine-before
  : >"$before_dir/pending"
  mv "$TI_PREFIX/bin/$f" "$work/$f.target"
  ln -s "$work/$f.target" "$TI_PREFIX/bin/$f"
  bin_was=$(tree_sums "$TI_PREFIX/bin")
  snap_sums=$(tree_sums "$before_dir")
  expect "$what" 1 "$(run --engine v1.0.0)"
  says "$what" "$TI_PREFIX/bin/$f"
  says "$what" "engine install is still unfinished"
  test -L "$TI_PREFIX/bin/$f" || fail "$what removed the link"
  expect "$what leaves bin" "$bin_was" "$(tree_sums "$TI_PREFIX/bin")"
  expect "$what keeps the snapshot and mark" "$snap_sums" "$(tree_sums "$before_dir")"
done

# Damage the kept build during the wait, after its preflight check. The
# final error must agree with the recovery check, even when other programs
# came back (docs/manual/server.md, "If a release fails part way").
for what in install save rollback; do
  fresh_server
  expect "prepare failed $what" 0 "$(run v1.0.0)"
  flag='' fail_mv='' build=previous
  case $what in
    install) args=(--auto-only v1.2.0); flag=" --auto-only"; reason="release v1.2.0 not installed" ;;
    save) args=(--engine v1.1.0); flag=" --engine"; fail_mv=$TI_PREFIX/releases/v1.1.0; reason="release v1.1.0 not recorded" ;;
    rollback) args=(--rollback); build=current; fail_mv=$TI_PREFIX/bin/ti-dashboard; reason="not rolled back" ;;
  esac
  expect "failed $what, intact build" 1 "$(FAKE_MV_FAIL=$fail_mv run "${args[@]}")"
  says "failed $what, intact build" "the $build build (v1.0.0) was put back"
  if test -n "$fail_mv"; then rm -f "$fail_mv.failed-once"; fi
  expect "failed $what, damaged build" 1 "$(TI_RELEASE_NOW=0 FAKE_TOUCH_AFTER_SLEEP=$TI_PREFIX/releases/v1.0.0/ti-reporter FAKE_MV_FAIL=$fail_mv run "${args[@]}")"
  says "failed $what" "ALERT: the kept build v1.0.0 failed its checksums"
  if grep -Fq "was put back" "$work/out"; then fail "failed $what claims recovery succeeded"; fi
  case $(tail -1 "$work/out") in
    *"$reason"*"build (v1.0.0) could NOT be put back"*"the programs in $TI_PREFIX/bin may be a mix of builds"*"ALERT above"*"sudo ti-release$flag <a good tag>"*) ;;
    *) fail "failed $what omits the recovery failure or remedy: $(tail -1 "$work/out")" ;;
  esac
done

# The original dashboard also fails its check after the programs come back
# (docs/manual/server.md, "If a release fails part way").
fresh_server
fake_program "$TI_PREFIX/bin/ti-dashboard" "echo BAD"
expect "dashboard down after recovery" 1 "$(run v1.2.0)"
says "dashboard down after recovery" "WARNING: the dashboard could not be confirmed active on initial"
unfinished "dashboard down after recovery" previous "the dashboard could not be confirmed active"
# A settling delay that fails is no proof that the dashboard stayed up, even
# when systemctl says it is active.
fresh_server
expect "a failed settling delay" 1 "$(FAKE_SLEEP_FAIL=1 run v1.3.0)"
says "a failed settling delay" "v1.3.0 did not install, or the dashboard did not stay up on it"
unfinished "a failed settling delay" previous "the dashboard could not be confirmed active"

# Links planted during the wait, after check_state, must leave both records
# intact if the second list fails to flush (docs/manual/server.md, "Release state").
fresh_server
expect "prepare move lists" 0 "$(run v1.0.0)"
expect "leave an unfinished move" 137 "$(FAKE_MV_KILL=$TI_PREFIX/bin/ti-reporter run v1.1.0 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
cp "$TI_PREFIX/releases/moved" "$TI_PREFIX/releases/installing" "$work/"
cat >"$work/stub/link-lists" <<'STUB'
#!/bin/bash
set -e
cd "$TI_PREFIX/releases"
ln -s moved moved.next.new
ln -s installing installing.new
echo "linked both temporary lists"
STUB
chmod +x "$work/stub/link-lists"
expect "linked lists not flushed" 1 "$(TI_RELEASE_NOW=0 TI_RELEASE_SLEEP=$work/stub/link-lists FAKE_SYNC_FAIL="releases/installing.new *" synced v1.3.0)"
says "linked lists" "linked both temporary lists"
says "linked lists" "could not record what this run is about to replace; nothing installed"
for f in moved installing; do
  cmp -s "$work/$f" "$TI_PREFIX/releases/$f" || fail "writing through a temporary link changed $f"
done
on "linked lists not flushed" v1.0.0 v1.0.0
for f in moved.next.new installing.new; do
  grep -q "^releases/$f " "$FAKE_SYNC_LOG" || fail "linked lists: $f never reached its flush"
done

# A refusal at creation names the path once and never reaches the flush
# (docs/manual/server.md, "Release state").
refused_plant() { # FILE KIND
  local path=$TI_PREFIX/releases/$1 what="$1 $2 planted after removal"
  expect "$what: first attempt and success" "tried $2 $path
$2 $path" "$(grep -Fx -A1 -e "tried link $path" -e "tried hard $path" "$FAKE_RM_PLANT_LOG")"
  if grep -q "^releases/$1 " "$FAKE_SYNC_LOG"; then fail "$what: written and flushed, not refused at creation"; fi
  expect "$what: diagnostic lines" 1 "$(grep -Fc "could not write $path:" "$work/out")"
  if grep -q 'Traceback' "$work/out"; then fail "$what: printed a traceback"; fi
}

# The first hard link fails because moved does not exist yet. Once it does,
# begin_moves' cleanup must not get a second chance to plant the entry and
# pass off the failed ln as a refusal at creation (server.md, "Release state").
fresh_server
mkdir "$TI_PREFIX/releases"
entry=$TI_PREFIX/releases/installing.new
if FAKE_RM_PLANT=$entry FAKE_RM_PLANT_KIND=hard rm -f "$entry" 2>"$work/ln-error"; then
  fail "planting a hard link to a missing moved succeeded"
fi
: >"$TI_PREFIX/releases/moved"
FAKE_RM_PLANT=$entry FAKE_RM_PLANT_KIND=hard rm -f "$entry" "$TI_PREFIX/releases/moved.next.new"
test ! -e "$entry" || fail "cleanup planted installing.new after the first ln failed"
expect "failed plant log" "tried hard $entry" "$(cat "$FAKE_RM_PLANT_LOG")"
# Even with the expected diagnostic and no flush, neither a failed attempt
# nor a success on a second attempt proves that the first plant succeeded.
: >"$FAKE_SYNC_LOG"
echo "ti-release: could not write $entry: File exists" >"$work/out"
for attempt in failed retried; do
  if test "$attempt" = retried; then
    printf 'tried hard %s\nhard %s\n' "$entry" "$entry" >>"$FAKE_RM_PLANT_LOG"
  fi
  if (before=$failures; refused_plant installing.new hard; test "$failures" -eq "$before") 2>"$work/plant-errors"; then
    fail "refused_plant counted a $attempt ln as a plant"
  fi
done

# An entry planted between a temporary list's removal and its creation, a link
# to a device or a hard link to a record, is refused at creation, never written
# through, so it never reaches its flush (docs/manual/server.md, "Release state").
for kind in link hard; do
  for f in moved.next.new installing.new; do
    fresh_server
    expect "prepare $f $kind planted" 0 "$(run v1.0.0)"
    cp "$TI_PREFIX/releases/moved" "$work/moved"
    expect "$f $kind planted after removal" 1 "$(FAKE_RM_PLANT="*/releases/$f" FAKE_RM_PLANT_KIND=$kind synced v1.1.0)"
    says "$f $kind planted after removal" "could not record what this run is about to replace; nothing installed"
    refused_plant "$f" "$kind"
    for g in moved installing moved.next; do
      test ! -L "$TI_PREFIX/releases/$g" || fail "$f $kind planted after removal: $g became a link"
    done
    cmp -s "$work/moved" "$TI_PREFIX/releases/moved" || fail "$f $kind planted after removal: moved changed"
    on "$f $kind planted after removal" v1.0.0 v1.0.0
  done
done

# A link to a device planted after removal must never become a record.
# Completing the same tag writes only current, so neither case has a prior
# change to previous (docs/manual/server.md, "Release state").
for f in current.new previous.new; do
  fresh_server
  expect "prepare $f link planted" 0 "$(run --auto-only v1.0.0)"
  cp "$TI_PREFIX/releases/current" "$TI_PREFIX/releases/previous" "$work/"
  arg=v1.1.0
  if test "$f" = current.new; then
    arg=v1.0.0
    cp "$TI_PREFIX/releases/$arg/.tags" "$work/auto-tags"
  fi
  expect "$f link planted after removal" 1 "$(FAKE_RM_PLANT="*/releases/$f" synced "$arg")"
  refused_plant "$f" link
  says "$f link planted after removal" "could not record"
  for g in current previous; do
    test ! -L "$TI_PREFIX/releases/$g" || fail "$f link planted after removal: $g became a link"
    cmp -s "$work/$g" "$TI_PREFIX/releases/$g" || fail "$f link planted after removal: $g changed"
  done
  # Both records are written after the programs are replaced. A same-tag
  # retry must wait for the owner to check both builds (docs/manual/server.md,
  # "Release state" and "Installing by class").
  test -f "$TI_PREFIX/releases/installing" || fail "$f link planted after removal: the installing mark was removed"
  rm -f "$TI_PREFIX/releases/$f"
  if test "$f" = previous.new; then
    expect "$f cleared: the next run" 0 "$(synced v1.1.0)"
    expect "$f cleared: current" v1.1.0 "$(cat "$TI_PREFIX/releases/current")"
    expect "$f cleared: previous" v1.0.0 "$(cat "$TI_PREFIX/releases/previous")"
    test ! -e "$TI_PREFIX/releases/installing" || fail "$f cleared: the next run left the installing mark"
  else
    says "$f link planted after removal" "ALERT: the original build $arg is kept at $TI_PREFIX/releases/.replaced"
    cmp -s "$work/auto-tags" "$TI_PREFIX/releases/.replaced/.tags" || fail "$f refusal lost the saved auto-only build"
    # Both whole builds, programs, kept copies and checksums included, must
    # survive the refused retry for the owner to compare.
    for b in .replaced "$arg"; do
      if test -L "$TI_PREFIX/releases/$b/ti-reporter" || ! cmp -s "$work/rel/$arg/ti-reporter" "$TI_PREFIX/releases/$b/ti-reporter"; then
        fail "$f refusal: releases/$b does not hold the published ti-reporter"
      fi
    done
    replaced_was=$(tree_sums "$TI_PREFIX/releases/.replaced")
    build_was=$(tree_sums "$TI_PREFIX/releases/$arg")
    expect "$f cleared: the next run" 1 "$(synced "$arg")"
    says "$f cleared" "Do not move .replaced onto an existing"
    expect "$f cleared: still unfinished" marked "$(marked)"
    expect "$f retry keeps the saved build" "$replaced_was" "$(tree_sums "$TI_PREFIX/releases/.replaced")"
    expect "$f retry keeps the replacement build" "$build_was" "$(tree_sums "$TI_PREFIX/releases/$arg")"
  fi
done

# Each record reaches disk before its rename and the directory before the
# next step, including recovery (docs/manual/server.md, "Release state").
# moved.done's entry is flushed with the releases folder before previous is
# renamed, so a failure there stops unfinished with previous unchanged.
for at in previous.new moved.done-dir previous current.new current recovery; do
  fresh_server
  expect "prepare $at flush" 0 "$(run v1.0.0)"
  arg=v1.1.0 cur=v1.0.0 prev=v1.0.0 only=
  case $at in
    previous.new) path=releases/previous.new; prev=initial ;;
    moved.done-dir) path=releases; prev=initial ;;
    previous) path=releases only=v1.0.0 ;;
    current.new) path=releases/current.new ;;
    current) path=releases; cur=v1.1.0 ;;
    recovery)
      expect "stop before recording current" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/current run v1.1.0 2>/dev/null)"
      rm -r "$TI_PREFIX/releases/.lock"
      arg=--rollback path=releases/current.new ;;
  esac
  expect "$at flush refused" 1 "$(FAKE_SYNC_PREVIOUS=$only FAKE_SYNC_FAIL="$path v1.1.0 marked $cur" synced "$arg")"
  says "$at flush" "could not record"
  if test "$at" = moved.done-dir; then says "$at flush" "could not record in $TI_PREFIX/releases/moved.done"; fi
  expect "$at flush: current" "$cur" "$(state current)"
  expect "$at flush: previous" "$prev" "$(state previous)"
  expect "$at flush: unfinished" marked "$(marked)"
done

# A failed final flush while completing the same tag leaves the saved
# auto-only build intact, and a retry refuses until the owner has checked
# both copies (server.md, Release state).
fresh_server
expect "save an auto-only build" 0 "$(run --auto-only v1.0.0)"
cp "$TI_PREFIX/releases/v1.0.0/.tags" "$work/auto-tags"
expect "same tag not flushed" 1 "$(FAKE_SYNC_FAIL="releases/current v1.0.0 marked v1.0.0" synced v1.0.0)"
says "same tag not flushed" "could not be forced to disk"
says "same tag not flushed" "Keep $TI_PREFIX/releases/.replaced and $TI_PREFIX/releases/v1.0.0 for the owner to check"
expect "the mark after the same tag not flushed" marked "$(marked)"
cmp -s "$work/auto-tags" "$TI_PREFIX/releases/.replaced/.tags" || fail "failed final flush lost the saved auto-only build"
expect "retry with both copies of the tag" 1 "$(run v1.0.0)"
says "retry with both copies of the tag" "Stop and ask the owner"
says "retry with both copies of the tag" "Do not move .replaced onto an existing"
rm "$TI_PREFIX/releases/.replaced/TAG"
expect "retry with both copies but no TAG" 1 "$(run v1.0.0)"
says "retry without TAG" "Stop and ask the owner"

for what in install rollback put-back; do
  fresh_server
  run v1.0.0 >/dev/null
  was=v1.0.0 now=v1.1.0 want=0 arg=v1.1.0
  case $what in
    rollback) run v1.1.0 >/dev/null; was=v1.1.0 now=v1.0.0 arg=--rollback ;;
    put-back) now=v1.0.0 want=1 arg=v1.2.0 ;;
  esac
  expect "a flushed $what" "$want" "$(synced "$arg")"
  flushed "$what, before the first program" "releases/installing.new $was unmarked $was"
  flushed "$what, before the first program" "releases $was marked $was"
  for f in $auto_names $weekend; do flushed "$what, before the mark goes" "bin/$f $now marked $now"; done
  for f in bin "releases/$now/.tags" "releases/$now" releases/current releases/previous releases; do
    flushed "$what, before the mark goes" "$f $now marked $now"
  done
  expect "the mark after a flushed $what" unmarked "$(marked)"

  # A flush that fails once programs were replaced keeps the mark.
  fresh_server
  run v1.0.0 >/dev/null
  if test "$what" = rollback; then run v1.1.0 >/dev/null; fi
  expect "$what not flushed" 1 "$(FAKE_SYNC_FAIL="bin $now marked $now" synced "$arg")"
  says "$what not flushed" "to disk"
  on "$what not flushed" "$now" "$now"
  expect "the mark after a $what not flushed" marked "$(marked)"
  expect "--rollback after a $what not flushed" 1 "$(run --rollback)"
  says "--rollback after a $what not flushed" "did not finish"
  expect "the current tag after a $what not flushed" 0 "$(run "$now")"
  expect "the mark once the $what is finished" unmarked "$(marked)"
done
# One that fails before the first program is replaced refuses: nothing is
# installed, and only a dead run's mark is left.
for at in "releases/installing.new *" "releases v1.0.0 marked *"; do
  for before in unmarked marked; do
    fresh_server
    run v1.0.0 >/dev/null
    if test "$before" = marked; then
      FAKE_MV_KILL=$TI_PREFIX/bin/ti-reporter run v1.1.0 >/dev/null 2>&1
      rm -r "$TI_PREFIX/releases/.lock"
      expect "the mark of the dead run" marked "$(marked)"
    fi
    before_hash=$(cat "$TI_PREFIX"/bin/* | shasum -a 256)
    expect "a mark not flushed at '$at' ($before)" 1 "$(FAKE_SYNC_FAIL=$at synced v1.3.0)"
    says "a mark not flushed at '$at' ($before)" "nothing installed"
    expect "programs after a mark not flushed at '$at' ($before)" "$before_hash" "$(cat "$TI_PREFIX"/bin/* | shasum -a 256)"
    expect "the mark not flushed at '$at'" "$before" "$(marked)"
    test ! -e "$TI_PREFIX/releases/installing.new" || fail "a mark not flushed at '$at' left installing.new"
    expect "the retry after a mark not flushed at '$at' ($before)" 0 "$(synced v1.3.0)"
  done
done
# A refusal while keeping copies removes them on disk, then the mark.
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
expect "copies not flushed" 1 "$(FAKE_SYNC_FAIL="releases/v1.1.0 *" synced v1.3.0)"
says "copies not flushed" "nothing installed"
expect "the mark after copies not flushed" unmarked "$(marked)"
expect "the copies' folder is flushed again before the mark goes" 2 "$(grep -cxF "releases/v1.1.0 v1.1.0 marked v1.1.0" "$FAKE_SYNC_LOG")"

# The command a run prints to finish itself moves no more than the run did:
# one that left the weekend programs alone is finished with --auto-only, or a
# weekday reader who follows it would move them.
fresh_server
run v1.0.0 >/dev/null
expect "--auto-only not flushed" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced --auto-only v1.1.0)"
says "--auto-only not flushed" "finish it: sudo ti-release --auto-only v1.1.0"
expect "status after --auto-only not flushed" 0 "$(run --status)"
says "status after --auto-only not flushed" "until sudo ti-release --auto-only <tag> completes"
expect "--rollback after --auto-only not flushed" 1 "$(run --rollback)"
says "--rollback after --auto-only not flushed" "Finish it first: sudo ti-release --auto-only v1.1.0"
expect "the printed command" 0 "$(run --auto-only v1.1.0)"
on "the printed command" v1.1.0 v1.0.0
expect "the mark after the printed command" unmarked "$(marked)"
run --auto-only v1.3.0 >/dev/null
expect "a rollback of --auto-only not flushed" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced --rollback)"
says "a rollback of --auto-only not flushed" "finish it: sudo ti-release --auto-only v1.1.0"
expect "the rollback's printed command" 0 "$(run --auto-only v1.1.0)"
on "the rollback's printed command" v1.1.0 v1.0.0
expect "an --auto-only put-back not flushed" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced --auto-only v1.2.0)"
says "an --auto-only put-back not flushed" "run sudo ti-release --auto-only <a good tag>"
# So is one whose retry fails as well, though the last whole move was between
# the same two builds; its rollback still leaves the weekend programs alone.
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
run --rollback >/dev/null
own_weekend
still_auto "--auto-only over an undone whole install"
still_auto "its retry"
still_auto "its second retry"
expect "--auto-only once the disk is well" 0 "$(run --auto-only v1.1.0)"
on "--auto-only once the disk is well" v1.1.0 own
expect "the rollback of the retried --auto-only" 0 "$(run --rollback)"
on "the rollback of the retried --auto-only" v1.0.0 own
# Repeating the tag of a whole install with --auto-only does not make that
# install smaller: its rollback still puts back all it replaced, also when the
# repeat was cut short as it finished.
for cut in none kept moved installing; do
  fresh_server
  run v1.0.0 >/dev/null
  run v1.1.0 >/dev/null
  expect "a put-back not flushed ($cut)" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced --auto-only v1.2.0)"
  still_auto "--auto-only of a whole install's tag ($cut)"
  still_auto "its retry ($cut)"
  case $cut in
    kept) expect "the repeat killed as it keeps the unfinished run's list" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/moved run --auto-only v1.1.0 2>/dev/null)"
      rm -r "$TI_PREFIX/releases/.lock" ;;
    moved) expect "the repeat killed as it writes moved" 137 "$(FAKE_MV_KILL_SECOND=1 FAKE_MV_KILL=$TI_PREFIX/releases/moved run --auto-only v1.1.0 2>/dev/null)"
      # The kept build it was replacing is set aside, as the refusal says.
      rm -r "$TI_PREFIX/releases/.lock"; mv "$TI_PREFIX/releases/.replaced" "$TI_PREFIX/releases/.aside-v1.1.0" ;;
    installing) expect "the repeat stopped before its mark goes" 1 "$(FAKE_RM_FAIL=$TI_PREFIX/releases/installing run --auto-only v1.1.0)" ;;
  esac
  expect "the repeat completes ($cut)" 0 "$(run --auto-only v1.1.0)"
  expect "the mark after the repeat ($cut)" unmarked "$(marked)"
  expect "the rollback of the whole install ($cut)" 0 "$(run --rollback)"
  on "the rollback of the whole install ($cut)" v1.0.0 v1.0.0
done
# A run that was leaving this build, not arriving at it, says nothing about the
# move that made it current: repeating the current tag after such a run died, or
# was put back with its flush failing, leaves a rollback that undoes that whole
# move.
for left in killed put-back; do
  fresh_server
  run v1.0.0 >/dev/null
  run v1.1.0 >/dev/null
  run --rollback >/dev/null
  if test "$left" = killed; then
    expect "--auto-only away killed at its first program" 137 "$(FAKE_MV_KILL=$TI_PREFIX/bin/ti-reporter run --auto-only v1.1.0 2>/dev/null)"
    rm -r "$TI_PREFIX/releases/.lock"
  else
    expect "--auto-only away put back, not flushed" 1 "$(FAKE_MV_FAIL=$TI_PREFIX/bin/ti-dashboard FAKE_SYNC_FAIL="bin v1.0.0 marked v1.0.0" synced --auto-only v1.1.0)"
  fi
  expect "the mark of the run away ($left)" marked "$(marked)"
  expect "the current tag after a run away ($left)" 0 "$(run --auto-only v1.0.0)"
  on "the current tag after a run away ($left)" v1.0.0 v1.0.0
  expect "the rollback after a run away ($left)" 0 "$(run --rollback)"
  on "the rollback after a run away ($left)" v1.1.0 v1.1.0
done
# The same with no list of that move left: it counts as every program.
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
old_state
expect "--auto-only away with no list killed" 137 "$(FAKE_MV_KILL=$TI_PREFIX/bin/ti-reporter run --auto-only v1.0.0 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
expect "the current tag after a run away with no list" 0 "$(run --auto-only v1.1.0)"
expect "the rollback after a run away with no list" 0 "$(run --rollback)"
on "the rollback after a run away with no list" v1.0.0 v1.0.0
# And with a run away killed between its two lists, so that only moved.next is
# its own and the mark is still that of the repeat before it.
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
expect "a put-back not flushed before a run away" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced --auto-only v1.2.0)"
still_auto "--auto-only of a whole install's tag before a run away"
expect "--auto-only away killed between its lists" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/installing run --auto-only v1.0.0 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
expect "the current tag after a run away killed between its lists" 0 "$(run --auto-only v1.1.0)"
expect "the rollback after a run away killed between its lists" 0 "$(run --rollback)"
on "the rollback after a run away killed between its lists" v1.0.0 v1.0.0
# An install that finished but was cut short as it ended, or whose last flush
# failed, is still the last install: one after it that is put back leaves a
# rollback that undoes all the finished one moved, whatever an older list of
# the same two builds names.
for end in killed unflushed; do
  for next in v1.2.0 v1.1.0; do
    fresh_server
    run v1.0.0 >/dev/null
    run --auto-only v1.1.0 >/dev/null
    run --rollback >/dev/null
    if test "$end" = killed; then
      expect "a whole install killed as it writes moved ($next)" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/moved run v1.1.0 2>/dev/null)"
      # The kept build it was replacing is set aside, as the refusal says.
      rm -r "$TI_PREFIX/releases/.lock"; mv "$TI_PREFIX/releases/.replaced" "$TI_PREFIX/releases/.aside-v1.1.0"
    else
      expect "a whole install not flushed at its end ($next)" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced v1.1.0)"
      park_original "a whole install not flushed at its end ($next)"
    fi
    expect "$next put back after an install $end at its end" 1 "$(FAKE_MV_FAIL=$TI_PREFIX/bin/ti-dashboard run "$next")"
    says "$next put back after an install $end at its end" "the previous build (v1.1.0) was put back"
    on "$next put back after an install $end at its end" v1.1.0 v1.1.0
    expect "the mark once $next is put back ($end)" unmarked "$(marked)"
    expect "the rollback of an install $end at its end, after $next" 0 "$(run --rollback)"
    on "the rollback of an install $end at its end, after $next" v1.0.0 v1.0.0
  done
done
# When that finished install's moved.next is there but cannot be read, what it
# moved is not known, so the older moved for the same two builds is not
# trusted: it goes, the next rollback is refused and a repeat of the tag counts
# every program. With no moved.next, moved is that install's own and stays.
# The rollback stays refused until a newer tag is installed: the tag again is
# already installed, so it changes nothing.
for list in unreadable absent; do
  fresh_server
  run v1.0.0 >/dev/null
  run --auto-only v1.1.0 >/dev/null
  run --rollback >/dev/null
  expect "a whole install not flushed at its end, moved.next $list" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced v1.1.0)"
  park_original "a whole install not flushed at its end, moved.next $list"
  if test "$list" = unreadable; then
    # A moved.done beside it that does not name it stops every install (see
    # the mismatched and torn cases), so the list here is one whose run left
    # no record.
    rm "$TI_PREFIX/releases/moved.done"
    : >"$TI_PREFIX/releases/moved.next"
  else
    mv "$TI_PREFIX/releases/moved.next" "$TI_PREFIX/releases/moved"
  fi
  expect "v1.2.0 put back, moved.next $list" 1 "$(FAKE_MV_FAIL=$TI_PREFIX/bin/ti-dashboard run v1.2.0)"
  says "v1.2.0 put back, moved.next $list" "the previous build (v1.1.0) was put back"
  on "v1.2.0 put back, moved.next $list" v1.1.0 v1.1.0
  if test "$list" = unreadable; then
    if test -e "$TI_PREFIX/releases/moved"; then fail "an older moved kept beside an unreadable moved.next"; fi
    expect "the rollback, moved.next unreadable" 1 "$(run --rollback)"
    says "the rollback, moved.next unreadable" "a rollback cannot tell what to put back; nothing changed"
    on "the rollback, moved.next unreadable" v1.1.0 v1.1.0
    expect "the tag again, moved.next unreadable" 0 "$(run v1.1.0)"
    says "the tag again, moved.next unreadable" "already installed"
    expect "the rollback after the tag again" 1 "$(run --rollback)"
    expect "a newer tag, moved.next unreadable" 0 "$(run v1.3.0)"
    expect "the rollback after a newer tag" 0 "$(run --rollback)"
    on "the rollback after a newer tag" v1.1.0 v1.1.0
  else
    expect "the rollback, moved.next absent" 0 "$(run --rollback)"
    on "the rollback, moved.next absent" v1.0.0 v1.0.0
  fi
done
# The same for an --auto-only repeat of a whole install's tag whose last flush
# failed: its mark names only the auto programs, its moved.next every one. Once
# that list cannot be read, finishing with the printed --auto-only command must
# not take the mark for what a rollback undoes, or the weekend programs would
# stay on the newer build.
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
# An auto program replaced by hand is what makes the repeat do anything.
fake_program "$TI_PREFIX/bin/ti-reporter" "echo ti-reporter own"
still_auto "an --auto-only repeat not flushed at its end"
rm "$TI_PREFIX/releases/moved.done"
: >"$TI_PREFIX/releases/moved.next"
expect "the printed --auto-only command, moved.next unreadable" 0 "$(run --auto-only v1.1.0)"
on "the printed --auto-only command, moved.next unreadable" v1.1.0 v1.1.0
expect "the rollback after it, moved.next unreadable" 0 "$(run --rollback)"
on "the rollback after it, moved.next unreadable" v1.0.0 v1.0.0

fi

if section durability-copies; then
parked=0

# An older move list cannot make rollback undo more than the last install.
# Weekend programs replaced by hand stay when that install left them alone.
for away in killed "put back"; do
  fresh_server
  run v1.0.0 >/dev/null
  run v1.1.0 >/dev/null
  run --rollback >/dev/null
  own_weekend
  still_auto "--auto-only before a run away ($away)"
  if test "$away" = killed; then
    expect "the run away after it killed" 137 "$(FAKE_MV_KILL=$TI_PREFIX/bin/ti-reporter run --auto-only v1.0.0 2>/dev/null)"
    rm -r "$TI_PREFIX/releases/.lock"
    expect "the tag again after it" 0 "$(run --auto-only v1.1.0)"
  else
    expect "the run away after it put back" 1 "$(run --auto-only v1.2.0)"
  fi
  on "before the rollback, the run away $away" v1.1.0 own
  expect "the rollback, the run away $away" 0 "$(run --rollback)"
  on "the rollback, the run away $away" v1.0.0 own
done
# Nor does a whole repeat of an --auto-only install that died before it was
# recorded, once the build it was repeating is put back.
for at in bin/ti-reporter releases/.replaced; do
  fresh_server
  run v1.0.0 >/dev/null
  run v1.1.0 >/dev/null
  run --rollback >/dev/null
  own_weekend
  run --auto-only v1.1.0 >/dev/null
  expect "a whole repeat killed at $at" 137 "$(FAKE_MV_KILL=$TI_PREFIX/$at run v1.1.0 2>/dev/null)"
  rm -r "$TI_PREFIX/releases/.lock"
  expect "an install put back after a whole repeat killed at $at" 1 "$(run v1.2.0)"
  on "an install put back after a whole repeat killed at $at" v1.1.0 own
  expect "the rollback after a whole repeat killed at $at" 0 "$(run --rollback)"
  on "the rollback after a whole repeat killed at $at" v1.0.0 own
done
# Nor does a whole repeat that did not finish, though the weekend programs put
# in by hand are the tag's own: its moved.next is not the last install's list
# until it records that it finished. It did not finish when killed during its
# moves, after its lists were written, or when it was put back and its last
# flush failed. One killed at current has written moved.done, so it counts as
# finished and rolls back as the same repeat uncut does: the command that
# finishes an unfinished install counts every program but the engine, so the
# weekend programs go back to the previous build too (docs/manual/server.md,
# "Installing by class").
for form in killed:bin/ti-gateway-heal killed:releases/current put-back; do
  for next in v1.2.0 v1.1.0; do
    fresh_server
    run v1.0.0 >/dev/null
    run v1.1.0 >/dev/null
    run --rollback >/dev/null
    own_weekend v1.1.0
    still_auto "--auto-only before a repeat that did not finish ($form, $next)"
    if test "$form" = put-back; then
      expect "a whole repeat put back, not flushed ($next)" 1 "$(FAKE_MV_FAIL=$TI_PREFIX/bin/ti-dashboard FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced v1.1.0)"
      # The stand-in mv fails only once per path: reset it for the next run.
      rm -f "$TI_PREFIX/bin/ti-dashboard.failed-once"
    else
      expect "a whole repeat killed at ${form#*:} ($next)" 137 "$(FAKE_MV_KILL=$TI_PREFIX/${form#*:} run v1.1.0 2>/dev/null)"
      # The kept build it was replacing is set aside, as the refusal says.
      rm -r "$TI_PREFIX/releases/.lock"
      if test -d "$TI_PREFIX/releases/.replaced"; then mv "$TI_PREFIX/releases/.replaced" "$TI_PREFIX/releases/.aside-v1.1.0"; fi
    fi
    if test "$next" = v1.2.0; then
      expect "v1.2.0 put back after a repeat that did not finish ($form)" 1 "$(run v1.2.0)"
    else
      expect "v1.1.0 put back after a repeat that did not finish ($form)" 1 "$(FAKE_MV_FAIL=$TI_PREFIX/bin/ti-dashboard run v1.1.0)"
    fi
    on "$next put back after a repeat that did not finish ($form)" v1.1.0 v1.1.0
    expect "the rollback after a repeat that did not finish ($form, $next)" 0 "$(run --rollback)"
    if test "$form" = killed:releases/current; then
      on "the rollback after a repeat killed at current ($next)" v1.0.0 v1.0.0
    else
      on "the rollback after a repeat that did not finish ($form, $next)" v1.0.0 v1.1.0
    fi
  done
done
# A change of build cut short at previous or current has every program in
# place and its moved.done written, so after a failed install is put back the
# rollback reads that change's own list, not an older one for the same two
# builds, and puts back what the same rollback puts back when nothing was cut
# short. One cut short before previous leaves records that name the old pair,
# so moved stays the list for them and the rollback undoes the older install.
# One whose record that it finished fails stops unfinished, keeping the mark
# and any record it left, and the command it prints finishes it
# (docs/manual/server.md, "Installing by class").
for change in whole auto; do
  for cut in none before-previous at-current current record; do
    fresh_server
    run v1.0.0 >/dev/null
    if test "$change" = whole; then
      run --auto-only v1.1.0 >/dev/null
      flag=
    else
      run v1.1.0 >/dev/null
      flag=--auto-only
    fi
    run --rollback >/dev/null
    own_weekend
    case $cut in
      none) expect "a $change change" 0 "$(run $flag v1.1.0)" ;;
      before-previous) expect "a $change change killed before previous" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/previous run $flag v1.1.0 2>/dev/null)" ;;
      at-current) expect "a $change change killed at current" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/current run $flag v1.1.0 2>/dev/null)" ;;
      current) expect "a $change change stopped after current" 99 "$(FAKE_EXIT_AFTER_MV=$TI_PREFIX/releases/current run $flag v1.1.0 2>/dev/null)" ;;
      record) expect "a $change change whose record failed" 1 "$(FAKE_SYNC_FAIL='releases/moved.done *' synced $flag v1.1.0)"
        says "a $change change whose record failed" "could not record in $TI_PREFIX/releases/moved.done that it finished" ;;
    esac
    case $cut in
      none) cur_want=v1.1.0 prev_want=v1.0.0 mark_want=unmarked ;;
      before-previous | record) cur_want=v1.0.0 prev_want=v1.1.0 mark_want=marked ;;
      at-current) cur_want=v1.0.0 prev_want=v1.0.0 mark_want=marked ;;
      current) cur_want=v1.1.0 prev_want=v1.0.0 mark_want=marked ;;
    esac
    expect "a $change change cut at $cut: current" "$cur_want" "$(state current)"
    expect "a $change change cut at $cut: previous" "$prev_want" "$(state previous)"
    expect "a $change change cut at $cut: the mark" "$mark_want" "$(marked)"
    if test "$cut" != none && test "$cut" != record && test ! -f "$TI_PREFIX/releases/moved.done"; then
      fail "a $change change cut at $cut has no moved.done"
    fi
    rm -rf "$TI_PREFIX/releases/.lock"
    if test -d "$TI_PREFIX/releases/.replaced"; then mv "$TI_PREFIX/releases/.replaced" "$TI_PREFIX/releases/.aside-$change-$cut"; fi
    if test "$cut" = record; then
      expect "the $change change finished after its record failed" 0 "$(run $flag v1.1.0)"
      expect "the $change change finished after its record failed: current" v1.1.0 "$(state current)"
    fi
    expect "a failed install after a $change change cut at $cut" nonzero "$(nonzero "$(run v1.2.0)")"
    expect "a failed install after a $change change cut at $cut clears the mark" unmarked "$(marked)"
    # The older install was the --auto-only v1.1.0 (whole) or the whole v1.1.0
    # (auto) the first rollback undid, and moved names its programs. After the
    # auto change the kept v1.1.0 build is the cut run's, which left the
    # weekend programs on no release it kept a copy of, so that rollback is
    # refused, changing nothing, rather than widened or read from another list.
    if test "$cut" = before-previous && test "$change" = auto; then
      before=$(for p in $programs; do installed "$p"; done)
      expect "the rollback after an auto change cut before previous" 1 "$(run --rollback)"
      says "the rollback after an auto change cut before previous" "no copy of it was kept, so it could not be put back; nothing changed"
      expect "the refused rollback after an auto change cut before previous changes nothing" "$before" "$(for p in $programs; do installed "$p"; done)"
      continue
    fi
    expect "the rollback after a $change change cut at $cut" 0 "$(run --rollback)"
    got=$(for p in $programs; do installed "$p"; done)
    case $cut in
      none) want=$got ;;
      before-previous) on "the rollback after a whole change cut before previous" v1.1.0 v1.0.0 ;;
      *) expect "the rollback after a $change change cut at $cut puts back what it would uncut" "$want" "$got" ;;
    esac
  done
done
# A moved.done that is there but is not exactly the SHA-256 of moved.next,
# whether it names another list or is torn, leaves what the last install moved
# unknown: an install refuses, changing nothing, and says to stop and ask the
# owner (docs/manual/server.md, "Release state").
for form in mismatched torn; do
  fresh_server
  run v1.0.0 >/dev/null
  run v1.1.0 >/dev/null
  run --rollback >/dev/null
  own_weekend
  still_auto "--auto-only before a $form moved.done"
  test -f "$TI_PREFIX/releases/moved.done" || fail "a run that recorded its build records moved.done"
  if test "$form" = mismatched; then
    # shellcheck disable=SC2086  # one name per line
    printf 'v1.0.0 v1.1.0 %d\n%s\n' "$(printf '%s\n' $auto | sed 1d | wc -l)" "$(printf '%s\n' $auto | sort -u | sed 1d)" >"$TI_PREFIX/releases/moved.next"
  else
    head -c 32 "$TI_PREFIX/releases/moved.done" >"$work/torn" && cat "$work/torn" >"$TI_PREFIX/releases/moved.done"
  fi
  server_files >"$work/before"
  expect "an --auto-only retry over a $form moved.done" 1 "$(run --auto-only v1.1.0)"
  says "an --auto-only retry over a $form moved.done" "$TI_PREFIX/releases/moved.done does not name $TI_PREFIX/releases/moved.next, so what the last install moved is not known; nothing installed. Stop and ask the owner"
  server_files >"$work/after"
  cmp -s "$work/before" "$work/after" || fail "an --auto-only retry over a $form moved.done changed the server: $(diff "$work/before" "$work/after")"
done
# A change of build from a build with no .tags cut short before previous
# keeps moved, so once a failed install is put back the rollback still undoes
# only the --auto-only install moved names, never every program
# (docs/manual/server.md, "Installing by class").
fresh_server
run --auto-only v1.0.0 >/dev/null
run --rollback >/dev/null
expect "a change from the first build killed before previous" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/previous run v1.1.0 2>/dev/null)"
rm -rf "$TI_PREFIX/releases/.lock"
if test -d "$TI_PREFIX/releases/.replaced"; then mv "$TI_PREFIX/releases/.replaced" "$TI_PREFIX/releases/.aside-first"; fi
expect "a failed install after the change from the first build" nonzero "$(nonzero "$(run v1.2.0)")"
expect "a failed install after the change from the first build clears the mark" unmarked "$(marked)"
test -f "$TI_PREFIX/releases/moved" || fail "a change from the first build cut before previous removed moved"
expect "the rollback after the change from the first build" 0 "$(run --rollback)"
on "the rollback after the change from the first build" v1.0.0 hand
# A moved.done that is a folder or a link is refused before anything changes.
for form in folder link; do
  fresh_server
  run v1.0.0 >/dev/null
  run v1.1.0 >/dev/null
  rm -f "$TI_PREFIX/releases/moved.done"
  if test "$form" = folder; then mkdir "$TI_PREFIX/releases/moved.done"; else echo x >"$work/done-target"; ln -s "$work/done-target" "$TI_PREFIX/releases/moved.done"; fi
  expect "an install over a moved.done that is a $form" 1 "$(run v1.0.0)"
  says "an install over a moved.done that is a $form" "malformed $TI_PREFIX/releases/moved.done"
  on "an install over a moved.done that is a $form" v1.1.0 v1.1.0
done
# Nor does one killed between its two lists, so that moved.next names the
# weekend programs and the mark does not: --auto-only may finish that install,
# and its rollback leaves them alone.
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
run --rollback >/dev/null
own_weekend
still_auto "--auto-only before a whole repeat killed between its lists"
expect "a whole repeat killed between its lists" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/installing run v1.1.0 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
on "a whole repeat killed between its lists" v1.1.0 own
expect "--auto-only after a whole repeat killed between its lists" 0 "$(run --auto-only v1.1.0)"
on "--auto-only after a whole repeat killed between its lists" v1.1.0 own
expect "the rollback after a whole repeat killed between its lists" 0 "$(run --rollback)"
on "the rollback after a whole repeat killed between its lists" v1.0.0 own
# The same when the programs put in by hand are that tag's own, so its .tags
# does not show that the install left them alone.
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
run --rollback >/dev/null
own_weekend v1.1.0
still_auto "--auto-only with the tag's own weekend programs"
expect "a whole repeat over the tag's own weekend programs killed" 137 "$(FAKE_MV_KILL=$TI_PREFIX/releases/installing run v1.1.0 2>/dev/null)"
rm -r "$TI_PREFIX/releases/.lock"
expect "--auto-only after that repeat" 0 "$(run --auto-only v1.1.0)"
on "--auto-only after that repeat" v1.1.0 v1.1.0
expect "the rollback after that repeat" 0 "$(run --rollback)"
on "the rollback after that repeat" v1.0.0 v1.1.0
# A finished install's list that cannot be put on disk as moved refuses the next
# run with nothing replaced, and the list is still right for the one after it.
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run --rollback >/dev/null
expect "a whole install not flushed before its list is kept" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced v1.1.0)"
park_original "a whole install not flushed before its list is kept"
expect "its list not flushed" 1 "$(FAKE_SYNC_FAIL="releases v1.1.0 marked v1.1.0" synced v1.3.0)"
says "its list not flushed" "could not keep the list of what the last install replaced; nothing installed"
on "its list not flushed" v1.1.0 v1.1.0
expect "the mark after its list is not flushed" marked "$(marked)"
expect "a put-back once its list is kept" 1 "$(run v1.2.0)"
expect "the rollback once its list is kept" 0 "$(run --rollback)"
on "the rollback once its list is kept" v1.0.0 v1.0.0
# One that moved, or may have moved, the weekend programs is not.
fresh_server
run v1.0.0 >/dev/null
expect "a whole install not flushed" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced v1.1.0)"
says "a whole install not flushed" "finish it: sudo ti-release v1.1.0"
if grep -Fq ".replaced" "$work/out"; then fail "a new tag suggests moving a nonexistent .replaced"; fi
run --status >/dev/null
says "status after a whole install not flushed" "until sudo ti-release <tag> completes"
: >"$TI_PREFIX/releases/installing"
run --status >/dev/null
says "status with a list that cannot be read" "until sudo ti-release <tag> completes"
expect "an --engine install not flushed" 1 "$(FAKE_SYNC_FAIL="bin v1.3.0 marked v1.3.0" synced --engine v1.3.0)"
says "an --engine install not flushed" "finish it: sudo ti-release --engine v1.3.0"
# A refused rollback of an --auto-only install names the same class.
fresh_server
rm "$TI_PREFIX/bin/ti-gateway-start"
run --auto-only v1.0.0 >/dev/null
expect "a rollback to a build with no starter" 1 "$(run --rollback)"
says "a rollback to a build with no starter" "Roll forward instead: sudo ti-release --auto-only v1.0.0 or a newer tag"

# The engine put back is on disk before its pending mark goes. While it is not
# known to be, the mark stays, so the next --engine run keeps the first
# snapshot and never takes one of a torn engine (ADR 0027 §6).
pending() { test -e "$TI_PREFIX/releases/.engine-before/pending" && echo pending || echo "done"; }
for f in bin bin/ti-engine bin/operator bin/BUILD; do
  fresh_server
  run v1.0.0 >/dev/null
  expect "an engine put back, $f not flushed" 1 "$(FAKE_SYNC_FAIL="$f v1.2.0 *" synced --engine v1.2.0)"
  flushed "an engine put back" "$f v1.2.0 marked v1.0.0"
  says "an engine put back, $f not flushed" "the engine put back could not be forced to disk"
  unfinished "an engine put back, $f not flushed" previous "the engine could not be forced to disk"
  on "an engine put back, $f not flushed" v1.0.0 v1.0.0
  expect "the engine's mark after $f not flushed" pending "$(pending)"
  expect "the programs' mark after $f not flushed" unmarked "$(marked)"
  run --status >/dev/null
  says "status after $f not flushed" "engine install: UNFINISHED"
  fake_program "$TI_PREFIX/bin/ti-engine" torn
  expect "the next --engine run after $f not flushed" 1 "$(run --engine v1.2.0)"
  on "the next --engine run after $f not flushed" v1.0.0 v1.0.0
  expect "the engine's mark after a flushed put-back" "done" "$(pending)"
done
# A same-tag engine reinstall must finish flushing the replacement before
# clearing pending (docs/manual/server.md, "The engine snapshot").
fresh_server
expect "install the engine before a same-tag retry" 0 "$(run --engine v1.1.0)"
FAKE_SYNC_FAIL="bin/ti-engine v1.2.0 *" synced --engine v1.2.0 >/dev/null
expect "the inherited mark before the same tag" pending "$(pending)"
expect "the same --engine tag not flushed" 1 "$(FAKE_SYNC_FAIL="bin/ti-engine *" synced --engine v1.1.0)"
says "the same --engine tag not flushed" "to disk"
expect "the engine's mark after the same tag not flushed" pending "$(pending)"
park_original "the same --engine tag not flushed"
expect "the same --engine tag" 0 "$(synced --engine v1.1.0)"
says "the same --engine tag" "keeping the pending engine snapshot"
says "the same --engine tag" "the engine build and its operator were installed"
flushed "the same --engine tag" "bin/ti-engine v1.1.0 marked v1.1.0"
expect "the engine's mark after the same tag" "done" "$(pending)"

# A saved tag cannot claim the older weekend programs as its own, even
# when their hashes match bin (server.md, Installing by class).
fresh_server
expect "install the target engine" 0 "$(run --engine v1.1.0)"
expect "install older weekend programs" 0 "$(run v1.0.0)"
expect "upgrade only the auto programs" 0 "$(run --auto-only v1.1.0)"
expect "leave the target engine pending" 1 "$(FAKE_SYNC_FAIL="bin/ti-engine v1.2.0 *" synced --engine v1.2.0)"
expect "the engine's mark before relabelling" pending "$(pending)"
on "before relabelling" v1.1.0 v1.0.0 v1.1.0
saved=$TI_PREFIX/releases/v1.1.0
awk '/^ti-gateway-/ { $2 = "v1.1.0" } { print }' "$saved/.tags" >"$work/relabelled"
mv "$work/relabelled" "$saved/.tags"
for flag in '' --engine; do
  description="same tag ${flag:-without flags} with relabelled weekend programs"
  expect "$description" 1 "$(run ${flag:+"$flag"} v1.1.0)"
  says "$description" "the tag list $saved/.tags is damaged"
  says "$description" "kept copy of the current build"
  expect "$description: engine's mark" pending "$(pending)"
  on "$description" v1.1.0 v1.0.0 v1.1.0
done

# Matching installed bytes and .tags cannot excuse an inconsistent saved
# generation or finish an engine install (server.md, Installing by class).
for marker in missing six; do
  fresh_server
  expect "finish the install before a $marker marker" 0 "$(run v1.0.0)"
  saved=$TI_PREFIX/releases/v1.0.0
  if test "$marker" = missing; then rm "$saved/.programs"; else echo six >"$saved/.programs"; fi
  for flag in '' --auto-only; do
    description="same tag ${flag:-without flags} with a $marker marker"
    expect "$description" 1 "$(run ${flag:+"$flag"} v1.0.0)"
    says "$description" "kept copy of the current build"
    if grep -Fq "nothing to do" "$work/out"; then fail "$description reports nothing to do"; fi
  done
done

for marker in missing six; do
  fresh_server
  expect "install the engine before a $marker marker" 0 "$(run --engine v1.0.0)"
  expect "leave the engine pending" 1 "$(FAKE_SYNC_FAIL="bin/ti-engine v1.2.0 *" synced --engine v1.2.0)"
  expect "the engine's mark before retry" pending "$(pending)"
  saved=$TI_PREFIX/releases/v1.0.0
  if test "$marker" = missing; then rm "$saved/.programs"; else echo six >"$saved/.programs"; fi
  expect "same --engine tag with a $marker marker" 1 "$(run --engine v1.0.0)"
  says "same --engine tag with a $marker marker" "kept copy of the current build"
  expect "the engine's mark after a $marker marker" pending "$(pending)"
done

# The copies a put-back needs are on disk before anything is replaced: the
# hand-installed build and the engine snapshot may have no other copy.
fresh_server
expect "a flushed first install" 0 "$(synced --engine v1.0.0)"
for f in $programs BUILD checksums.txt; do flushed "a first install, before the first program" "releases/initial/$f hand unmarked "; done
for f in releases/initial releases releases/current.new; do flushed "a first install, before the first program" "$f hand unmarked "; done
for f in /initial.new/ti-engine /initial.new/operator /initial.new/BUILD /initial.new/checksums.txt /initial.new/engine-set /initial.new ''; do
  flushed "an --engine install, before the first program" "releases/.engine-before$f hand unmarked initial"
done
flushed "an --engine install, after marking the snapshot" "releases/.engine-before hand unmarked initial pending"
for at in releases/initial/ti-engine releases/initial releases/current.new; do
  fresh_server
  expect "a first install, $at not flushed" 1 "$(FAKE_SYNC_FAIL="$at *" synced v1.0.0)"
  says "a first install, $at not flushed" "nothing installed"
  on "a first install, $at not flushed" hand hand
  expect "current after $at not flushed" none "$(state current)"
  expect "the retry after $at not flushed" 1 "$(synced v1.0.0)"
  says "the retry after $at not flushed" "current and previous are missing but a saved build exists"
  on "the retry after $at not flushed" hand hand
done
for at in /initial.new/ti-engine /initial.new swap pending; do
  fresh_server
  expect "setup for snapshot flush at $at" 0 "$(synced --engine v1.0.0)"
  snap=$TI_PREFIX/releases/.engine-before/initial
  snap_sums=$(tree_sums "$snap")
  bin_was=$(tree_sums "$TI_PREFIX/bin")
  what="an engine snapshot, '$at' not flushed"
  reason="could not keep a copy of the installed engine; nothing installed"
  case $at in
    swap) line="releases/.engine-before v1.0.0 unmarked v1.0.0" ;;
    pending) line="releases/.engine-before v1.0.0 unmarked v1.0.0 pending"; reason="could not mark the engine copy; nothing installed" ;;
    *) line="releases/.engine-before$at v1.0.0 unmarked v1.0.0" ;;
  esac
  expect "$what" 1 "$(FAKE_SYNC_FAIL="$line" synced --engine v1.1.0)"
  flushed "$what" "$line"
  says "$what" "$reason"
  expect "$what leaves bin" "$bin_was" "$(tree_sums "$TI_PREFIX/bin")"
  case $at in
    swap | pending)
      for f in ti-engine operator BUILD; do cmp -s "$snap/$f" "$TI_PREFIX/bin/$f" || fail "$what: snapshot differs from bin/$f"; done ;;
    *) expect "$what keeps the old snapshot" "$snap_sums" "$(tree_sums "$snap")" ;;
  esac
  expect "the engine's mark, '$at' not flushed" "done" "$(pending)"
  expect "the programs' mark, '$at' not flushed" unmarked "$(marked)"
  expect "the retry after '$at' not flushed" 0 "$(synced --engine v1.1.0)"
done

# The engine and operator move only with --engine, and their tags with them.
fresh_server
run --engine v1.0.0 >/dev/null
tags "--engine" v1.0.0 v1.0.0 v1.0.0
run --auto-only v1.1.0 >/dev/null
run v1.3.0 >/dev/null
on "later installs keep the engine" v1.3.0 v1.3.0 v1.0.0
tags "later installs keep the engine's tag" v1.3.0 v1.3.0 v1.0.0
expect "rollback keeps the engine" 0 "$(run --rollback)"
on "rollback keeps the engine" v1.1.0 v1.0.0 v1.0.0
tags "rollback keeps the engine's tag" v1.1.0 v1.0.0 v1.0.0

# A damaged tag list is refused before anything moves, and claims nothing.
for damage in '' 'ti-reporter v1.1.0' 'ti-reporter v9.9.9 0'; do
  fresh_server
  run v1.0.0 >/dev/null
  run --auto-only v1.1.0 >/dev/null
  printf '%s\n' "$damage" >"$TI_PREFIX/releases/v1.1.0/.tags"
  expect "an install over the damaged list '$damage'" 1 "$(run v1.3.0)"
  says "an install over a damaged list" "nothing installed"
  on "an install over the damaged list '$damage'" v1.1.0 v1.0.0
done
# So is a weekday build whose kept copy of a held-back program is gone.
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run v1.3.0 >/dev/null
rm "$TI_PREFIX/releases/v1.1.0/.ti-gateway-heal-installed"
expect "a rollback with a missing kept copy" 1 "$(run --rollback)"
says "a rollback with a missing kept copy" "nothing changed"
on "a rollback with a missing kept copy" v1.3.0 v1.3.0

# A rollback to a split build puts its weekend programs back from their kept
# copies, which may be the only ones: those programs and bin reach the disk
# before current names the build or the copies kept with it go. A flush that
# fails there leaves the records, the copies and their checksums as they were,
# keeps the mark, and reports the rollback failed (docs/manual/server.md,
# "After an install or rollback that died").
kept_copies() { (cd "$TI_PREFIX/releases/v1.1.0" && for f in .*-installed .*-installed.sha256; do printf '%s %s\n' "$f" "$(sha "$f")"; done); }
for at in bin bin/ti-gateway-start; do
  what="a rollback whose restored $at cannot be flushed"
  fresh_server
  run v1.0.0 >/dev/null
  run --auto-only v1.1.0 >/dev/null
  run v1.3.0 >/dev/null
  kept_copies >"$work/kept-before"
  expect "$what" 1 "$(FAKE_SYNC_FAIL="$at * marked v1.3.0" synced --rollback)"
  says "$what" "could not be forced to disk"
  says "$what" "the copies kept with v1.1.0 were left"
  expect "$what: current" v1.3.0 "$(state current)"
  expect "$what: previous" v1.1.0 "$(state previous)"
  expect "$what: the mark" marked "$(marked)"
  expect "$what: the kept copies" "$(cat "$work/kept-before")" "$(kept_copies)"
  # Finishing the build the records name, then rolling back again, works.
  expect "$what: finished" 0 "$(run v1.3.0)"
  expect "$what: rolled back again" 0 "$(run --rollback)"
  on "$what: rolled back again" v1.1.0 v1.0.0
done
# The same under --engine --rollback: the previous build's engine is already
# in, so the engine mark stays too, and the command printed to finish is run at
# the approved fresh run (ADR 0027 section 6).
what="an --engine rollback whose restored bin cannot be flushed"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run v1.3.0 >/dev/null
kept_copies >"$work/kept-before"
expect "$what" 1 "$(FAKE_SYNC_FAIL="bin * marked v1.3.0" synced --engine --rollback)"
says "$what" "the copies kept with v1.1.0 were left"
says "$what" "sudo ti-release --engine v1.3.0 at the approved fresh run"
expect "$what: current" v1.3.0 "$(state current)"
expect "$what: the mark" marked "$(marked)"
expect "$what: the engine mark" pending "$(pending)"
expect "$what: the kept copies" "$(cat "$work/kept-before")" "$(kept_copies)"
expect "$what: finished" 0 "$(run --engine v1.3.0)"
expect "$what: the engine mark after it" "done" "$(pending)"
expect "$what: the mark after it" unmarked "$(marked)"
# A failed install puts the weekend programs back from the copies kept with the
# current build, which may be the only ones: those copies go only once the
# programs put back are on disk.
what="a failed install whose put-back cannot be flushed"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
expect "$what" 1 "$(FAKE_SYNC_FAIL="bin v1.1.0 marked v1.1.0" synced v1.2.0)"
says "$what" "the programs put back could not be forced to disk"
unfinished "$what" previous "the programs could not be forced to disk"
says "$what" "the copies kept with v1.1.0 were left"
for p in $weekend; do
  k=$TI_PREFIX/releases/v1.1.0/.$p-installed
  if test "$p" = ti-gateway-start; then k=$TI_PREFIX/releases/v1.1.0/.starter-installed; fi
  test -e "$k" || fail "$what: the copy of $p was dropped"
  expect "$what: the copy of $p is the program put back" "$(sha "$TI_PREFIX/bin/$p")" "$(sha "$k" 2>/dev/null)"
done
expect "$what: the mark" marked "$(marked)"
on "$what" v1.1.0 v1.0.0
# The same, but the build's folder cannot be forced to disk once those copies
# are gone: they could come back after a power cut, so the mark stays.
what="a failed install whose put-back folder cannot be flushed"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
expect "$what" 1 "$(FAKE_SYNC_GONE=$TI_PREFIX/releases/v1.1.0/.starter-installed FAKE_SYNC_FAIL="releases/v1.1.0 v1.1.0 marked v1.1.0" synced v1.2.0)"
says "$what" "WARNING: the folder $TI_PREFIX/releases/v1.1.0 could not be forced to disk after its kept copies were removed"
unfinished "$what" previous "the build folder could not be forced to disk"
test ! -e "$TI_PREFIX/releases/v1.1.0/.starter-installed" || fail "$what: the copy of ti-gateway-start was kept"
expect "$what: the mark" marked "$(marked)"
on "$what" v1.1.0 v1.0.0
# A put-back whose unfinished-run mark cannot be removed is not a finished
# recovery: the next --rollback would be refused.
what="a failed install whose mark cannot be removed"
fresh_server
run v1.0.0 >/dev/null
expect "$what" 1 "$(FAKE_RM_FAIL=$TI_PREFIX/releases/installing FAKE_MV_FAIL=$TI_PREFIX/bin/ti-reporter run v1.1.0)"
rm -f "$TI_PREFIX/bin/ti-reporter.failed-once"
says "$what" "WARNING: could not remove $TI_PREFIX/releases/installing, so the next --rollback will be refused; run sudo ti-release <a good tag>"
unfinished "$what" previous "$TI_PREFIX/releases/installing could not be removed"
expect "$what: the mark" marked "$(marked)"
# A put-back whose kept copies cannot be removed is not a finished recovery,
# and each copy left loses its checksum, so no later put-back installs it and
# the next install is refused until it is removed by hand (fail closed,
# docs/manual/server.md, "If a release fails part way").
what="a failed install whose kept copies cannot be removed"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
expect "$what" 1 "$(FAKE_RM_FAIL="$TI_PREFIX/releases/v1.1.0/.*-installed" FAKE_MV_FAIL=$TI_PREFIX/bin/ti-reporter run v1.2.0)"
rm -f "$TI_PREFIX/bin/ti-reporter.failed-once"
says "$what" "WARNING: could not remove the kept copy"
unfinished "$what" previous "a copy kept with v1.1.0 could not be removed"
for p in $weekend; do
  k=$TI_PREFIX/releases/v1.1.0/.$p-installed
  if test "$p" = ti-gateway-start; then k=$TI_PREFIX/releases/v1.1.0/.starter-installed; fi
  test -e "$k" || fail "$what: the copy of $p was removed"
  test ! -e "$k.sha256" || fail "$what: the checksum of the copy of $p left was kept"
done
expect "$what: the next install" nonzero "$(nonzero "$(run v1.2.0)")"
says "$what: the next install" "a copy kept with the current build (v1.1.0) failed its check"
# The same after a rollback: the copies it put back but could not remove lose
# their checksums, and the rollback does not say it finished.
what="a rollback whose kept copies cannot be removed"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run v1.3.0 >/dev/null
expect "$what" 1 "$(FAKE_RM_FAIL="$TI_PREFIX/releases/v1.1.0/.*-installed" run --rollback)"
says "$what" "WARNING: could not remove the kept copy"
says "$what" "the rollback to v1.1.0 is installed and recorded, but a copy kept with v1.1.0 could not be removed; see the WARNING or ALERT above"
expect "$what: current" v1.1.0 "$(state current)"
for p in $weekend; do
  k=$TI_PREFIX/releases/v1.1.0/.$p-installed
  if test "$p" = ti-gateway-start; then k=$TI_PREFIX/releases/v1.1.0/.starter-installed; fi
  test -e "$k" || fail "$what: the copy of $p was removed"
  test ! -e "$k.sha256" || fail "$what: the checksum of the copy of $p left was kept"
done
expect "$what: the next install" nonzero "$(nonzero "$(run v1.3.0)")"
says "$what: the next install" "a copy kept with the current build (v1.1.0) failed its check"
# An engine-class copy, which an older ti-release could keep, is never put
# back, so a put-back leaves it as it is (docs/manual/server.md, "If a release
# fails part way").
what="a failed install over an engine-class kept copy"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
k=$TI_PREFIX/releases/v1.1.0/.ti-engine-installed
cp "$TI_PREFIX/bin/ti-engine" "$k"
sha "$k" >"$k.sha256"
expect "$what" 1 "$(FAKE_RM_FAIL=$k FAKE_MV_FAIL=$TI_PREFIX/bin/ti-reporter run v1.2.0)"
rm -f "$TI_PREFIX/bin/ti-reporter.failed-once"
if grep -Fq "$k" "$work/out"; then fail "$what: the put-back tried the engine-class copy: $(cat "$work/out")"; fi
test -e "$k.sha256" || fail "$what: the engine-class copy's checksum was removed"
says "$what" "was put back"
# A put-back that leaves a kept copy with its checksum and keeps the
# unfinished-run mark says the next install is not refused for that copy:
# that install skips left_kept (docs/manual/server.md, "If a release fails
# part way").
what="a failed install that leaves a kept copy and its mark"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
expect "$what" 1 "$(FAKE_RM_FAIL="@($TI_PREFIX/releases/installing|$TI_PREFIX/releases/v1.1.0/.starter-installed?(.sha256))" FAKE_MV_FAIL=$TI_PREFIX/bin/ti-reporter run v1.2.0)"
rm -f "$TI_PREFIX/bin/ti-reporter.failed-once"
says "$what" "ALERT: these copies kept with v1.1.0 could not be removed, nor their checksums: $TI_PREFIX/releases/v1.1.0/.starter-installed; $TI_PREFIX/releases/installing is kept, so the next install is NOT refused for them"
unfinished "$what" previous "a copy kept with v1.1.0 could not be removed, $TI_PREFIX/releases/installing could not be removed"
# When every kept copy and its checksum are left, the ALERT names each one:
# removing only some would leave the rest for a later failed install to put
# back (docs/manual/server.md, "If a release fails part way").
what="a failed install that leaves every kept copy and its mark"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
expect "$what" 1 "$(FAKE_RM_FAIL="@($TI_PREFIX/releases/installing|$TI_PREFIX/releases/v1.1.0/.*-installed?(.sha256))" FAKE_MV_FAIL=$TI_PREFIX/bin/ti-reporter run v1.2.0)"
rm -f "$TI_PREFIX/bin/ti-reporter.failed-once"
unfinished "$what" previous "a copy kept with v1.1.0 could not be removed, $TI_PREFIX/releases/installing could not be removed"
alert=$(grep -F "is NOT refused" "$work/out" || true)
n=0
for k in "$TI_PREFIX"/releases/v1.1.0/.*-installed; do
  test -f "$k.sha256" || fail "$what: the checksum of $k was removed"
  n=$((n + 1))
  case $alert in
    *" $k"[,\;\ ]*) ;;
    *) fail "$what: the ALERT does not name $k: $alert" ;;
  esac
done
expect "$what: the copies left, one per weekend program" "$(xargs -n1 <<<"$weekend" | wc -l | tr -d ' ')" "$n"
# kept_v110_left: the copies kept with v1.1.0 and their checksums still there.
kept_v110_left() { (cd "$TI_PREFIX/releases/v1.1.0" && for f in .*-installed .*-installed.sha256; do if test -e "$f"; then echo "$f"; fi; done); }
# With the mark kept, a copy left without its checksum, or a checksum left
# without its copy, is still refused by the next install's check before
# anything is installed, so neither is said to be one the next install could
# put back (docs/manual/server.md, "If a release fails part way").
for how in copy checksum; do
  case $how in
    copy) left="$TI_PREFIX/releases/v1.1.0/.*-installed" ;;
    checksum) left="$TI_PREFIX/releases/v1.1.0/.*-installed.sha256" ;;
  esac
  what="a failed install that leaves a kept $how alone and its mark"
  fresh_server
  run v1.0.0 >/dev/null
  run --auto-only v1.1.0 >/dev/null
  expect "$what" 1 "$(FAKE_RM_FAIL="@($TI_PREFIX/releases/installing|$left)" FAKE_MV_FAIL=$TI_PREFIX/bin/ti-reporter run v1.2.0)"
  rm -f "$TI_PREFIX/bin/ti-reporter.failed-once"
  unfinished "$what" previous "a copy kept with v1.1.0 could not be removed, $TI_PREFIX/releases/installing could not be removed"
  if grep -Fq "is NOT refused" "$work/out"; then fail "$what: says the next install is not refused: $(cat "$work/out")"; fi
  if test "$how" = checksum; then
    test -n "$(kept_v110_left)" || fail "$what: no checksum was left"
  fi
  expect "$what: the next install" nonzero "$(nonzero "$(run v1.3.0)")"
  says "$what: the next install" "a copy kept with the current build (v1.1.0) failed its check"
  says "$what: the next install" "nothing installed"
done
# When neither a kept copy nor its checksum can be removed, or only its
# checksum is left, the next install is refused until both are removed by
# hand: a program installed meanwhile would otherwise be replaced by that old
# copy at a later failed install (fail closed, docs/manual/server.md, "If a
# release fails part way"). A copy left with its checksum is refused as one a
# run could not remove; a checksum left alone fails the kept copies' check
# first, as the copy it records is missing, so the run cannot tell it from a
# lost copy.
for how in both checksum; do
  case $how in
    both)
      left="$TI_PREFIX/releases/v1.1.0/.starter-installed?(.sha256)" said="ALERT: could not remove the kept copy"
      refused="was left by a run that could not remove it" ;;
    checksum)
      left="$TI_PREFIX/releases/v1.1.0/.*-installed.sha256" said="WARNING: removed the kept copy $TI_PREFIX/releases/v1.1.0/.starter-installed but not its checksum $TI_PREFIX/releases/v1.1.0/.starter-installed.sha256"
      refused="the kept copy $TI_PREFIX/releases/v1.1.0/.starter-installed is missing, though its checksum $TI_PREFIX/releases/v1.1.0/.starter-installed.sha256 was recorded" ;;
  esac
  what="a failed install that leaves kept files ($how)"
  fresh_server
  run v1.0.0 >/dev/null
  run --auto-only v1.1.0 >/dev/null
  expect "$what" 1 "$(FAKE_RM_FAIL=$left FAKE_MV_FAIL=$TI_PREFIX/bin/ti-reporter run v1.2.0)"
  rm -f "$TI_PREFIX/bin/ti-reporter.failed-once"
  says "$what" "$said"
  unfinished "$what" previous "a copy kept with v1.1.0 could not be removed"
  test -n "$(kept_v110_left)" || fail "$what: nothing was left"
  for p in $weekend; do fake_program "$TI_PREFIX/bin/$p" "echo $p newer"; done
  expect "$what: the next install" nonzero "$(nonzero "$(run v1.3.0)")"
  says "$what: the next install" "$refused"
  says "$what: the next install" "nothing installed"
  for p in $weekend; do expect "$what: $p left as it is" "echo $p newer" "$(installed "$p")"; done
  what="a rollback that leaves kept files ($how)"
  fresh_server
  run v1.0.0 >/dev/null
  run --auto-only v1.1.0 >/dev/null
  run v1.3.0 >/dev/null
  expect "$what" 1 "$(FAKE_RM_FAIL=$left run --rollback)"
  says "$what" "$said"
  says "$what" "the rollback to v1.1.0 is installed and recorded, but a copy kept with v1.1.0 could not be removed"
  test -n "$(kept_v110_left)" || fail "$what: nothing was left"
  for p in $weekend; do fake_program "$TI_PREFIX/bin/$p" "echo $p newer"; done
  expect "$what: the next install" nonzero "$(nonzero "$(run v1.3.0)")"
  says "$what: the next install" "$refused"
  says "$what: the next install" "nothing installed"
  for p in $weekend; do expect "$what: $p left as it is" "echo $p newer" "$(installed "$p")"; done
  # The run after a rollback that died as it recorded its build: the build is
  # not recorded and the mark stays, so the run after it settles it again and
  # checks those copies against what is installed then.
  what="a run after a killed rollback that leaves kept files ($how)"
  fresh_server
  run v1.0.0 >/dev/null
  run --auto-only v1.1.0 >/dev/null
  run v1.3.0 >/dev/null
  expect "$what: killed" 137 "$(FAKE_RM_KILL=$TI_PREFIX/releases/v1.1.0/.starter-installed run --rollback 2>/dev/null)"
  rm -r "$TI_PREFIX/releases/.lock"
  expect "$what" 1 "$(FAKE_RM_FAIL=$left run v1.3.0)"
  says "$what" "$said"
  says "$what" "the last run died as it recorded v1.1.0, and a copy kept with it could not be removed"
  expect "$what: current" v1.3.0 "$(state current)"
  expect "$what: the mark" marked "$(marked)"
  test -n "$(kept_v110_left)" || fail "$what: nothing was left"
  if test "$how" = both; then
    fake_program "$TI_PREFIX/bin/ti-gateway-start" "echo ti-gateway-start newer"
    expect "$what: the next run" 1 "$(run v1.3.0)"
    says "$what: the next run" "Stop and ask the owner to decide which ti-gateway-start should be installed"
    expect "$what: ti-gateway-start left as it is" "echo ti-gateway-start newer" "$(installed ti-gateway-start)"
  else
    # Each checksum left records a copy now gone, so the next run stops at the
    # first, though the installed program has the bytes it records: only a
    # person can tell that from a lost copy, and nothing changes (fail closed,
    # docs/manual/server.md, "After an install or rollback that died").
    left_before=$(kept_v110_left)
    expect "$what: the next run" 1 "$(run --rollback)"
    says "$what: the next run" "has the bytes recorded for the copy kept with v1.1.0"
    says "$what: the next run" "nothing changed"
    expect "$what: current after the next run" v1.3.0 "$(state current)"
    expect "$what: the mark after the next run" marked "$(marked)"
    expect "$what: what the next run left" "$left_before" "$(kept_v110_left)"
    # Once each checksum it names is removed by hand, as it says, the run
    # after it records the build.
    rm -f "$TI_PREFIX"/releases/v1.1.0/.*-installed.sha256
    expect "$what: the run after the checksums are removed" 1 "$(run --rollback)"
    says "$what: the run after the checksums are removed" "now recorded as the current build"
    expect "$what: current after the checksums are removed" v1.1.0 "$(state current)"
    test -z "$(kept_v110_left)" || fail "$what: the run after the checksums are removed left $(kept_v110_left)"
  fi
done
# A starter copy left without its checksum, byte-identical to the installed
# starter, is the one exception: the next install removes it, since it stands
# for nothing the installed one does not (docs/manual/server.md, "Upgrading
# from the six-program ti-release").
what="a failed install that leaves only the starter copy"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
expect "$what" 1 "$(FAKE_RM_FAIL=$TI_PREFIX/releases/v1.1.0/.starter-installed FAKE_MV_FAIL=$TI_PREFIX/bin/ti-reporter run v1.2.0)"
rm -f "$TI_PREFIX/bin/ti-reporter.failed-once"
unfinished "$what" previous "a copy kept with v1.1.0 could not be removed"
expect "$what: what is left" .starter-installed "$(kept_v110_left)"
expect "$what: the next install" 0 "$(run v1.3.0)"
# drop_legacy_starter removed the copy left, and keep_uncarried kept the
# installed starter again, with its checksum, for a rollback to v1.1.0.
test -e "$TI_PREFIX/releases/v1.1.0/.starter-installed.sha256" || fail "$what: the next install did not keep the starter again with its checksum"
# From the hand-installed build, a rollback whose restored bin cannot be flushed
# names the tag it was rolling back to: installing it finishes the run, and a
# second rollback would put the hand-installed build back.
what="a rollback from the hand-installed build whose restored bin cannot be flushed"
fresh_server
run v1.0.0 >/dev/null
run --rollback >/dev/null
expect "$what: on the hand-installed build" initial "$(state current)"
expect "$what" 1 "$(FAKE_SYNC_FAIL="bin v1.0.0 marked initial" synced --rollback)"
says "$what" "finish it: sudo ti-release v1.0.0, which finishes the rollback"
if grep -qF "roll back again" "$work/out"; then fail "$what says to roll back again: $(cat "$work/out")"; fi
expect "$what: finished" 0 "$(run v1.0.0)"
expect "$what: current after it" v1.0.0 "$(state current)"
# A rollback whose build's folder cannot be forced to disk once the copies kept
# with that build are gone: they could come back after a power cut while
# current names the build, so it is not recorded and the mark stays; the run
# after it settles it.
what="a rollback whose folder cannot be flushed after its kept copies are dropped"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run v1.3.0 >/dev/null
expect "$what" 1 "$(FAKE_SYNC_GONE=$TI_PREFIX/releases/v1.1.0/.starter-installed FAKE_SYNC_FAIL="releases/v1.1.0 v1.1.0 marked v1.3.0" synced --rollback)"
says "$what" "the folder $TI_PREFIX/releases/v1.1.0 could not be forced to disk after the copies kept with it were removed"
# previous already names the build being left, so the message says what
# --status shows: the build rolled back to as current, through the mark.
says "$what" "so previous names v1.3.0, current is still v1.3.0 on disk, and $TI_PREFIX/releases/installing is kept: sudo ti-release --status shows v1.1.0 as current: and the rollback counts as unfinished"
says "$what" "finish it: sudo ti-release v1.1.0"
if grep -qF "the records still name v1.3.0" "$work/out"; then fail "$what says the records still name v1.3.0: $(cat "$work/out")"; fi
expect "$what: current" v1.3.0 "$(state current)"
expect "$what: previous" v1.3.0 "$(state previous)"
expect "$what: the mark" marked "$(marked)"
expect "$what: --status" 0 "$(run --status)"
says "$what: --status" "current: v1.1.0"
test ! -e "$TI_PREFIX/releases/v1.1.0/.starter-installed" || fail "$what: a used copy was left"
expect "$what: the next run" 1 "$(run --rollback)"
says "$what: the next run" "now recorded as the current build"
expect "$what: current after the next run" v1.1.0 "$(state current)"
# With no copy kept with the build rolled back to, none was removed, and the
# message does not say so.
what="a rollback with no kept copies whose folder cannot be flushed"
fresh_server
run v1.0.0 >/dev/null
run v1.1.0 >/dev/null
expect "$what" 1 "$(FAKE_SYNC_PREVIOUS=v1.1.0 FAKE_SYNC_FAIL="releases/v1.0.0 v1.0.0 marked v1.1.0" synced --rollback)"
says "$what" "ALERT: the folder $TI_PREFIX/releases/v1.0.0 could not be forced to disk, so previous names v1.1.0"
says "$what" "finish it: sudo ti-release v1.0.0"
if grep -qF "were removed" "$work/out"; then fail "$what says copies were removed: $(cat "$work/out")"; fi
if grep -qF "at a weekend" "$work/out"; then fail "$what says to run at a weekend: $(cat "$work/out")"; fi
expect "$what: finished" 0 "$(run v1.0.0)"
expect "$what: current after it" v1.0.0 "$(state current)"
expect "$what: previous after it" v1.1.0 "$(state previous)"
expect "$what: the mark after it" unmarked "$(marked)"
# A copy that could not be removed is named as left, not as removed.
what="a rollback whose kept copy is left and whose folder cannot be flushed"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run v1.3.0 >/dev/null
expect "$what" 1 "$(FAKE_RM_FAIL=$TI_PREFIX/releases/v1.1.0/.starter-installed FAKE_SYNC_PREVIOUS=v1.3.0 FAKE_SYNC_FAIL="releases/v1.1.0 v1.1.0 marked v1.3.0" synced --rollback)"
says "$what" "could not be forced to disk after a kept copy or its checksum could not be removed (see the WARNING or ALERT above"
if grep -qF "were removed" "$work/out"; then fail "$what says copies were removed: $(cat "$work/out")"; fi
expect "$what: the mark" marked "$(marked)"
# The copy is left without its checksum, so the finishing command stops for
# the owner, and removing that copy by hand would pass over that stop: the
# message says to keep everything in place and ask the owner, and never to
# remove it (fail closed, docs/manual/server.md, "After an install or rollback
# that died").
says "$what" "Check the disk, keep every copy and checksum left in $TI_PREFIX/releases/v1.1.0 in place, and stop and ask the owner to decide which program should be installed: a copy kept with v1.1.0 has no checksum, so the finishing command, sudo ti-release v1.1.0, stops until then"
if grep -qF "remove what" "$work/out"; then fail "$what says to remove what is left: $(cat "$work/out")"; fi
if grep -qF "by hand once the installed programs are known good" "$work/out"; then fail "$what says to remove a copy by hand: $(cat "$work/out")"; fi
# The finishing command replaces the weekend programs put back from the copies
# kept with v1.1.0, so the message says to run it at a weekend
# (docs/manual/server.md, "After an install or rollback that died").
says "$what" "it also replaces the weekend programs put back from the copies kept with v1.1.0 with that tag's own, so run it at a weekend"
expect "$what: the finishing command before the removal" 1 "$(run v1.1.0)"
says "$what: the finishing command before the removal" "no checksum was recorded for that copy"
expect "$what: the mark before the removal" marked "$(marked)"
# Only once the owner has decided is the copy removed by hand.
rm -f "$TI_PREFIX/releases/v1.1.0/.starter-installed"
expect "$what: the finishing command after the removal" 0 "$(run v1.1.0)"
expect "$what: current after it" v1.1.0 "$(state current)"
expect "$what: previous after it" v1.3.0 "$(state previous)"
expect "$what: the mark after it" unmarked "$(marked)"
# A copy left without its checksum for a program the rollback did not move is
# passed over by the finishing run (restored_kept checks only the moved
# programs), so it does not stop for the owner: the message says to remove it
# first (docs/manual/server.md, "After an install or rollback that died").
what="a rollback whose untouched program's copy is left without its checksum and whose folder cannot be flushed"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
k=$TI_PREFIX/releases/v1.0.0/.starter-installed
cp "$TI_PREFIX/bin/ti-gateway-start" "$k"
sha "$k" >"$k.sha256"
expect "$what" 1 "$(FAKE_RM_FAIL=$k FAKE_SYNC_PREVIOUS=v1.1.0 FAKE_SYNC_FAIL="releases/v1.0.0 v1.0.0 marked v1.1.0" synced --rollback)"
test -e "$k" && test ! -e "$k.sha256" || fail "$what: the case did not leave the copy without its checksum"
if grep -qF "stop and ask the owner" "$work/out"; then fail "$what stops for the owner over a program it did not move: $(cat "$work/out")"; fi
says "$what" "remove what the WARNING or ALERT above names (the copy, its .sha256, or both) by hand once the installed programs are known good, then finish it: sudo ti-release --auto-only v1.0.0"
rm -f "$k"
expect "$what: the finishing command after the removal" 0 "$(run --auto-only v1.0.0)"
expect "$what: current after it" v1.0.0 "$(state current)"
expect "$what: the mark after it" unmarked "$(marked)"
# A copy removed whose checksum is left is named as left too, and the
# finishing command stops on that checksum until it is gone.
what="a rollback whose kept checksum is left and whose folder cannot be flushed"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run v1.3.0 >/dev/null
expect "$what" 1 "$(FAKE_RM_FAIL=$TI_PREFIX/releases/v1.1.0/.starter-installed.sha256 FAKE_SYNC_PREVIOUS=v1.3.0 FAKE_SYNC_FAIL="releases/v1.1.0 v1.1.0 marked v1.3.0" synced --rollback)"
says "$what" "removed the kept copy $TI_PREFIX/releases/v1.1.0/.starter-installed but not its checksum"
says "$what" "could not be forced to disk after a kept copy or its checksum could not be removed"
# Only a checksum is left, which the installed program can be checked against,
# so the message still puts its removal first.
says "$what" "Check the disk, remove what the WARNING or ALERT above names (the copy, its .sha256, or both) by hand once the installed programs are known good, then finish it: sudo ti-release v1.1.0, which records it and finishes the rollback"
expect "$what: the finishing command before the removal" 1 "$(run v1.1.0)"
says "$what: the finishing command before the removal" "its copy is missing, though its checksum was recorded"
rm -f "$TI_PREFIX/releases/v1.1.0/.starter-installed.sha256"
expect "$what: the finishing command after the removal" 0 "$(run v1.1.0)"
expect "$what: the mark after it" unmarked "$(marked)"
# Under --engine --rollback the engine mark stays too, and the finishing
# command is the --engine install, run at the approved fresh run (ADR 0027
# section 6).
what="an --engine rollback whose folder cannot be flushed after its kept copies are dropped"
fresh_server
run v1.0.0 >/dev/null
run --auto-only v1.1.0 >/dev/null
run v1.3.0 >/dev/null
expect "$what" 1 "$(FAKE_SYNC_GONE=$TI_PREFIX/releases/v1.1.0/.starter-installed FAKE_SYNC_FAIL="releases/v1.1.0 v1.1.0 marked v1.3.0" synced --engine --rollback)"
says "$what" "the folder $TI_PREFIX/releases/v1.1.0 could not be forced to disk after the copies kept with it were removed"
says "$what" "finish it: sudo ti-release --engine v1.1.0 at the approved fresh run"
says "$what" "engine install stays unfinished"
says "$what" "it also replaces the weekend programs put back from the copies kept with v1.1.0 with that tag's own, so run it at a weekend"
expect "$what: the mark" marked "$(marked)"
expect "$what: the engine mark" pending "$(pending)"
expect "$what: finished" 0 "$(run --engine v1.1.0)"
expect "$what: current after it" v1.1.0 "$(state current)"
expect "$what: previous after it" v1.3.0 "$(state previous)"
expect "$what: the engine mark after it" "done" "$(pending)"
expect "$what: the mark after it" unmarked "$(marked)"
# Rolled back to the hand-installed build, there is no tag to finish with.
what="a rollback to the hand-installed build whose folder cannot be flushed"
fresh_server
run v1.0.0 >/dev/null
expect "$what" 1 "$(FAKE_SYNC_PREVIOUS=v1.0.0 FAKE_SYNC_FAIL="releases/initial * marked v1.0.0" synced --rollback)"
says "$what" "sudo ti-release --status shows initial as current:"
says "$what" "Check the disk, keep any copies and checksums left in $TI_PREFIX/releases/initial, and stop and ask the owner: there is no tag to finish it with"
if grep -qF "remove what" "$work/out"; then fail "$what says to remove what is left: $(cat "$work/out")"; fi
expect "$what: the mark" marked "$(marked)"

for args in "--auto-only" "--auto-only --engine v1.0.0" "--auto-only --rollback" "--auto-only --status" "--auto-only --auto-only v1.0.0" "--engine --installed" "--installed v1.0.0"; do
  # shellcheck disable=SC2086  # the arguments are split on purpose
  expect "ti-release $args" 1 "$(run $args)"
  says "ti-release $args" "usage:"
done

fi

if section confirm; then

# --confirm asks a program once more just before anything is replaced
# (docs/manual/server.md, "Asking again before the swap").
unset TI_RELEASE_CONFIRM_WAIT
confirm=$work/confirm
# asker BODY: the program --confirm runs; it first logs that it was asked, how
# many arguments it got and what is installed at that moment.
asker() {
  # shellcheck disable=SC2016  # expanded when the program runs
  printf '#!/bin/bash\necho "CONFIRM $# $(tail -1 "$TI_PREFIX/bin/ti-reporter")" >>"$FAKE_CTL_LOG"\necho "$*" >"$FAKE_CTL_LOG.args"\n%s\n' "$1" >"$confirm"
  chmod 0755 "$confirm"
}
# confirm_server [TAG]: install v1.0.0 and optionally TAG, then note every file.
confirm_server() {
  fresh_server
  expect "prepare the first release" 0 "$(run v1.0.0)"
  if test "$#" = 1; then expect "prepare $1" 0 "$(run "$1")"; fi
  : >"$work/ctl.log"
  : >"$work/curl.log"
  (cd "$TI_PREFIX" && find . -type f -exec cksum {} + | sort) >"$work/as-it-was"
}
# nothing_changed DESCRIPTION: every file under the prefix is as it was, no
# unit was restarted, no lock is left and no window of this run is open.
nothing_changed() {
  (cd "$TI_PREFIX" && find . -type f -exec cksum {} + | sort) >"$work/as-it-is"
  cmp -s "$work/as-it-was" "$work/as-it-is" || fail "$1: files changed: $(diff "$work/as-it-was" "$work/as-it-is" | xargs)"
  if grep -q '^restart' "$work/ctl.log"; then fail "$1: a unit was restarted"; fi
  if test -e "$TI_PREFIX/releases/.lock"; then fail "$1: the lock is left"; fi
  if test -e "$work/ctl.log.maint"; then fail "$1: the maintenance window is left open"; fi
}

confirm_server
asker 'exit 0'
expect "a confirmed install" 0 "$(TI_RELEASE_NOW=0 run --auto-only --confirm "$confirm" v1.1.0)"
on "a confirmed install" v1.1.0 v1.0.0
expect "the auto question" "v1.1.0 $auto_names" "$(cat "$work/ctl.log.args")"
expect "the question comes after the wait, once, with nothing replaced" "SLEEP 60 CONFIRM 5 echo ti-reporter v1.0.0 restart ti-dashboard" \
  "$(grep -E '^(SLEEP|CONFIRM|restart)' "$work/ctl.log" | xargs)"
expect "a tag already installed" 0 "$(run --auto-only --confirm "$confirm" v1.1.0)"
expect "a tag already installed asks nothing" 1 "$(grep -c '^CONFIRM' "$work/ctl.log")"
expect "a confirmed whole install" 0 "$(run --confirm "$confirm" v1.3.0)"
on "a confirmed whole install" v1.3.0 v1.3.0
expect "the whole question" "v1.3.0 $auto_names $weekend_names" "$(cat "$work/ctl.log.args")"

# An automatic run can repair operator only with the installed engine's copy.
fresh_server
expect "prepare a matching pair" 0 "$(run --engine v1.0.0)"
cp "$work/rel/v1.1.0/operator" "$TI_PREFIX/bin/operator"
asker 'exit 0'
expect "confirm an operator repair" 0 "$(run --auto-only --confirm "$confirm" v1.1.0)"
expect "the repair is named" "v1.1.0 $auto_names operator" "$(cat "$work/ctl.log.args")"
on "operator comes back to the engine" v1.1.0 v1.0.0 v1.0.0
says "the repair summary" "operator: changed"
expect "finish the same tag" 0 "$(run --confirm "$confirm" v1.1.0)"
expect "all six are replaced and operator already matches" "v1.1.0 $auto_names $weekend_names" "$(cat "$work/ctl.log.args")"

# If operator starts to differ after the list was made, a yes for just the
# auto programs must not authorize a repair.
# shellcheck disable=SC2016  # expanded when the program runs
asker 'echo changed >"$TI_PREFIX/bin/operator"'
expect "no unasked repair" 1 "$(run --auto-only --confirm "$confirm" v1.3.0)"
expect "operator was not replaced" changed "$(installed operator)"

# An invalid wait must not reach shell arithmetic or fall through to rollback.
confirm_server v1.1.0
asker 'exit 0'
for bad in 20s 08 2.5 0 181 '' ' ' -1 0001; do
  expect "wait '$bad'" 1 "$(TI_RELEASE_CONFIRM_WAIT="$bad" run --confirm "$confirm" v1.3.0)"
  says "wait '$bad'" "nothing installed"
  expect "wait '$bad' fetches nothing" "" "$(cat "$work/curl.log")"
  expect "wait '$bad' asks nothing" 0 "$(grep -c '^CONFIRM' "$work/ctl.log")"
  nothing_changed "wait '$bad'"
done

# Simulate Bash skipping the release block. Only --rollback may put v1.0.0 back.
sed 's/^if test "[$]mode" = release; then$/if false; then/' "$script" >"$work/skip-release"
chmod +x "$work/skip-release"
expect "falling through refuses" 1 "$(script=$work/skip-release run --confirm "$confirm" v1.3.0)"
says "falling through" "nothing installed"
nothing_changed "falling through"
expect "explicit rollback still works" 0 "$(run --rollback)"
on "explicit rollback" v1.0.0 v1.0.0

# The real decision as the question: a yes at 10:29Z holds no longer at 10:30Z,
# and a kill switch made during the wait stops the install, as does a decision
# that refuses.
# shellcheck disable=SC2016  # expanded when the program runs
second_ask="work='$work'
repo='$repo'
script='$script'
"'
test "$#" -ge 2 || exit 1
tag=$1
shift
"$script" --programs >"$work/programs.txt" || exit 1
"$script" --installed >"$work/installed.txt" || exit 1
python3 "$repo/deploy/auto_install.py" --now "$(cat "$work/now")" --newest "$tag" \
  --installed "$work/installed.txt" --programs "$work/programs.txt" \
  --calendar "$repo/adapter/marketdata/nyse_calendar.py" --kill-switch "$work/kill/stop" >"$work/permitted"
case $? in
  10)
    # An auto or weekend program already on the tag is replaced by itself.
    for name in "$@"; do
      if grep -Fxq -- "$name" "$work/permitted"; then continue; fi
      grep -Fxq -e "$name auto" -e "$name weekend" "$work/programs.txt" && grep -Fxq -- "$name $tag" "$work/installed.txt" || exit 1
    done
    exit 0 ;;
  11) exit 11 ;;
  *) exit 1 ;;
esac'
mkdir -p "$work/kill"
confirm_server
asker "$second_ask"
asks "Sunday allows the whole release" 2026-12-20T23:59Z v1.1.0 10 "$auto_names $weekend_names"
echo 2026-12-21T00:01Z >"$work/now"
expect "Monday no longer allows the whole release" 1 "$(run --confirm "$confirm" v1.1.0)"
says "Monday" "waiting for Saturday or Sunday UTC"
says "Monday" "nothing installed"
nothing_changed "Monday"
expect "Monday allows just the auto programs" 0 "$(run --auto-only --confirm "$confirm" v1.1.0)"
on "Monday" v1.1.0 v1.0.0
# The weekend programs left behind are still due on Saturday, though the auto
# programs the same run names are no longer in the decision's list.
echo "$saturday" >"$work/now"
expect "Saturday finishes the tag" 0 "$(run --confirm "$confirm" v1.1.0)"
on "Saturday" v1.1.0 v1.1.0

# operator goes back to the installed engine's build, not to the tag, so being
# on the tag already is no permission for it.
fresh_server
expect "prepare an engine and its operator" 0 "$(run --engine v1.0.0)"
expect "prepare the auto programs" 0 "$(run --auto-only v1.1.0)"
cp "$work/rel/v1.1.0/operator" "$TI_PREFIX/bin/operator"
expect "Saturday does not cover operator" 1 "$(run --confirm "$confirm" v1.1.0)"
says "Saturday with operator" "nothing installed"
expect "operator is not replaced" "echo operator v1.1.0" "$(installed operator)"
expect "no Gateway program is replaced" "echo ti-gateway-heal v1.0.0" "$(installed ti-gateway-heal)"

for how in --auto-only ""; do
  for why in late switch refused; do
    confirm_server
    rm -f "$work/kill/stop"
    asker "$second_ask"
    echo 2026-12-19T10:29:59Z >"$work/now"
    asks "the first answer" 2026-12-19T10:29:00Z v1.1.0 10 "$(xargs <<<"$auto $weekend")"
    appears=$work/unrelated want=11
    case $why in
      late) echo 2026-12-19T10:30:00Z >"$work/now"; reason="inside the forbidden window 10:30-14:30Z" ;;
      switch) appears=$work/kill/stop; reason="the kill switch $work/kill/stop is present" ;;
      refused) echo yesterday >"$work/now"; reason="auto-install: refused" want=1 ;;
    esac
    # shellcheck disable=SC2086  # an empty flag is no argument
    expect "a second answer of no ($why $how)" "$want" "$(TI_RELEASE_NOW=0 FAKE_TOUCH_AFTER_SLEEP=$appears run $how --confirm "$confirm" v1.1.0)"
    says "a second answer of no ($why $how)" "$reason"
    says "a second answer of no ($why $how)" "nothing installed"
    expect "it was asked ($why $how)" 1 "$(grep -c '^CONFIRM' "$work/ctl.log")"
    nothing_changed "a second answer of no ($why $how)"
  done
done
rm -f "$work/kill/stop"
echo 2026-12-19T10:29:59Z >"$work/now"
expect "a second answer of yes from the decision" 0 "$(run --confirm "$confirm" v1.1.0)"
on "a second answer of yes from the decision" v1.1.0 v1.1.0

# A child left running after the timeout must not keep the caller's pipe open.
confirm_server
asker 'echo waiting
echo diagnostic >&2
sleep 25
exit 0'
started=$SECONDS
s=0
TI_RELEASE_CONFIRM_WAIT=2 "$script" --confirm "$confirm" v1.1.0 2>&1 | cat >"$work/out" || s=$?
elapsed=$((SECONDS - started))
expect "a question that times out" 1 "$s"
test "$elapsed" -lt 15 || fail "the pipe stayed open for $elapsed seconds"
says "a timeout" "waiting"
says "a timeout" "diagnostic"
says "a timeout" "no answer within 2 seconds"
says "a timeout" "nothing installed"
nothing_changed "a timeout"

# A yes holds only until the deadline: a caller that reads the output slowly
# (more of it than a pipe holds) must not stretch it.
many_lines="yes 'a line of output' | head -n 20000"
confirm_server
asker "$many_lines
exit 0"
# read_late: start reading 8 seconds after the question was asked, however long
# the run took to reach it; give up waiting for it after 60.
read_late() {
  local tries=0
  until test -e "$work/ctl.log.args" || test "$tries" -ge 300; do tries=$((tries + 1)); sleep 0.2; done
  sleep 8
  cat
}
rm -f "$work/ctl.log.args"
s=0
TI_RELEASE_CONFIRM_WAIT=2 "$script" --confirm "$confirm" v1.1.0 2>&1 | read_late >"$work/out" || s=$?
expect "a yes read too slowly" 1 "$s"
says "a yes read too slowly" "a line of output"
says "a yes read too slowly" "was not read within 2 seconds"
says "a yes read too slowly" "nothing installed"
nothing_changed "a yes read too slowly"
# The same output read at once is a yes.
confirm_server
asker "$many_lines
exit 0"
expect "a long yes read at once" 0 "$(run --confirm "$confirm" v1.1.0)"
says "a long yes read at once" "says the install may go on"
on "a long yes read at once" v1.1.0 v1.1.0

# Only 11 is a hold. No answer, or one that says neither, ends as a failure.
for body in 'exit 143' 'exec /nonexistent/interpreter' 'exit 1' 'exit 10'; do
  confirm_server
  asker "$body"
  expect "no answer ($body)" 1 "$(TI_RELEASE_CONFIRM_WAIT=2 run --confirm "$confirm" v1.1.0)"
  says "no answer ($body)" "nothing installed"
  nothing_changed "no answer ($body)"
done
confirm_server
printf '#!/nonexistent/interpreter\n' >"$confirm"
expect "a question that cannot start" 1 "$(run --confirm "$confirm" v1.1.0)"
says "a question that cannot start" "nothing installed"
nothing_changed "a question that cannot start"

# An engine that goes mid-restart while the question is asked stops the install.
confirm_server
# shellcheck disable=SC2016  # expanded when the program runs
asker ': >"$FAKE_CTL_LOG.busy"'
expect "an engine mid-restart during the question" 1 "$(run --confirm "$confirm" v1.1.0)"
says "an engine mid-restart during the question" "mid-restart; nothing installed"
nothing_changed "an engine mid-restart during the question"

# The window must outlast the question too: 120 seconds is enough without it.
confirm_server
asker 'exit 0'
expect "a window of 130 seconds with a question" 0 "$(FAKE_MAINT_OPEN=1 FAKE_MAINT_LEFT=130 run --confirm "$confirm" v1.1.0)"
says "a window of 130 seconds with a question" "only 130 seconds left; waiting for it to end"
expect "the question follows the short window and precedes the swap" "SLEEP 131 CONFIRM 7 echo ti-reporter v1.0.0 restart ti-dashboard" \
  "$(grep -E '^(SLEEP|CONFIRM|restart)' "$work/ctl.log" | xargs)"

# A question that is not a program only its owner can change is refused before
# anything is fetched.
ln -sf "$confirm" "$work/confirm-link"
for bad in relative missing folder plain group-writable world-writable linked-writable other-owner empty; do
  confirm_server
  asker 'exit 0'
  path=$confirm
  case $bad in
    relative) path=confirm ;;
    missing) path=$work/no-such-program ;;
    folder) path=$work/kill ;;
    plain) chmod 0644 "$confirm" ;;
    group-writable) chmod 0775 "$confirm" ;;
    world-writable) chmod 0757 "$confirm" ;;
    linked-writable) chmod 0775 "$confirm"; path=$work/confirm-link ;;
    other-owner)
      path=/usr/bin/true
      if test "$EUID" = 0; then
        path=$work/other-owner
        cp "$confirm" "$path"
        chown 1 "$path"
      fi ;;
    empty) path= ;;
  esac
  expect "a $bad question" 1 "$(run --confirm "$path" v1.1.0)"
  if test "$bad" = other-owner; then says "a $bad question" "belongs to another user"; fi
  says "a $bad question" "nothing installed"
  expect "a $bad question fetches nothing" "" "$(cat "$work/curl.log")"
  nothing_changed "a $bad question"
done
asker 'exit 0'
for args in "--confirm" "--confirm $confirm" "v1.1.0 --confirm" "--confirm $confirm --confirm $confirm v1.1.0" "--engine --confirm $confirm v1.1.0" \
  "--confirm $confirm --rollback" "--confirm $confirm --status" "--confirm $confirm --installed" "--confirm $confirm --install"; do
  # shellcheck disable=SC2086  # the arguments are split on purpose
  expect "ti-release $args" 1 "$(run $args)"
  says "ti-release $args" "usage:"
done

fi

if ! "$matched"; then echo "test-release: unknown section $wanted" >&2; exit 2; fi
if test "$failures" -ne 0; then echo "$failures failure(s)" >&2; exit 1; fi
# A skipped case is not a pass: a required run must not go green with the
# stop protection unchecked (docs/manual/server.md, "Installing a build").
if test "$skipped" -ne 0; then
  echo "test-release: $skipped case(s) skipped; rerun with HUP, INT and TERM at their defaults" >&2
  exit 1
fi
echo "test-release: ok"
