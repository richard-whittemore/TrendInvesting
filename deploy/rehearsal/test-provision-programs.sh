#!/bin/bash
# Services install the staged build without interrupting an engine's run
# (docs/manual/server.md, Installing a build). All writes stay in a copied
# deployment tree, with stand-ins for installation and systemd.
# shellcheck disable=SC2034,SC2329
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
work=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$work"' EXIT
unset TI_DIST TI_DATA_BUILD TI_TARGET TI_REHEARSAL ENGINE_STATE
mkdir -p "$work/source"
cp -R "$here/.." "$work/source/deploy"
# Redirect literal host paths too, including the final binary and its backup.
python3 - "$work" <<'PY'
import pathlib, re, sys
work = pathlib.Path(sys.argv[1])
p = work / 'source/deploy/provision.sh'
s = p.read_text()
s = re.sub(r'(?<![a-zA-Z0-9_}])/(opt|var|usr|run|etc)/',
           lambda m: str(work / 'root') + m.group(), s)
p.write_text(s)
# Read the actual output names from the build entry points.
build = (work / 'source/deploy/build-engine.sh').read_text()
programs = re.findall(r'mv "\$stage/([^"]+)" "\$out/[^\"]+"', build)
tools = re.search(r'for tool in (.*); do', build).group(1).split()
programs += [tool.split(':')[1] for tool in tools]
assert len(programs) == 8, programs
import subprocess
release = [line.split()[0] for line in subprocess.run(
    [str(work / 'source/deploy/release.sh'), '--programs'],
    check=True, capture_output=True, text=True).stdout.splitlines()]
assert sorted(release) == sorted(programs), ('release and build program lists differ', release, programs)
(work / 'release-programs').write_text('\n'.join(release) + '\n')
(work / 'programs').write_text('\n'.join(programs) + '\n')
PY
mkdir -p "$work/dist" "$work/override" "$work/root/opt/trend-investing/bin" "$work/root/etc/systemd/system"
bin=$work/root/opt/trend-investing/bin
releases=$work/root/opt/trend-investing/releases
lock=$releases/.lock
while IFS= read -r program; do
  printf '\177ELF\002\001\001' >"$work/dist/$program"
  head -c 11 /dev/zero >>"$work/dist/$program"
  printf '\076\000new-%s' "$program" >>"$work/dist/$program"
done <"$work/programs"
printf '\000new-build\000' >>"$work/dist/ti-engine"
cp "$work/dist/ti-engine" "$work/unstamped-engine"
# Go records the -X ldflag in each binary's build info; the engine and its
# operator carry the stamp services compares (docs/manual/server.md, Installing a build).
printf '\000buildinfo.Version=new-build\000' >>"$work/dist/ti-engine"
printf '\000buildinfo.Version=new-build\000' >>"$work/dist/operator"
# The reporter knows the host watch units its unit file names.
printf 'ti-cpu-steal|ti-network-watchdog' >>"$work/dist/ti-reporter"
printf 'staged data\n' >"$work/dist/ti-data"
printf 'override data\n' >"$work/override/ti-data"
mkdir -p "$work/source/dist"
printf 'fallback data\n' >"$work/source/dist/ti-data"
printf 'new-build\n' >"$work/dist/BUILD"
# seal DIR: the checksum manifest deploy/build-engine.sh writes beside the
# programs it built and their BUILD; a fixture that changes a program as
# another build reseals it, and one that leaves a program out stands for a
# build without it (docs/manual/server.md, Installing a build).
seal() {
  local p have=()
  while IFS= read -r p; do
    if test -f "$1/$p"; then have+=("$p"); fi
  done <"$work/programs"
  if test -f "$1/BUILD"; then have+=(BUILD); fi
  (cd "$1" && sha256sum "${have[@]}") >"$1/checksums.txt"
}
seal "$work/dist"

failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }
export work
# The installers need flock(1); a machine without it (the Mac the tests run
# on) gets the stand-in beside this file.
if ! command -v flock >/dev/null 2>&1; then PATH=$here/stubs:$PATH; export PATH; fi
export TI_UNIT_DIR=$work/root/etc/systemd/system TI_LINK_DIR=$work/root/usr/local/bin TI_PROC=$work/proc
cat >"$work/scenario.sh" <<'SCENARIO'
  # shellcheck source=/dev/null
  . "$work/source/deploy/provision.sh"
  etc=$work/root/etc/trend-investing
  unit_dir=$work/root/etc/systemd/system
  rehearsal=0
  uname() { echo x86_64; }
  secrets_migrate() {
    if test "${LOSE_LOCK:-}" = migration; then
      printf '999999\n' >"$lock/pid"
      exit 1
    fi
    # Rewrite the build after validation but before any program install
    # (docs/manual/server.md, Installing a build).
    if test "${REWRITE_DIST:-0}" = 1; then
      local program
      while IFS= read -r program; do
        printf 'changed' | command dd of="$work/dist/$program" conv=notrunc 2>/dev/null
      done <"$work/programs"
      printf 'other-build\n' >"$work/dist/BUILD"
      printf 'other data\n' >"$work/dist/ti-data"
    fi
  }
  mkdir() {
    guard "$@"
    if test "${FIRST_RELEASE:-0}" = 1 && test "${*: -1}" = "$work/root/opt/trend-investing/releases/.lock"; then
      printf 'v1.2.3\n' >"$work/root/opt/trend-investing/releases/current"
    fi
    command mkdir "$@"
  }
  init_gateway_login() { :; }
  set_gateway_heap() { :; }
  ensure_operator_user() { :; }
  chown() { record chown "$@"; }
  record() { printf '%s\n' "$*" >>"$work/calls"; }
  guard() {
    local path
    for path in "$@"; do
      case $path in
        -*) ;;
        "$work"/*) ;;
        *) echo "unsafe test write: $path" >&2; exit 97 ;;
      esac
    done
  }
  install() {
    record install "$@"
    local dest=${*: -1} src=${*: -2:1}
    guard "$dest"
    if test "${1:-}" = -d; then
      # Only the final directory needs materializing for this harness.
      command mkdir -p "$dest"
      return
    fi
    command mkdir -p "$(dirname "$dest")"
    if test -d "$dest"; then dest=$dest/$(basename "$src"); fi
    if test -n "${PARTIAL:-}" && test "$src" = "$snapshot/$PARTIAL"; then
      printf partial >"$dest"
      return 1
    fi
    if test "${FAIL_ENGINE_INSTALL:-0}" = 1 && test "$dest" = "$bin/.ti-engine.new"; then return 1; fi
    if test "${FAIL_OPERATOR_STAGE:-0}" = 1 && [[ $dest = "$bin"/.operator.* ]]; then
      printf partial >"$dest"
      return 1
    fi
    if test "${FAIL_BUILD_INSTALL:-0}" = 1 && test "$dest" = "$work/root/opt/trend-investing/bin/.BUILD.new"; then return 1; fi
    command cp "$src" "$dest"
    if [[ $dest = "$bin"/.operator.* ]]; then
      echo "$dest" >"$work/staged-path"
      if test "${CORRUPT_OPERATOR_STAGE:-0}" = header; then
        printf X | command dd of="$dest" conv=notrunc 2>/dev/null
      elif test "${CORRUPT_OPERATOR_STAGE:-0}" = 1; then
        printf '\000buildinfo.Version=swapped-build\000' >>"$dest"
      fi
    fi
    command chmod "${2}" "$dest"
  }
  sync() {
    record sync "$@"
    # The installer pauses in the sync of its staged operator while the
    # runbook's stale-lock takeover runs: the folder is removed, a second
    # installer tries its luck, and another holder's pid is recorded. The
    # sync then returns successfully (docs/manual/server.md, Installing a build).
    # TAKEOVER_SYNC is a pattern for the last path synced instead.
    if test "${TAKEOVER:-0}" = 1 && [[ ${*: -1} = "$bin"/.operator.* ]]; then take_over
    elif test -n "${TAKEOVER_SYNC:-}" && [[ ${*: -1} == $TAKEOVER_SYNC ]]; then take_over
    fi
    case ${FAIL_SYNC:-} in
      operator) [[ ${*: -1} != "$bin"/.operator.* ]] ;;
      backup)
        if [[ $# == 3 && $1 == -- && $2 == "$bin/ti-engine.sync-build.bak" && $3 == "$bin" ]]; then return 1; fi ;;
      directory)
        if [[ $# == 2 && $1 == -- && $2 == "$bin" ]] &&
          grep -Fxq "mv -f $bin/.BUILD.new $bin/BUILD" "$work/calls"; then return 1; fi ;;
    esac
  }
  take_over() {
    command rm -r "$lock"
    if TAKEOVER=0 TAKEOVER_SYNC= TAKEOVER_MV= bash -e "$work/scenario.sh" >"$work/takeover-out" 2>&1; then echo ran >"$work/takeover-ran"; fi
    command mkdir "$lock"
    printf '999999\n' >"$lock/pid"
    find "$bin" -print0 | xargs -0 ls -di | sort >"$work/takeover-tree"
  }
  # With FAIL_STAMP_SORT=1 the second sort -u (the operator's stamp check, after
  # the engine's) fails without printing anything.
  sort() {
    if test "${FAIL_STAMP_SORT:-0}" = 1 && test "$*" = -u; then
      echo x >>"$work/sort-calls"
      if test "$(wc -l <"$work/sort-calls")" -eq 2; then return 1; fi
    fi
    command sort "$@"
  }
  date() { echo 20261115T120000Z; }
  mv() {
    record mv "$@"; guard "$@"
    # The installer pauses just after the rename onto the path TAKEOVER_MV
    # matches, while the same takeover runs.
    if test -n "${TAKEOVER_MV:-}" && [[ ${*: -1} == $TAKEOVER_MV ]]; then
      command mv "$@" || return
      take_over
      return 0
    fi
    if test "${*: -1}" = "$bin/operator"; then
      if test "${FAIL_OPERATOR_RENAME:-0}" = 1; then return 1; fi
      # Try both competing installers at the last program rename, with no
      # earlier release to restore (docs/manual/server.md, Installing a build).
      if test "${TRY_RELEASE:-0}" = 1; then
        cat "$work/root/opt/trend-investing/releases/.lock/pid" >"$work/holder" || true
        TI_PREFIX="${bin%/bin}" TI_RELEASE_NO_ROOT=1 TI_RELEASE_ANY_ARCH=1 TI_SYSTEMCTL=true \
          "$here/release.sh" --rollback >"$work/release-out" 2>&1 && return 1
        TRY_RELEASE=0 bash -e "$work/scenario.sh" >"$work/overlap-out" 2>&1 && return 1
        grep -qx "$$" "$work/holder" || return 1
        cmp -s "$work/holder" "$work/root/opt/trend-investing/releases/.lock/pid" || return 1
      fi
    fi
    command mv "$@"
  }
  cp() {
    record cp "$@"; guard "$@"
    if test "${FAIL_BACKUP_COPY:-0}" = 1 && test "${*: -2:1}" = "$work/root/opt/trend-investing/bin/ti-engine"; then
      printf partial >"${*: -1}"
      return 1
    fi
    command cp "$@"
    if test "${SWAP_HELPER:-0}" = copied && test "$1" = "$work/dist/ti-reporter"; then
      printf 'replacement' >>"$1"
      echo swapped >"$work/swap"
    fi
    if test "${SWAP_HELPER:-0}" = next && test "$1" = "$work/dist/ti-engine"; then
      printf replacement >>"$work/dist/ti-reporter"
      echo swapped >"$work/swap"
    fi
    if test "${PUBLISH_BUILD:-0}" = 1 && test "$1" = "$work/dist/ti-dashboard"; then
      printf 'new-build\n' >"$work/dist/BUILD"
    fi
  }
  # A writer replaces a later helper with another build's while the first
  # checksum pass is part way through, then pauses: every comparison of the
  # build directory with the private copy agrees (server.md, Installing a build).
  sha256sum() {
    if test "${SWAP_HELPER:-0}" = prepass && test "$PWD" = "$work/dist" && test ! -e "$work/swap"; then
      local f
      for f in "$@"; do
        command sha256sum "$f" || return 1
        if test "$f" = ti-engine; then
          printf '\177ELF\002\001\001' >"$work/dist/universe-rank"
          head -c 11 /dev/zero >>"$work/dist/universe-rank"
          printf '\076\000other-build universe-rank' >>"$work/dist/universe-rank"
          echo swapped >"$work/swap"
        fi
      done
      return 0
    fi
    command sha256sum "$@"
  }
  rm() {
    guard "$@"
    command rm "$@"
    if test "${LOSE_LOCK:-}" = cleanup && test "${*: -1}" = "$snapshot"; then
      printf '999999\n' >"$lock/pid"
    fi
  }
  ln() { record ln "$@"; }
  runuser() { record runuser "$@"; }
  nft() { record nft "$@"; }
  systemctl() {
    record systemctl "$@"
    if test "${1:-}" = list-units; then
      test "$*" = "list-units --plain --no-legend --state=activating,deactivating,reloading ti-engine@*" || return 97
      if test "${RETARGET_DIST:-0}" = 1; then
        command rm -f "$work/selected"
        command ln -s "$work/other" "$work/selected"
      fi
      local state=${ENGINE_STATE:-active}
      if test "$state" = late-transition; then
        if test -e "$work/queried"; then state=activating; else touch "$work/queried"; state=active; fi
      fi
      case $state in
        query-failed) return 1 ;;
        activating|deactivating|reloading) echo "ti-engine@boost.service loaded $state" ;;
      esac
      return 0
    fi
    local arg verb= engine=0 now=0
    for arg in "$@"; do
      case $arg in
        ti-engine*) engine=1 ;;
        --now) now=1 ;;
        start|stop|restart|try-restart|reload|reload-or-restart|try-reload-or-restart|kill|isolate|enable|disable) verb=$arg ;;
      esac
    done
    if test "$engine" = 1; then
      case $verb in
        enable|disable) test "$now" != 1 || { record forbidden-engine-state-change; return 97; } ;;
        '') ;;
        *) record forbidden-engine-state-change; return 97 ;;
      esac
    fi
  }
  step_services
SCENARIO
# Each run starts from a complete build: a fixture that changed a program in
# dist/ stands for another whole build, so its manifest is resealed unless
# SEAL=0 keeps the one on disk.
run_scenario() {
  rm -f "$work/queried" "$work/staged-path"
  if test "${SEAL:-1}" = 1; then seal "$work/dist"; fi
  : >"$work/calls"
  set +e
  bash -e "$work/scenario.sh" >"$work/out" 2>&1
  status=$?
  set -e
  if grep -q '^forbidden-engine-state-change$' "$work/calls"; then
    fail 'services changed an engine unit running state'
  fi
}
run_services() {
  run_scenario
  if test "$status" != 0; then
    cat "$work/out" >&2
    fail 'services failed'
  fi
}
check_units() {
  grep -q '^systemctl restart ti-dashboard.service$' "$work/calls" || fail 'live systemctl branch was not exercised'
}

export TI_DIST=$work/dist
# The first services run must leave the programs reachable even for an
# owner with umask 077 (server.md, Installing a build).
rmdir "$bin" "${bin%/bin}"
(umask 077; run_scenario; exit "$status") || fail 'fresh install with umask 077 failed'
python3 - "${bin%/bin}" "$releases" <<'PYCODE' || fail 'restrictive umask blocked service users'
from pathlib import Path
import sys
for path in sys.argv[1:]:
    assert Path(path).stat().st_mode & 0o777 == 0o755, path
PYCODE
rm -rf "$bin"
mkdir "$bin"
for when in migration cleanup; do
  LOSE_LOCK=$when run_scenario
  test "$status" != 0 || fail "lock takeover during $when succeeded"
  grep -qx 999999 "$lock/pid" || fail "cleanup removed another installer's lock during $when"
  rm -rf "$lock" "$bin"
  mkdir "$bin"
done
# A release-managed installation keeps every release program while provisioning services
# and the data step (docs/manual/server.md, Installing a build).
while IFS= read -r program; do
  printf 'installed %s\n' "$program" >"$bin/$program"
done <"$work/programs"
printf 'ti-cpu-steal|ti-network-watchdog\n' >>"$bin/ti-reporter"
printf 'installed data\n' >"$bin/ti-data"
printf 'installed-build\n' >"$bin/BUILD"
cp -R "$bin" "$work/managed-bin"
# A refused run must leave the holder and all files alone, even before
# the first release (docs/manual/server.md, Installing a build).
mkdir -p "$lock" "$work/proc/123"
echo 123 >"$lock/pid"
run_scenario
test "$status" != 0 || fail 'services ran alongside ti-release'
grep -Fq "$lock" "$work/out" || fail 'missing lock path'
grep -Fq 'sudo ti-release --status' "$work/out" || fail 'missing lock recovery diagnostic'
if grep -q '^install ' "$work/calls"; then fail 'services installed files while locked'; fi
diff -qr "$work/managed-bin" "$bin" || fail 'locked services changed programs'
grep -qx 123 "$lock/pid" || fail 'refused services disturbed the lock'
printf '/bin/bash\0deploy/provision.sh\0services\0' >"$work/proc/123/cmdline"
TI_PREFIX="${bin%/bin}" TI_PROC="$work/proc" "$work/source/deploy/release.sh" --status >"$work/status"
grep -q 'pid 123 is running' "$work/status" || fail 'ti-release treats live provisioning as a stale lock'
rm -rf "$lock" "$bin"; cp -R "$work/managed-bin" "$bin"
rel=$releases/v1.2.3
mkdir -p "$rel"
printf 'eight\n' >"$rel/.programs"
while IFS= read -r program; do
  printf 'kept %s\n' "$program" >"$rel/$program"
  (cd "$rel" && shasum -a 256 "$program")
done <"$work/release-programs" >"$rel/checksums.txt"
# A release that finishes just before mkdir owns the programs already.
FIRST_RELEASE=1 run_services
cmp -s "$work/managed-bin/ti-engine" "$bin/ti-engine" || fail 'services chose programs before locking'
test ! -e "$lock" || fail 'services left its lock behind'
printf 'v1.2.3\n' >"$releases/current"
for staged_engine in present absent; do
  rm -rf "$bin"
  cp -R "$work/managed-bin" "$bin"
  if test "$staged_engine" = absent; then mv "$work/dist/ti-engine" "$work/staged-engine"; fi
  rm -f "$work/root/etc/systemd/system/ti-engine@.service"
  run_services
  grep -Fq "programs are managed by ti-release (releases/current names v1.2.3); skipping $(tr '\n' ' ' <"$work/release-programs" | sed 's/ $//') (docs/manual/server.md, Installing a release)" "$work/out" || fail 'missing release-managed diagnostic'
  while IFS= read -r program; do
    cmp -s "$work/managed-bin/$program" "$bin/$program" || fail "managed installation changed $program"
  done <"$work/release-programs"
  cmp -s "$work/managed-bin/BUILD" "$bin/BUILD" || fail 'managed installation changed BUILD'
  cmp -s "$work/dist/ti-data" "$bin/ti-data" || fail 'managed installation skipped data'
  test -f "$work/root/etc/systemd/system/ti-engine@.service" || fail 'managed installation skipped units'
  check_units
  if test "$staged_engine" = absent; then mv "$work/staged-engine" "$work/dist/ti-engine"; fi
done
# The reporter unit names the host watch units, and a reporter that refuses a
# name fails every firing, so services installs nothing beside an installed one
# that does not know both (docs/manual/server.md, "The network watchdog").
for known in '' ti-cpu-steal ti-network-watchdog; do
  rm -rf "$bin"; cp -R "$work/managed-bin" "$bin"
  printf 'installed ti-reporter %s\n' "$known" >"$bin/ti-reporter"
  run_scenario
  test "$status" != 0 || fail "services installed units an installed reporter (knows '$known') refuses"
  grep -Fq 'does not know' "$work/out" || fail "missing older-reporter diagnostic: $(cat "$work/out")"
  if grep -q '^install ' "$work/calls"; then fail 'services wrote files beside an older reporter'; fi
done
rm -rf "$bin"; cp -R "$work/managed-bin" "$bin"
# A release-managed installation installs no staged Go program, so a staged
# build for another machine does not stop services (ti-release checks the
# release's programs itself).
for program in ti-gateway-heal universe-rank; do
  cp "$work/dist/$program" "$work/saved-program"
  printf 'wrong architecture' >"$work/dist/$program"
  run_scenario
  test "$status" = 0 || { cat "$work/out" >&2; fail "managed installation was stopped by a staged $program it does not install"; }
  cmp -s "$work/managed-bin/$program" "$bin/$program" || fail "managed installation installed $program"
  mv "$work/saved-program" "$work/dist/$program"
done
sums=$rel/checksums.txt
cp "$sums" "$work/full-sums"
refuse_unchanged() {
  rm -rf "$bin"; cp -R "$work/managed-bin" "$bin"
  run_scenario
  test "$status" != 0 || fail "services accepted $1"
  if grep -q '^install ' "$work/calls"; then fail "installed files with $1"; fi
  diff -qr "$work/managed-bin" "$bin" || fail "$1 changed programs"
  test ! -e "$lock" || fail "$1 left the lock held"
}
# A read error is never proof that a release lacks a program (server.md,
# Installing a release). Fail only the requested file, including in subprocesses.
mkdir "$work/read-error"
for reader in cat awk; do
  cat >"$work/read-error/$reader" <<'STUB'
#!/bin/bash
for arg; do
  if test "$arg" = "$FAIL_READ"; then
    echo failed >"$work/read-failed"
    if test "${0##*/}" = cat; then "$REAL_READER" "$@"; fi
    exit 2
  fi
