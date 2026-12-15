#!/bin/bash
# Shadow-replays the committed synthetic durable logs with the named engine
# program (docs/manual/shadow-replay.md, "In the release and nightly on
# main"): the release workflow runs it on the program it built for the
# server, before attesting or publishing it, and the nightly workflow on
# main's build. The logs were recorded by the real engine from invented
# inputs, so they name no broker account and hold no market price.
#
#   scripts/shadow-replay/replay-committed-logs.sh <ti-engine>
#
# The candidate tree is this checkout, so each declaration's ADR or manual
# section is looked up in it; the committed declarations file is passed
# only when it exists, since the engine refuses an empty one. The engine's
# report is printed, and in a GitHub Actions run also written to the run's
# summary page; the engine's exit status is this script's, so any
# undeclared difference, or a log it cannot replay, fails the step that
# runs it (fail closed, AGENTS.md rule 5).
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
logs=$root/cmd/engine/testdata/shadow-replay
test $# -eq 1 || { echo "usage: scripts/shadow-replay/replay-committed-logs.sh <ti-engine>" >&2; exit 2; }
engine=$1
test -x "$engine" && test -f "$engine" || { echo "replay-committed-logs: $engine is not an executable engine program" >&2; exit 2; }

args=(shadow-replay -repo "$root")
if test -f "$logs/expected.json"; then args+=(-expected "$logs/expected.json"); fi
report=$(mktemp)
trap 'rm -f "$report"' EXIT
status=0
"$engine" "${args[@]}" "$logs" >"$report" 2>&1 || status=$?
cat "$report"
if test -n "${GITHUB_STEP_SUMMARY:-}"; then
  {
    echo '### Shadow replay of the committed synthetic logs'
    echo '```text'
    cat "$report"
    echo '```'
  } >>"$GITHUB_STEP_SUMMARY"
fi
exit "$status"
