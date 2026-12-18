#!/bin/bash
# Check both phone channels against failed-unit fixtures without Docker
# or systemd (manual "A failed unit").
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
probe=$(mktemp -d)
trap 'rm -rf "$probe"' EXIT
# shellcheck source=deploy/rehearsal/pages.sh
. "$here/pages.sh"
failures=0
wrong() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }
fail() { echo "REHEARSAL FAIL: $*"; exit 1; }
expect() { if test "$2" != "$3"; then wrong "$1: want '$2', got '$3'"; fi; }

engine=ti-engine@boost.service
engine_page="The unit $engine is failed as of 2026-10-23T00:00:00Z. Its last journal line is on the server only. Read docs/manual/engine.md, \"While it runs\", the row \"The engine's unit failed\", then \`journalctl -u $engine\` on the server."
ira_page="The unit ti-data@trad-ira.service is failed as of 2026-10-23T00:00:00Z. Its last journal line is on the server only. Read docs/manual/server.md, \"What can go wrong, and what happens then\", the row \"The data job fails\", then \`journalctl -u ti-data@trad-ira.service\` on the server."
post() { echo "$1" >>"$probe/posts"; echo "$2" >>"$probe/posts.bodies"; }
reset() { : >"$probe/posts"; : >"$probe/posts.bodies"; }
push() {
  post /1/messages.json "priority=2&message=$1+failed%0ARead+the+unit%27s+row+in+its+chapter%2C+journalctl+-u+%3Cunit%3E$2&title=$1+failed"
}
reject() {
  if (check_unit_pages "$1") >/dev/null; then wrong "accepted $2"; fi
}

for order in ntfy-first pushover-first; do
  reset
  expect "$order: no page yet" "" "$(last_page)"
  post /rehearsal "an earlier run 100% a+b"
  push earlier ""
  case $order in
    ntfy-first) post /rehearsal "$engine_page"; push "$engine" "" ;;
    pushover-first) push "$engine" ""; post /rehearsal "$engine_page" ;;
  esac
  expect "$order: the latest page" "$engine_page" "$(last_page)"
  check_unit_pages "$engine"
done

for unit in ti-data.service ti-data@trad-ira.service ti-data@roth-ira.service; do
  page=${ira_page//ti-data@trad-ira.service/$unit}
  post /rehearsal "$page"
  push "$unit" ""
  check_unit_pages "$unit"
  reject "$engine" "an older engine page"
  post /rehearsal "${page/The data job fails/wrong row}"
  reject "$unit" "the wrong data manual row"
done
reject ti-data@trad-ira.service "the other IRA's page"

reset
reject "$engine" "no pages"
post /rehearsal "$engine_page"
reject "$engine" "missing Pushover"
push ti-data.service ""
reject "$engine" "Pushover for another unit"
push "$engine" ""
for bad in "${engine_page/on the server only/unknown}" "${engine_page/journalctl/other}" "${engine_page/engine.md/other.md}" "${engine_page/unit failed/unit stopped}"; do
  post /rehearsal "$bad"
  reject "$engine" "incomplete manual or journal instructions"
done
for private in marker-A marker-D marker-I "HTTP 403" "Failed with result 'exit-code'" "Failed to load environment files" "No entries" "The failed run's last journal line:"; do
  reset
  post /rehearsal "$engine_page $private"
  push "$engine" ""
  reject "$engine" "private ntfy text ($private)"
  post /rehearsal "$engine_page"
  push "$engine" "+${private// /+}"
  reject "$engine" "private Pushover text ($private)"
done

# Stand in for the failed process and PID 1, scoped to the invocation.
journalctl() {
  case "$*" in
    *"_SYSTEMD_UNIT=$engine _SYSTEMD_INVOCATION_ID=first "*) echo "engine stopping: marker-A from the first run" ;;
    *"_PID=1 UNIT=$engine INVOCATION_ID=silent "*) echo "$engine: Failed with result 'exit-code'." ;;
    *"_PID=1 UNIT=$engine INVOCATION_ID=missing "*) echo "$engine: Failed to load environment files" ;;
    *"_SYSTEMD_UNIT=ti-data.service _SYSTEMD_INVOCATION_ID=data "*) echo "ti-data: HTTP 403 for session 2026-10-23, marker-D" ;;
    *"_SYSTEMD_UNIT=ti-data@trad-ira.service _SYSTEMD_INVOCATION_ID=ira "*) echo "ti-data: HTTP 403 for session 2026-10-23, marker-I" ;;
  esac
}
check_failure_evidence "$engine" first "engine stopping: marker-A from the first run"
check_failure_evidence "$engine" silent "Failed with result 'exit-code'"
check_failure_evidence "$engine" missing "Failed to load environment files"
check_failure_evidence ti-data.service data "HTTP 403 for session 2026-10-23, marker-D"
check_failure_evidence ti-data@trad-ira.service ira "HTTP 403 for session 2026-10-23, marker-I"
if (check_failure_evidence "$engine" silent marker-A) >/dev/null; then wrong "accepted earlier evidence"; fi
if (check_failure_evidence ti-data@roth-ira.service ira marker-I) >/dev/null; then wrong "accepted other IRA evidence"; fi

test "$failures" = 0 || { echo "$failures failure(s)" >&2; exit 1; }
echo "pages tests passed"