done
exec "$REAL_READER" "$@"
STUB
  chmod +x "$work/read-error/$reader"
  if test "$reader" = cat; then file=$releases/current; else file=$sums; fi
  REAL_READER=$(command -v "$reader") FAIL_READ=$file PATH="$work/read-error:$PATH" refuse_unchanged "failed $reader on $file"
  test -f "$work/read-failed" || fail "did not exercise failed $reader"
  rm -f "$work/read-failed"
  if test "$reader" = awk; then
    # Catch an attempted FIFO read without blocking the installer (server.md, Installing a build).
    mkfifo "$rel/.tags"
    REAL_READER=$(command -v awk) FAIL_READ=$rel/.tags PATH="$work/read-error:$PATH" refuse_unchanged 'FIFO tag list'
    test ! -e "$work/read-failed" || fail 'inventory tried to read the FIFO tag list'
    REAL_READER=$(command -v awk) FAIL_READ=$rel/.tags PATH="$work/read-error:$PATH" TI_PREFIX="${bin%/bin}" \
      "$work/source/deploy/release.sh" --installed >/dev/null
    test ! -e "$work/read-failed" || fail 'installed tag lookup tried to read the FIFO tag list'
    rm "$rel/.tags"
  fi
  rm -f "$work/read-error/$reader"
done
ln -s missing "$rel/.tags"
refuse_unchanged 'dangling tag list'
rm "$rel/.tags"
printf 'v1.2.3\n\n' >"$releases/current"
refuse_unchanged 'malformed current'
rm "$releases/current"
ln -s missing "$releases/current"
refuse_unchanged 'dangling current'
rm "$releases/current"
refuse_unchanged 'missing current with a saved release'
printf 'v1.2.3\n' >"$releases/previous"
refuse_unchanged 'previous without current'
cp "$releases/previous" "$releases/current"
refuse_unchanged 'identical release pointers'
rm "$releases/previous"
printf 'unknown\n' >"$rel/.programs"
refuse_unchanged 'unknown generation'
printf 'eight\n' >"$rel/.programs"
printf 'changed' >>"$rel/ti-dashboard"
refuse_unchanged 'bad checksum'
printf 'kept ti-dashboard\n' >"$rel/ti-dashboard"
grep -v -e ti-gateway-heal -e universe-rank "$work/full-sums" >"$sums"
refuse_unchanged 'truncated eight-program manifest'
# A six-program release lacks ti-gateway-heal and universe-rank. Only a
# completed install allows services to supply them (server.md, Installing a build).
printf 'six\n' >"$rel/.programs"
mv "$rel/ti-gateway-heal" "$work/kept-heal"; mv "$rel/universe-rank" "$work/kept-rank"
# A crash after previous but before current leaves both pointing at the
# old six-program build (server.md, Installing by class).
cp "$releases/current" "$releases/previous"
printf 'v1.2.3 v1.2.4\nuniverse-rank\nti-gateway-heal\n' >"$releases/installing"
refuse_unchanged 'unfinished upgrade to eight programs'
rm "$releases/previous"
refuse_unchanged 'unfinished release before either pointer moved'
rm "$releases/installing"
mv "$work/dist/BUILD" "$work/publishing"
mv "$work/dist/ti-engine" "$work/staged-engine"
refuse_unchanged 'unpublished helpers beside a six-program release'
grep -Fq "no valid BUILD in $work/dist for universe-rank ti-gateway-heal; deploy/build-engine.sh writes it" "$work/out" || fail 'missing unpublished helpers diagnostic'
mv "$work/staged-engine" "$work/dist/ti-engine"
mv "$work/publishing" "$work/dist/BUILD"
rm -rf "$bin"; cp -R "$work/managed-bin" "$bin"
run_services
grep -Fq "except universe-rank ti-gateway-heal, which that release does not carry" "$work/out" || fail 'missing six-program release diagnostic'
for program in ti-gateway-heal universe-rank; do
  cmp -s "$work/dist/$program" "$bin/$program" || fail "services did not install $program the six-program release lacks"
done
for program in ti-engine ti-reporter ti-gateway-start; do
  cmp -s "$work/managed-bin/$program" "$bin/$program" || fail "services changed $program the six-program release carries"
done
cp "$work/dist/universe-rank" "$work/saved-program"
printf 'wrong architecture' >"$work/dist/universe-rank"
run_scenario
test "$status" != 0 || fail 'services installed a universe-rank for another machine'
mv "$work/saved-program" "$work/dist/universe-rank"
# The six-program ti-release keeps an eight-program release's whole
# checksums.txt but only its own six programs: a listed program whose file is
# not in the release folder is not carried, so services installs it.
cp "$work/full-sums" "$sums"
rm -rf "$bin"; cp -R "$work/managed-bin" "$bin"
run_services
for program in ti-gateway-heal universe-rank; do
  cmp -s "$work/dist/$program" "$bin/$program" || fail "services did not install $program listed but absent from the release folder"
done
cmp -s "$work/managed-bin/ti-reporter" "$bin/ti-reporter" || fail 'services changed ti-reporter the release carries'
# Every engine-class program is left to ti-release, whatever its name, and an
# unknown class is refused (ADR 0027 section 6).
release_sh=$work/source/deploy/release.sh
cp "$release_sh" "$work/saved-release.sh"
sed 's/^universe-rank auto$/universe-rank engine/' "$work/saved-release.sh" >"$release_sh"
rm -rf "$bin"; cp -R "$work/managed-bin" "$bin"
run_services
cmp -s "$work/managed-bin/universe-rank" "$bin/universe-rank" || fail 'services installed an engine-class program'
cmp -s "$work/dist/ti-gateway-heal" "$bin/ti-gateway-heal" || fail 'services did not install ti-gateway-heal beside an engine-class program'
{ printf '#!/bin/bash\ncat <<LIST\n'; "$work/saved-release.sh" --programs | sed 's/^universe-rank .*/universe-rank bogus/'; printf 'LIST\n'; } >"$release_sh"
rm -rf "$bin"; cp -R "$work/managed-bin" "$bin"
run_scenario
test "$status" != 0 || fail 'services accepted a release program with an unknown install class'
grep -Fq "universe-rank has the install class 'bogus'" "$work/out" || fail "missing unknown-class diagnostic: $(cat "$work/out")"
cmp -s "$work/managed-bin/universe-rank" "$bin/universe-rank" || fail 'services installed a program with an unknown class'
mv "$work/saved-release.sh" "$release_sh"
mv "$work/kept-heal" "$rel/ti-gateway-heal"; mv "$work/kept-rank" "$rel/universe-rank"
# With no release, the staged reporter is the one services installs, so it is
# the one checked, whatever is installed now.
mv "$work/root/opt/trend-investing/releases" "$work/kept-releases"
cp "$work/dist/ti-reporter" "$work/saved-program"
run_services
sed 's/ti-network-watchdog/older/' "$work/saved-program" >"$work/dist/ti-reporter"
run_scenario
test "$status" != 0 || fail 'services installed a staged reporter that refuses its own unit'
if grep -q '^install ' "$work/calls"; then fail 'services wrote files for an older staged reporter'; fi
mv "$work/saved-program" "$work/dist/ti-reporter"
# The install lock file outlives every run, so its inode stays stable.
if test -d "$releases"; then rm -f "$releases/.install.flock"; rmdir "$releases"; fi
mv "$work/kept-releases" "$releases"
rm -rf "$bin"; cp -R "$work/managed-bin" "$bin"
# A current release whose checksums are missing is refused loudly.
rm "$sums"
run_scenario
test "$status" != 0 || fail 'services accepted a current release with no checksums'
cp "$work/full-sums" "$sums"
mv "$releases" "$work/saved-releases"
mkdir "$releases"
for swap in next copied; do
  cp "$work/dist/ti-reporter" "$work/saved-program"
  SWAP_HELPER=$swap refuse_unchanged "replacement of $swap helper between snapshot copies"
  test -e "$work/swap" || fail "did not swap $swap helper during copy"
  rm -f "$work/swap"
  mv "$work/saved-program" "$work/dist/ti-reporter"
