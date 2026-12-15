#!/usr/bin/env bash
# The sh -c bodies below are single-quoted on purpose: $TMPDIR, $0 and $1
# must expand in the child that run.sh starts, not in this script.
# shellcheck disable=SC2016
# Tests of run.sh: a command run under a temporary folder of its own, short,
# private to that run, and removed after it whatever its exit status, a
# signalled run included (docs/development.md, "Local checks").
#
# The signalled-run case signals one process only: the wrapper this script
# started, by its exact pid (docs/development.md, "Ending processes"). Every
# other check asks ps whether a process still runs and signals nothing.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
run="$here/run.sh"
# The TMPDIR this script inherited: under make check, the outer run's own
# folder, which this script must never remove.
outer_tmp=${TMPDIR:-}
work=$(mktemp -d)
# The folder and symlink the removal guard's own checks make in /tmp, set
# only once this script has made them and cleared once it has removed them,
# so the EXIT trap removes exactly those paths when a check fails first.
made=
link=
trap 'chmod -R u+w "$work" 2>/dev/null || true; rm -rf "$work"
  if test -n "$link" && test -L "$link"; then rm -f -- "$link"; fi
  if test -n "$made"; then rm -rf -- "$made"; fi' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# Waits up to ten seconds for a file to exist.
wait_for() {
  n=0
  while test ! -s "$1"; do
    n=$((n + 1))
    test "$n" -le 100 || fail "timed out waiting for $1"
    sleep 0.1
  done
}

# True while the process with this pid runs; asks ps, sends no signal.
running() { ps -p "$1" >/dev/null 2>&1; }

# The /tmp/ti.XXXXXX paths that existed before a run.sh run whose folder
# this script may remove, one per line; snapshot_run_dirs records them just
# before that run starts.
existing=
snapshot_run_dirs() {
  local d
  existing=
  for d in /tmp/ti.??????; do
    if test -e "$d" || test -L "$d"; then existing+="$d"$'\n'; fi
  done
}

