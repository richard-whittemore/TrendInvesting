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
# install command: a lint that silently skips is not a gate.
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
  echo "Install it: brew install shellcheck, or download v$pin from https://github.com/koalaman/shellcheck/releases (CI installs the same version)." >&2
  exit 1
fi

found=$("$bin" --version | sed -n 's/^version: //p')
if [ "$found" != "$pin" ]; then
  echo "shellcheck.sh: shellcheck $pin is required (the version CI pins); found ${found:-unknown}." >&2
  echo "Install it: brew upgrade shellcheck, or download v$pin from https://github.com/koalaman/shellcheck/releases." >&2
  exit 1
fi

if [ "$#" -gt 0 ]; then
  exec "$bin" "$@"
fi
cd "$root"
git ls-files -z '*.sh' | xargs -0 "$bin"