done
# The private copy must be one build: each selected program is checked
# against the build's own checksum manifest, so a helper replaced before the
# first checksum pass reaches it is refused and nothing is published.
cp "$work/dist/universe-rank" "$work/saved-program"
SWAP_HELPER=prepass refuse_unchanged 'a later helper replaced during the first checksum pass'
test -e "$work/swap" || fail 'did not replace universe-rank during the first checksum pass'
grep -Fq "$work/dist/universe-rank is not the program $work/dist/checksums.txt lists" "$work/out" || fail "missing mixed-build diagnostic: $(cat "$work/out")"
rm -f "$work/swap"
mv "$work/saved-program" "$work/dist/universe-rank"
# A build without its manifest, or whose manifest does not list a selected
# program, is refused rather than installed unchecked.
rm "$work/dist/checksums.txt"
SEAL=0 refuse_unchanged 'a build with no checksums.txt'
grep -Fq "no checksums.txt in $work/dist for $(paste -sd ' ' "$work/release-programs"); deploy/build-engine.sh writes it" "$work/out" || fail "missing no-manifest diagnostic: $(cat "$work/out")"
seal "$work/dist"
grep -v ' universe-rank$' "$work/dist/checksums.txt" >"$work/short-sums"
mv "$work/short-sums" "$work/dist/checksums.txt"
SEAL=0 refuse_unchanged 'a manifest that does not list universe-rank'
grep -Fq "$work/dist/checksums.txt does not list universe-rank once" "$work/out" || fail "missing unlisted-program diagnostic: $(cat "$work/out")"
# A selected program the manifest lists but the build directory lacks is a
# copy cut short, not a smaller selection: refused before anything is
# installed, the engine included, so no install mixes two builds.
for program in universe-rank ti-engine; do
  seal "$work/dist"
  mv "$work/dist/$program" "$work/saved-program"
  SEAL=0 refuse_unchanged "a copy missing the $program its manifest lists"
  grep -Fq "$work/dist/checksums.txt lists $program but $work/dist has no $program" "$work/out" || fail "missing incomplete-copy diagnostic for $program: $(cat "$work/out")"
  mv "$work/saved-program" "$work/dist/$program"
done
# The manifest names its own BUILD: another build's BUILD beside it, or a
# manifest with no BUILD line, is refused, even with no engine staged whose
# stamp BUILD could be compared with.
for staged in engine helpers; do
  if test "$staged" = helpers; then mv "$work/dist/ti-engine" "$work/staged-engine"; fi
  seal "$work/dist"
  printf 'other-build\n' >"$work/dist/BUILD"
  SEAL=0 refuse_unchanged "a BUILD from another build than its manifest ($staged staged)"
  grep -Fq "$work/dist/BUILD is not the BUILD $work/dist/checksums.txt lists" "$work/out" || fail "missing BUILD-mismatch diagnostic ($staged staged): $(cat "$work/out")"
  printf 'new-build\n' >"$work/dist/BUILD"
  if test "$staged" = helpers; then mv "$work/staged-engine" "$work/dist/ti-engine"; fi
done
seal "$work/dist"
grep -v ' BUILD$' "$work/dist/checksums.txt" >"$work/short-sums"
mv "$work/short-sums" "$work/dist/checksums.txt"
SEAL=0 refuse_unchanged 'a manifest that does not list BUILD'
grep -Fq "$work/dist/checksums.txt does not list BUILD once" "$work/out" || fail "missing unlisted-BUILD diagnostic: $(cat "$work/out")"
# A copy cut short after BUILD and its manifest, before any selected program
# arrived, is refused too: only a copy with no BUILD, no checksums.txt and no
# selected program is a data-only install (docs/manual/server.md, Installing
# a build).
seal "$work/dist"
mkdir "$work/held-programs"
while IFS= read -r program; do mv "$work/dist/$program" "$work/held-programs/"; done <"$work/release-programs"
SEAL=0 refuse_unchanged 'a copy holding BUILD and checksums.txt but no selected program'
grep -Fq "$work/dist/checksums.txt lists $(head -n 1 "$work/release-programs") but $work/dist has no $(head -n 1 "$work/release-programs")" "$work/out" || fail "missing cut-short diagnostic with no program staged: $(cat "$work/out")"
# With no manifest, or no valid BUILD, and no program staged, the refusal
# names no program.
rm "$work/dist/checksums.txt"
SEAL=0 refuse_unchanged 'a copy holding BUILD but no checksums.txt and no selected program'
grep -Fq "no checksums.txt in $work/dist; deploy/build-engine.sh writes it, so copy the whole build again; nothing installed" "$work/out" || fail "wrong no-manifest diagnostic with no program staged: $(cat "$work/out")"
printf 'not a build\n' >"$work/dist/BUILD"
SEAL=0 refuse_unchanged 'a copy holding an invalid BUILD alone'
grep -Fq "no valid BUILD in $work/dist; deploy/build-engine.sh writes it" "$work/out" || fail "wrong invalid-BUILD diagnostic with no program staged: $(cat "$work/out")"
printf '%s  BUILD\n' "$(printf '0%.0s' $(seq 64))" >"$work/dist/checksums.txt"
SEAL=0 refuse_unchanged 'a copy holding an invalid BUILD and checksums.txt but no selected program'
grep -Fq "no valid BUILD in $work/dist for the build its checksums.txt lists; deploy/build-engine.sh writes it" "$work/out" || fail "wrong invalid-BUILD diagnostic with a manifest and no program staged: $(cat "$work/out")"
rm "$work/dist/checksums.txt"
printf 'new-build\n' >"$work/dist/BUILD"
mv "$work/held-programs/"* "$work/dist/"
rmdir "$work/held-programs"
# The manifest lists each file once with a 64-character lowercase sha256: a
# duplicated line or a malformed hash, for a selected program or for BUILD,
# is refused.
for listed in universe-rank BUILD; do
  for flaw in duplicate short uppercase; do
    seal "$work/dist"
    case $flaw in
      duplicate) awk -v f="$listed" '{ print } $2 == f { print }' "$work/dist/checksums.txt" >"$work/flawed-sums" && mv "$work/flawed-sums" "$work/dist/checksums.txt" ;;
      short) awk -v f="$listed" '$2 == f { $1 = substr($1, 1, 63) } { print }' "$work/dist/checksums.txt" >"$work/flawed-sums" && mv "$work/flawed-sums" "$work/dist/checksums.txt" ;;
      uppercase) awk -v f="$listed" '$2 == f { $1 = toupper($1) } { print }' "$work/dist/checksums.txt" >"$work/flawed-sums" && mv "$work/flawed-sums" "$work/dist/checksums.txt" ;;
    esac
    SEAL=0 refuse_unchanged "a manifest with a $flaw line for $listed"
    grep -Fq "$work/dist/checksums.txt does not list $listed once" "$work/out" || fail "missing $flaw-line diagnostic for $listed: $(cat "$work/out")"
  done
done
seal "$work/dist"
rm "$work/dist/BUILD"
PUBLISH_BUILD=1 refuse_unchanged 'BUILD published part way through snapshot'
printf 'new-build\n' >"$work/dist/BUILD"
for job in ti-reporter ti-data; do
  PARTIAL=$job run_scenario
  test "$status" != 0 || fail "partial $job write succeeded"
  cmp -s "$bin/$job" "$work/managed-bin/$job" || fail "partial write destroyed $job"
  rm -rf "$bin"; cp -R "$work/managed-bin" "$bin"
done
# Engine transitions and a failed query preserve the installed engine and BUILD
# (docs/manual/server.md, Installing a build).
for state in activating deactivating reloading query-failed; do
  export ENGINE_STATE=$state
  cp -R "$work/root" "$work/before-refusal"
  run_scenario
  diff -r "$work/before-refusal" "$work/root" || fail "$state changed installed files"
  rm -rf "$work/before-refusal"
  test "$status" != 0 || fail "accepted engine state $state"
  cmp -s "$work/managed-bin/ti-engine" "$bin/ti-engine" || fail "$state replaced engine"
  cmp -s "$work/managed-bin/BUILD" "$bin/BUILD" || fail "$state changed BUILD"
  if test "$state" = query-failed; then
    grep -Fq 'could not ask systemd whether an engine unit is mid-restart' "$work/out" || fail 'missing failed-query diagnostic'
  else
    grep -Fq 'an engine unit is mid-restart' "$work/out" || fail "missing $state diagnostic"
  fi
  if grep -Ev '^systemctl list-units ' "$work/calls"; then fail "$state changed files before refusal"; fi
done
export ENGINE_STATE=late-transition
run_scenario
test "$status" != 0 || fail 'late transition accepted'
grep -Fq 'units, settings, data and Gateway files already provisioned' "$work/out" || fail 'late refusal lacks provisioning diagnostic'
cmp -s "$work/managed-bin/ti-engine" "$bin/ti-engine" || fail 'late transition replaced engine'
unset ENGINE_STATE
# The staged engine must carry one distinct stamp equal to BUILD before
# any installation (docs/manual/server.md, "Installing a build").
refuse_engine_stamp() {
  run_scenario
  test "$status" != 0 || fail "accepted $1"
  grep -Fq "ti-engine in $work/dist was not built as new-build; copy the whole build again" "$work/out" || fail "missing mismatched BUILD diagnostic for $1"
  grep -Fq "(its build stamp: $2)" "$work/out" || fail "the refusal for $1 does not name the stamp found ($2): $(cat "$work/out")"
  if grep -q '^install ' "$work/calls"; then fail "$1 installed files"; fi
}
cp "$work/dist/ti-engine" "$work/stamped-engine"
head -c 20 "$work/stamped-engine" >"$work/dist/ti-engine"
refuse_engine_stamp 'truncated engine' none
cp "$work/unstamped-engine" "$work/dist/ti-engine"
printf '\000buildinfo.Version=new-build-2\000' >>"$work/dist/ti-engine"
refuse_engine_stamp 'engine with a longer stamp and bare BUILD text' new-build-2
cp "$work/stamped-engine" "$work/dist/ti-engine"
printf '\000buildinfo.Version=another-build\000' >>"$work/dist/ti-engine"
refuse_engine_stamp 'engine with two distinct stamps' 'more than one distinct stamp'
# A partial result cannot prove a single build (server.md, "Installing a build").
mkdir "$work/sort-error"
cat >"$work/sort-error/sort" <<'STUB'
#!/bin/bash
if test "$1" != -u; then exec "$REAL_SORT" "$@"; fi
head -n 1
exit 2
STUB
chmod +x "$work/sort-error/sort"
REAL_SORT=$(command -v sort) PATH="$work/sort-error:$PATH" refuse_engine_stamp 'sort failed after the matching stamp' 'check failed'
mkdir "$work/grep-error"
cat >"$work/grep-error/grep" <<'STUB'
#!/bin/bash
case $1 in -v*) exit 2 ;; esac
exec "$REAL_GREP" "$@"
STUB
chmod +x "$work/grep-error/grep"
cp "$work/stamped-engine" "$work/dist/ti-engine"
REAL_GREP=$(command -v grep) PATH="$work/grep-error:$PATH" refuse_engine_stamp 'stamp validation grep failed' 'check failed'
cp "$work/unstamped-engine" "$work/dist/ti-engine"
refuse_engine_stamp 'engine with only bare BUILD text' none
printf '\000otherbuildinfo.Version=new-build\000' >>"$work/dist/ti-engine"
refuse_engine_stamp 'engine with a prefixed symbol' malformed
for engine in unstamped-engine stamped-engine; do
  cp "$work/$engine" "$work/dist/ti-engine"
  printf '\000buildinfo.Version=new-build' >>"$work/dist/ti-engine"
  refuse_engine_stamp "$engine with an unterminated stamp at EOF" malformed
