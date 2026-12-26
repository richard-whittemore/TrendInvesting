#!/usr/bin/env bash
# The sh -c bodies below are single-quoted on purpose: $TMPDIR, $0 and $1
# must expand in the child that run.sh starts, not in this script.
# shellcheck disable=SC2016
# Tests of run.sh: a command run under one temporary folder per worktree,
# /tmp/ti. and eight hex digits derived from the folder run.sh is started
# in, short, the same on every run there so go test keeps its cached
# results, different for every other folder, emptied when a run starts and
# left in place when it ends (docs/development.md, "Local checks").
#
# Every run.sh run here is started in a stand-in folder under this
# script's own fresh folder, never in the worktree: there run.sh would
# empty the outer make check's own TMPDIR. This script removes only the
# /tmp/ti. folders derived from those stand-in folders, and their sibling
# lock files, each one only if it did not exist before this script made
# its stand-in.
#
# A check that signals signals one process only: a wrapper this script
# started, by its exact pid (docs/development.md, "Ending processes"). A
# command left running by a killed wrapper is ended by a go-ahead file it
# waits for, which the EXIT trap gives too, never by a signal.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
run="$here/run.sh"
# The TMPDIR this script inherited: under make check, the outer run's own
# folder, which this script must never remove or empty.
outer_tmp=${TMPDIR:-}
work=$(mktemp -d)
# The /tmp/ti. folders derived from this script's stand-in folders, one per
# line, which the EXIT trap removes; and the symlink the removal guard's
# own check makes in /tmp.
made=
link=
# The go-ahead files that commands outliving their wrapper wait for.
goes=()
cleanup_test() {
  local d
  if test "${#goes[@]}" -gt 0; then
    touch "${goes[@]}" 2>/dev/null || true
    sleep 0.5
  fi
  chmod -R u+w "$work" 2>/dev/null || true
  rm -rf "$work"
  if test -n "$link" && test -L "$link"; then rm -f -- "$link"; fi
  while IFS= read -r d; do
    case "$d" in
      /tmp/ti.????????)
        if test -d "$d" && test ! -L "$d"; then
          chmod -R u+w "$d" 2>/dev/null || true
          rm -rf -- "$d"
        fi
        rm -rf -- "$d.lock"
        ;;
    esac
  done <<<"$made"
}
trap cleanup_test EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# The folder run.sh derives for a run started in "$1": /tmp/ti. and the CRC
# of the folder's physical path as eight hex digits. Computed here
# independently of run.sh, so a run.sh that derived it some other way fails.
derived() {
  local real
  real=$(cd -P -- "$1" && pwd)
  printf '/tmp/ti.%08x' "$(printf '%s' "$real" | cksum | awk '{print $1}')"
}

# Makes a fresh stand-in worktree folder "$work/t/$1" and records the /tmp/ti.
# folder derived from it for removal at exit. Fails, touching nothing, when
# that folder already exists: it is then not this script's to empty.
standin_tree() {
  local tree=$work/t/$1 dir
  mkdir -p "$tree"
  dir=$(derived "$tree")
  if test -e "$dir" || test -L "$dir" || test -e "$dir.lock" || test -L "$dir.lock"; then
    fail "$dir or its lock already exists; not this test's to use"
  fi
  made+="$dir"$'\n'
}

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

# The inode number of a file, which a file made anew under its name changes.
inode() { perl -e 'print((lstat shift)[1])' "$1"; }

# Runs run.sh in the stand-in folder "$work/t/$1" with the rest as its
# command.
run_in() {
  local tree=$work/t/$1
  shift
  (cd "$tree" && exec "$run" "$@")
}

# Runs run.sh in the stand-in folder "$work/t/$1" and fails unless it
# refuses: a non-zero status, the command never started, and a reason
# matching "$2" printed.
refused() {
  local ran=$work/$1.refused
  if run_in "$1" sh -c 'touch "$0"' "$ran.ran" 2>"$ran.err"; then fail "$1: a run that must be refused succeeded"; fi
  test ! -e "$ran.ran" || fail "$1: a refused run started its command"
  grep -q -- "$2" "$ran.err" || { cat "$ran.err" >&2; fail "$1: a refused run did not say: $2"; }
}

