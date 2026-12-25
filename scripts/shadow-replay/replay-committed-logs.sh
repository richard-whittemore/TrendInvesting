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
# standard error, the engine's own standard error included, and in a GitHub
# Actions run the report and this check's result are also written to the
# run's summary page. Preserve a non-zero engine status. Even on exit 0 the
# report must end in a single complete PASS and the engine's standard error
# hold no verdict line, and neither may hold unreadable text (verdict.py;
# fail closed, AGENTS.md rule 5).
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
# Match the engine's folder listing, every entry named *.log with hidden ones
# included (docs/manual/shadow-replay.md, "In the release and nightly on
# main"), and refuse a newline in a name, which would give grep several patterns.
shopt -s dotglob nullglob
for path in "$logs"/*.log; do
  name=${path##*/}
  [[ $name != *$'\n'* ]] || sums_fail "a log name contains a newline"
  grep -qxF -- "$name" <(cut -c67- "$logs/SHA256SUMS") || sums_fail "does not list $name"
done
if command -v sha256sum >/dev/null 2>&1; then check=(sha256sum -c); else check=(shasum -a 256 -c); fi
(cd "$logs" && "${check[@]}" SHA256SUMS) >&2 || sums_fail "a committed log does not have its recorded SHA-256"

args=(shadow-replay -repo "$root")
if test -f "$logs/expected.json"; then args+=(-expected "$logs/expected.json"); fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
status=0
"$engine" "${args[@]}" "$logs" >"$tmp/report" 2>"$tmp/messages" || status=$?
cat "$tmp/messages" >&2
cat "$tmp/report"
# The report is judged alone, and the engine's standard error must hold no
# verdict line, so a message cannot join or hide a FAIL.
verdict=FAIL
if test "$status" -ne 0; then
  why="the engine exited $status"
elif ! python3 "$root/scripts/shadow-replay/verdict.py" <"$tmp/report"; then
  why="engine exited 0 but the report lacks a single complete final PASS or holds unreadable text"
elif ! python3 "$root/scripts/shadow-replay/verdict.py" --none <"$tmp/messages"; then
  why="engine exited 0 but its standard error holds a verdict line or unreadable text"
else
  verdict=PASS
fi
if test -n "${GITHUB_STEP_SUMMARY:-}"; then
  {
    echo '### Shadow replay of the committed synthetic logs'
    echo '```text'
    cat "$tmp/report"
    echo '```'
    echo "Result of this check: $verdict"
    if test "$verdict" = FAIL; then echo "($why)"; fi
  } >>"$GITHUB_STEP_SUMMARY"
fi
if test "$status" -ne 0; then exit "$status"; fi
if test "$verdict" != PASS; then
  echo "replay-committed-logs: $why" >&2
  exit 1
fi
