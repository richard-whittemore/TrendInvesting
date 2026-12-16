#!/bin/bash
# Tests for the shadow replay the release and the nightly run on main make
# of the committed synthetic logs (docs/manual/shadow-replay.md, "In the
# release and nightly on main"). It checks:
# - the script runs the named engine's shadow-replay on the committed logs'
#   folder, with the candidate tree as -repo, and passes -expected only when
#   the committed declarations file exists;
# - the engine's exit status is the script's, its report is printed, and in
#   a GitHub Actions run it is also written to the run's summary page;
# - a missing or non-executable engine fails before anything runs;
# - the committed logs are checked against their SHA256SUMS before the
#   engine runs: a log cut or edited, a log the list does not name, a listed
#   log that is missing, a name listed twice, a malformed line or no list at
#   all fails, and the engine is never run;
# - the release workflow replays the program it built, before it attests or
#   publishes it, and the nightly workflow replays main's own Linux build;
#   in both, the script's result is the step's and the job's: nothing after
#   it, no `|| true`, no continue-on-error and no if: on the step, on any
#   step after it or on the job, and the step has a timeout.
# The workflows and the stand-in hold literal $ expressions, matched as text.
# shellcheck disable=SC2016
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../.." && pwd)
script=$here/replay-committed-logs.sh
logs=$root/cmd/engine/testdata/shadow-replay
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# A run of this test inside a GitHub Actions job must not write that job's
# summary page; the summary cases below name a file of their own.
unset GITHUB_STEP_SUMMARY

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
# a copy of the tree's layout so the real folder is never written. The copy
# holds one log with its SHA-256 listed.
fake=$work/tree
flogs=$fake/cmd/engine/testdata/shadow-replay
mkdir -p "$fake/scripts/shadow-replay" "$flogs"
cp "$script" "$fake/scripts/shadow-replay/" 2>/dev/null || fail "the script is missing"
echo 'a synthetic log' >"$flogs/a-1.0.0.log"
if command -v sha256sum >/dev/null 2>&1; then sum_of() { sha256sum "$1" | cut -d' ' -f1; }; else sum_of() { shasum -a 256 "$1" | cut -d' ' -f1; }; fi
good_sums="$(sum_of "$flogs/a-1.0.0.log")  a-1.0.0.log"
printf '%s\n' "$good_sums" >"$flogs/SHA256SUMS"
"$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >/dev/null 2>&1 || fail "the replay failed on a tree with no declarations"
grep -qx -- -expected "$work/args" && fail "-expected was passed with no declarations file"
echo '{}' >"$fake/cmd/engine/testdata/shadow-replay/expected.json"
"$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >/dev/null 2>&1 || fail "the replay failed on a tree with declarations"
grep -qx -- "$fake/cmd/engine/testdata/shadow-replay/expected.json" "$work/args" || fail "the declarations file was not passed with -expected"

# The logs are checked against SHA256SUMS before the engine runs: each way
# a log can differ from the list fails, and the engine is never run, so a
# cut log never replays fewer sessions and passes (AGENTS.md rule 6).
rm -f "$flogs/expected.json"
sums_refused() {
  local what=$1
  rm -f "$work/args"
  s=0
  "$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
  test "$s" != 0 || fail "a tree with $what passed"
  test ! -f "$work/args" || fail "the engine ran on a tree with $what"
  grep -q 'SHA256SUMS' "$work/out" || fail "the failure on a tree with $what does not name SHA256SUMS: $(cat "$work/out")"
}
cp "$flogs/a-1.0.0.log" "$work/a.saved"
printf 'a synthetic' >"$flogs/a-1.0.0.log"
sums_refused 'a log cut short'
echo 'an edited log' >"$flogs/a-1.0.0.log"
sums_refused 'an edited log'
cp "$work/a.saved" "$flogs/a-1.0.0.log"
echo 'unlisted' >"$flogs/b-1.0.0.log"
sums_refused 'a log the list does not name'
rm -f "$flogs/b-1.0.0.log"
printf '%s\n%s  b-1.0.0.log\n' "$good_sums" "$(sum_of "$work/a.saved")" >"$flogs/SHA256SUMS"
sums_refused 'a listed log that is missing'
printf '%s\n%s\n' "$good_sums" "$good_sums" >"$flogs/SHA256SUMS"
sums_refused 'a name listed twice'
printf '%s\nnot a sum line\n' "$good_sums" >"$flogs/SHA256SUMS"
sums_refused 'a malformed line in the list'
rm -f "$flogs/SHA256SUMS"
sums_refused 'no SHA256SUMS'
printf '%s\n' "$good_sums" >"$flogs/SHA256SUMS"
"$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >"$work/out" 2>&1 || fail "the replay failed on a tree whose logs match SHA256SUMS: $(cat "$work/out")"

