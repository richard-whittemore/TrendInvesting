# shellcheck shell=bash
# shellcheck disable=SC2154  # reports, engine and hook are inside-systemd.sh's
# Sourced by inside-systemd.sh (and first-day.sh) in the rehearsal container
# in which systemd is PID 1. The maintenance window as the owner meets it
# (docs/manual/alerts-and-dashboard.md, "Maintenance windows"; ADR 0019,
# "Alerting"): the real ti-maintenance, the real OnFailure hook unit and the
# real reporter unit, with the stand-in channels of inside-systemd.sh.
# Needs its helpers: fail, pass, note, new_episode, fail_engine,
# instances, run_of, ntfy_pages, pushover_pages, decoded_bodies.

# bodies_since k: the decoded text of every message the stand-in channels took
# after the first k (k from posts_count), so an earlier step's page cannot
# satisfy a check of this one's.
posts_count() { wc -l <"$probe/posts.bodies"; }
bodies_since() { tail -n "+$(($1 + 1))" "$probe/posts.bodies" | python3 -c 'import sys, urllib.parse; sys.stdout.write(urllib.parse.unquote_plus(sys.stdin.read()))'; }

# report.SessionNear and Alert.Class (internal/report/paging.go and
# docs/manual/alerts-and-dashboard.md, "Paging invariant"): 05:30 inclusive
# to 16:00 exclusive New York time on NYSE trading days, even on early
# closes. A hold during those hours fails even if the surrounding readings
# would otherwise warrant a retry. The container has the calendar under /adapter.
ny_clock() { TZ=America/New_York date +%Y-%m-%dT%H:%M:%S%z; }
engine_class() {
  python3 -I - "${BASH_SOURCE[0]}" "$@" <<'PY'
from datetime import datetime, time
from functools import cache
from pathlib import Path
import re
import runpy
import sys
from zoneinfo import ZoneInfo

ny = ZoneInfo("America/New_York")

@cache
def load_calendar():
    path = Path(sys.argv[1]).resolve().parents[2] / "adapter/marketdata/nyse_calendar.py"
    try:
        return runpy.run_path(str(path))
    except OSError as err:
        sys.exit(f"NYSE calendar unavailable: {err}")

def classify(reading):
    # A Go time.Time in JSON carries up to nine fractional digits; keep six.
    reading = re.sub(r"(\.\d{6})\d+", r"\1", reading.replace("Z", "+00:00"))
    at = datetime.fromisoformat(reading)
    if at.tzinfo is None:
        sys.exit(f"missing time zone in reading {reading}")
    at = at.astimezone(ny)
    if at.weekday() >= 5 or not time(5, 30) <= at.time() < time(16):
        return "operational"
    calendar = load_calendar()
    try:
        near = calendar["is_trading_day"](at.date())
    except calendar["OutOfRange"] as err:
        sys.exit(f"NYSE calendar unavailable: {err}")
    return "capital-safety" if near else "operational"

readings = sys.argv[2:]
if readings[0] == "--held":
    held, readings = readings[1], readings[2:]
    if held and classify(held) == "capital-safety":
        sys.exit(f"capital-safety hold at {held}")
classes = {classify(reading) for reading in readings}
print(classes.pop() if len(classes) == 1 else "retry")
PY
}

# A reminder is a comment, never a substitute for a new issue
# (github_standin.py; docs/manual/alerts-and-dashboard.md, "Alerts as GitHub Issues").
github_issues() { awk '$0 == "POST /gh/repos/owner/repo/issues" {n++} END {print n+0}' "$probe/posts.github"; }
github_comments() { awk '$1 == "POST" && $2 ~ /^\/gh\/repos\/owner\/repo\/issues\/[0-9]+\/comments$/ {n++} END {print n+0}' "$probe/posts.github"; }

# Each drill takes its own baseline before failing the unit.
window_baseline() {
  ntfy0=$(ntfy_pages)
  push0=$(pushover_pages)
  issues0=$(github_issues)
  comments0=$(github_comments)
  posts0=$(posts_count)
}

