#!/usr/bin/env bash
# Runs a command with TMPDIR set to a new folder of its own, /tmp/ti.XXXXXX,
# and removes that folder when the command ends, whatever its exit status;
# the wrapper exits with the command's status. make check runs under it, so
# concurrent runs on one machine (one per worktree) share no temporary
# folder and so no lock file in one: the Flex token lock is an flock on a
# ledger folder's parent, which a test's ledger in the shared temporary
# folder would make the shared folder itself (docs/development.md, "Local
# checks"). The folder stays short because a Unix socket's path is bounded
# (104 bytes on macOS) and cmd/triage's session socket is made inside it.
#
# A TERM, HUP or INT sent to the wrapper is passed on to the command, and
# the folder is removed only once the command has ended, so a signalled run
# leaves no command running in a removed folder. The wrapper signals one
# process only, the command it started, by that exact pid
# (docs/development.md, "Ending processes"). A KILL to the wrapper cannot be
# caught, so it leaves the folder behind.
set -euo pipefail

if test "$#" -eq 0; then
  echo "usage: $0 command [argument...]" >&2
  exit 2
fi

dir=$(mktemp -d /tmp/ti.XXXXXX)
# Removes only the folder made above, and only while its name is still the
# shape mktemp gave it. A removal that fails is reported and never replaces
# the command's exit status.
cleanup() {
  case "$dir" in
    /tmp/ti.??????) rm -rf -- "$dir" || echo "$0: could not remove $dir" >&2 ;;
    *) echo "$0: not removing unexpected folder $dir" >&2 ;;
  esac
}
trap cleanup EXIT

child=
signalled=
# Passes a signal to the command started below, never to any other pid. A
# command started in the background by a non-interactive shell ignores INT,
# so an INT is passed on as TERM.
forward() {
  signalled=1
  case "$child" in
    '' | *[!0-9]*) return 0 ;;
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
exit "$status"