# Starts run.sh in the stand-in folder "$work/t/$1" with the rest as its
# command and sets wrapper to its pid. Not run_in in the background: that
# would run in a subshell of its own, whose pid $! would be.
start_in() {
  local tree=$work/t/$1
  shift
  (cd "$tree" && exec "$run" "$@") &
  wrapper=$!
}

# Ends the wrapper start_in started, by its exact pid, without letting it
# run any trap: a crash.
crash_wrapper() {
  test "$wrapper" -gt 1 || fail "refusing to signal pid $wrapper"
  kill -KILL "$wrapper"
  wait "$wrapper" 2>/dev/null || true
}

# Waits up to ten seconds until no process holds the lock of "$1": a run
# there starts.
wait_free() {
  local n=0
  until run_in "$1" true 2>"$work/free.err"; do
    n=$((n + 1))
    test "$n" -le 100 || { cat "$work/free.err" >&2; fail "$1: runs are still refused with no run live"; }
    sleep 0.1
  done
}

# True when "$1" is one run.sh folder this script may remove: exactly
# /tmp/ti. and eight hex digits (no slash, dot or other character, so no
# ".." or deeper path), an existing directory that is not a symlink, one
# derived from a stand-in folder of this script's (the list made above),
# and neither the TMPDIR this script inherited nor a parent of it, compared
# both as written and with symlinks resolved.
removable_run_dir() {
  local dir=$1 outer real_dir real_outer
  [[ "$dir" =~ ^/tmp/ti\.[0-9a-f]{8}$ ]] || return 1
  test -d "$dir" && test ! -L "$dir" || return 1
  case $'\n'"$made" in *$'\n'"$dir"$'\n'*) ;; *) return 1 ;; esac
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

# The command sees the folder derived from where it was started: an
# existing folder under /tmp, not the caller's, short enough for a Unix
# socket path inside it (cmd/triage makes one there; 104 bytes on macOS).
standin_tree a
TMPDIR="$work" run_in a sh -c 'echo "$TMPDIR" >"$0"; test -d "$TMPDIR" && echo yes >"$0.dir"; touch "$TMPDIR/kept"' "$work/seen" \
  || fail "run.sh failed a command that passed"
seen=$(cat "$work/seen")
test "$(cat "$work/seen.dir")" = yes || fail "the command's TMPDIR $seen was not a folder"
test "$seen" = "$(derived "$work/t/a")" || fail "the command's TMPDIR $seen is not $(derived "$work/t/a"), the folder derived from its worktree"
test "$seen" != "$work" || fail "the command kept the caller's TMPDIR"
test "${#seen}" -le 20 || fail "the command's TMPDIR $seen is longer than 20 bytes"

# It is left in place once the command ends, emptied. Its lock file is left
# too, the same file for the next run: removing it would let two runs lock
# two different files of one name.
test -d "$seen" || fail "the command's TMPDIR $seen was removed at the end of the run"
test ! -e "$seen/kept" || fail "the command's file in $seen was left behind at the end of the run"
test -f "$seen.lock" || fail "the run's lock file $seen.lock was not left in place"
lock_inode=$(inode "$seen.lock")

# A second run in the same worktree gets the same folder, emptied first:
# a crashed run's file, a hidden file, a read-only subfolder, a nested
# subfolder with no permissions at all and a symlink out of the folder are
# gone, and what the symlink pointed at is untouched.
mkdir "$work/outside"
touch "$work/outside/precious"
mkdir "$seen/ro"
touch "$seen/ro/f" "$seen/.hidden"
chmod 555 "$seen/ro"
mkdir -p "$seen/deep/none/inner"
touch "$seen/deep/none/inner/f"
chmod 000 "$seen/deep/none"
ln -s "$work/outside" "$seen/link"
run_in a sh -c 'echo "$TMPDIR" >"$0"; ls -A "$TMPDIR" >"$0.ls"' "$work/again" \
  || fail "run.sh failed a second run in the same worktree"