check_window_pages() {
  local delta=$1 ntfy push issues comments
  ntfy=$(ntfy_pages)
  push=$(pushover_pages)
  issues=$(github_issues)
  comments=$(github_comments)
  test "$comments" = "$comments0" || fail "$2: GitHub comments changed from $comments0 to $comments"
  { test "$ntfy" = "$((ntfy0 + delta))" && test "$push" = "$((push0 + delta))" && test "$issues" = "$((issues0 + delta))"; } ||
    fail "$2: expected $delta new page(s) per channel (ntfy $ntfy from $ntfy0, Pushover $push from $push0, GitHub issues $issues from $issues0)"
}

# Before a boundary retry discards an attempt, what is wrong under either
# class still fails (ADR 0019, "Alerting": delivery is deduplicated): a
# GitHub reminder comment, more than one page on a channel, or a page
# alongside a hold.
check_retry_evidence() {
  local held=$1 ntfy push issues
  ntfy=$(ntfy_pages)
  push=$(pushover_pages)
  issues=$(github_issues)
  test "$(github_comments)" = "$comments0" || fail "$2: a GitHub comment was posted before the retry"
  { test "$ntfy" -le "$((ntfy0 + 1))" && test "$push" -le "$((push0 + 1))" && test "$issues" -le "$((issues0 + 1))"; } ||
    fail "$2: more than one page on a channel before the retry (ntfy $ntfy from $ntfy0, Pushover $push from $push0, GitHub issues $issues from $issues0)"
  test -z "$held" || { test "$ntfy" = "$ntfy0" && test "$push" = "$push0" && test "$issues" = "$issues0"; } ||
    fail "$2: $key was both held and paged before the retry"
}

# check_reporter_retry_evidence hook_held held: at the reporter stage a page
# alongside a hold is wrong only when the hook itself held. A hook that paged
# a near failure just before 16:00 holds nothing, and the reporter then holds
# the same still-failed run off-session (cmd/reporter/unitfailed.go): each
# decision is correct for its own reading, so the retry absorbs it.
check_reporter_retry_evidence() {
  check_retry_evidence "${1:+$2}" "reporter across a session boundary"
}

