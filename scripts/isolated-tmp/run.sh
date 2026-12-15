#!/usr/bin/env bash
# Runs a command with TMPDIR set to the one temporary folder of the worktree
# it is started in, /tmp/ti. and eight hex digits (the CRC of the starting
# folder's physical path), and exits with the command's status. The folder
# is emptied when a run starts and again when it ends, and the empty folder
# is left in place, so a second unchanged make check in the same worktree
# sees the same TMPDIR and go test reuses its cached results (go test
# caches only while the environment its tests read, TMPDIR included, is
# unchanged). Runs in different worktrees on one machine get different
# folders, so they share no temporary folder and so no lock file in one:
# the Flex token lock is an flock on a ledger folder's parent, which a
# test's ledger in a shared temporary folder would make the shared folder
# itself. A second run in the same worktree while one is live is refused:
# the folder's lock, the sibling folder /tmp/ti.<digits>.lock holding the
# wrapper's pid, is taken before the folder is emptied and released on exit
# (docs/development.md, "Local checks"). The folder stays short
# because a Unix socket's path is bounded (104 bytes on macOS) and
# cmd/triage's session socket is made inside it.
#
# A TERM, HUP or INT sent to the wrapper is passed on to the command. The
# signal reaches the command's own pid and nothing else: what the command
# does with its own children is up to the command. The wrapper signals one
# process only, the command it started, by that exact pid
# (docs/development.md, "Ending processes"). A signal that arrives before
# the command has started is held and passed on as soon as it has.
set -euo pipefail

if test "$#" -eq 0; then
  echo "usage: $0 command [argument...]" >&2
  exit 2
fi

root=$(pwd -P)
# The checksum is computed on its own, so a failed or empty one is refused
# rather than giving every worktree the same folder.
sum=$(printf '%s' "$root" | cksum | awk '{print $1}') || sum=
case "$sum" in
  '' | *[!0-9]*) echo "$0: refusing: no checksum for $root" >&2; exit 1 ;;
esac
dir=$(printf '/tmp/ti.%08x' "$sum")
lock=$dir.lock

# Uses only the folder derived above and its lock, and only while the name
# is that shape and each is a real folder (not a symlink) owned by this
# user, decided in one find without -L, which never follows a symlink: a
# real folder of this user's in sticky /tmp cannot be swapped by another
# user afterwards. A missing one is made first, then checked the same way.
# rm -rf removes a symlink itself, never what it points at, so nothing
# outside the folder is touched.
case "$dir" in
  /tmp/ti.[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]) ;;
  *) echo "$0: refusing unexpected folder '$dir'" >&2; exit 1 ;;
esac
uid=$(id -u)
owned() {
  test -n "$(find "$1" -maxdepth 0 -type d -user "$uid" 2>/dev/null)"
}
mkdir -m 700 "$dir" 2>/dev/null || true
if ! owned "$dir"; then
  echo "$0: refusing $dir: it is not a real folder of this user's" >&2
  exit 1
fi

# A run nested in its own worktree's run, whose inherited TMPDIR is the
# folder or a folder below it, would empty the outer run's folder.
real=$(cd -P -- "$dir" && pwd)
if test -n "${TMPDIR:-}" && test -d "$TMPDIR"; then
  inherited=$(cd -P -- "$TMPDIR" && pwd)
  case "$inherited/" in
    "$real"/*)
      echo "$0: refusing $dir: a run in this worktree is already using it" >&2
      exit 1
      ;;
  esac
fi

# Takes the lock: an atomic mkdir, then the wrapper's pid in it. A lock
# whose pid is alive (kill -0 to that one pid, which signals nothing) or
# not yet written is refused; one whose pid no longer runs was left by a
# run that died and is taken over.
in_use() {
  echo "$0: refusing $dir: it is in use by another run in this worktree ($1)" >&2
  exit 1
}
locked=
if ! mkdir -m 700 "$lock" 2>/dev/null; then
  owned "$lock" || in_use "$lock is not a real folder of this user's"
  old=$(cat "$lock/pid" 2>/dev/null || true)
  case "$old" in
    '' | *[!0-9]*) in_use "$lock holds no pid; remove it if no run is live" ;;
  esac
  if test "$old" -gt 1 && kill -0 "$old" 2>/dev/null; then in_use "pid $old"; fi
  rm -rf -- "$lock"
  mkdir -m 700 "$lock" 2>/dev/null || in_use "$lock was taken meanwhile"
fi
locked=1
echo "$$" >"$lock/pid"

# Empties the folder. A leftover subfolder may lack any of the owner's
# read, write and search permissions, and find cannot descend into one
# before its chmod has run, so they are granted again until none lacks
# them; the count bounds the loop.
empty() {
  local n=0
  while test -n "$(find "$dir" -mindepth 1 -type d ! -perm -u+rwx -print 2>/dev/null | head -n 1)"; do
    n=$((n + 1))
    test "$n" -le 100 || return 1
    find "$dir" -mindepth 1 -type d ! -perm -u+rwx -exec chmod u+rwx {} + 2>/dev/null || true
  done
  find "$dir" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
}
# On exit the folder is emptied (and left in place) and the lock released,
# only by the run that holds it. Called by the EXIT trap below.
# shellcheck disable=SC2329
release() {
  if test -n "$locked"; then
    if owned "$dir"; then empty || echo "$0: could not empty $dir" >&2; fi
    rm -rf -- "$lock"
  fi
}
trap release EXIT
if ! empty; then
  echo "$0: could not empty $dir" >&2
  exit 1
fi

child=
signalled=
pending=
# Passes a signal to the command started below, never to any other pid. A
# command started in the background by a non-interactive shell ignores INT,
# so an INT is passed on as TERM. A signal that arrives before the command's
# pid is known is held in pending and passed on once it is; one that
# arrives after child has been emptied again, once the command has been
# reaped, signals nothing. A signal trapped in the few steps between the
# reap and that clearing can still reach the reaped pid; the window is
# narrowed, not closed.
forward() {
  signalled=1
  case "$child" in
    '') pending=$1; return 0 ;;
    *[!0-9]*) return 0 ;;
  esac
  test "$child" -gt 1 || return 0
  kill -"$1" "$child" 2>/dev/null || true
}
trap 'forward TERM' TERM
trap 'forward HUP' HUP
trap 'forward TERM' INT

# The explicit <&0 keeps the caller's stdin, which a background command
# would otherwise read from /dev/null.
TMPDIR="$dir" "$@" <&0 &
child=$!
if test -n "$pending"; then forward "$pending"; fi

# A trapped signal ends wait early, before the command has ended; wait
# again until a wait returns that no signal interrupted, whose status is
# the command's.
while :; do
  signalled=
  set +e
  wait "$child"
  status=$?
  set -e
  test -n "$signalled" || break
done
# The command has been reaped, so its pid may be reused: clearing child
# narrows the window in which a signal could reach it to the few steps
# between the reap and this line. The exit status survives either way:
# wait returns the remembered status of an already-reaped command.
child=
exit "$status"