test "$(cat "$work/again")" = "$seen" || fail "a second run in the same worktree got $(cat "$work/again"), not $seen"
test ! -s "$work/again.ls" || fail "the folder was not emptied at the start of a run: $(tr '\n' ' ' <"$work/again.ls")"
test -e "$work/outside/precious" || fail "emptying the folder followed a symlink out of it"
test "$(inode "$seen.lock")" = "$lock_inode" || fail "a second run replaced the lock file"

# Two different worktrees get two different folders, also when they run at
# once: each records its folder and waits for the go-ahead, so both are
# compared while both runs are live.
standin_tree one
standin_tree two
run_in one sh -c 'echo "$TMPDIR" >"$0"; while test ! -e "$0.go"; do sleep 0.1; done' "$work/one.seen" &
one=$!
run_in two sh -c 'echo "$TMPDIR" >"$0"; while test ! -e "$0.go"; do sleep 0.1; done' "$work/two.seen" &
two=$!
wait_for "$work/one.seen"
wait_for "$work/two.seen"
test "$(cat "$work/one.seen")" != "$(cat "$work/two.seen")" || fail "two worktrees shared the TMPDIR $(cat "$work/one.seen")"
test "$(cat "$work/one.seen")" = "$(derived "$work/t/one")" || fail "the first worktree's TMPDIR is not its derived folder"
test "$(cat "$work/two.seen")" = "$(derived "$work/t/two")" || fail "the second worktree's TMPDIR is not its derived folder"
test -d "$(cat "$work/one.seen")" && test -d "$(cat "$work/two.seen")" || fail "a concurrent run's TMPDIR was gone while it ran"
touch "$work/one.seen.go" "$work/two.seen.go"
wait "$one" || fail "the first concurrent run failed"
wait "$two" || fail "the second concurrent run failed"

# The same worktree reached through a symlink gets the same folder: the
# folder is derived from the physical path.
ln -s "$work/t/a" "$work/t/a-alias"
run_in a-alias sh -c 'echo "$TMPDIR" >"$0"' "$work/alias-seen" || fail "run.sh failed through a symlinked worktree"
test "$(cat "$work/alias-seen")" = "$seen" || fail "a symlinked path to the worktree got $(cat "$work/alias-seen"), not $seen"

# A run nested in another run in the same worktree refuses to start: it
# would empty the outer run's folder under it. The command never runs.
set +e
TMPDIR="$seen" run_in a sh -c 'touch "$0"' "$work/nested-ran" 2>"$work/nested.err"
status=$?
set -e
test "$status" -ne 0 || fail "a run nested in its own worktree's run succeeded"
test ! -e "$work/nested-ran" || fail "a run nested in its own worktree's run started its command"
grep -q "already" "$work/nested.err" || fail "a refused nested run printed no reason"
# So does one whose inherited TMPDIR is a folder below it.
mkdir "$seen/sub"
set +e
TMPDIR="$seen/sub" run_in a sh -c 'touch "$0"' "$work/below-ran" 2>"$work/below.err"
status=$?
set -e
rmdir "$seen/sub"
test "$status" -ne 0 || fail "a run whose inherited TMPDIR is below its own folder succeeded"
test ! -e "$work/below-ran" || fail "a run whose inherited TMPDIR is below its own folder started its command"