# cmd/reporter/maintenance.go, holdAlert: the value dates the decision.
# The timestamp in the key is the window's end, a valid instant. With a
# previous decision, require a later one for this invocation (the reporter
# refreshed the hold). A duplicate member fails, as the reporter's strict
# decoder does (cmd/reporter/main.go): it could hide a capital-safety hold.
held_at() {
  python3 -I - "$reports/unit-failures.json" "$@" <<'PY'
from datetime import datetime
import json
import sys

def instant(value):
    at = datetime.fromisoformat(value.replace("Z", "+00:00"))
    if at.tzinfo is None:
        sys.exit("hold time has no time zone")
    return at

def unique(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        sys.exit("duplicate member in delivery record")
    return obj

with open(sys.argv[1]) as record:
    sent = json.load(record, object_pairs_hook=unique).get("sent", {})
holds = []
for key, at in sent.items():
    window, _, alert = key.partition("|")
    if window.startswith("held:") and alert == sys.argv[2]:
        try:
            instant(window.removeprefix("held:"))
        except ValueError:
            sys.exit(f"malformed window end in {key}")
        holds.append(at)
if holds:
    at, = holds
    current = instant(at)
    if len(sys.argv) == 4 and current <= instant(sys.argv[3]):
        sys.exit("hold time did not advance")
    print(at)
elif len(sys.argv) == 4:
    sys.exit("hold disappeared")
PY
}

# With TI_ESCALATE_AFTER=0 both classes reach Pushover. Check the class on
# the receipt (cmd/reporter/receipts.go, keepReceipt) for this very run.
check_window_delivery() {
  local unit=$1 key=$2 class=$3 record=$reports/unit-failures.json
  check_window_pages 1 "$unit delivery"
  bodies_since "$posts0" | grep -Fq "$unit failed" || fail "the page does not name $unit"
  python3 -I -c '
import json
import re
import sys
import time

path, key, kind = sys.argv[1:]
def checked_object(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        sys.exit("duplicate member in delivery record")
    if any(k.startswith("held:") for k in obj):
        sys.exit("a hold remains after paging")
    return obj

with open(path) as record:
    state = json.load(record, object_pairs_hook=checked_object)
keys = state["keys"]
expected = {channel + "|" + key for channel in ("ntfy", "pushover", "github-issues")}
if not isinstance(keys, list) or len(keys) != 4 or len(set(keys)) != 4 or not expected.issubset(keys):
    sys.exit("expected three channel deliveries and one receipt")
receipt, = set(keys) - expected
# notify.go receiptShape, or receipts.go noReceipt for the stand-in.
# The stamp is the send time in Unix seconds (receipts.go, receiptChannel),
# so it lies within the last hour of the drill.
pattern = r"receipt:pushover:(?:-|[A-Za-z0-9]{1,64}):([1-9][0-9]*):" + re.escape(kind + "|" + key)
match = re.fullmatch(pattern, receipt)
if not match:
    sys.exit("invalid Pushover receipt key")
if not 0 <= time.time() - int(match.group(1)) < 3600:
    sys.exit("Pushover receipt stamp is not a send time in Unix seconds")
' "$record" "$key" "$class" || fail "invalid $class delivery record for $key"
}

# flex_status_now: a synthetic Boost Flex status, as the reader writes one
# as it begins a reading (internal/event/flex.go, DecodeFlexStatus), stamped
# now in whole seconds. The clean container has no reader, so without it the
# first reporter firing sends the missing-reading alert
# (docs/manual/reconciliation.md, "When no reading ran"), which a window does
# not hold, and the drills' page counts would include it.
flex_status_now() { printf '{"state":"running","checked_at":"%s"}\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"; }

rehearse_maintenance_window() {
  local ntfy0 push0 issues0 comments0 posts0
  /deploy/release.sh --install >/dev/null || fail "release.sh --install failed"
  test -x /usr/local/sbin/ti-maintenance || fail "release.sh --install did not install ti-maintenance"
  install -d -o ti-trader -g ti-trader -m 0750 /var/lib/trend-investing/flex /var/lib/trend-investing/flex/boost
  flex_status_now >/var/lib/trend-investing/flex/boost/cash-movements.jsonl.status.json || fail "cannot write the Boost Flex status"
  chown ti-trader:ti-trader /var/lib/trend-investing/flex/boost/cash-movements.jsonl.status.json
  chmod 0640 /var/lib/trend-investing/flex/boost/cash-movements.jsonl.status.json
  new_episode
  rehearse_data_hold
  rehearse_engine_window
  rehearse_window_expiry
}

# "Maintenance windows" in docs/manual/alerts-and-dashboard.md: capital-safety
# pages at once. A still-failed operational unit pages at the first firing
# after the window closes. If a decision straddles a session boundary, repeat
# with a fresh failure and fresh channel counts instead of guessing its class.
rehearse_engine_window() {
  local marker=/run/ti-maintenance/maintenance.json n
  local attempt clock0 clock1 clock2 held hook_held key class
  for attempt in 1 2; do
    if test "$attempt" = 2; then
      note "session boundary during the engine drill, retrying with a new failure"
      new_episode
    fi
    n=$(($(instances) + 1))
    window_baseline
    ti-maintenance start 10m >/dev/null || fail "ti-maintenance start failed"
    runuser -u ti-trader -- test -r "$marker" || fail "the reporter's user cannot read the window's marker"
    ti-maintenance status | grep -q 'maintenance window open until' || fail "ti-maintenance status does not show the window"

    clock0=$(ny_clock)
    fail_engine
    wait_hook "$n" "$hook"
    clock1=$(ny_clock)
    key="unit-failed:$engine/$(run_of)"
    held=$(held_at "$key") || fail "cannot read the engine hook's record"
    class=$(engine_class --held "$held" "$clock0" "$clock1") || fail "cannot classify the engine hook for $key"
    case $class in
      retry)
        check_retry_evidence "$held" "engine hook across a session boundary"
        ti-maintenance end >/dev/null || fail "ti-maintenance end failed"
        continue ;;
      capital-safety)
        test -z "$held" || fail "the hook held $key at $held while a session was near"
        check_window_delivery "$engine" "$key" "$class" ;;
      operational)
        check_window_pages 0 "off-session engine hook"
        test -n "$held" || fail "the hook did not hold $key off-session" ;;
      *) fail "unknown engine class: $class" ;;
    esac

    hook_held=$held
    systemctl start ti-reporter@boost.service || fail "the reporter's firing inside a window failed"
    clock2=$(ny_clock)
    held=$(held_at "$key") || fail "cannot read the reporter's record"
    ti-maintenance end >/dev/null || fail "ti-maintenance end failed"
    test ! -e "$marker" || fail "ti-maintenance end left the marker"
    class=$(engine_class --held "$held" "$clock1" "$clock2") || fail "cannot classify the reporter firing for $key"
    if test "$class" = retry; then
      check_reporter_retry_evidence "$hook_held" "$held"
      continue
    fi
    if test "$class" = capital-safety; then
      check_window_delivery "$engine" "$key" "$class"
      pass "a session-near engine failure pages each channel immediately and only once inside maintenance"
      return
    fi

    check_window_pages 0 "off-session reporter inside maintenance"
    test -n "$held" || fail "the reporter lost the hold on $key"
    # Each failed-unit decision refreshes the hold (cmd/reporter/unitfailed.go),
    # so the hook's own timestamp is no evidence of the reporter's decision.
    test -z "$hook_held" || held_at "$key" "$hook_held" >/dev/null || fail "the reporter did not refresh the hook's hold on $key"
    systemctl start ti-reporter@boost.service || fail "the reporter's firing after the window failed"
    held=$(held_at "$key") || fail "cannot read the reporter's record after maintenance"
    test -z "$held" || fail "the reporter still held $key after maintenance"
    class=$(engine_class "$clock2" "$(ny_clock)") || fail "cannot classify the firing after maintenance for $key"
    if test "$class" = retry; then
      check_retry_evidence "" "firing after maintenance across a session boundary"
      continue
    fi
    check_window_delivery "$engine" "$key" "$class"
    systemctl start ti-reporter@boost.service || fail "the second reporter firing after the window failed"
    check_window_pages 1 "second firing after the window"
    pass "an off-session engine failure stays held until the first firing after maintenance and pages once"
    return
  done
  fail "could not rehearse the engine failure with a stable NYSE session classification"
}

