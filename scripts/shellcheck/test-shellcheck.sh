#!/bin/sh
# The local shell lint's own test (docs/development.md, "Shell lint"). It checks:
# - an unquoted variable (SC2086) fails and a clean file passes;
# - a missing shellcheck fails, naming the pinned version and how to install it;
# - a different version fails, naming the pinned and the found version;
# - the no-argument path (what make shellcheck runs) lints the tracked *.sh
#   files, fails when git fails, and passes on an empty list as CI does;
# - a workflow with no pin fails, never skips;
# - the install advice links the pinned release and never suggests brew;
# - the pin is set once, at workflow level, and the job that runs make check
#   installs the checksum-verified release;
# - the same workflow cancels only a pull request's replaced run, never one on
#   main (docs/development.md, "Local checks").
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

# The no-argument path (what make shellcheck runs) lints the tracked *.sh
# files, fails when git fails, and passes on an empty list like CI's
# --no-run-if-empty.
mkdir "$work/bin"
# The stand-in is literal script text.
# shellcheck disable=SC2016
printf '#!/bin/sh\nif [ "$1" = --version ]; then echo "version: %s"; exit 0; fi\necho "$@" >> "%s/calls"\n' "$pin" "$work" > "$work/pinned"
chmod +x "$work/pinned"
TI_SHELLCHECK="$work/pinned" "$here/shellcheck.sh" > "$work/out" 2>&1 || fail "the no-argument path failed"
grep -q "scripts/shellcheck/shellcheck.sh" "$work/calls" || fail "the no-argument path did not lint the tracked shell files"

printf '#!/bin/sh\nexit 1\n' > "$work/bin/git"
chmod +x "$work/bin/git"
if PATH="$work/bin:$PATH" TI_SHELLCHECK="$work/pinned" "$here/shellcheck.sh" > "$work/out" 2>&1; then
  fail "a failing git passed the shell lint"
fi

printf '#!/bin/sh\nexit 0\n' > "$work/bin/git"
rm -f "$work/calls"
PATH="$work/bin:$PATH" TI_SHELLCHECK="$work/pinned" "$here/shellcheck.sh" > "$work/out" 2>&1 || fail "an empty file list failed"
[ ! -f "$work/calls" ] || fail "an empty file list still ran shellcheck"

# A workflow with no pin is a failure, never a skip.
mkdir -p "$work/tree/scripts/shellcheck" "$work/tree/.github/workflows"
cp "$here/shellcheck.sh" "$work/tree/scripts/shellcheck/"
printf 'name: ci\n' > "$work/tree/.github/workflows/ci.yml"
if "$work/tree/scripts/shellcheck/shellcheck.sh" "$work/good.sh" > "$work/out" 2>&1; then
  fail "a missing pin passed"
fi
grep -q SHELLCHECK_VERSION "$work/out" || fail "the missing-pin message does not name SHELLCHECK_VERSION"

# The install advice points at the pinned release, never a brew upgrade.
rm -f "$work/out"
if TI_SHELLCHECK="$work/absent" "$here/shellcheck.sh" "$work/good.sh" > "$work/out" 2>&1; then :; fi
grep -q "releases/tag/v$pin" "$work/out" || fail "the install advice does not link the pinned release"
if grep -q "brew install shellcheck\|brew upgrade shellcheck" "$work/out"; then
  fail "the install advice suggests an unpinned brew install"
fi

# One pin for every job: SHELLCHECK_VERSION and SHELLCHECK_SHA256 are set once,
# in the workflow-level env, and the job that runs make check (which runs this
# lint) installs the verified release before it.
ci="$root/.github/workflows/ci.yml"
[ "$(grep -c '^ *SHELLCHECK_VERSION:' "$ci")" -eq 1 ] || fail "SHELLCHECK_VERSION is not set exactly once"
grep -q '^  SHELLCHECK_VERSION:' "$ci" || fail "SHELLCHECK_VERSION is not in the workflow-level env"
grep -q '^  SHELLCHECK_SHA256:' "$ci" || fail "SHELLCHECK_SHA256 is not in the workflow-level env"
job=$(awk '/^  [a-z0-9-]+:$/ { in_job = ($0 == "  go-amd64:") } in_job' "$ci")
printf '%s\n' "$job" | grep -q 'make check' || fail "the go-amd64 job no longer runs make check"
printf '%s\n' "$job" | grep -q 'sha256sum -c' || fail "the go-amd64 job does not verify a checksum before make check"
printf '%s\n' "$job" | grep -q 'SHELLCHECK_SHA256' || fail "the go-amd64 job does not install the pinned shellcheck"

# A push to a pull request cancels the unfinished run of the head it replaced.
# Nothing else cancels a run: a reopened pull request keeps its head's run, and
# a run on main is never cancelled and never waits for another
# (docs/development.md, "Local checks").
concurrency=$(awk '/^[a-z]+:/ { in_block = ($0 == "concurrency:") } in_block' "$ci")
# The expressions are literal workflow text.
# shellcheck disable=SC2016
printf '%s\n' "$concurrency" | grep -qxF '  group: ci-${{ github.event.pull_request.number || github.run_id }}' \
  || fail "ci.yml does not give each pull request one concurrency group, and each run on main its own"
# shellcheck disable=SC2016
printf '%s\n' "$concurrency" | grep -qxF "  cancel-in-progress: \${{ github.event.action == 'synchronize' }}" \
  || fail "ci.yml does not cancel a pull request's replaced run, or may cancel a current head's or main's"
# A job's own group could cancel a run on main past the block above.
[ "$(grep -vE '^ *#' "$ci" | grep -cE 'concurrency["'\'']?:')" -eq 1 ] || fail "ci.yml sets concurrency in more than one place"

echo "test-shellcheck: ok"
