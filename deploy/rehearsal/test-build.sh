#!/bin/bash
# Tests for deploy/build-engine.sh's target architecture: linux/amd64 by
# default (the Lightsail server), linux/arm64 on request (the Mac mini's
# container), the same stamp for both, a dirty tree and an unknown
# architecture refused. Each binary's architecture is read from the file
# itself (its ELF header and the build settings Go records in it), not from
# what the script prints.
#
# The script under test is committed into a fresh clone of this checkout's
# HEAD, so the build runs in a clean tree whatever state this one is in.
# Each run has a directory of its own, so two runs at once (checks in two
# worktrees) never remove or read each other's clone.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/../.." && pwd)
tmp=${TMPDIR:-/tmp}
work=$(mktemp -d "${tmp%/}/ti-test-build.XXXXXX")
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT
unset TI_ALLOW_DIRTY GOOS GOARCH

failures=0
expect() { # description expected actual
  if test "$2" != "$3"; then
    echo "FAIL: $1: want '$2', got '$3'" >&2
    failures=$((failures + 1))
  fi
}

clone=$work/repo
git clone -q --shared "$repo" "$clone"
cp "$repo/deploy/build-engine.sh" "$clone/deploy/build-engine.sh"
cp "$repo/Makefile" "$clone/Makefile"
git -C "$clone" -c user.name=test -c user.email=test@invalid commit -q --allow-empty -am "the build script under test"
stamp=$(cd "$clone" && scripts/build-stamp.sh)
case $stamp in *dirty*) expect "the clone is clean" clean "$stamp" ;; esac

programs="ti-engine ti-reporter ti-dashboard operator journal-query ti-gateway-start universe-rank"

# ELF e_machine, the two bytes at offset 18, little-endian: 62 is x86-64,
# 183 is AArch64.
elf_machine() { od -An -tu2 -j18 -N2 "$1" | tr -d ' '; }
# A Go build setting recorded in the binary (`go version -m`).
# Its lines are tab-separated: "", "build", "KEY=VALUE".
build_setting() { go version -m "$1" | awk -F'\t' -v k="$2" '$2 == "build" && index($3, k "=") == 1 { print substr($3, length(k) + 2) }'; }

# check_build DIR GOARCH MACHINE: every program in DIR is a linux/GOARCH
# binary (by its ELF header and its recorded GOOS and GOARCH) stamped $stamp.
check_build() {
  local dir=$1 goarch=$2 machine=$3 p
  expect "BUILD matches the binary stamp" "$stamp" "$(cat "$dir/BUILD")"
  LC_ALL=C grep -qx '[A-Za-z0-9._-]\{1,64\}' "$dir/BUILD" || expect "BUILD fits services identity validation" valid invalid
  # The manifest services checks each program against (docs/manual/server.md,
  # "Installing a build") lists all eight and the BUILD beside them, and each
  # matches.
  expect "checksums.txt lists the eight programs and BUILD" 9 "$(awk 'END { print NR }' "$dir/checksums.txt" 2>/dev/null)"
  expect "checksums.txt lists BUILD once" 1 "$(awk '$2 == "BUILD" { n++ } END { print n + 0 }' "$dir/checksums.txt" 2>/dev/null)"
  (cd "$dir" && sha256sum -c --status checksums.txt) || expect "checksums.txt matches the programs" match mismatch
  for p in $programs; do
    expect "$p is an ELF file for $goarch" "$machine" "$(elf_machine "$dir/$p")"
    expect "$p records GOOS linux" linux "$(build_setting "$dir/$p" GOOS)"
    expect "$p records GOARCH $goarch" "$goarch" "$(build_setting "$dir/$p" GOARCH)"
    case $(build_setting "$dir/$p" -ldflags) in
      *"buildinfo.Version=$stamp"*) ;;
      *) expect "$p carries the stamp" "$stamp" "$(build_setting "$dir/$p" -ldflags)" ;;
    esac
  done
}

# run_build NAME ARGS...: run the script in the clone; keep dist/ as NAME
# and its output as NAME.out; print its exit status.
run_build() {
  local name=$1 status=0
  shift
  rm -rf "$clone/dist"
  (cd "$clone" && deploy/build-engine.sh "$@") >"$work/$name.out" 2>&1 || status=$?
  if test -d "$clone/dist"; then cp -R "$clone/dist" "$work/$name"; fi
  echo "$status"
}

expect "the default build succeeds" 0 "$(run_build default)"
check_build "$work/default" amd64 62
grep -q "$stamp" "$work/default.out" || expect "the default build prints its stamp" "$stamp" "$(cat "$work/default.out")"
grep -q "linux/amd64" "$work/default.out" || expect "the default build names its platform" linux/amd64 "$(cat "$work/default.out")"

expect "an arm64 build succeeds" 0 "$(run_build arm64 --arch arm64)"
check_build "$work/arm64" arm64 183
grep -q "linux/arm64" "$work/arm64.out" || expect "the arm64 build names its platform" linux/arm64 "$(cat "$work/arm64.out")"