# Wait for the nth hook start. ExecStartPre records it, and only inactive
# with a successful result confirms it finished (deploy/systemd/ti-unit-failed@.service).
# Each systemctl query is bounded by what is left of the 15 seconds.
wait_hook() {
  local n=$1 unit=$2 state result deadline=$((SECONDS + 15))
  for _ in $(seq 150); do
    if test "$(instances)" -ge "$n"; then
      state=$(timeout "$((deadline - SECONDS > 0 ? deadline - SECONDS : 1))" systemctl show -p ActiveState --value "$unit") || fail "cannot query $unit state within the 15 seconds"
      case $state in
        inactive)
          result=$(timeout "$((deadline - SECONDS > 0 ? deadline - SECONDS : 1))" systemctl show -p Result --value "$unit") || fail "cannot query $unit result within the 15 seconds"
          test "$result" = success || fail "$unit finished with Result=$result"
          if (( SECONDS < deadline )); then return; fi ;;
        activating|deactivating) ;;
        *) fail "$unit has unexpected ActiveState=$state" ;;
      esac
    fi
    if (( SECONDS >= deadline )); then break; fi
    sleep 0.1
  done
  fail "$unit did not complete within 15 seconds"
}

# rehearse_data_hold: the data job's failure is operational at every hour
# (docs/manual/alerts-and-dashboard.md, the `<host>: <unit> failed` row), so a
# window holds it whatever the clock says: this is the hold rehearsed during
# a session too. A stand-in ti-data.service that refuses carries the real
# unit's OnFailure= line, as in inside-systemd.sh; the real unit is put back
# and the record cleared afterwards.
rehearse_data_hold() {
  local data_hook=ti-unit-failed@ti-data.service.service ondata before key held
  ondata=$(grep -x 'OnFailure=.*' /deploy/systemd/ti-data.service) || fail "the data job's unit names no OnFailure="
  cat >/etc/systemd/system/ti-data.service <<UNIT
[Unit]
Description=Stand-in data job (rehearsal): fails as the real one can
$ondata

[Service]
Type=oneshot
ExecStart=/bin/sh -c 'echo "ti-data: HTTP 403 for session 2026-10-23, marker-W" >&2; exit 1'
UNIT
  systemctl daemon-reload
  before=$(instances)
  window_baseline
  ti-maintenance start 10m >/dev/null || fail "ti-maintenance start failed"
  systemctl start ti-data.service 2>/dev/null && fail "the stand-in data job did not fail"
  wait_hook "$((before + 1))" "$data_hook"
  key="unit-failed:ti-data.service/$(systemctl show -p InvocationID --value ti-data.service)"
  check_window_pages 0 "data hook inside maintenance"
  held=$(held_at "$key") || fail "cannot read the data hook's record"
  test -n "$held" || fail "the hook did not hold $key"
  systemctl start ti-reporter@boost.service || fail "the reporter's firing with the data job held failed"
  check_window_pages 0 "data reporter inside maintenance"
  held_at "$key" "$held" >/dev/null || fail "the reporter did not refresh the hold on $key"
  ti-maintenance end >/dev/null || fail "ti-maintenance end failed"
  systemctl start ti-reporter@boost.service || fail "the reporter's firing after maintenance failed"
  check_window_delivery ti-data.service "$key" operational
  systemctl start ti-reporter@boost.service || fail "the second reporter firing after maintenance failed"
  check_window_pages 1 "second firing with the data job still failed"
  systemctl reset-failed ti-data.service
  cp /deploy/systemd/ti-data.service /etc/systemd/system/ti-data.service
  rm -f "$reports/unit-failures.json"
  systemctl daemon-reload
  pass "the hook and reporter hold a failed data job silently at any hour, then the first firing after maintenance pages each channel once"
}