done
# A stamp ends at a delimiter the linker leaves (NUL, white space or a
# quote): one running on into other text is not BUILD.
for tail in '+other' '/other' ':x'; do
  cp "$work/unstamped-engine" "$work/dist/ti-engine"
  printf '\000buildinfo.Version=new-build%s\000' "$tail" >>"$work/dist/ti-engine"
  refuse_engine_stamp "engine stamped new-build$tail" malformed
done
cp "$work/unstamped-engine" "$work/dist/ti-engine"
printf '\000buildinfo.Version=new-build\000buildinfo.Version=new-build+x\000' >>"$work/dist/ti-engine"
refuse_engine_stamp 'engine with BUILD and a stamp running past it' malformed
mv "$work/stamped-engine" "$work/dist/ti-engine"
# The linker records the same value twice (server.md, "Installing a build").
printf 'github.com/richard-whittemore/TrendInvesting/internal/buildinfo.Version=new-build"' >>"$work/dist/ti-engine"
printf 'old engine\n' >"$bin/ti-engine"
printf 'old-build\n' >"$bin/BUILD"
# A hard link models the old inode held open by a running engine.
ln "$bin/ti-engine" "$work/open-engine"
run_services
while IFS= read -r program; do
  cmp -s "$work/dist/$program" "$bin/$program" || fail "$program was not installed from TI_DIST"
done <"$work/programs"
cmp -s "$work/dist/ti-data" "$bin/ti-data" || fail 'ti-data was not installed from TI_DIST'
cmp -s "$work/dist/BUILD" "$bin/BUILD" || fail 'bin/BUILD was not updated'
printf 'old engine\n' >"$work/expected-old"
cmp -s "$work/expected-old" "$bin/ti-engine.old-build.bak" || fail 'stamped engine backup missing'
cmp -s "$work/expected-old" "$work/open-engine" || fail 'old engine inode was overwritten'
if grep -Fxq "install -m 0755 $work/dist/ti-engine $bin/ti-engine" "$work/calls"; then fail 'engine installed directly over running binary'; fi
grep -E "^mv .*${bin}/.* ${bin}/ti-engine$" "$work/calls" >/dev/null || fail 'engine was not renamed into place'
check_units

rm -f "$bin/BUILD"
chmod 0600 "$bin/ti-engine"
ln "$bin/ti-engine" "$work/identical-engine"
export TI_DATA_BUILD=$work/override/ti-data
run_services
test ! -e "$bin/ti-engine.bak" || fail 'identical engine was backed up'
test "$bin/ti-engine" -ef "$work/identical-engine" || fail 'identical engine inode replaced'
test -x "$bin/ti-engine" || fail 'identical engine executable mode not restored'
grep -Fxq "chown root:root $bin/ti-engine" "$work/calls" || fail 'identical engine ownership not restored'
grep -q "ti-engine already at new-build" "$work/out" || fail 'identical engine was not logged'
if grep -E "(install|cp|mv).*($bin/\.ti-engine.new|$bin/ti-engine$)" "$work/calls"; then fail 'identical engine was staged or renamed'; fi
cmp -s "$TI_DATA_BUILD" "$bin/ti-data" || fail 'explicit TI_DATA_BUILD was ignored'
check_units
unset TI_DATA_BUILD TI_DIST
# The copied provisioner defaults to its sibling dist directory.
run_services
cmp -s "$work/source/dist/ti-data" "$bin/ti-data" || fail 'unset TI_DIST lost the old data fallback'
check_units

export TI_DIST=$work/dist
printf 'keep engine\n' >"$bin/ti-engine"
printf 'keep-build\n' >"$bin/BUILD"
export FAIL_ENGINE_INSTALL=1
run_scenario
test "$status" != 0 || fail 'failed engine install succeeded'
grep -qx 'keep engine' "$bin/ti-engine" || fail 'failed install replaced engine'
grep -qx 'keep-build' "$bin/BUILD" || fail 'failed install changed BUILD'
unset FAIL_ENGINE_INSTALL

# Both staged files precede any backup or engine replacement (server.md).
export FAIL_BUILD_INSTALL=1
run_scenario
test "$status" != 0 || fail 'failed BUILD staging succeeded'
grep -qx 'keep engine' "$bin/ti-engine" || fail 'BUILD staging failure replaced engine'
grep -qx 'keep-build' "$bin/BUILD" || fail 'BUILD staging failure changed BUILD'
if grep -q '^cp -p ' "$work/calls"; then fail 'backup preceded successful BUILD staging'; fi
unset FAIL_BUILD_INSTALL

for identity in missing '' 'bad/build' "$(printf '%065d' 0)"; do
  printf '%s\n' "$identity" >"$work/dist/BUILD"
  if test "$identity" = missing; then rm "$work/dist/BUILD"; fi
  run_scenario
  test "$status" != 0 || fail "accepted incoming BUILD: $identity"
  grep -Fq "no valid BUILD in $work/dist for $(paste -sd ' ' "$work/release-programs"); deploy/build-engine.sh writes it" "$work/out" || fail 'missing identity diagnostic'
  grep -qx 'keep engine' "$bin/ti-engine" || fail 'invalid identity replaced engine'
  grep -qx 'keep-build' "$bin/BUILD" || fail 'invalid identity changed BUILD'
  if grep -q '^install ' "$work/calls"; then fail 'invalid identity installed files'; fi
done
printf 'new-build\n' >"$work/dist/BUILD"
printf '%065d\n' 0 >"$bin/BUILD"
run_scenario
test "$status" != 0 || fail 'accepted overlong installed BUILD'
grep -qx 'keep engine' "$bin/ti-engine" || fail 'invalid installed identity replaced engine'
printf 'keep-build\n' >"$bin/BUILD"

for target in "$work/dist/BUILD" "$bin/BUILD"; do
  for malformed in nul trailing-nul extra-newline embedded-newline non-ascii; do
    printf 'keep engine\n' >"$bin/ti-engine"
    printf 'new-build\n' >"$work/dist/BUILD"
    printf 'keep-build\n' >"$bin/BUILD"
    case $malformed in
      nul) printf 'valid\000suffix\n' >"$target" ;;
      trailing-nul) printf 'valid\000' >"$target" ;;
      extra-newline) printf 'valid\n\n' >"$target" ;;
      embedded-newline) printf 'valid\nother' >"$target" ;;
      non-ascii) printf 'valid\377\n' >"$target" ;;
    esac
    run_scenario
    test "$status" != 0 || fail "accepted $malformed in $target"
    grep -qx 'keep engine' "$bin/ti-engine" || fail 'malformed BUILD replaced engine'
    if grep -q '^install ' "$work/calls"; then fail 'malformed BUILD installed files'; fi
  done
done
printf 'keep engine\n' >"$bin/ti-engine"
printf 'new-build' >"$work/dist/BUILD"
printf 'keep-build\n' >"$bin/BUILD"
export FAIL_BACKUP_COPY=1
run_scenario
test "$status" != 0 || fail 'failed backup copy succeeded'
test ! -e "$bin/ti-engine.keep-build.bak" || fail 'failed copy published partial backup'
grep -qx 'keep engine' "$bin/ti-engine" || fail 'failed backup replaced engine'
unset FAIL_BACKUP_COPY
rm -f "$bin/ti-engine.keep-build.bak"

printf 'earlier backup\n' >"$bin/ti-engine.keep-build.bak"
run_services
grep -qx 'earlier backup' "$bin/ti-engine.keep-build.bak" || fail 'differing backup overwritten'
grep -qx 'keep engine' "$bin/ti-engine.keep-build.20261115T120000Z.bak" || fail 'timestamped backup missing'
grep -Fq 'installed ti-engine new-build over keep-build (backup ti-engine.keep-build.20261115T120000Z.bak)' "$work/out" || fail 'installation summary missing'
python3 - "$work/calls" "$bin" <<'PYCODE' || fail 'engine staging and replacement order differs'
from pathlib import Path
import sys
calls = Path(sys.argv[1]).read_text().splitlines()
b = sys.argv[2]
engine_stage = next(i for i, c in enumerate(calls) if c.startswith('install ') and c.endswith(b + '/.ti-engine.new'))
build_stage = next(i for i, c in enumerate(calls) if c.startswith('install ') and c.endswith(b + '/.BUILD.new'))
backup = next(i for i, c in enumerate(calls) if c.startswith('cp -p '))
engine_move = calls.index(f'mv -f {b}/.ti-engine.new {b}/ti-engine')
build_move = calls.index(f'mv -f {b}/.BUILD.new {b}/BUILD')
backup_move = calls.index(f'mv -f {b}/.ti-engine.bak.new {b}/ti-engine.keep-build.20261115T120000Z.bak')
assert calls[backup].endswith(b + '/.ti-engine.bak.new')
backup_sync = calls.index(f'sync -- {b}/ti-engine.keep-build.20261115T120000Z.bak {b}')
directory_sync = calls.index(f'sync -- {b}', build_move)
for name in ('ti-reporter', 'ti-data'):
    move = next(c for c in calls if c.startswith("mv -f ") and c.endswith(f" {b}/{name}"))
    stage = move.split()[-2]
    assert Path(stage).parent == Path(b)
    written = next(i for i,c in enumerate(calls) if c.startswith("install ") and c.endswith(" " + stage))
    assert written < calls.index(f"sync -- {stage}") < calls.index(move) < calls.index(f"sync -- {b}", calls.index(move))
