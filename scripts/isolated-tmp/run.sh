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
set -euo pipefail

if test "$#" -eq 0; then
  echo "usage: $0 command [argument...]" >&2
  exit 2
fi

dir=$(mktemp -d /tmp/ti.XXXXXX)
# Removes only the folder made above, and only while its name is still the
# shape mktemp gave it.
cleanup() {
  case "$dir" in
    /tmp/ti.??????) rm -rf -- "$dir" ;;
    *) echo "$0: not removing unexpected folder $dir" >&2 ;;
  esac
}
trap cleanup EXIT

set +e
TMPDIR="$dir" "$@"
status=$?
set -e
exit "$status"
