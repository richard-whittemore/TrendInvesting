#!/usr/bin/env bash
# Tests of make fmt-check (docs/development.md, "Local checks"): it passes on
# formatted files and fails, naming the file, on an unformatted one and on one
# gofmt cannot parse, with or without a space in the path; and make fmt
# formats a file with a space in its path. Each case runs in a fresh folder.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

good=$'package p\n\nfunc F() {}\n'
bad=$'package p\n\nfunc   F( ) {}\n'
broken=$'package p\n\nfunc F( {\n'

fail() {
  echo "test-fmt-check: $1" >&2
  [ ! -f "$work/out" ] || cat "$work/out" >&2
  exit 1
}

# run <name> <expected: pass|fail> <must-name-or-empty> <relative-path> <content>
run() {
  local name=$1 expect=$2 named=$3 path=$4 content=$5 dir rc=0
  dir=$work/$name
  mkdir -p "$dir/$(dirname "$path")"
  printf '%s' "$content" >"$dir/$path"
  "$here/gofmt.sh" check "$dir" >"$work/out" 2>&1 || rc=$?
  if [ "$expect" = pass ] && [ "$rc" -ne 0 ]; then fail "$name: expected a pass"; fi
  if [ "$expect" = fail ] && [ "$rc" -eq 0 ]; then fail "$name: expected a failure"; fi
  if [ -n "$named" ] && ! grep -qF -- "$named" "$work/out"; then fail "$name: output does not name $named"; fi
}

run formatted pass "" a.go "$good"
run unformatted fail ./a.go a.go "$bad"
run unparsable fail ./a.go a.go "$broken"
run space-formatted pass "" "dir with space/a b.go" "$good"
run space-unformatted fail "./dir with space/a b.go" "dir with space/a b.go" "$bad"
run space-unparsable fail "./dir with space/a b.go" "dir with space/a b.go" "$broken"
run vendor-ignored pass "" vendor/x/a.go "$bad"

# No Go files at all passes and does not wait on stdin.
mkdir "$work/empty"
"$here/gofmt.sh" check "$work/empty" </dev/null >"$work/out" 2>&1 || fail "empty folder: expected a pass"

# make fmt-check and make fmt run this script, over the repository.
grep -q 'scripts/fmt-check/gofmt.sh check' "$root/Makefile" || fail "make fmt-check does not run gofmt.sh check"
grep -q 'scripts/fmt-check/gofmt.sh write' "$root/Makefile" || fail "make fmt does not run gofmt.sh write"

# make fmt formats a file with a space in its path.
mkdir -p "$work/w/a dir"
printf '%s' "$bad" >"$work/w/a dir/a b.go"
"$here/gofmt.sh" write "$work/w" >"$work/out" 2>&1 || fail "write: failed"
[ "$(cat "$work/w/a dir/a b.go")" = "${good%$'\n'}" ] || fail "write: file not formatted"

# make fmt fails on a file gofmt cannot parse.
mkdir "$work/wb"
printf '%s' "$broken" >"$work/wb/a.go"
if "$here/gofmt.sh" write "$work/wb" >"$work/out" 2>&1; then fail "write: expected a failure on an unparsable file"; fi

# make fmt fails when gofmt is not on the PATH (a folder of links to the tools the script uses).
mkdir "$work/nobin"
for tool in bash env find xargs mktemp rm cat dirname; do
  ln -s "$(command -v "$tool")" "$work/nobin/$tool"
done
if PATH="$work/nobin" "$here/gofmt.sh" write "$work/w" >"$work/out" 2>&1; then fail "write: expected a failure without gofmt"; fi
echo "test-fmt-check: ok"