assert engine_stage < build_stage < backup < backup_move < backup_sync < engine_move < build_move < directory_sync
assert Path(b + '/BUILD').read_bytes() == b'new-build\n'
PYCODE

# A failed durability operation refuses at its installation boundary.
for sync_target in backup directory; do
  printf 'sync engine\n' >"$bin/ti-engine"
  printf 'sync-build\n' >"$bin/BUILD"
  export FAIL_SYNC=$sync_target
  run_scenario
  test "$status" != 0 || fail "failed $sync_target sync succeeded"
  if test "$sync_target" = backup; then
    grep -Fxq "sync -- $bin/ti-engine.sync-build.bak $bin" "$work/calls" || fail 'backup sync not reached'
    grep -Fq 'could not sync ti-engine backup' "$work/out" || fail 'missing backup sync diagnostic'
    grep -qx 'sync engine' "$bin/ti-engine" || fail 'failed backup sync replaced engine'
    grep -qx 'sync-build' "$bin/BUILD" || fail 'failed backup sync replaced BUILD'
  else
    awk -v b="$bin" '$0 == "mv -f " b "/.BUILD.new " b "/BUILD" { moved=1 }
      moved && $0 == "sync -- " b { synced=1 } END { exit !synced }' "$work/calls" || fail 'engine directory sync not reached after BUILD rename'
    grep -Fq 'could not sync installed ti-engine and BUILD' "$work/out" || fail 'missing engine directory sync diagnostic'
  fi
  if grep -q '^systemctl restart ti-dashboard.service$' "$work/calls"; then fail 'failed sync continued provisioning'; fi
  unset FAIL_SYNC
done

# A takeover between the changed engine's publish renames: each rename checks
# ownership again first, so the run stops at the next one and changes nothing
# more in bin (server.md, Installing a build). takeover_case NAME VAR=PATTERN.
takeover_case() {
  local name=$1
  printf 'taken engine\n' >"$bin/ti-engine"
  printf 'taken-%s\n' "${name// /-}" >"$bin/BUILD"
  rm -f "$work/takeover-ran" "$work/takeover-tree"
  case $2 in
    TAKEOVER_SYNC=*) TAKEOVER_SYNC=${2#*=} run_scenario ;;
    TAKEOVER_MV=*) TAKEOVER_MV=${2#*=} run_scenario ;;
  esac
  test "$status" != 0 || fail "a run that lost the lock before $name succeeded"
  test -e "$work/takeover-tree" || fail "the pause before $name was never reached: $(cat "$work/out")"
  test ! -e "$work/takeover-ran" || fail "a second installer ran during the pause before $name: $(cat "$work/takeover-out")"
  grep -Fq "lost the install lock before publishing $name; $name unchanged" "$work/out" || fail "missing lost-ownership diagnostic for $name: $(cat "$work/out")"
  grep -Fq 'nothing further was changed' "$work/out" || fail "lost ownership before $name did not say nothing further changed: $(cat "$work/out")"
  find "$bin" -print0 | xargs -0 ls -di | sort >"$work/takeover-after"
  diff "$work/takeover-tree" "$work/takeover-after" >"$work/takeover-diff" || fail "the run changed bin after the takeover before $name: $(cat "$work/takeover-diff")"
  grep -qx 999999 "$lock/pid" || fail "the paused installer disturbed the new holder before $name"
  rm -rf "$lock"
  rm -f "$bin/.ti-engine.new" "$bin/.BUILD.new" "$bin/.ti-engine.bak.new"
}
takeover_case 'the ti-engine backup' "TAKEOVER_SYNC=$bin/.BUILD.new"
takeover_case ti-engine "TAKEOVER_MV=$bin/ti-engine.*.bak"
grep -qx 'taken engine' "$bin/ti-engine" || fail 'a run that lost the lock replaced ti-engine'
takeover_case BUILD "TAKEOVER_MV=$bin/ti-engine"
grep -qx 'taken-BUILD' "$bin/BUILD" || fail 'a run that lost the lock between the engine and BUILD replaced BUILD'
# A retry repairs the interrupted installation.
run_services
cmp -s "$work/dist/ti-engine" "$bin/ti-engine" || fail 'the retry after a takeover did not install ti-engine'
grep -qx new-build "$bin/BUILD" || fail "the retry after a takeover did not install BUILD: $(cat "$bin/BUILD")"

# A retry in the same second preserves an existing timestamped backup too.
printf 'another engine\n' >"$bin/ti-engine"
printf 'keep-build\n' >"$bin/BUILD"
run_scenario
test "$status" != 0 || fail 'timestamp collision succeeded'
grep -qx 'keep engine' "$bin/ti-engine.keep-build.20261115T120000Z.bak" || fail 'timestamped backup overwritten'
grep -qx 'another engine' "$bin/ti-engine" || fail 'timestamp collision replaced engine'

rm "$bin/ti-engine" "$bin/BUILD"
run_services
grep -Fq 'installed ti-engine new-build over none (backup none)' "$work/out" || fail 'fresh installation summary missing'