# Asking for amd64 is the default build, byte for byte.
expect "an explicit amd64 build succeeds" 0 "$(run_build amd64 --arch amd64)"
for p in $programs; do
  cmp -s "$work/default/$p" "$work/amd64/$p" || expect "$p from --arch amd64 is the default build" same different
done

# --out DIR writes the five there and leaves dist/ alone: the Mac-side arm64
# rehearsal never replaces the build the Lightsail runbook copies.
mkdir -p "$clone/dist"
echo lightsail >"$clone/dist/ti-engine"
status=0
(cd "$clone" && deploy/build-engine.sh --arch arm64 --out "$work/elsewhere") >"$work/out.out" 2>&1 || status=$?
expect "an arm64 build into --out succeeds" 0 "$status"
check_build "$work/elsewhere" arm64 183
expect "a build into --out leaves dist/ as it was" lightsail "$(cat "$clone/dist/ti-engine")"
grep -q "$work/elsewhere" "$work/out.out" || expect "the build names where it wrote" "$work/elsewhere" "$(cat "$work/out.out")"
expect "a missing --out directory is refused" 1 "$(run_build noout --out)"

expect "an unknown architecture is refused" 1 "$(run_build riscv --arch riscv64)"
test ! -e "$work/riscv" || expect "nothing is built for an unknown architecture" absent present
expect "a missing architecture is refused" 1 "$(run_build noarch --arch)"

git -C "$clone" -c user.name=test -c user.email=test@invalid tag -a -m "a tag the services step cannot name" release/v1
expect "a stamp the services step would refuse is refused" 1 "$(run_build slash)"
grep -q "release/v1" "$work/slash.out" || expect "the refusal names the stamp" release/v1 "$(cat "$work/slash.out")"
test ! -e "$work/slash" || expect "nothing is built under an unusable stamp" absent present
git -C "$clone" tag -d release/v1 >/dev/null

# Two builds of one checkout at once, one per architecture, never share a
# file: each engine is built in a staging folder of its own run. The stand-in
# go writes its GOARCH as the "binary" and holds each engine build until the
# test releases it, so both engines are built before either run moves one.
mkdir -p "$work/standin" "$work/gate"
cat >"$work/standin/go" <<'STANDIN'
#!/bin/bash
out= pkg=
while test $# -gt 0; do
  case $1 in -o) out=$2; shift ;; ./cmd/*) pkg=$1 ;; esac
  shift
done
mkdir -p "$(dirname "$out")" && echo "$GOARCH" >"$out"
test "$pkg" = ./cmd/engine || exit 0
test -z "${STANDIN_FAIL:-}" || exit 1
touch "$STANDIN_GATE/built-$GOARCH"
for _ in $(seq 600); do
  test -e "$STANDIN_GATE/release-$GOARCH" && exit 0
  sleep 0.1
done
exit 1
STANDIN
chmod 0755 "$work/standin/go"
wait_for() { # path
  for _ in $(seq 600); do
    test -e "$1" && return 0
    sleep 0.1
  done
  expect "the stand-in build reached ${1##*/}" present absent
}
standin_build() { # goarch
  (cd "$clone" && PATH="$work/standin:$PATH" STANDIN_GATE="$work/gate" deploy/build-engine.sh --arch "$1" --out "$work/at once $1") >"$work/at-once-$1.out" 2>&1
}
standin_build amd64 & amd64_run=$!
wait_for "$work/gate/built-amd64"
standin_build arm64 & arm64_run=$!
wait_for "$work/gate/built-arm64"
test ! -e "$clone/bin/ti-engine" || expect "no engine is built at the shared bin/ti-engine" absent present
touch "$work/gate/release-amd64"
status=0
wait "$amd64_run" || status=$?
expect "the amd64 build beside an arm64 one succeeds" 0 "$status"
touch "$work/gate/release-arm64"
status=0
wait "$arm64_run" || status=$?
expect "the arm64 build beside an amd64 one succeeds" 0 "$status"
for arch in amd64 arm64; do
  expect "the $arch build holds its own engine" "$arch" "$(cat "$work/at once $arch/ti-engine" 2>/dev/null)"
  expect "the $arch build leaves no staging folder" "" "$(find "$work/at once $arch" -mindepth 1 -type d)"
done

# A failed engine build removes its staging folder and publishes no build.
status=0
(cd "$clone" && PATH="$work/standin:$PATH" STANDIN_FAIL=1 deploy/build-engine.sh --out "$work/failed") >"$work/failed.out" 2>&1 || status=$?
test "$status" -ne 0 || expect "a failed engine build fails the script" non-zero "$status"
expect "a failed build leaves nothing behind" "" "$(find "$work/failed" -mindepth 1)"

touch "$clone/untracked.go"
expect "a dirty tree is refused for arm64" 1 "$(run_build dirty --arch arm64)"
grep -q "dirty" "$work/dirty.out" || expect "the refusal says the tree is dirty" dirty "$(cat "$work/dirty.out")"
test ! -e "$work/dirty" || expect "nothing is built from a dirty tree" absent present

test "$failures" -eq 0 || exit 1
echo "build tests ok"
