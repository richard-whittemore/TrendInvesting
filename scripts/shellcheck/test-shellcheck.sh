#!/bin/sh
# The local shell lint's own test (docs/development.md, "Shell lint"). It checks:
# - an unquoted variable (SC2086) fails and a clean file passes;
# - a missing shellcheck fails, naming the pinned version and how to install it;
# - a different version fails, naming the pinned and the found version;
# - the no-argument path (what make shellcheck runs) lints the tracked *.sh
#   files, fails when git fails, and passes on an empty list as CI does;
# - a workflow with no pin fails, never skips;
# - the install advice links the pinned release and never suggests brew;
# - the pin is set once, at workflow level, and the job that runs make
#   check-main-ci installs the checksum-verified release;
# - the same workflow cancels only the jobs of a pull request's replaced head;
#   on main it never cancels a run that has started, only a waiting one that a
#   newer one replaces (docs/development.md, "Local checks").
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
# in the workflow-level env, and the job that runs make check-main-ci (which runs this
# lint) installs the verified release before it.
ci="$root/.github/workflows/ci.yml"
[ "$(grep -c '^ *SHELLCHECK_VERSION:' "$ci")" -eq 1 ] || fail "SHELLCHECK_VERSION is not set exactly once"
grep -q '^  SHELLCHECK_VERSION:' "$ci" || fail "SHELLCHECK_VERSION is not in the workflow-level env"
grep -q '^  SHELLCHECK_SHA256:' "$ci" || fail "SHELLCHECK_SHA256 is not in the workflow-level env"
job=$(awk '/^  [a-z0-9-]+:$/ { in_job = ($0 == "  go-amd64:") } in_job' "$ci")
printf '%s\n' "$job" | grep -q 'make check-main-ci' || fail "the go-amd64 job no longer runs make check-main-ci"
printf '%s\n' "$job" | grep -q 'sha256sum -c' || fail "the go-amd64 job does not verify a checksum before make check-main-ci"
printf '%s\n' "$job" | grep -q 'SHELLCHECK_SHA256' || fail "the go-amd64 job does not install the pinned shellcheck"
# The install comes before the check that needs it; comment lines don't count.
steps=$(printf '%s\n' "$job" | grep -v '^ *#')
install_line=$(printf '%s\n' "$steps" | grep -n 'sha256sum -c' | head -n 1 | cut -d: -f1)
check_line=$(printf '%s\n' "$steps" | grep -n 'make check-main-ci' | head -n 1 | cut -d: -f1)
[ -n "$install_line" ] || fail "the go-amd64 job has no step that verifies a checksum"
[ -n "$check_line" ] || fail "the go-amd64 job has no step that runs make check-main-ci"
[ "$install_line" -lt "$check_line" ] \
  || fail "the go-amd64 job installs the verified shellcheck after the step that runs make check-main-ci"

# A push to a pull request cancels the unfinished jobs of the head it replaced,
# and marking a draft ready cancels its light-set jobs, which the ready run
# repeats; a re-run keeps its event, so re-running an older run does the same
# to the newer run, which only blocks the merge. No other event cancels a job:
# a reopened pull request's jobs are for the same head, and they and a run on
# main have groups of their own. A pull
# request's groups are on the jobs and never on the whole workflow or on `go`:
# `go` always runs, so a cancelled run would last until `go` got a runner, and
# the new head's jobs would wait for it (docs/development.md, "Local checks").
needed_jobs() {
  awk '
    /^    needs: [a-z0-9-]+$/ { print $2; next }
    /^    needs:$/ { in_needs = 1; next }
    /^[[:space:]]*(#|$)/ { next }
    in_needs && /^      - [a-z0-9-]+$/ { print $2; next }
    { in_needs = 0 }
  ' "$1"
}

# A blank line or comment must not hide a job whose concurrency group is missing.
printf '    needs:\n      - first\n\n      - second\n      # last job\n      - rule-surface-append-only\n' > "$work/needs"
[ "$(needed_jobs "$work/needs")" = "first
second
rule-surface-append-only" ] || fail "a blank line or comment cut short the needs list"

# Several jobs need the same changed-paths output (docs/development.md, "What CI runs").
needed=$(needed_jobs "$ci" | sort -u)
[ -n "$needed" ] || fail "cannot read the gating jobs from ci.yml"
for name in $needed; do
  job=$(awk -v want="  $name:" '/^  [a-z0-9-]+:$/ { in_job = ($0 == want) } in_job' "$ci")
  group=ci-$name
  case "$name" in
    deploy-amd64-shard|go-amd64-engine-shard|go-arm64-engine-shard) group="$group-\${{ matrix.shard }}" ;;
  esac
  printf '%s\n' "$job" | grep -qxF "      group: $group-\${{ github.event.action != 'reopened' && github.event.pull_request.number || github.run_id }}" \
    || fail "ci.yml's $name has no group per pull request, or shares one with a reopened run or a run on main"
  printf '%s\n' "$job" | grep -qxF "      cancel-in-progress: \${{ github.event.action == 'synchronize' || github.event.action == 'ready_for_review' }}" \
    || fail "ci.yml's $name is not cancelled by a push that replaces its head or by marking the draft ready, or may be cancelled by another event"
done

# Runs on main share one group for the whole workflow, so a waiting run is
# dropped when a newer one arrives; one that has started always ends, since
# nothing in the group is cancelled in progress. Every other run has a group of
# its own there, so a pull request's runs never wait for each other.
[ "$(sed -n '/^concurrency:$/,/^$/p' "$ci")" = "concurrency:
  group: ci-\${{ github.event_name == 'push' && github.ref || github.run_id }}
  cancel-in-progress: false" ] || fail "ci.yml's runs on main do not share one group that never cancels a started run, or a pull request's run does"
[ "$(grep -vE '^ *#' "$ci" | grep -cE 'concurrency["'\'']?:')" -eq "$(($(printf '%s\n' "$needed" | wc -l) + 1))" ] \
  || fail "ci.yml sets concurrency somewhere other than the whole workflow and the gating jobs"

echo "test-shellcheck: ok"