# With no release, operator goes in only beside the engine build it came with:
# a newer operator can write a fresh-run approval an older engine cannot read
# (docs/manual/server.md, Installing a build).
cp "$work/dist/operator" "$work/stamped-operator"
stage_operator() {
  printf '\177ELF\002\001\001' >"$work/dist/operator"
  head -c 11 /dev/zero >>"$work/dist/operator"
  printf '\076\000new-operator' >>"$work/dist/operator"
  if test -n "$1"; then printf '\000buildinfo.Version=%s\000' "$1" >>"$work/dist/operator"; fi
}
reset_operator() {
  printf 'installed operator\n' >"$bin/operator"
  cp "$work/stamped-operator" "$work/dist/operator"
}
operator_kept() { grep -qx 'installed operator' "$bin/operator" || fail "$1: operator was replaced"; }
operator_installed() { cmp -s "$work/dist/operator" "$bin/operator" || fail "$1: operator was not installed"; }
mv "$work/dist/ti-engine" "$work/staged-engine"
# a. Operator staged alone beside an older installed engine.
reset_operator
printf 'old engine buildinfo.Version=old-build\n' >"$bin/ti-engine"
printf 'old-build\n' >"$bin/BUILD"
printf 'older reporter\n' >"$bin/ti-reporter"
run_services
operator_kept 'operator beside an older engine'
grep -Fq 'operator in '"$work/dist"' is build new-build, but the engine it would run beside is build old-build; operator left as it is (docs/manual/server.md, "Installing a build")' "$work/out" || fail "missing operator-left diagnostic: $(cat "$work/out")"
cmp -s "$work/dist/ti-reporter" "$bin/ti-reporter" || fail 'other programs were not installed beside a held operator'
# b. Operator staged alone beside the engine build it came with.
reset_operator
printf 'new engine buildinfo.Version=new-build\n' >"$bin/ti-engine"
printf 'new-build\n' >"$bin/BUILD"
run_services
operator_installed 'operator beside its own installed engine'
# b2. The installed engine is its build, but BUILD says otherwise.
reset_operator
printf 'other-build\n' >"$bin/BUILD"
run_services
operator_kept 'operator beside an engine BUILD disagrees with'
grep -Fq 'the engine it would run beside is build new-build; '"$bin"'/BUILD is other-build; operator left as it is' "$work/out" || fail "missing BUILD-disagreement diagnostic: $(cat "$work/out")"
mv "$work/staged-engine" "$work/dist/ti-engine"
# c. Operator staged beside a different engine build.
reset_operator
stage_operator other-build
printf 'old engine buildinfo.Version=old-build\n' >"$bin/ti-engine"
printf 'old-build\n' >"$bin/BUILD"
run_services
cmp -s "$work/dist/ti-engine" "$bin/ti-engine" || fail 'engine not installed beside a mismatched operator'
operator_kept 'operator beside a different staged engine'
grep -Fq 'operator in '"$work/dist"' is build other-build, but the engine it would run beside is build new-build; operator left as it is' "$work/out" || fail "missing mismatched-operator diagnostic: $(cat "$work/out")"
# d. Both staged at one build: operator goes in after the engine's rename.
reset_operator
printf 'old engine buildinfo.Version=old-build\n' >"$bin/ti-engine"
printf 'old-build\n' >"$bin/BUILD"
run_services
operator_installed 'operator staged with its engine'
python3 - "$work/calls" "$bin" "$work/staged-path" <<'PYCODE' || fail 'operator was installed before the engine'
from pathlib import Path
import sys
calls = Path(sys.argv[1]).read_text().splitlines()
b, stage = sys.argv[2], Path(sys.argv[3]).read_text().strip()
engine_move = calls.index(f'mv -f {b}/.ti-engine.new {b}/ti-engine')
op = next(i for i, c in enumerate(calls) if c.startswith('install -m 0755 ') and c.endswith('/operator ' + stage))
staged_sync = calls.index(f'sync -- {stage}')
published = calls.index(f'mv -f {stage} {b}/operator')
dir_sync = calls.index(f'sync -- {b}', published)
assert engine_move < op < staged_sync < published < dir_sync
PYCODE
# e. A failed engine install leaves operator alone.
reset_operator
printf 'old engine buildinfo.Version=old-build\n' >"$bin/ti-engine"
printf 'old-build\n' >"$bin/BUILD"
export FAIL_ENGINE_INSTALL=1
run_scenario
unset FAIL_ENGINE_INSTALL
test "$status" != 0 || fail 'failed engine install succeeded beside an operator'
operator_kept 'operator beside a failed engine install'
# f. An operator with no build stamp is never installed.
reset_operator
stage_operator ''
run_services
operator_kept 'operator with no build stamp'
grep -Fq 'operator in '"$work/dist"' is no build stamp, but' "$work/out" || fail "missing unstamped-operator diagnostic: $(cat "$work/out")"
cp "$work/stamped-operator" "$work/dist/operator"
# f2. The skip log names why the stamp was refused, not only that it was.
reset_operator
stage_operator 'bad/stamp'
run_services
operator_kept 'operator with a malformed build stamp'
grep -Fq 'operator in '"$work/dist"' is a malformed build stamp, but' "$work/out" || fail "missing malformed-stamp diagnostic: $(cat "$work/out")"
reset_operator
stage_operator 'one-build'
printf '\000buildinfo.Version=two-build\000' >>"$work/dist/operator"
run_services
operator_kept 'operator with two distinct build stamps'
grep -Fq 'operator in '"$work/dist"' is more than one distinct build stamp, but' "$work/out" || fail "missing two-stamp diagnostic: $(cat "$work/out")"
# f3. A stamp check that fails without a reason is not reported as no stamp:
# the engine's check passes, the operator's sort step fails silently.
reset_operator
export FAIL_STAMP_SORT=1
rm -f "$work/sort-calls"
run_services
unset FAIL_STAMP_SORT
operator_kept 'operator whose build stamp could not be checked'
grep -Fq 'operator in '"$work/dist"' is a build stamp that could not be checked, but' "$work/out" || fail "missing unchecked-stamp diagnostic: $(cat "$work/out")"
if grep -Fq 'is no build stamp' "$work/out"; then fail "a failed stamp check was reported as no build stamp: $(cat "$work/out")"; fi
# g. If BUILD is only a stamp prefix, services must leave both programs alone
# (docs/manual/server.md, "Installing a build").
mv "$work/dist/ti-engine" "$work/staged-engine"
printf '\177ELF\002\001\001' >"$work/dist/ti-engine"
head -c 11 /dev/zero >>"$work/dist/ti-engine"
printf '\076\000new-ti-engine\000buildinfo.Version=new-build-2-gabc\000' >>"$work/dist/ti-engine"
reset_operator
printf 'old engine buildinfo.Version=old-build\n' >"$bin/ti-engine"
printf 'old-build\n' >"$bin/BUILD"
refuse_engine_stamp 'engine with BUILD only as a stamp prefix' new-build-2-gabc
grep -Fxq 'old engine buildinfo.Version=old-build' "$bin/ti-engine" || fail 'engine stamped past BUILD replaced the installed engine'
operator_kept 'operator beside a staged engine stamped past BUILD'
mv "$work/staged-engine" "$work/dist/ti-engine"
# h. A staged engine identical to the installed one, beside its operator.
reset_operator
cp "$work/dist/ti-engine" "$bin/ti-engine"
printf 'new-build\n' >"$bin/BUILD"
run_services
grep -Fq 'ti-engine already at new-build' "$work/out" || fail "identical engine not reported as already installed: $(cat "$work/out")"
operator_installed 'operator beside an identical staged engine'
# i. A re-run after the engine went in but operator was left.
reset_operator
mv "$work/dist/ti-engine" "$work/staged-engine"
run_services
operator_installed 'operator on a re-run beside its installed engine'
# j. An installed stamped engine with no BUILD: operator is left.
reset_operator
rm "$bin/BUILD"
run_services
operator_kept 'operator beside an engine with no BUILD'
grep -Fq 'operator in '"$work/dist"' is build new-build, but the engine it would run beside is build new-build; '"$bin"'/BUILD is missing; operator left as it is' "$work/out" || fail "missing no-BUILD diagnostic: $(cat "$work/out")"
mv "$work/staged-engine" "$work/dist/ti-engine"
# k. Corruption during staging must still be caught on the copy in bin.
reset_operator
printf 'new-build\n' >"$bin/BUILD"
CORRUPT_OPERATOR_STAGE=1 run_scenario
test "$status" != 0 || fail 'operator stamp corruption succeeded'
operator_kept 'operator corrupted during staging'
test ! -e "$(cat "$work/staged-path")" || fail 'a refused operator copy was left in bin'
grep -Fq 'staged operator differs from the private copy' "$work/out" || fail "missing changed-mid-run diagnostic: $(cat "$work/out")"
cp "$work/stamped-operator" "$work/dist/operator"
reset_operator
CORRUPT_OPERATOR_STAGE=header run_scenario
test "$status" != 0 || fail 'operator header corruption succeeded'
operator_kept 'operator with corrupted ELF header and intact stamp'
test ! -e "$(cat "$work/staged-path")" || fail 'corrupt operator stage left behind'
# l. A failed operator copy stops the run and leaves neither a new operator
# nor its partial copy in bin.
reset_operator
export FAIL_OPERATOR_STAGE=1
run_scenario
unset FAIL_OPERATOR_STAGE
test "$status" != 0 || fail 'a failed operator copy succeeded'
grep -Fq 'could not stage operator; operator unchanged' "$work/out" || fail "missing failed-copy diagnostic: $(cat "$work/out")"
operator_kept 'operator beside a failed operator copy'
if compgen -G "$bin/.operator.*" >/dev/null; then fail 'a failed operator copy was left in bin'; fi

# The lock covers the operator rename and protects the reserved staging
# name through cleanup (docs/manual/server.md, Installing a build).
TRY_RELEASE=1 run_services
grep -Fq "$lock" "$work/release-out" || fail 'ti-release did not refuse on the services lock'
grep -Fq "$lock" "$work/overlap-out" || fail 'a second services run did not refuse on the same lock'
first_stage=$(cat "$work/staged-path")
# A power cut can leave a partial file at this exact path. No other file
# beside it belongs to the retry (server.md, Installing a build).
printf partial >"$first_stage"
printf unrelated >"$bin/.operator.other"
run_services
test ! -e "$first_stage" || fail 'retry leaked interrupted operator stage'
grep -qx unrelated "$bin/.operator.other" || fail 'retry disturbed an unrelated file'
rm -f "$first_stage" "$bin/.operator.other"
# A takeover while the installer is paused: the kernel lock it still holds
# refuses the second installer, and once the paused command returns the
# installer finds its pid record gone and publishes nothing (server.md,
# Installing a build).
reset_operator
rm -f "$work/takeover-ran"
TAKEOVER=1 run_scenario
test "$status" != 0 || fail 'an installer that lost the lock while paused succeeded'
test ! -e "$work/takeover-ran" || fail "a second installer ran while the paused one held the kernel lock: $(cat "$work/takeover-out")"
grep -Fq "$releases/.install.flock" "$work/takeover-out" || fail "the second installer did not name the kernel lock: $(cat "$work/takeover-out")"
operator_kept 'operator after a takeover while paused'
grep -Fq 'cannot confirm ownership' "$work/out" || fail "missing lost-ownership diagnostic: $(cat "$work/out")"
grep -Fq 'operator unchanged' "$work/out" || fail "lost ownership did not say operator is unchanged: $(cat "$work/out")"
grep -qx 999999 "$lock/pid" || fail 'the paused installer disturbed the new holder'
rm -rf "$lock"
rm -f "$(cat "$work/staged-path")"
for failure in sync rename; do
  reset_operator
  printf 'unrelated\n' >"$bin/.operator.new"
  if test "$failure" = sync; then
    FAIL_SYNC=operator run_scenario
    message='could not sync staged operator'
  else
    FAIL_OPERATOR_RENAME=1 run_scenario
    message='could not replace operator'
  fi
  test "$status" != 0 || fail "operator $failure succeeded"
  grep -Fq "$message" "$work/out" || fail "operator $failure did not fail as expected"
  operator_kept "failed operator $failure"
  test ! -e "$(cat "$work/staged-path")" || fail "failed $failure left a staged operator"
  grep -qx unrelated "$bin/.operator.new" || fail "failed $failure disturbed another staged file"
  test ! -e "$lock" || fail "failed $failure left the lock held"
done
rm -f "$bin/.operator.new"

