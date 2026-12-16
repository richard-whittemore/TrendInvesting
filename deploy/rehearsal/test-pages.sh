#!/bin/bash
# Tests for deploy/rehearsal/pages.sh: last_page gives the latest ntfy
# message and nothing of an earlier one, and the silent run's check refuses a
# page that gives an earlier run's line. The messages are written as the
# rehearsal's stand-in writes them; no Docker, no systemd.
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

# page order reason: one failed run's page on both channels: ntfy's carries the
# reason, Pushover's short page does not; order says which is posted first.
post() { echo "$1" >>"$probe/posts"; echo "$2" >>"$probe/posts.bodies"; }
ntfy() { post /rehearsal "The failed run's last journal line: $1 100% a+b"; }
pushover() { post /1/messages.json 'priority=2&message=The+unit+is+failed%0ARead+the+manual'; }
page() {
  case $1 in
    ntfy-first) ntfy "$2"; pushover ;;
    pushover-first) pushover; ntfy "$2" ;;
  esac
}
reset() { : >"$probe/posts"; : >"$probe/posts.bodies"; }

first='engine stopping: marker-A from the first run'
silent="ti-engine@boost.service: Failed with result 'exit-code'."
for order in ntfy-first pushover-first; do
  reset
  expect "$order: no page yet" "" "$(last_page)"
  page "$order" "$first"
  page "$order" "$silent"
  expect "$order: the latest page" "The failed run's last journal line: $silent 100% a+b" "$(last_page)"
  said=$(check_silent_run_page "$(last_page)") || wrong "$order: the silent run's own page was refused: $said"

  # The defect the check exists for: the second page gives the first run's line.
  reset
  page "$order" "$first"
  page "$order" "$first"
  if said=$(check_silent_run_page "$(last_page)"); then wrong "$order: a page with the earlier run's line was accepted"; fi
  expect "$order: the refusal" "REHEARSAL FAIL: the second page's reason is the first run's line" "$said"
done

# A page with no reason, and no page at all, are refused too.
if said=$(check_silent_run_page "The unit is failed"); then wrong "a page with no reason was accepted"; fi
if said=$(check_silent_run_page ""); then wrong "a missing page was accepted"; fi
if said=$(check_silent_run_page "-- No entries --"); then wrong "journalctl's own notice was accepted"; fi

# check_ira_data_page ira page: the IRA data job's page names that account's
# unit, gives the job's own line and the manual row. The earlier account's
# page, a page with no reason and a missing page are all refused.
ira_page() { echo "The failed run's last journal line: The unit ti-data@$1.service is failed. The failed run's last journal line: ti-data: HTTP 403 for session 2026-10-23, marker-I. Read: The data job fails"; }
reset
post /rehearsal "$(ira_page trad-ira)"
post /rehearsal "$(ira_page roth-ira)"
said=$(check_ira_data_page roth-ira "$(last_page)") || wrong "the second account's own page was refused: $said"
reset
post /rehearsal "$(ira_page trad-ira)"
post /rehearsal "$(ira_page roth-ira)"
if said=$(check_ira_data_page trad-ira "$(last_page)"); then wrong "the other account's page was accepted"; fi
reset
post /rehearsal "$(ira_page trad-ira)"
post /rehearsal "The failed run's last journal line: The unit ti-data@roth-ira.service is failed. Read: The data job fails"
if said=$(check_ira_data_page roth-ira "$(last_page)"); then wrong "a page with no reason was accepted"; fi
post /rehearsal "The failed run's last journal line: The unit ti-data@roth-ira.service is failed: marker-I"
if said=$(check_ira_data_page roth-ira "$(last_page)"); then wrong "a page without the manual row was accepted"; fi
reset
if said=$(check_ira_data_page trad-ira "$(last_page)"); then wrong "a missing page was accepted"; fi

test "$failures" = 0 || { echo "$failures failure(s)" >&2; exit 1; }
echo "pages tests passed"
