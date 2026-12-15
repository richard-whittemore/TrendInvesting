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
# report is printed and its result is this script's: any undeclared
# difference, or a log it cannot replay, fails (fail closed, AGENTS.md
# rule 5).
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
logs=$root/cmd/engine/testdata/shadow-replay
test $# -eq 1 || { echo "usage: scripts/shadow-replay/replay-committed-logs.sh <ti-engine>" >&2; exit 2; }
engine=$1
test -x "$engine" && test -f "$engine" || { echo "replay-committed-logs: $engine is not an executable engine program" >&2; exit 2; }

args=(shadow-replay -repo "$root")
if test -f "$logs/expected.json"; then args+=(-expected "$logs/expected.json"); fi
exec "$engine" "${args[@]}" "$logs"