# A second run in the same worktree while the first is live refuses to
# start and leaves the live run's folder alone; once the first has ended,
# the next run starts.
standin_tree busy
goes+=("$work/busy.go")
run_in busy sh -c 'echo "$TMPDIR" >"$0"; touch "$TMPDIR/live"; while test ! -e "$0.go"; do sleep 0.1; done; test -e "$TMPDIR/live"' "$work/busy" &
busy=$!
wait_for "$work/busy"
# The refusal names the program that shows which process holds the lock.
refused busy "in use.*lsof $(derived "$work/t/busy").lock"
touch "$work/busy.go"
wait "$busy" || fail "a live run's folder was emptied by a second run in its worktree"
run_in busy true || fail "a run after the live one ended was refused"

# The command holds the lock itself: after its wrapper is killed, a run is
# refused and the folder left alone until the command has ended too, and
# then nothing is left to clear by hand.
standin_tree orphan
goes+=("$work/orphan.go")
start_in orphan sh -c 'touch "$TMPDIR/live"; echo "$TMPDIR" >"$0"; while test ! -e "$0.go"; do sleep 0.1; done' "$work/orphan"
wait_for "$work/orphan"
crash_wrapper
refused orphan "in use"
test -e "$(cat "$work/orphan")/live" || fail "an orphaned command's folder was emptied under it"
touch "$work/orphan.go"
wait_free orphan

# So does a process the command left running, here below a make: the
# wrapper's exit and the next run both leave the folder to it.
standin_tree left
goes+=("$work/left.go")
printf 'left:\n\t@touch "$$TMPDIR/live"; (while test ! -e "$(GO)"; do sleep 0.1; done) >/dev/null 2>&1 &\n' >"$work/t/left/Makefile"
(cd "$work/t/left" && exec env -u MAKEFLAGS -u MAKELEVEL "$run" make GO="$work/left.go") 2>"$work/left.err" \
  || { cat "$work/left.err" >&2; fail "a make that left a process running failed"; }
test -e "$(derived "$work/t/left")/live" || fail "the folder was emptied under a process the command left running"
grep -q "not emptied" "$work/left.err" || fail "a run that left its folder unemptied did not say so"
refused left "in use"
touch "$work/left.go"
wait_free left
test ! -e "$(derived "$work/t/left")/live" || fail "the next run did not empty the folder"

# A wrapper killed just after it took the lock, before it did anything
# else, leaves nothing that blocks the next run. The stand-in perl pauses
# after the real one when it was given the lock's name.
standin_tree early
goes+=("$work/early.go")
mkdir "$work/pausebin"
cat >"$work/pausebin/perl" <<EOF
#!/bin/sh
"$(command -v perl)" "\$@"
status=\$?
case "\$*" in
  *.lock*) echo paused >"$work/early"; while test ! -e "$work/early.go"; do sleep 0.1; done ;;
esac
exit "\$status"
EOF
chmod +x "$work/pausebin/perl"
PATH="$work/pausebin:$PATH" start_in early true
wait_for "$work/early"
crash_wrapper
touch "$work/early.go"
wait_free early

# Runs started close together after a crash never overlap. The stand-in rm
# is slow, so a lock that was taken over by removing it would be removed
# again under the run that had just taken it.
standin_tree race
goes+=("$work/race-crash.go")
start_in race sh -c 'echo "$TMPDIR" >"$0"; while test ! -e "$0.go"; do sleep 0.1; done; echo ended >"$0.end"' "$work/race-crash"
wait_for "$work/race-crash"
crash_wrapper
touch "$work/race-crash.go"
wait_for "$work/race-crash.end"
sleep 0.5
mkdir "$work/slowbin"
printf '#!/bin/sh\nsleep 0.5\nexec "%s" "$@"\n' "$(command -v rm)" >"$work/slowbin/rm"
chmod +x "$work/slowbin/rm"
racers=()
for _ in 1 2 3; do
  PATH="$work/slowbin:$PATH" start_in race sh -c 'mkdir "$0.in" 2>/dev/null || { touch "$0.overlap"; exit 1; }; sleep 1.5; rmdir "$0.in"' "$work/race" 2>/dev/null
  racers+=("$wrapper")
  sleep 0.2
done
won=0
for racer in "${racers[@]}"; do
  if wait "$racer"; then won=$((won + 1)); fi
