#!/bin/sh
# Runs shellcheck the way CI's workflow-and-shell-lint job does
# (.github/workflows/ci.yml): the pinned version, no extra options, over every
# tracked *.sh file. The pin is read from that workflow's SHELLCHECK_VERSION,
# the one place it is set (docs/development.md, "Shell lint").
#
#   scripts/shellcheck/shellcheck.sh            every tracked *.sh file
#   scripts/shellcheck/shellcheck.sh a.sh b.sh  just those files
#
# A missing shellcheck, or a version other than the pin, fails with the
# pinned-release install advice: a lint that silently skips is not a gate.
# TI_SHELLCHECK names the binary to use (the script's own test sets it).
set -eu

root=$(cd "$(dirname "$0")/../.." && pwd)
bin=${TI_SHELLCHECK:-shellcheck}

pin=$(sed -n 's/^ *SHELLCHECK_VERSION: "\([0-9.][0-9.]*\)"$/\1/p' "$root/.github/workflows/ci.yml")
if [ -z "$pin" ]; then
  echo "shellcheck.sh: no SHELLCHECK_VERSION in .github/workflows/ci.yml" >&2
  exit 1
fi

if ! command -v "$bin" > /dev/null 2>&1; then
  echo "shellcheck.sh: shellcheck $pin is required and was not found." >&2
  echo "Install the pinned version, not the latest: download the release for this platform from https://github.com/koalaman/shellcheck/releases/download/v$pin/, put it on PATH (or point TI_SHELLCHECK at it), and do not brew upgrade past the pin." >&2
  exit 1
fi

found=$("$bin" --version | sed -n 's/^version: //p')
if [ "$found" != "$pin" ]; then
  echo "shellcheck.sh: shellcheck $pin is required (the version CI pins); found ${found:-unknown}." >&2
  echo "Install the pinned version, not the latest: download the release for this platform from https://github.com/koalaman/shellcheck/releases/download/v$pin/, put it on PATH (or point TI_SHELLCHECK at it), and do not brew upgrade past the pin." >&2
  exit 1
fi

if [ "$#" -gt 0 ]; then
  exec "$bin" "$@"
fi
cd "$root"
# The list goes through a file so a git failure fails the lint (a pipe would
# hide it). An empty list has nothing to check and passes, as in CI.
list=$(mktemp)
trap 'rm -f "$list"' EXIT
git ls-files -z '*.sh' > "$list"
[ -s "$list" ] || exit 0
xargs -0 "$bin" < "$list"
