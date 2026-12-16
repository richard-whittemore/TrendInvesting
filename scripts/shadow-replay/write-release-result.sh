#!/bin/bash
# Records a release's shadow replay (docs/manual/shadow-replay.md, "In the
# release and nightly on main"): replays the committed logs with the named
# engine program and writes, in the folder given:
#   shadow-replay.txt     the report, then one last line, PASS or FAIL
#   shadow-replay.sha256  its SHA-256, as sha256sum prints it
#
#   scripts/shadow-replay/write-release-result.sh <ti-engine> <folder>
#
# PASS only when the replay exited 0 and its report ends in the engine's own
# "PASS:" line. Anything else, a replay that could not run or ended with no
# verdict included, is FAIL (fail closed, AGENTS.md rule 5). A FAIL is a
# result, so it exits 0: it keeps the engine, and no other program, from
# being installed (ti-release --engine reads it). It exits non-zero only when
# the result could not be written, which fails the release.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
test $# -eq 2 || { echo "usage: scripts/shadow-replay/write-release-result.sh <ti-engine> <folder>" >&2; exit 2; }
engine=$1
out=$2

# The replay's own exit status decides, so it is never run through a pipe.
report=$(mktemp)
trap 'rm -f "$report"' EXIT
status=0
"$here/replay-committed-logs.sh" "$engine" >"$report" 2>&1 || status=$?
verdict=FAIL
if test "$status" -eq 0 && [[ "$(tail -n 1 "$report")" == "PASS: "* ]]; then verdict=PASS; fi

{ cat "$report"; printf '\nreplay exit status %s\n%s\n' "$status" "$verdict"; } >"$out/shadow-replay.txt"
if command -v sha256sum >/dev/null 2>&1; then sum=(sha256sum); else sum=(shasum -a 256); fi
(cd "$out" && "${sum[@]}" shadow-replay.txt >shadow-replay.sha256)
cat "$out/shadow-replay.txt"