done
test ! -e "$work/race.overlap" || fail "two runs in one worktree ran at once after a crash"
test "$won" -ge 1 || fail "no run started after a crash"

# What the lock file holds decides nothing: one naming a live pid, as any
# reused pid would be, does not block a run.
standin_tree pid
echo "$$" >"$(derived "$work/t/pid").lock"
run_in pid true || fail "a lock file no process holds blocked a run"

# A lock that is not a regular file is refused and left as it was: a
# folder, a symlink to a file, and a symlink to nothing, whose target is
# not made.
standin_tree lockdir
mkdir "$(derived "$work/t/lockdir").lock"
refused lockdir "not a regular file"
test -d "$(derived "$work/t/lockdir").lock" || fail "a refused lock folder was removed"
for target in precious missing; do
  standin_tree "lock-$target"
  ln -s "$work/outside/$target" "$(derived "$work/t/lock-$target").lock"
  refused "lock-$target" "not a regular file"
  test -L "$(derived "$work/t/lock-$target").lock" || fail "a refused lock symlink was removed"
done
test ! -e "$work/outside/missing" || fail "the lock was made through a symlink"

# A lock that cannot be decided is refused: the program that takes it
# fails, or the file was replaced between its opening and its locking.
standin_tree undecided
mkdir "$work/noperl" "$work/swapperl"
printf '#!/bin/sh\nexit 1\n' >"$work/noperl/perl"
swapped=$(derived "$work/t/undecided").lock
printf '#!/bin/sh\nrm -f -- "%s"\n: >"%s"\nexec "%s" "$@"\n' "$swapped" "$swapped" "$(command -v perl)" >"$work/swapperl/perl"
chmod +x "$work/noperl/perl" "$work/swapperl/perl"
PATH="$work/noperl:$PATH" refused undecided "cannot lock"
rm -f -- "$work/undecided.refused.err"
PATH="$work/swapperl:$PATH" refused undecided "cannot lock"

# A checksum that is not all digits is refused, and the command never runs:
# every worktree would otherwise share one folder.
standin_tree sum
mkdir "$work/fakebin"
printf '#!/bin/sh\nexit 0\n' >"$work/fakebin/cksum"
chmod +x "$work/fakebin/cksum"
set +e
(cd "$work/t/sum" && PATH="$work/fakebin:$PATH" exec "$run" sh -c 'touch "$0"' "$work/sum-ran") 2>"$work/sum.err"
status=$?
set -e
test "$status" -ne 0 || fail "run.sh accepted an empty checksum"
test ! -e "$work/sum-ran" || fail "run.sh started its command with an empty checksum"

# A derived path that is a symlink or not a folder is refused, the command
# never runs, and nothing behind the path is touched.
standin_tree sym
ln -s "$work/outside" "$(derived "$work/t/sym")"
set +e
run_in sym sh -c 'touch "$0"' "$work/sym-ran" 2>"$work/sym.err"
status=$?
set -e
rm -f -- "$(derived "$work/t/sym")"
test "$status" -ne 0 || fail "run.sh used a derived folder that was a symlink"
test ! -e "$work/sym-ran" || fail "run.sh started its command in a symlinked folder"
test -e "$work/outside/precious" || fail "run.sh emptied the target of a symlinked folder"
standin_tree file
touch "$(derived "$work/t/file")"
set +e
run_in file sh -c 'touch "$0"' "$work/file-ran" 2>"$work/file.err"
status=$?
set -e
rm -f -- "$(derived "$work/t/file")"
test "$status" -ne 0 || fail "run.sh used a derived path that was a file"
test ! -e "$work/file-ran" || fail "run.sh started its command when its folder was a file"