# Failing: the engine's FAIL is the script's failure.
s=0
STANDIN_EXIT=1 "$script" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
test "$s" != 0 || fail "a failing replay passed"
grep -q 'stand-in report' "$work/out" || fail "a failing replay's report is not printed"

# The engine's own exit status is the script's, so a FAIL (1) and a log it
# cannot read (another status) both fail the step that runs it.
s=0
STANDIN_EXIT=3 "$script" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
test "$s" = 3 || fail "an engine that exited 3 made the script exit $s"

# In a GitHub Actions run the report also goes to the run's summary page,
# under its heading, pass or fail, and the result is still the engine's.
for code in 0 1; do
  rm -f "$work/summary"
  s=0
  GITHUB_STEP_SUMMARY=$work/summary STANDIN_EXIT=$code "$script" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
  test "$s" = "$code" || fail "with a summary page, an engine that exited $code made the script exit $s"
  grep -q 'stand-in report' "$work/out" || fail "with a summary page, the report (exit $code) is not printed"
  grep -qx '### Shadow replay of the committed synthetic logs' "$work/summary" 2>/dev/null || fail "the summary page (exit $code) has no shadow replay heading"
  grep -q 'stand-in report' "$work/summary" 2>/dev/null || fail "the report (exit $code) is not on the summary page"
done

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