# True when "$1" is one run.sh folder this script may remove: exactly
# /tmp/ti. and six letters or digits, as mktemp's XXXXXX gives (no slash,
# dot or other character, so no ".." or deeper path), an existing directory
# that is not a symlink, not one that existed before the run started (the
# snapshot above), and neither the TMPDIR this script inherited nor a
# parent of it, compared both as written and with symlinks resolved. A
# run.sh that reused its caller's folder or another run's would otherwise
# have this script remove the outer make check's folder or that run's.
removable_run_dir() {
  local dir=$1 outer real_dir real_outer
  [[ "$dir" =~ ^/tmp/ti\.[A-Za-z0-9]{6}$ ]] || return 1
  test -d "$dir" && test ! -L "$dir" || return 1
  case $'\n'"$existing" in *$'\n'"$dir"$'\n'*) return 1 ;; esac
  outer=$outer_tmp
  while test "${outer%/}" != "$outer"; do outer=${outer%/}; done
  if test -n "$outer"; then
    case "$outer/" in "$dir"/*) return 1 ;; esac
    real_dir=$(cd -P -- "$dir" && pwd) || return 1
    if real_outer=$(cd -P -- "$outer" 2>/dev/null && pwd); then
      case "$real_outer/" in "$real_dir"/*) return 1 ;; esac
    fi
  fi
  return 0
}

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

# Two runs at once never share one: each records its folder and waits for
# the go-ahead, so both folders are compared while both runs are live.
"$run" sh -c 'echo "$TMPDIR" >"$0"; while test ! -e "$0.go"; do sleep 0.1; done' "$work/one" &
one=$!
"$run" sh -c 'echo "$TMPDIR" >"$0"; while test ! -e "$0.go"; do sleep 0.1; done' "$work/two" &
two=$!
wait_for "$work/one"
wait_for "$work/two"
test "$(cat "$work/one")" != "$(cat "$work/two")" || fail "two concurrent runs shared the TMPDIR $(cat "$work/one")"
test -d "$(cat "$work/one")" && test -d "$(cat "$work/two")" || fail "a concurrent run's TMPDIR was gone while it ran"
touch "$work/one.go" "$work/two.go"
wait "$one" || fail "the first concurrent run failed"
wait "$two" || fail "the second concurrent run failed"

# The command's exit status is the wrapper's, and a failed run's folder is
# removed too.
set +e
"$run" sh -c 'echo "$TMPDIR" >"$0"; touch "$TMPDIR/left"; exit 3' "$work/failed"
status=$?
set -e
test "$status" -eq 3 || fail "run.sh exited $status, not the command's 3"
test ! -e "$(cat "$work/failed")" || fail "a failed run's TMPDIR was left behind"

# A folder that cannot be removed does not replace the command's status:
# the wrapper still exits with it and says on stderr what it left. The
# command leaves a file in a read-only subfolder, which rm cannot remove.
# This script then removes that folder, only while removable_run_dir
# accepts it.
for want in 0 3; do
  snapshot_run_dirs
  set +e
  "$run" sh -c 'echo "$TMPDIR" >"$0"; mkdir "$TMPDIR/ro"; touch "$TMPDIR/ro/f"; chmod 555 "$TMPDIR/ro"; exit "$1"' \
    "$work/stuck$want" "$want" 2>"$work/stuck$want.err"
  status=$?
  set -e
  stuck=$(cat "$work/stuck$want")
  removable_run_dir "$stuck" || fail "the run reported a TMPDIR this test may not remove: $stuck"
  chmod -R u+w "$stuck" && rm -rf -- "$stuck"
  test "$status" -eq "$want" || fail "a failed removal turned the command's status $want into $status"
  grep -q "could not remove" "$work/stuck$want.err" || fail "a failed removal printed no warning"
done

# A signal to the wrapper (TERM or HUP, as a supervisor, a timeout or a
# closed session sends it) is passed to the command, which ends first; the
# wrapper then removes the folder and exits with the command's status. The
# command is a sleep this script started through the wrapper (exec keeps
# its pid the one written to the file).
for sig in TERM HUP; do
  "$run" sh -c 'echo "$TMPDIR" >"$0"; echo $$ >"$0.pid"; exec sleep 30' "$work/sig$sig" &
  wrapper=$!
  wait_for "$work/sig$sig.pid"
  child=$(cat "$work/sig$sig.pid")
  test "$wrapper" -gt 1 || fail "refusing to signal pid $wrapper"
  kill -"$sig" "$wrapper"
  set +e
  wait "$wrapper"
  status=$?
  set -e
  if running "$child"; then fail "the command $child kept running after SIG$sig to the wrapper"; fi
  test ! -e "$(cat "$work/sig$sig")" || fail "a SIG$sig run's TMPDIR was left behind"
  test "$status" -gt 128 || fail "a SIG$sig run exited $status, not a signal's status"
done

# run.sh passes on a make's failure (docs/development.md, "Local checks"):
# around a stand-in Makefile, not the real check-run, run.sh exits non-zero
# when the stand-in's Python unittest fails, and when the run's own TMPDIR
# is removed while a test is using it, and make runs no later recipe line
# after the failing one. A stand-in whose unittest passes exits 0, so
# neither failure is the stand-in's own doing. The real check-run's
# prerequisites in the Makefile stop at the first failure by make's
# default stop-on-error alone (no -k, .IGNORE or "-" recipe prefix), which
# this does not run. The inner make is run without the outer make's
# MAKEFLAGS and MAKELEVEL: under make check they carry its options (a -k
# would keep the stand-in going past its failure, a -n would run nothing)
# and make the stand-in a sub-make of it.
standin="$work/standin"
mkdir "$standin"
cat >"$standin/test_standin.py" <<'EOF'
import os
import tempfile
import time
import unittest


class Passes(unittest.TestCase):
    def test_passes(self):
        self.assertEqual(1, 1)


class Fails(unittest.TestCase):
    def test_fails(self):
        self.assertEqual(1, 2)


class UsesTemporaryFolder(unittest.TestCase):
    # Fixes the temporary folder (as any test's first tempfile call does),
    # reports it, waits for the go-ahead, then makes a file in it.
    def test_makes_a_file(self):
        folder = tempfile.gettempdir()
        ready = os.environ["STANDIN_READY"]
        with open(ready + ".part", "w") as out:
            out.write(folder)
        os.rename(ready + ".part", ready)
        for _ in range(100):
            if os.path.exists(os.environ["STANDIN_GO"]):
                break
            time.sleep(0.1)
        else:
            self.fail("no go-ahead")
        with tempfile.NamedTemporaryFile():
            pass
EOF
printf 'passes:\n\tpython3 -m unittest test_standin.Passes\nfails:\n\tpython3 -m unittest test_standin.Fails\n\ttouch reached\nuses-tmp:\n\tpython3 -m unittest test_standin.UsesTemporaryFolder\n' \
  >"$standin/Makefile"
standin_make() { env -u MAKEFLAGS -u MAKELEVEL "$run" make -C "$standin" "$@"; }

standin_make passes >"$work/passes.out" 2>&1 \
  || { cat "$work/passes.out" >&2; fail "run.sh failed a make whose unittest passed"; }

if standin_make fails >"$work/fails.out" 2>&1; then
  cat "$work/fails.out" >&2
  fail "run.sh passed a make whose unittest failed"
fi
grep -q "FAILED" "$work/fails.out" || fail "the failing stand-in's unittest did not fail"
test ! -e "$standin/reached" || fail "make went on past a failing unittest"

# With its folder left in place the temporary-folder stand-in passes.
touch "$work/go-kept"
STANDIN_READY="$work/ready-kept" STANDIN_GO="$work/go-kept" standin_make uses-tmp >"$work/kept.out" 2>&1 \
  || { cat "$work/kept.out" >&2; fail "run.sh failed a make whose unittest's folder was left in place"; }

# The removal guard refuses every path but a run.sh-shaped folder of its
# own: a path that only looks like one, a missing folder, a symlink, and
# a folder that existed before the run, and the inherited TMPDIR or a
# parent of it, as written or through a symlink. The folders checked here
# are made, and removed, by this script.
for bad in '/tmp/ti.a/../x' '/tmp/ti./../..' '/tmp/ti.ab/cde' '/tmp/ti.abc$de' '/tmp/ti.abcdefg' '/tmp/ti.abcde' '/tmp' ''; do
  if removable_run_dir "$bad"; then fail "the removal guard accepted $bad"; fi
done
made=$(mktemp -d /tmp/ti.XXXXXX)
candidate=$(mktemp -u /tmp/ti.XXXXXX)
ln -s "$made" "$candidate"
link=$candidate
saved_outer=$outer_tmp
outer_tmp=
removable_run_dir "$made" || fail "the removal guard refused a fresh run folder $made"
if removable_run_dir "$link"; then fail "the removal guard accepted the symlink $link"; fi
outer_tmp=$made
if removable_run_dir "$made"; then fail "the removal guard accepted the inherited TMPDIR"; fi
outer_tmp=$made/
if removable_run_dir "$made"; then fail "the removal guard accepted the inherited TMPDIR with a trailing slash"; fi
mkdir "$made/inner"
outer_tmp=$made/inner
if removable_run_dir "$made"; then fail "the removal guard accepted a parent of the inherited TMPDIR"; fi
ln -s "$made" "$work/alias"
outer_tmp=$work/alias/inner
if removable_run_dir "$made"; then
  fail "the removal guard accepted a parent of the inherited TMPDIR reached through a symlink"
fi
outer_tmp=
existing="$made"$'\n'
if removable_run_dir "$made"; then fail "the removal guard accepted a folder that existed before the run"; fi
existing=
outer_tmp=$saved_outer
rm -f -- "$link"
link=
rm -rf -- "$made"
made=

# Removed mid-run, it fails, and so does the run. Only the folder this run
# reports is removed, and only while removable_run_dir accepts it.
snapshot_run_dirs
STANDIN_READY="$work/ready-gone" STANDIN_GO="$work/go-gone" standin_make uses-tmp >"$work/gone.out" 2>&1 &
gone=$!
wait_for "$work/ready-gone"
gone_dir=$(cat "$work/ready-gone")
if ! removable_run_dir "$gone_dir"; then
  touch "$work/go-gone"
  wait "$gone" || true
  fail "the run reported a TMPDIR this test may not remove: $gone_dir"
fi
rm -rf -- "$gone_dir"
touch "$work/go-gone"
set +e
wait "$gone"
status=$?
set -e
test "$status" -ne 0 || { cat "$work/gone.out" >&2; fail "run.sh passed a make whose TMPDIR was removed mid-run"; }
grep -q "FileNotFoundError" "$work/gone.out" || { cat "$work/gone.out" >&2; fail "the removed-folder run did not fail on its missing folder"; }

# With no command it refuses and makes no folder: a stand-in mktemp, first
# on the PATH, records any call.
mkdir "$work/bin"
printf '#!/bin/sh\ntouch "%s/mktemp-called"\nexit 1\n' "$work" >"$work/bin/mktemp"
chmod +x "$work/bin/mktemp"
if PATH="$work/bin:$PATH" "$run" 2>"$work/err"; then fail "run.sh with no command succeeded"; fi
grep -q "usage" "$work/err" || fail "run.sh with no command did not print its usage"
test ! -e "$work/mktemp-called" || fail "run.sh with no command made a folder"

# True when the make database on stdin gives TI_MOMENTUM_MEMORY_FULL the
# value 1. GNU Make 3.81 prints a target variable as "# NAME = 1"; Make 4.x
# prints it under its target, as "check-run: export NAME = 1" or
# "check-run: NAME := 1".
sets_memory_full() {
  grep -Eq '^(# |check-run: (export )?)TI_MOMENTUM_MEMORY_FULL :?= 1$'
}

# True when the make database in "$1" sets the variable. A here-string, not
# a pipe: grep -q exits at its first match, and under pipefail the writer's
# SIGPIPE on a large database would fail the pipeline.
db_sets_memory_full() {
  sets_memory_full <<<"$1"
}

# The matcher on synthetic databases of both formats, and refusals.
printf '# TI_MOMENTUM_MEMORY_FULL = 1\n' | sets_memory_full \
  || fail "the matcher refused a Make 3.81 database"
printf 'check-run: export TI_MOMENTUM_MEMORY_FULL = 1\n' | sets_memory_full \
  || fail "the matcher refused a Make 4.x export database"
printf 'check-run: TI_MOMENTUM_MEMORY_FULL := 1\n' | sets_memory_full \
  || fail "the matcher refused a Make 4.x simple-variable database"
if printf 'check-run: export TI_MOMENTUM_MEMORY_FULL = 0\n' | sets_memory_full; then
  fail "the matcher accepted a value of 0"
fi
if printf '# TI_MOMENTUM_MEMORY_FULL = 10\n' | sets_memory_full; then
  fail "the matcher accepted a value of 10"
fi
if printf 'check: export TI_MOMENTUM_MEMORY_FULL = 1\n# OTHER = 1\n' | sets_memory_full; then
  fail "the matcher accepted another target's variable"
fi
if printf '# OTHER = 1\n' | sets_memory_full; then
  fail "the matcher accepted a database without the variable"
fi

# A database larger than the pipe buffer, with the match near the start.
big="check-run: export TI_MOMENTUM_MEMORY_FULL = 1"
filler=$(awk 'BEGIN { for (i = 0; i < 4000; i++) print "# filler line to pad the database well past the pipe buffer" }')
big="$big
$filler"
test "${#big}" -gt 200000 || fail "the synthetic database is not large enough"
db_sets_memory_full "$big" \
  || fail "the matcher refused a database larger than the pipe buffer"

# make check runs the momentum memory-budget test on its two-year fixture,
# as CI does (docs/development.md, "Local checks"): check-run exports
# TI_MOMENTUM_MEMORY_FULL=1 (a target variable in make's database, whose
# format differs between Make versions). Runs no recipe. MAKEFLAGS and
# MAKELEVEL are cleared for the reason given at the stand-in make above:
# the outer make's options must not change what this make reads or prints.
repo=$(cd "$here/../.." && pwd)
db=$(env -u MAKEFLAGS -u MAKELEVEL make -C "$repo" -pn check-run 2>/dev/null) \
  || fail "make could not read the Makefile"
db_sets_memory_full "$db" \
  || fail "check-run does not set TI_MOMENTUM_MEMORY_FULL=1"
grep -Eq '^check-run: export TI_MOMENTUM_MEMORY_FULL = 1$' "$repo/Makefile" \
  || fail "Makefile does not export TI_MOMENTUM_MEMORY_FULL=1 on check-run"

echo "PASS: isolated-tmp"
