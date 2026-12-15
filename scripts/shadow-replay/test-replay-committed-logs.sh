#!/bin/bash
# Tests for the shadow replay the release and the nightly run on main make
# of the committed synthetic logs (docs/manual/shadow-replay.md, "In the
# release and nightly on main"). It checks:
# - the script runs the named engine's shadow-replay on the committed logs'
#   folder, with the candidate tree as -repo, and passes -expected only when
#   the committed declarations file exists;
# - the engine's failure is the script's failure, and its report is printed;
# - a missing or non-executable engine fails before anything runs;
# - the release workflow replays the program it built, before it attests or
#   publishes it, and the nightly workflow replays main's own Linux build.
# The workflows and the stand-in hold literal $ expressions, matched as text.
# shellcheck disable=SC2016
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../.." && pwd)
script=$here/replay-committed-logs.sh
logs=$root/cmd/engine/testdata/shadow-replay
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }

# A stand-in engine: records its arguments one per line, prints a report
# line and exits with STANDIN_EXIT.
cat >"$work/ti-engine" <<'STANDIN'
#!/bin/bash
printf '%s\n' "$@" >"$STANDIN_ARGS"
echo "stand-in report"
exit "${STANDIN_EXIT:-0}"
STANDIN
chmod +x "$work/ti-engine"
export STANDIN_ARGS=$work/args

# Passing: the arguments, in order, and the report printed.
s=0
STANDIN_EXIT=0 "$script" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
test "$s" = 0 || fail "a passing replay exited $s: $(cat "$work/out")"
grep -q 'stand-in report' "$work/out" || fail "the engine's report is not printed"
if test -f "$logs/expected.json"; then
  want=$(printf '%s\n' shadow-replay -repo "$root" -expected "$logs/expected.json" "$logs")
else
  want=$(printf '%s\n' shadow-replay -repo "$root" "$logs")
fi
test "$(cat "$work/args")" = "$want" || fail "the engine was run with $(tr '\n' ' ' <"$work/args"), want $(echo "$want" | tr '\n' ' ')"

# -expected is passed exactly when the declarations file exists: checked on
# a copy of the tree's layout so the real folder is never written.
fake=$work/tree
mkdir -p "$fake/scripts/shadow-replay" "$fake/cmd/engine/testdata/shadow-replay"
cp "$script" "$fake/scripts/shadow-replay/" 2>/dev/null || fail "the script is missing"
"$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >/dev/null 2>&1 || fail "the replay failed on a tree with no declarations"
grep -qx -- -expected "$work/args" && fail "-expected was passed with no declarations file"
echo '{}' >"$fake/cmd/engine/testdata/shadow-replay/expected.json"
"$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >/dev/null 2>&1 || fail "the replay failed on a tree with declarations"
grep -qx -- "$fake/cmd/engine/testdata/shadow-replay/expected.json" "$work/args" || fail "the declarations file was not passed with -expected"

# Failing: the engine's FAIL is the script's failure.
s=0
STANDIN_EXIT=1 "$script" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
test "$s" != 0 || fail "a failing replay passed"
grep -q 'stand-in report' "$work/out" || fail "a failing replay's report is not printed"

# No engine, or one that cannot run, fails before anything runs.
rm -f "$work/args"
s=0
"$script" "$work/missing" >"$work/out" 2>&1 || s=$?
test "$s" != 0 || fail "a missing engine passed"
test ! -f "$work/args" || fail "something ran with a missing engine"
s=0
"$script" >"$work/out" 2>&1 || s=$?
test "$s" != 0 || fail "no engine named passed"

# The release workflow replays the program it built, before the attestation
# and the release, so a build that fails is never published.
wf=$root/.github/workflows/release.yml
replay=$(grep -n 'scripts/shadow-replay/replay-committed-logs.sh "$RUNNER_TEMP/release/$engine"' "$wf" | head -1 | cut -d: -f1 || true)
build=$(grep -n 'deploy/build-engine.sh --out "$RUNNER_TEMP/release"' "$wf" | head -1 | cut -d: -f1 || true)
attest=$(grep -n 'actions/attest-build-provenance@' "$wf" | head -1 | cut -d: -f1 || true)
if test -z "$replay"; then
  fail "the release workflow does not shadow-replay the engine it built"
elif test -z "$build" || test -z "$attest" || test "$replay" -le "$build" || test "$replay" -ge "$attest"; then
  fail "the release workflow's shadow replay is not between the build and the attestation"
fi

# The nightly run on main: scheduled, on main only, builds main's Linux
# program the release's way and replays it; read-only.
nw=$root/.github/workflows/shadow-replay-nightly.yml
if test ! -f "$nw"; then
  fail "there is no nightly shadow replay workflow"
else
  grep -Eq '^\s+schedule:' "$nw" || fail "the nightly shadow replay is not scheduled"
  grep -Eq -- '- cron: ' "$nw" || fail "the nightly shadow replay has no cron"
  grep -q 'ref: main' "$nw" || fail "the nightly shadow replay does not check out main"
  grep -q 'deploy/build-engine.sh --out "$RUNNER_TEMP/build"' "$nw" || fail "the nightly shadow replay does not build the release's program"
  grep -q 'scripts/shadow-replay/replay-committed-logs.sh "$RUNNER_TEMP/build/$engine"' "$nw" || fail "the nightly shadow replay does not replay the program it built"
  if grep -Eq 'contents: write|id-token: write|secrets\.' "$nw"; then fail "the nightly shadow replay writes or reads a secret"; fi
  if grep -E '^\s*(- )?uses:' "$nw" | grep -Ev '@[0-9a-f]{40} #'; then fail "an action in the nightly shadow replay is not pinned by SHA"; fi
  grep -q 'timeout-minutes:' "$nw" || fail "the nightly shadow replay has no timeout"
fi
if command -v actionlint >/dev/null 2>&1; then
  (cd "$root" && actionlint .github/workflows/release.yml) || fail "actionlint rejects the release workflow"
  if test -f "$nw"; then (cd "$root" && actionlint .github/workflows/shadow-replay-nightly.yml) || fail "actionlint rejects the nightly workflow"; fi
fi

test "$failures" = 0 || { echo "test-replay-committed-logs: $failures failure(s)" >&2; exit 1; }
echo "test-replay-committed-logs: ok"