# The command's exit status is the wrapper's, and a failed run's folder is
# left in place, emptied, too.
standin_tree failed
set +e
run_in failed sh -c 'echo "$TMPDIR" >"$0"; touch "$TMPDIR/left"; exit 3' "$work/failed"
status=$?
set -e
test "$status" -eq 3 || fail "run.sh exited $status, not the command's 3"
test -d "$(cat "$work/failed")" || fail "a failed run's TMPDIR was not left in place"
test ! -e "$(cat "$work/failed")/left" || fail "a failed run's TMPDIR was not emptied"

# go test reuses its cached result on a second unchanged run in the same
# worktree, for a test that uses t.TempDir (docs/development.md, "Local
# checks"). A tiny module of this script's own, with its own build cache so
# no other run's cache answers for it, tested with the go test flags of the
# Makefile's test recipe: the ones it passes after "--" to the sharded
# runner, which adds a -coverprofile to every go test it starts
# (docs/development.md, "Sharded Go tests"; the profile is written under
# this script's folder), so a flag there that defeats the cache fails this;
# GOFLAGS is cleared so a -count from outside cannot defeat the cache.
# The flags of the sharded test line in the Makefile given, or a failure
# that names what was looked for when it has none.
gotest_flags_of() {
  local flags
  flags=$(sed -n 's/^	.*--profile \$(COVERAGE_PROFILE) -- \(.*\)$/\1 -coverprofile=$(COVERAGE_PROFILE)/p' "$1")
  test -n "$flags" || { echo "FAIL: found no go test flags after -- on the Makefile's sharded test line" >&2; return 1; }
  printf '%s\n' "$flags"
}
: >"$work/empty-makefile"
missing=$(gotest_flags_of "$work/empty-makefile" 2>&1) && fail "a Makefile with no sharded test line gave go test flags"
case "$missing" in
  *"found no go test flags after -- on the Makefile's sharded test line"*) ;;
  *) fail "the missing-line message does not name what was looked for: $missing" ;;
esac
gotest_flags=$(gotest_flags_of "$here/../../Makefile") || exit 1
gotest_flags=${gotest_flags//'$(COVERAGE_PROFILE)'/$work/coverage.out}
case "$gotest_flags" in *'$('*) fail "the Makefile's go test flags hold a make variable: $gotest_flags" ;; esac
if ! command -v go >/dev/null 2>&1; then
  echo "SKIP: go not found; the go test cache check did not run"
else
  standin_tree gomod
  cat >"$work/t/gomod/go.mod" <<'EOF'
module standin

go 1.21
EOF
  cat >"$work/t/gomod/standin_test.go" <<'EOF'
package standin

import "testing"

func TestTempDir(t *testing.T) {
	if t.TempDir() == "" {
		t.Fatal("no temporary folder")
	}
}
EOF
  # The flags are split into words on purpose.
  # shellcheck disable=SC2086
  go_standin() { (cd "$work/t/gomod" && env -u GOFLAGS GOCACHE="$work/gocache" GOTOOLCHAIN=local "$run" go test $gotest_flags ./...); }
  go_standin >"$work/go1.out" 2>&1 || { cat "$work/go1.out" >&2; fail "the go stand-in failed"; }
  go_standin >"$work/go2.out" 2>&1 || { cat "$work/go2.out" >&2; fail "the go stand-in failed on its second run"; }
  grep -q "(cached)" "$work/go2.out" || { cat "$work/go2.out" >&2; fail "go test reran a t.TempDir test on a second unchanged run"; }
fi

