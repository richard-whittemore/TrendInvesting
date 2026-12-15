#!/usr/bin/env bash
# Runs a command with TMPDIR set to the one temporary folder of the worktree
# it is started in, /tmp/ti. and eight hex digits (the CRC of the starting
# folder's physical path), and exits with the command's status. The folder
# is emptied when a run starts and left in place when it ends, so a second
# unchanged make check in the same worktree sees the same TMPDIR and go
# test reuses its cached results (go test caches only while the
# environment its tests read, TMPDIR included, is unchanged). Runs in
# different worktrees on one machine get different folders, so they share
# no temporary folder and so no lock file in one: the Flex token lock is an
# flock on a ledger folder's parent, which a test's ledger in a shared
# temporary folder would make the shared folder itself. Two runs at once in
# the same worktree are not supported: the second would empty the first's
# folder (docs/development.md, "Local checks"). The folder stays short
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
dir=$(printf '/tmp/ti.%08x' "$(printf '%s' "$root" | cksum | awk '{print $1}')")

# Empties only the folder derived above, and only while its name is that
# shape, it is a real folder (not a symlink) owned by this user, and it is
# not the TMPDIR this run inherited (a run nested in its own worktree's run
# would empty the outer run's folder). find without -L never follows a
# symlink, and rm -rf removes a symlink itself, never what it points at, so
# nothing outside the folder is touched.
case "$dir" in
  /tmp/ti.[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]) ;;
  *) echo "$0: refusing unexpected folder '$dir'" >&2; exit 1 ;;
esac
if test -L "$dir"; then
  echo "$0: refusing $dir: it is a symlink" >&2
  exit 1
fi
if test -e "$dir" && test ! -d "$dir"; then
  echo "$0: refusing $dir: it is not a folder" >&2
  exit 1
fi
if test -n "${TMPDIR:-}" && test -d "$TMPDIR"; then
  inherited=$(cd -P -- "$TMPDIR" && pwd)
  if test -d "$dir" && test "$inherited" = "$(cd -P -- "$dir" && pwd)"; then
    echo "$0: refusing $dir: a run in this worktree is already using it" >&2
    exit 1
  fi
fi
if test -d "$dir"; then
  if test ! -O "$dir"; then
    echo "$0: refusing $dir: it is not this user's" >&2
    exit 1
  fi
  if ! { find "$dir" -mindepth 1 -type d ! -perm -u+w -exec chmod u+w {} + &&
    find "$dir" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +; }; then
    echo "$0: could not empty $dir" >&2
    exit 1
  fi
else
  mkdir -m 700 "$dir"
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
# between the reap and this line. The exit status survives either way: wait returns the remembered status of an
# already-reaped command.
child=
exit "$status"
