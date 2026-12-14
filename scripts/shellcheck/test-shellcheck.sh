#!/bin/sh
# The local shell lint's own test (docs/development.md, "Shell lint"):
# The script fails on a deliberate finding (an unquoted variable, SC2086),
# passes on a clean file, fails with a message naming the pinned version when
# the linter is missing or a different version, and reads the pin from the
# CI workflow.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() {
  echo "test-shellcheck: $1" >&2
  [ ! -f "$work/out" ] || cat "$work/out" >&2
  exit 1
}

pin=$(sed -n 's/^ *SHELLCHECK_VERSION: "\([0-9.]*\)"$/\1/p' "$root/.github/workflows/ci.yml")
[ -n "$pin" ] || fail "no SHELLCHECK_VERSION in the CI workflow"

# The fixtures are literal script text, so the single quotes are intended.
# shellcheck disable=SC2016
printf '#!/bin/sh\nx=$(date)\necho $x\n' > "$work/bad.sh"
# shellcheck disable=SC2016
printf '#!/bin/sh\nx=a\necho "$x"\n' > "$work/good.sh"

if "$here/shellcheck.sh" "$work/bad.sh" > "$work/out" 2>&1; then
  fail "an unquoted variable passed the shell lint"
fi
grep -q SC2086 "$work/out" || fail "no SC2086 in the output"

"$here/shellcheck.sh" "$work/good.sh" > "$work/out" 2>&1 || fail "a clean file failed the shell lint"

# A missing shellcheck is a failure naming the pinned version, never a skip.
if TI_SHELLCHECK="$work/absent" "$here/shellcheck.sh" "$work/good.sh" > "$work/out" 2>&1; then
  fail "a missing shellcheck passed"
fi
grep -q "shellcheck $pin" "$work/out" || fail "the missing-shellcheck message does not name $pin"
grep -qi install "$work/out" || fail "the missing-shellcheck message does not say how to install"

# A different version is a failure naming the pinned and the found version.
printf '#!/bin/sh\necho "ShellCheck - shell script analysis tool"\necho "version: 0.0.1"\n' > "$work/fake"
chmod +x "$work/fake"
if TI_SHELLCHECK="$work/fake" "$here/shellcheck.sh" "$work/good.sh" > "$work/out" 2>&1; then
  fail "a different shellcheck version passed"
fi
grep -q "$pin" "$work/out" || fail "the version-mismatch message does not name $pin"
grep -q "0.0.1" "$work/out" || fail "the version-mismatch message does not name the found version"

echo "test-shellcheck: ok"