# A signal to the wrapper (TERM or HUP, as a supervisor, a timeout or a
# closed session sends it) is passed to the command, which ends first; the
# wrapper then exits with the command's status and leaves the folder in
# place. The command is a sleep this script started through the wrapper
# (exec keeps its pid the one written to the file).
for sig in TERM HUP; do
  standin_tree "sig$sig"
  start_in "sig$sig" sh -c 'echo "$TMPDIR" >"$0"; touch "$TMPDIR/left"; echo $$ >"$0.pid"; exec sleep 30' "$work/sig$sig"
  wait_for "$work/sig$sig.pid"
  child=$(cat "$work/sig$sig.pid")
  test "$wrapper" -gt 1 || fail "refusing to signal pid $wrapper"
  kill -"$sig" "$wrapper"
  set +e
  wait "$wrapper"
  status=$?
  set -e
  if running "$child"; then fail "the command $child kept running after SIG$sig to the wrapper"; fi
  test -d "$(cat "$work/sig$sig")" || fail "a SIG$sig run's TMPDIR was not left in place"
  test ! -e "$(cat "$work/sig$sig")/left" || fail "a SIG$sig run's TMPDIR was not emptied"
  test "$status" -gt 128 || fail "a SIG$sig run exited $status, not a signal's status"
  run_in "sig$sig" true || fail "a run after a SIG$sig run was refused"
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
standin_tree standin
standin="$work/t/standin"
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
standin_make() { (cd "$standin" && exec env -u MAKEFLAGS -u MAKELEVEL "$run" make "$@"); }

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


# The removal guard refuses every path but a run.sh-shaped folder derived
# from one of this script's stand-in folders: a path that only looks like
# one, a missing folder, a symlink, a folder not derived from a stand-in of
# this script's, and the inherited TMPDIR or a parent of it, as written or
# through a symlink. The folders checked here are made, and removed, by
# this script.
for bad in '/tmp/ti.a/../x' '/tmp/ti./../..' '/tmp/ti.ab/cdefgh' '/tmp/ti.abc$defg' '/tmp/ti.abcdefgh' '/tmp/ti.0123456789' '/tmp/ti.0123456' '/tmp/ti.ABCDEF01' '/tmp' ''; do
  if removable_run_dir "$bad"; then fail "the removal guard accepted $bad"; fi
done
standin_tree guard
guard_dir=$(derived "$work/t/guard")
mkdir "$guard_dir"
standin_tree guardlink
candidate=$(derived "$work/t/guardlink")
ln -s "$guard_dir" "$candidate"
link=$candidate
saved_outer=$outer_tmp
outer_tmp=
removable_run_dir "$guard_dir" || fail "the removal guard refused a stand-in's folder $guard_dir"
if removable_run_dir "$link"; then fail "the removal guard accepted the symlink $link"; fi
outer_tmp=$guard_dir
if removable_run_dir "$guard_dir"; then fail "the removal guard accepted the inherited TMPDIR"; fi
outer_tmp=$guard_dir/
if removable_run_dir "$guard_dir"; then fail "the removal guard accepted the inherited TMPDIR with a trailing slash"; fi
mkdir "$guard_dir/inner"
outer_tmp=$guard_dir/inner
if removable_run_dir "$guard_dir"; then fail "the removal guard accepted a parent of the inherited TMPDIR"; fi
ln -s "$guard_dir" "$work/alias"
outer_tmp=$work/alias/inner
if removable_run_dir "$guard_dir"; then
  fail "the removal guard accepted a parent of the inherited TMPDIR reached through a symlink"
fi
outer_tmp=
saved_made=$made
made=
if removable_run_dir "$guard_dir"; then fail "the removal guard accepted a folder not derived from a stand-in"; fi
made=$saved_made
outer_tmp=$saved_outer
rm -f -- "$link"
link=
rm -rf -- "$guard_dir"

# Removed mid-run, it fails, and so does the run. Only the folder this run
# reports is removed, and only while removable_run_dir accepts it.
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

# With no command it refuses and makes no folder.
standin_tree none
if run_in none 2>"$work/err"; then fail "run.sh with no command succeeded"; fi
grep -q "usage" "$work/err" || fail "run.sh with no command did not print its usage"
test ! -e "$(derived "$work/t/none")" || fail "run.sh with no command made a folder"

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
grep -Eq '^marketdata-full-test: export TI_MOMENTUM_MEMORY_FULL = 1$' "$repo/Makefile" \
  || fail "Makefile does not export TI_MOMENTUM_MEMORY_FULL=1 on marketdata-full-test"

echo "PASS: isolated-tmp"