# replay_step_decides WORKFLOW COMMAND: the step that runs COMMAND ends with
# it, so its exit status is the step's (the run block's shell is bash -e),
# with nothing after it on its line (no `|| true`, no `|| status=$?`), and
# neither the step, any step after it nor any job carries
# continue-on-error or an if:, so a FAIL always fails the job and nothing
# after it runs; the step has its own timeout-minutes. The release workflow's
# alert job is left out: it must run after a failure, and
# scripts/release-tag/test_alert_failed_release.py pins it whole, so it
# cannot publish.
replay_step_decides() {
  local wf=$1 cmd=$2 step
  awk '/^  [A-Za-z0-9_-]+:/ { alert = ($1 == "alert:") } !alert { print }' "$wf" >"$work/deciding.yml"
  wf=$work/deciding.yml
  step=$(awk -v cmd="$cmd" '
    /^      - name:/ { if (found) exit; block = "" }
    { block = block $0 "\n" }
    index($0, cmd) { found = 1 }
    END { if (found) printf "%s", block }' "$wf")
  test -n "$step" || { fail "$wf has no step that runs $cmd"; return; }
  if printf '%s\n' "$step" | grep -Eq '^\s+(continue-on-error|if):'; then fail "$wf: the replay step has continue-on-error or an if:"; fi
  # A step after the replay with an if: (always(), !cancelled(), failure())
  # or continue-on-error could still run, or let the job go on, after a
  # FAIL, so an attestation or a release would follow a failed replay.
  local after
  after=$(awk -v cmd="$cmd" '
    index($0, cmd) { found = 1; next }
    found && /^      - name:/ { past = 1 }
    past { print }' "$wf")
  if printf '%s\n' "$after" | grep -Eq '^\s+(continue-on-error|if):'; then fail "$wf: a step after the replay has continue-on-error or an if:"; fi
  # The replay runs a build not yet trusted: a hang must end the step, not
  # hold the run for GitHub's six-hour default.
  printf '%s\n' "$step" | grep -Eq '^        timeout-minutes: [0-9]+$' || fail "$wf: the replay step has no timeout-minutes"
  if grep -Eq '^    (continue-on-error|if):' "$wf"; then fail "$wf: a job has continue-on-error or an if:"; fi
  local last
  last=$(printf '%s\n' "$step" | grep -v '^\s*$' | tail -1 | sed 's/^ *//')
  test "$last" = "$cmd" || fail "$wf: the replay step does not end with the replay itself (its last line is: $last)"
}
replay_step_decides "$wf" 'scripts/shadow-replay/replay-committed-logs.sh "$RUNNER_TEMP/release/$engine"'

# The check itself catches each way the step could stop deciding the job.
release_cmd='scripts/shadow-replay/replay-committed-logs.sh "$RUNNER_TEMP/release/$engine"'
mutant() {
  local what=$1 expr=$2
  perl -pe "$expr" "$wf" >"$work/mutant.yml"
  cmp -s "$wf" "$work/mutant.yml" && { fail "the mutant ($what) changed nothing"; return; }
  # The check's own failures on a mutant are the expected result, not this
  # test's: they are counted, then taken back.
  local before=$failures
  replay_step_decides "$work/mutant.yml" "$release_cmd" 2>/dev/null
  if test "$failures" = "$before"; then
    fail "a release replay step with $what is not caught"
  else
    failures=$before
  fi
}
mutant '`|| true` after the replay' 's{(replay-committed-logs\.sh "\$RUNNER_TEMP/release/\$engine")$}{$1 || true}'
mutant 'a command after the replay' 's{^(\s+)(scripts/shadow-replay/replay-committed-logs\.sh .*)$}{$1$2\n$1true}'
# Escapes in the step's text are read as written: a literal \n that would
# split an echo line in two must not make the echo's argument look like the
# step's last command.
mutant 'the replay only echoed, behind a literal backslash-n' 's{^(\s+)(scripts/shadow-replay/replay-committed-logs\.sh .*)$}{$1echo \\n$1$2}'
mutant 'continue-on-error on the step' 's{^(      - name: Shadow-replay.*)$}{$1\n        continue-on-error: true}'
mutant 'an if: on the step' 's{^(      - name: Shadow-replay.*)$}{$1\n        if: false}'
mutant 'continue-on-error on the job' 's{^(    runs-on:.*)$}{$1\n    continue-on-error: true}'
mutant 'an if: on the release job' 's{^(  release:)$}{$1\n    if: always()}'
mutant 'a second job that runs after a failed replay' 's{^(  alert:)$}{  publish:\n    if: always()\n$1}'
mutant 'if: always() on the attest step' 's{^(      - name: Attest the build)$}{$1\n        if: always()}'
mutant 'continue-on-error on the publish step' 's{^(      - name: Publish the release)$}{$1\n        continue-on-error: true}'
mutant 'no timeout on the replay step' 's{^\s+timeout-minutes:.*\n}{}'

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
  replay_step_decides "$nw" 'scripts/shadow-replay/replay-committed-logs.sh "$RUNNER_TEMP/build/$engine"'
fi
if command -v actionlint >/dev/null 2>&1; then
  (cd "$root" && actionlint .github/workflows/release.yml) || fail "actionlint rejects the release workflow"
  if test -f "$nw"; then (cd "$root" && actionlint .github/workflows/shadow-replay-nightly.yml) || fail "actionlint rejects the nightly workflow"; fi
fi

test "$failures" = 0 || { echo "test-replay-committed-logs: $failures failure(s)" >&2; exit 1; }
echo "test-replay-committed-logs: ok"
