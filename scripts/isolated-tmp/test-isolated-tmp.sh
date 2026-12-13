#!/usr/bin/env bash
# Tests of run.sh: a command run under a temporary folder of its own, short,
# private to that run, and removed after it whatever its exit status
# (docs/development.md, "Local checks").
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
run="$here/run.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# The command sees a TMPDIR of its own: an existing folder under /tmp, not
# the caller's, short enough for a Unix socket path inside it.
TMPDIR="$work" "$run" sh -c 'echo "$TMPDIR" >"$0"; test -d "$TMPDIR" && echo yes >"$0.dir"' "$work/seen" \
  || fail "run.sh failed a command that passed"
seen=$(cat "$work/seen")
test "$(cat "$work/seen.dir")" = yes || fail "the command's TMPDIR $seen was not a folder"
case "$seen" in /tmp/ti.*) ;; *) fail "the command's TMPDIR $seen is not under /tmp/ti." ;; esac
test "$seen" != "$work" || fail "the command kept the caller's TMPDIR"
test "${#seen}" -le 20 || fail "the command's TMPDIR $seen is longer than 20 bytes"

# It is removed once the command ends.
test ! -e "$seen" || fail "the command's TMPDIR $seen was left behind"

# Two runs never share one.
"$run" sh -c 'echo "$TMPDIR" >"$0"' "$work/second"
test "$(cat "$work/second")" != "$seen" || fail "two runs shared the TMPDIR $seen"

# The command's exit status is the wrapper's, and a failed run's folder is
# removed too.
set +e
"$run" sh -c 'echo "$TMPDIR" >"$0"; touch "$TMPDIR/left"; exit 3' "$work/failed"
status=$?
set -e
test "$status" -eq 3 || fail "run.sh exited $status, not the command's 3"
test ! -e "$(cat "$work/failed")" || fail "a failed run's TMPDIR was left behind"

# With no command it refuses, creating nothing.
if "$run" 2>"$work/err"; then fail "run.sh with no command succeeded"; fi
grep -q "usage" "$work/err" || fail "run.sh with no command did not print its usage"

echo "PASS: isolated-tmp"