# rehearse_window_expiry: a window that expires on its own: nobody ends it,
# and it holds nothing after, at any hour (with no window open, the failure
# pages either way).
rehearse_window_expiry() {
  local marker=/run/ti-maintenance/maintenance.json n
  new_episode
  n=$(($(instances) + 1))
  window_baseline
  ti-maintenance start 2s >/dev/null || fail "ti-maintenance start 2s failed"
  sleep 4
  fail_engine
  wait_hook "$n" "$hook"
  check_window_pages 1 "failure after maintenance expired"
  ti-maintenance status | grep -q 'maintenance window closed' || fail "ti-maintenance status calls the expired window open"
  test -e "$marker" || fail "the hook removed the expired marker: no reader removes one, so a start in flight is never undone"
  new_episode
  pass "a window that expires on its own holds nothing after its expiry, and no reader removes the marker"
}

# rehearse_capital_safety_in_window: the engine is Halted (the drill in
# first-day.sh); a reporter firing inside a window pages it all the same.
rehearse_capital_safety_in_window() {
  local push0 ntfy0
  push0=$(pushover_pages)
  ntfy0=$(ntfy_pages)
  ti-maintenance start 10m >/dev/null || fail "ti-maintenance start failed"
  systemctl start ti-reporter@boost.service || fail "the reporter's firing inside a window failed: $(journalctl -u ti-reporter@boost.service --no-pager -o cat | tail -n 5)"
  ti-maintenance end >/dev/null || fail "ti-maintenance end failed"
  test "$(pushover_pages)" -gt "$push0" || fail "a Halted engine did not page Pushover inside a window"
  test "$(ntfy_pages)" -gt "$ntfy0" || fail "a Halted engine did not page ntfy inside a window"
  decoded_bodies | grep -qi 'halted' || fail "the pages inside the window do not say the engine is Halted; the last was: $(last_page)"
  pass "a Halted engine pages inside a maintenance window, as a capital-safety alert always does"
}
