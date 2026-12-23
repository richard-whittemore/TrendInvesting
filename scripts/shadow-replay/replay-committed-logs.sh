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
# Before the engine runs, every committed log is checked against
# SHA256SUMS in its folder: a log cut short or edited, a log the list does
# not name, a listed log that is missing, a name listed twice or a
# malformed line fails here, so a damaged log never replays fewer sessions
# and passes (AGENTS.md rule 6: a committed log is never rewritten).
#
# The candidate tree is this checkout, so each declaration's ADR or manual
# section is looked up in it; the committed declarations file is passed
# only when it exists, since the engine refuses an empty one. The engine's
# report alone is printed on standard output, the checks and messages on
# standard error, and in a GitHub Actions run the report is also written to
# the run's summary page. Preserve a non-zero engine status. Even on exit 0 the
# report must end in a single complete PASS (fail closed, AGENTS.md rule 5).
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
logs=$root/cmd/engine/testdata/shadow-replay
test $# -eq 1 || { echo "usage: scripts/shadow-replay/replay-committed-logs.sh <ti-engine>" >&2; exit 2; }
engine=$1
test -x "$engine" && test -f "$engine" || { echo "replay-committed-logs: $engine is not an executable engine program" >&2; exit 2; }

sums_fail() { echo "replay-committed-logs: $logs/SHA256SUMS: $*" >&2; exit 1; }
test -f "$logs/SHA256SUMS" || sums_fail "missing: every committed log is listed there with its SHA-256"
if grep -Evq '^[0-9a-f]{64}  [A-Za-z0-9._-]+\.log$' "$logs/SHA256SUMS"; then
  sums_fail "a line is not \"<sha256>  <name>.log\""
fi
twice=$(cut -c67- "$logs/SHA256SUMS" | sort | uniq -d)
test -z "$twice" || sums_fail "lists $twice more than once"
for path in "$logs"/*.log; do
  test -e "$path" || continue
  grep -qxF "$(basename "$path")" <(cut -c67- "$logs/SHA256SUMS") || sums_fail "does not list $(basename "$path")"
done
if command -v sha256sum >/dev/null 2>&1; then check=(sha256sum -c); else check=(shasum -a 256 -c); fi
(cd "$logs" && "${check[@]}" SHA256SUMS) >&2 || sums_fail "a committed log does not have its recorded SHA-256"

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
if test "$status" -ne 0; then exit "$status"; fi
if ! python3 "$root/scripts/shadow-replay/verdict.py" <"$report"; then
  echo "replay-committed-logs: engine exited 0 but the report lacks a single complete final PASS" >&2
  exit 1
fi
