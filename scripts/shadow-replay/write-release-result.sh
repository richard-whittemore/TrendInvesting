#!/bin/bash
# Records a release's shadow replay (docs/manual/shadow-replay.md, "In the
# release and nightly on main"): replays the committed logs with the named
# engine program and writes, in the folder given:
#   shadow-replay.txt     the replay's checks and messages, the engine's
#                         report, then one last line, PASS or FAIL
#   shadow-replay.sha256  its SHA-256, as sha256sum prints it
#
#   scripts/shadow-replay/write-release-result.sh <ti-engine> <folder>
#
# PASS only when the replay exited 0 and the engine's own report, the text
# the nightly run judges, holds one verdict, a complete final PASS line. The
# checksum lines and messages the replay prints before or after it are kept
# as evidence but not judged. Anything else, including a replay that could not
# run, is FAIL (fail closed, AGENTS.md rule 5). A FAIL is a
# result, so it exits 0: it keeps the engine, and no other program, from
# being installed (ti-release --engine reads it). It exits non-zero only when
# the result could not be written, which fails the release.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
test $# -eq 2 || { echo "usage: scripts/shadow-replay/write-release-result.sh <ti-engine> <folder>" >&2; exit 2; }
engine=$1
out=$2

# Keep the replay's exit status. Its standard output is the engine's report
# alone; its checks and messages go to standard error.
report=$(mktemp)
checks=$(mktemp)
trap 'rm -f "$report" "$checks"' EXIT
status=0
"$here/replay-committed-logs.sh" "$engine" >"$report" 2>"$checks" || status=$?
verdict=FAIL
if test "$status" -eq 0 && python3 "$here/verdict.py" <"$report"; then verdict=PASS; fi

{ printf '== replay checks and messages ==\n'; cat "$checks"; printf '== engine report ==\n'; cat "$report"; printf '\nreplay exit status %s\n%s\n' "$status" "$verdict"; } >"$out/shadow-replay.txt"
if command -v sha256sum >/dev/null 2>&1; then sum=(sha256sum); else sum=(shasum -a 256); fi
(cd "$out" && "${sum[@]}" shadow-replay.txt >shadow-replay.sha256)
cat "$out/shadow-replay.txt"