# Neither retargeting TI_DIST nor rewriting its checked files (including
# the ELF headers) changes the install (docs/manual/server.md, Installing a build).
cp -R "$work/dist" "$work/other"
printf 'other' >>"$work/other/operator"
ln -s "$work/dist" "$work/selected"
TI_DIST="$work/selected" RETARGET_DIST=1 run_services
test "$work/selected" -ef "$work/other" || fail 'TI_DIST was not retargeted'
operator_installed 'retargeted TI_DIST'
printf 'new-build\n' >"$work/dist/BUILD"
cp -R "$work/dist" "$work/original"
reset_operator
REWRITE_DIST=1 run_services
grep -qx other-build "$work/dist/BUILD" || fail 'TI_DIST was not rewritten'
for original in "$work/original/"*; do
  program=${original##*/}
  # The manifest is checked, not installed.
  test "$program" != checksums.txt || continue
  cmp -s "$original" "$bin/$program" || fail "TI_DIST rewrite changed installed $program"
done

# Exercise the build entry point with local stand-ins for Go compilation.
mkdir -p "$work/build-repo/deploy" "$work/build-repo/scripts" "$work/build-tools"
cp "$here/../build-engine.sh" "$work/build-repo/deploy/"
printf '#!/bin/bash\necho test-clean-tree\n' >"$work/build-repo/scripts/build-stamp.sh"
# Like the Makefile's engine target, writes where TI_ENGINE_BIN names.
cat >"$work/engine-make" <<'MAKE'
#!/bin/bash
out=${TI_ENGINE_BIN:-bin/ti-engine}
mkdir -p "$(dirname "$out")"
echo engine >"$out"
MAKE
chmod +x "$work/engine-make"
cp "$work/engine-make" "$work/build-tools/make"
cat >"$work/build-tools/go" <<'GO'
#!/bin/bash
while test "$1" != -o; do shift; done
test ! -e "$BUILD_OUTPUT/BUILD" || { echo 'BUILD visible during compilation' >>"$BUILD_OUTPUT/observed"; }
if test "${FAIL_GO_BUILD:-0}" = 1; then exit 1; fi
echo tool >"$2"
GO
chmod +x "$work/build-repo/scripts/build-stamp.sh" "$work/build-tools/"*
git -C "$work/build-repo" init -q
git -C "$work/build-repo" add .
git -C "$work/build-repo" -c user.name=Test -c user.email=test@example.com commit -qm fixture
export BUILD_OUTPUT=$work/build-output
set +e
PATH="$work/build-tools:$PATH" bash -e "$work/build-repo/deploy/build-engine.sh" --out "$work/build-output" >"$work/build-out" 2>&1
status=$?
set -e
test "$status" = 0 || fail 'build of a clean tree failed'
printf 'test-clean-tree\n' >"$work/expected-build"
cmp -s "$work/expected-build" "$work/build-output/BUILD" || fail 'build did not write binary stamp to selected output BUILD'
# The build writes the manifest services checks every program against: one
# line per program it built and one for its BUILD, in sha256sum's format.
{ cat "$work/programs"; echo BUILD; } | (cd "$work/build-output" && xargs sha256sum) | sort >"$work/expected-sums"
sort "$work/build-output/checksums.txt" 2>/dev/null | cmp -s "$work/expected-sums" - || fail "build did not write the checksum manifest of its programs: $(cat "$work/build-output/checksums.txt" 2>&1)"

for failing_tool in make go; do
  printf 'stale-build\n' >"$BUILD_OUTPUT/BUILD"
  printf 'stale sums\n' >"$BUILD_OUTPUT/checksums.txt"
  if test "$failing_tool" = make; then
    cat >"$work/build-tools/make" <<'MAKE'
#!/bin/bash
test ! -e "$BUILD_OUTPUT/BUILD" || echo visible >"$BUILD_OUTPUT/observed"
exit 1
MAKE
  else
    cp "$work/engine-make" "$work/build-tools/make"
  fi
  set +e
  FAIL_GO_BUILD=1 PATH="$work/build-tools:$PATH" bash -e "$work/build-repo/deploy/build-engine.sh" --out "$BUILD_OUTPUT" >"$work/build-out" 2>&1
  status=$?
  set -e
  test "$status" != 0 || fail "failed $failing_tool build succeeded"
  test ! -e "$BUILD_OUTPUT/BUILD" || fail "failed $failing_tool build retained stale BUILD"
  test ! -e "$BUILD_OUTPUT/checksums.txt" || fail "failed $failing_tool build retained a stale checksum manifest"
  test ! -e "$BUILD_OUTPUT/observed" || fail 'BUILD existed during compilation'
  rm -f "$BUILD_OUTPUT/observed"
done

# Run the rehearsal's compilation block without Docker or Go. Its BUILD must
# match the engine's and operator's embedded stamps (docs/manual/server.md, Installing a build).
python3 - "$here/../rehearse.sh" "$work" <<'PYCODE' || fail 'rehearsal did not stamp its engine and operator with its BUILD, or write the manifest of its eight programs'
from pathlib import Path
import subprocess
import sys
source = Path(sys.argv[1]).read_text()
work = Path(sys.argv[2])
block = source[source.index('for tool in engine:ti-engine'):source.index('# Compile-time clock injection')]
script = r'''
set -euo pipefail
repo=$1
dist=$2
mkdir -p "$dist"
goarch=amd64
go() {
  local stamp= arg
  while test "$#" -gt 0; do
    arg=$1
    shift
    case $arg in
      -ldflags) stamp=${1##*=}; shift ;;
      -o) printf '%s\n' "$stamp" >"$1"; shift ;;
    esac
  done
}
''' + block + r'''
test -s "$dist/BUILD"
printf 'rehearsal\n' | cmp - "$dist/BUILD"
cmp "$dist/ti-engine" "$dist/BUILD"
cmp "$dist/operator" "$dist/BUILD"
(cd "$dist" && sha256sum -c --status checksums.txt)
test "$(awk '{ print $2 }' "$dist/checksums.txt" | sort | paste -sd ' ' -)" = "$({ cat "$4"; echo BUILD; } | sort | paste -sd ' ' -)"
'''
subprocess.run(['bash', '-c', script, 'rehearsal-build', str(work), str(work / 'rehearsal-dist'), '', str(work / 'programs')], check=True)
PYCODE

# A lock file that is not a regular file is refused before it is opened, so a
# FIFO cannot block the run; the reader held here keeps a wrong open from
# blocking this test. A flock failure other than contention is reported as
# such (server.md, Installing a build).
rm -f "$releases/.install.flock"
mkfifo "$releases/.install.flock"
python3 -c 'import os, subprocess, sys
fd = os.open(sys.argv[1], os.O_RDONLY | os.O_NONBLOCK)
code = subprocess.run(["bash", "-e", sys.argv[2]], stdout=open(sys.argv[3], "w"), stderr=subprocess.STDOUT).returncode
os.close(fd)
sys.exit(code)' "$releases/.install.flock" "$work/scenario.sh" "$work/out" && fail 'services ran with a FIFO for its lock file'
grep -Fq "$releases/.install.flock exists but is not a regular file" "$work/out" || fail "a FIFO lock file was not refused before it was opened: $(cat "$work/out")"
rm -f "$releases/.install.flock"
mkdir -p "$work/flock-error"
printf '#!/bin/sh\nexit 71\n' >"$work/flock-error/flock"
chmod +x "$work/flock-error/flock"
PATH=$work/flock-error:$PATH run_scenario
test "$status" != 0 || fail 'services ran when flock failed'
grep -Fq "cannot take the kernel lock on $releases/.install.flock (flock exit 71); nothing installed" "$work/out" || fail "a flock error was not reported as one: $(cat "$work/out")"
if grep -Fq 'another installer holds' "$work/out"; then fail "a flock error was reported as another installer: $(cat "$work/out")"; fi
rm -rf "$lock"

# A staged program that is missing leaves any installed copy as it is, and the
# log says so: "not installed" only when none is (docs/manual/server.md,
# Installing a build). A data-only install stages no Go program and no ti-data.
mkdir "$work/dist-none"
rm -rf "$bin" "$releases/current"
mkdir "$bin"
TI_DIST=$work/dist-none
for b in $(<"$work/programs") ti-data; do
  printf 'installed %s\n' "$b" >"$bin/$b"
  chmod 0755 "$bin/$b"
done
printf 'ti-cpu-steal|ti-network-watchdog' >>"$bin/ti-reporter"
cp -R "$bin" "$work/kept-bin"
run_services
for b in $(<"$work/programs"); do
  grep -Fq "no $work/dist-none/$b: the installed $b is kept unchanged (deploy/build-engine.sh builds a new one)" "$work/out" || fail "a missing staged $b with one installed does not say the installed copy is kept: $(cat "$work/out")"
done
grep -Fq "no $work/dist-none/ti-data: the installed ti-data is kept unchanged (deploy/build-data.sh builds a new one)" "$work/out" || fail "a missing staged ti-data with one installed does not say the installed copy is kept: $(cat "$work/out")"
if grep -Fq 'is not installed' "$work/out"; then fail "a missing staged program with every one installed says one is not installed: $(grep -F 'is not installed' "$work/out")"; fi
diff -qr "$work/kept-bin" "$bin" || fail 'a missing staged program changed an installed one'
# Only ti-data and the reporter installed: those are kept, the rest are not installed.
rm -rf "$bin"
mkdir "$bin"
for b in ti-data ti-reporter; do
  printf 'installed %s\n' "$b" >"$bin/$b"
  chmod 0755 "$bin/$b"
done
printf 'ti-cpu-steal|ti-network-watchdog' >>"$bin/ti-reporter"
run_services
grep -Fq "no $work/dist-none/ti-data: the installed ti-data is kept unchanged" "$work/out" || fail "mixed: ti-data kept is not said: $(cat "$work/out")"
grep -Fq "no $work/dist-none/ti-reporter: the installed ti-reporter is kept unchanged" "$work/out" || fail "mixed: ti-reporter kept is not said: $(cat "$work/out")"
grep -Fq "no $work/dist-none/operator: operator is not installed (deploy/build-engine.sh builds it)" "$work/out" || fail "mixed: a missing operator with none installed does not say not installed: $(cat "$work/out")"
grep -Fq "no $work/dist-none/ti-engine: ti-engine is not installed (deploy/build-engine.sh builds it)" "$work/out" || fail "mixed: a missing ti-engine with none installed does not say not installed: $(cat "$work/out")"
if grep -Fq "the installed operator is kept" "$work/out"; then fail 'mixed: operator said kept with none installed'; fi
# None installed.
rm -rf "$bin"
mkdir "$bin"
run_services
grep -Fq "no $work/dist-none/ti-data: the data step is not installed (deploy/build-data.sh builds it)" "$work/out" || fail "none installed: ti-data is not reported as not installed: $(cat "$work/out")"
if grep -Fq 'is kept unchanged' "$work/out"; then fail "none installed: a program is reported kept: $(grep -F 'is kept unchanged' "$work/out")"; fi
TI_DIST=$work/dist
rm -rf "$work/kept-bin" "$work/dist-none"

# Both installers take the same kernel lock, word for word (server.md,
# Installing a build).
lock_fn() { sed -n '/^take_install_flock() {/,/^}/p' "$1"; }
test -n "$(lock_fn "$here/../provision.sh")" || fail 'provision.sh has no take_install_flock'
test "$(lock_fn "$here/../provision.sh")" = "$(lock_fn "$here/../release.sh")" ||
  fail 'take_install_flock differs between provision.sh and release.sh'

if test "$failures" -gt 0; then echo "$failures provisioning program test(s) failed" >&2; exit 1; fi
echo 'provision programs tests passed'
