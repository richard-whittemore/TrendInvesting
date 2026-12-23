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
programs = re.findall(r'mv bin/([^ ]+) "\$out/[^\"]+"', build)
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

failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }
export work
cat >"$work/scenario.sh" <<'SCENARIO'
  # shellcheck source=/dev/null
  . "$work/source/deploy/provision.sh"
  etc=$work/root/etc/trend-investing
  unit_dir=$work/root/etc/systemd/system
  rehearsal=0
  uname() { echo x86_64; }
  secrets_migrate() {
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
    if test "${FAIL_ENGINE_INSTALL:-0}" = 1 && test "$dest" = "$bin/.ti-engine.new"; then return 1; fi
    if test "${FAIL_OPERATOR_STAGE:-0}" = 1 && [[ $dest = "$bin"/.operator.* ]]; then
      printf partial >"$dest"
      return 1
    fi
    if test "${FAIL_BUILD_INSTALL:-0}" = 1 && test "$dest" = "$work/root/opt/trend-investing/bin/.BUILD.new"; then return 1; fi
    command cp "$src" "$dest"
    if [[ $dest = "$bin"/.operator.* ]]; then
      echo "$dest" >"$work/staged-path"
      if test "${CORRUPT_OPERATOR_STAGE:-0}" = 1; then
        printf '\000buildinfo.Version=swapped-build\000' >>"$dest"
      fi
    fi
    command chmod "${2}" "$dest"
  }
  sync() {
    record sync "$@"
    case ${FAIL_SYNC:-} in
      operator) [[ ${*: -1} != "$bin"/.operator.* ]] ;;
      backup) test "$#" != 3 ;;
      directory) test "$#" != 2 ;;
    esac
  }
  date() { echo 20261115T120000Z; }
  mv() {
    record mv "$@"; guard "$@"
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
  }
  rm() { guard "$@"; command rm "$@"; }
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
run_scenario() {
  rm -f "$work/queried" "$work/staged-path"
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
mkdir -p "$work/root/opt/trend-investing/releases/v1.2.3"
while IFS= read -r program; do
  printf '0  %s\n' "$program"
  printf 'kept %s\n' "$program" >"$work/root/opt/trend-investing/releases/v1.2.3/$program"
done <"$work/release-programs" >"$work/root/opt/trend-investing/releases/v1.2.3/checksums.txt"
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
# A release saved by the six-program ti-release carries neither
# ti-gateway-heal nor universe-rank: services installs those two from TI_DIST
# (never the engine), so their units do not point at missing programs.
sums=$work/root/opt/trend-investing/releases/v1.2.3/checksums.txt
cp "$sums" "$work/full-sums"
grep -v -e ti-gateway-heal -e universe-rank "$work/full-sums" >"$sums"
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
rel=$work/root/opt/trend-investing/releases/v1.2.3
mv "$rel/ti-gateway-heal" "$work/kept-heal"; mv "$rel/universe-rank" "$work/kept-rank"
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
{ printf '#!/bin/bash\ncat <<LIST\n'; "$work/saved-release.sh" --programs | sed 's/^universe-rank .*/universe-rank engine/'; printf 'LIST\n'; } >"$release_sh"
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
if test -d "$releases"; then rmdir "$releases"; fi
mv "$work/kept-releases" "$releases"
rm -rf "$bin"; cp -R "$work/managed-bin" "$bin"
# A current release whose checksums are missing is refused loudly.
rm "$sums"
run_scenario
test "$status" != 0 || fail 'services accepted a current release with no checksums'
cp "$work/full-sums" "$sums"
rm "$work/root/opt/trend-investing/releases/current"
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
# BUILD must be embedded in the staged engine before any installation.
cp "$work/dist/ti-engine" "$work/stamped-engine"
head -c 20 "$work/stamped-engine" >"$work/dist/ti-engine"
run_scenario
test "$status" != 0 || fail 'accepted engine without BUILD stamp'
grep -Fq "ti-engine in $work/dist was not built as new-build; copy the whole build again" "$work/out" || fail 'missing mismatched BUILD diagnostic'
if grep -q '^install ' "$work/calls"; then fail 'mismatched BUILD installed files'; fi
mv "$work/stamped-engine" "$work/dist/ti-engine"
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
  grep -Fq "ti-engine in $work/dist has no valid BUILD; deploy/build-engine.sh writes it" "$work/out" || fail 'missing identity diagnostic'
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
directory_sync = calls.index(f'sync -- {b}')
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
    grep -qx 'sync engine' "$bin/ti-engine" || fail 'failed backup sync replaced engine'
    grep -qx 'sync-build' "$bin/BUILD" || fail 'failed backup sync replaced BUILD'
  fi
  if grep -q '^systemctl restart ti-dashboard.service$' "$work/calls"; then fail 'failed sync continued provisioning'; fi
  unset FAIL_SYNC
done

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
# g. A staged engine whose own stamp merely contains BUILD is another build:
# the engine installs as before, operator is left.
mv "$work/dist/ti-engine" "$work/staged-engine"
printf '\177ELF\002\001\001' >"$work/dist/ti-engine"
head -c 11 /dev/zero >>"$work/dist/ti-engine"
printf '\076\000new-ti-engine\000buildinfo.Version=new-build-2-gabc\000' >>"$work/dist/ti-engine"
reset_operator
printf 'old engine buildinfo.Version=old-build\n' >"$bin/ti-engine"
printf 'old-build\n' >"$bin/BUILD"
run_services
cmp -s "$work/dist/ti-engine" "$bin/ti-engine" || fail 'engine stamped past BUILD was not installed as before'
operator_kept 'operator beside a staged engine stamped past BUILD'
grep -Fq 'operator in '"$work/dist"' is build new-build, but the engine it would run beside is build new-build-2-gabc; '"$work/dist"'/BUILD is new-build; operator left as it is' "$work/out" || fail "missing staged-engine-stamp diagnostic: $(cat "$work/out")"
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
export CORRUPT_OPERATOR_STAGE=1
run_services
unset CORRUPT_OPERATOR_STAGE
operator_kept 'operator corrupted during staging'
test ! -e "$(cat "$work/staged-path")" || fail 'a refused operator copy was left in bin'
grep -Fq 'operator in '"$work/dist"', the installed engine or '"$bin"'/BUILD changed during this run' "$work/out" || fail "missing changed-mid-run diagnostic: $(cat "$work/out")"
cp "$work/stamped-operator" "$work/dist/operator"
# l. A failed operator copy stops the run and leaves neither a new operator
# nor its partial copy in bin.
reset_operator
export FAIL_OPERATOR_STAGE=1
run_scenario
unset FAIL_OPERATOR_STAGE
test "$status" != 0 || fail 'a failed operator copy succeeded'
grep -Fq 'could not stage operator; the other programs are installed, operator unchanged' "$work/out" || fail "missing failed-copy diagnostic: $(cat "$work/out")"
operator_kept 'operator beside a failed operator copy'
if compgen -G "$bin/.operator.*" >/dev/null; then fail 'a failed operator copy was left in bin'; fi

# The release lock covers the operator rename. Each run owns only its own
# staged file, even on failure (docs/manual/server.md, Installing a build).
TRY_RELEASE=1 run_services
grep -Fq "$lock" "$work/release-out" || fail 'ti-release did not refuse on the services lock'
grep -Fq "$lock" "$work/overlap-out" || fail 'a second services run did not refuse on the same lock'
first_stage=$(cat "$work/staged-path")
run_services
test "$first_stage" != "$(cat "$work/staged-path")" || fail 'two services runs used the same staged name'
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
  cmp -s "$original" "$bin/$program" || fail "TI_DIST rewrite changed installed $program"
done

# Exercise the build entry point with local stand-ins for Go compilation.
mkdir -p "$work/build-repo/deploy" "$work/build-repo/scripts" "$work/build-tools"
cp "$here/../build-engine.sh" "$work/build-repo/deploy/"
printf '#!/bin/bash\necho test-clean-tree\n' >"$work/build-repo/scripts/build-stamp.sh"
printf '#!/bin/bash\nmkdir -p bin\necho engine >bin/ti-engine\n' >"$work/build-tools/make"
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

for failing_tool in make go; do
  printf 'stale-build\n' >"$BUILD_OUTPUT/BUILD"
  if test "$failing_tool" = make; then
    cat >"$work/build-tools/make" <<'MAKE'
#!/bin/bash
test ! -e "$BUILD_OUTPUT/BUILD" || echo visible >"$BUILD_OUTPUT/observed"
exit 1
MAKE
  else
    printf '#!/bin/bash\nmkdir -p bin\necho engine >bin/ti-engine\n' >"$work/build-tools/make"
  fi
  set +e
  FAIL_GO_BUILD=1 PATH="$work/build-tools:$PATH" bash -e "$work/build-repo/deploy/build-engine.sh" --out "$BUILD_OUTPUT" >"$work/build-out" 2>&1
  status=$?
  set -e
  test "$status" != 0 || fail "failed $failing_tool build succeeded"
  test ! -e "$BUILD_OUTPUT/BUILD" || fail "failed $failing_tool build retained stale BUILD"
  test ! -e "$BUILD_OUTPUT/observed" || fail 'BUILD existed during compilation'
  rm -f "$BUILD_OUTPUT/observed"
done

# Run the rehearsal's compilation block without Docker or Go. Its BUILD must
# match the engine's and operator's embedded stamps (docs/manual/server.md, Installing a build).
python3 - "$here/../rehearse.sh" "$work" <<'PYCODE' || fail 'rehearsal did not stamp its engine and operator with its BUILD'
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
'''
subprocess.run(['bash', '-c', script, 'rehearsal-build', str(work), str(work / 'rehearsal-dist')], check=True)
PYCODE

if test "$failures" -gt 0; then echo "$failures provisioning program test(s) failed" >&2; exit 1; fi
echo 'provision programs tests passed'
