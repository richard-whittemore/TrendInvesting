#!/bin/bash
# Prints the name of the engine program in ti-release's list: ti-engine, the
# program the release and the nightly run on main shadow-replay
# (docs/manual/shadow-replay.md, "In the release and nightly on main").
#
#   scripts/shadow-replay/engine-program.sh
#
# Other programs may have the engine class too, such as operator, which
# moves with the engine (docs/manual/server.md, "What a release carries").
# It prints nothing and fails unless the list can be read and has ti-engine
# exactly once, with the class engine (fail closed, AGENTS.md rule 5).
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
list=$("$root/deploy/release.sh" --programs) || { echo "engine-program: could not read the program list from $root/deploy/release.sh" >&2; exit 1; }
entry=$(awk '$1 == "ti-engine"' <<<"$list")
test "$entry" = "ti-engine engine" || { echo "engine-program: ti-release's list does not have ti-engine exactly once with the class engine; it has: ${entry:-no ti-engine}" >&2; exit 1; }
echo ti-engine
