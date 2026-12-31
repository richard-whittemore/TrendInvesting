# shellcheck shell=bash
# shellcheck disable=SC2154  # reports, engine and hook are inside-systemd.sh's
# Sourced by inside-systemd.sh (and first-day.sh) in the rehearsal container
# in which systemd is PID 1. The maintenance window as the owner meets it
# (docs/manual/alerts-and-dashboard.md, "Maintenance windows"; ADR 0019,
# "Alerting"): the real ti-maintenance, the real OnFailure hook unit and the
# real reporter unit, with the stand-in channels of inside-systemd.sh.
# Needs its helpers: fail, pass, note, new_episode, fail_engine,
# instances, run_of, ntfy_pages, pushover_pages, decoded_bodies.

# report.SessionNear and Alert.Class (internal/report/paging.go and
# docs/manual/alerts-and-dashboard.md, "Paging invariant"): 05:30 inclusive
# to 16:00 exclusive New York time on NYSE trading days, even on early
# closes. A hold during those hours fails even if the surrounding readings
# would otherwise warrant a retry. The container has the calendar under /adapter.
ny_clock() { TZ=America/New_York date +%Y-%m-%dT%H:%M:%S%z; }
engine_class() {
  python3 -I -c "$delivery_time_py"'
from datetime import time
from functools import cache
from pathlib import Path
import runpy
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
    # ny_clock uses %z without the colon required by Go time.Time.
    at, _ = instant(re.sub(r"([+-]\d\d)(\d\d)$", r"\1:\2", reading), "clock reading")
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
' "${BASH_SOURCE[0]}" "$@"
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
  posts0=$(wc -l <"$probe/posts.pages")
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

# The stand-in numbers issues in creation order and logs every write.
# The same incident must stay open without edits while the unit is failed
# (docs/manual/alerts-and-dashboard.md, "Alerts as GitHub Issues").
check_window_incident() {
  local writes
  writes=$(wc -l <"$probe/posts.github") || fail "cannot count GitHub writes"
  test "$writes" = "$writes0" || fail "the second firing wrote to GitHub for $1"
  python3 -I /deploy/rehearsal/github_standin.py "$((issues0 + 1))" "$1" ||
    fail "the original GitHub incident for $1 is missing, closed or resolved"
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

# Save the marker's canonical UTC end before ti-maintenance end removes it
# (docs/manual/alerts-and-dashboard.md, "Maintenance windows").
window_until() {
  python3 -I -c 'import json, sys; print(json.load(sys.stdin)["until"])' <"$1"
}

# Both record readers parse Go time.Time (cmd/reporter/main.go, delivered).
# Python 3.9 needs six fractional digits and normalises offsets like +00:99.
# Validate first and retain sub-microsecond digits for hold comparisons.
delivery_time_py='
from datetime import datetime
import re
import sys

def instant(value, field="hold time"):
    # Go refuses hour 24, which Python 3.15 rolls over to the next midnight.
    pattern = (r"(\d{4}-\d\d-\d\dT(?:[01]\d|2[0-3]):\d\d:\d\d)(?:\.(\d+))?"
               r"(Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)")
    match = isinstance(value, str) and re.fullmatch(pattern, value, re.ASCII)
    if not match:
        sys.exit(f"invalid {field}")
    seconds, fraction, zone = match.groups("")
    nanos = fraction[:9].ljust(9, "0")
    try:
        at = datetime.fromisoformat(seconds + "." + nanos[:6] + zone.replace("Z", "+00:00"))
    except ValueError:
        sys.exit(f"invalid {field}")
    return at, nanos[6:]
'

# Both readers enforce the unit record layout before using any part of it
# (cmd/reporter/main.go, decodeDeliveryState and stateFromRaw).
delivery_record_py=$delivery_time_py'
import json
import os
import stat

def unique(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        sys.exit("duplicate member in delivery record")
    return obj

def delivery_channel(name, field):
    channel, _, alert = name.partition("|")
    if not channel or not alert:
        sys.exit(f"invalid {field} key")
    if field != "delivery" and channel.startswith(("receipt:", "cancel:")):
        sys.exit(f"{field} for a receipt or cancellation")
    return channel

def validate_time(value, field):
    # Go accepts year zero. Use another Gregorian leap year only to check
    # its layout and calendar date, never for freshness or comparisons.
    if isinstance(value, str) and value.startswith("0000-"):
        value = "2000" + value[4:]
    instant(value, field)

def delivery_record(path):
    # Check the open descriptor before reading (cmd/reporter/unitfailed.go, loadUnitRecord).
    with open(path, encoding="utf-8", opener=lambda p, flags: os.open(p, flags | os.O_NONBLOCK)) as record:
        if not stat.S_ISREG(os.fstat(record.fileno()).st_mode):
            sys.exit("delivery record is not a regular file")
        state = json.load(record, object_pairs_hook=unique)
    # json/v2 refuses lone surrogates even when escaped in a name or value.
    try:
        json.dumps(state, ensure_ascii=False).encode("utf-8")
    except UnicodeEncodeError:
        sys.exit("invalid Unicode in delivery record")
    if not isinstance(state, dict) or state.keys() - {"keys", "sent", "repeats", "baselines"}:
        sys.exit("invalid delivery record fields")
    sent = state.get("sent", {})
    repeats = state.get("repeats", {})
    baselines = state.get("baselines", {})
    if not all(isinstance(field, dict) for field in (sent, repeats, baselines)):
        sys.exit("invalid delivery record map")
    keys = state.get("keys")
    if not isinstance(keys, list) or not all(isinstance(k, str) for k in keys):
        sys.exit("invalid delivery keys")
    for name in keys:
        delivery_channel(name, "delivery")
    for stamp in baselines.values():
        validate_time(stamp, "baseline time")
    for name, count in repeats.items():
        delivery_channel(name, "repeat count")
        # cmd/reporter/main.go, refusedCount: a negative count or math.MaxInt is
        # refused, so the reporter would not use this record.
        if type(count) is not int or not 0 <= count < sys.maxsize:
            sys.exit("invalid repeat count")
    for name, stamp in sent.items():
        validate_time(stamp, "channel send time")
        channel = delivery_channel(name, "send time")
        if channel in ("observed", "escalation", "handled") or channel.startswith(("held:", "run:", "reminded:")):
            continue
        if name not in keys:
            sys.exit("send time without a matching delivery key")
    return state
'

# held_at key until [previous]: the value dates the decision (cmd/reporter/maintenance.go).
# The timestamp in the key must match this marker's end. With a
# previous decision, require a later one for this invocation (the reporter
# refreshed the hold). A duplicate member fails, as the reporter's strict
# decoder does (cmd/reporter/main.go): it could hide a capital-safety hold.
held_at() {
  python3 -I -c "$delivery_record_py"'
sent = delivery_record(sys.argv[1]).get("sent", {})
expected_end = sys.argv[3]
instant(expected_end)
holds = []
for key, at in sent.items():
    window, _, alert = key.partition("|")
    if window.startswith("held:") and alert == sys.argv[2]:
        if window != "held:" + expected_end:
            sys.exit(f"expected window ending at {expected_end}, got {key}")
        holds.append(at)
if holds:
    at, = holds
    current = instant(at)
    if len(sys.argv) == 5 and current <= instant(sys.argv[4]):
        sys.exit("hold time did not advance")
    print(at)
elif len(sys.argv) == 5:
    sys.exit("hold disappeared")
' "$reports/unit-failures.json" "$@"
}

# With TI_ESCALATE_AFTER=0 both classes reach Pushover. Check the class on
# the receipt (cmd/reporter/receipts.go, keepReceipt) for this very run, and
# that the pages are keyed to this run, not an earlier one of the same unit:
# the issue's one marker (cmd/reporter/issues.go, issueMarker and markerIn)
# and the key on Pushover's last line (cmd/reporter/notify.go, pushoverPage).
# A unit-failure key holds no account number, so the phone's masking
# (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone")
# leaves it whole: a masked or cut key is refused. Save the channel times
# and write count at delivery for comparison on the next firing.
check_window_delivery() {
  local unit=$1 key=$2 class=$3 record=$reports/unit-failures.json times
  check_window_pages 1 "$unit delivery"
  times=$(python3 -I -c "$delivery_record_py"'
import hashlib
import time
from urllib.parse import parse_qs

path, key, kind, unit, pages, start = sys.argv[1:]

# UnitFailedAlert (internal/report/unit_failed.go) and pushoverPage
# (cmd/reporter/notify.go): the short message starts with the title.
with open(pages) as log:
    rows = [json.loads(line) for n, line in enumerate(log) if n >= int(start)]

def posted(endpoint):
    body, = [body for target, body in rows if target == endpoint]
    return body

head = f"The unit {unit} is failed "
title = f": {unit} failed"
if not posted("/rehearsal").startswith(head):
    sys.exit(f"wrong ntfy body for {unit}")
form = parse_qs(posted("/1/messages.json"), keep_blank_values=True)
subject, = form["title"]
message, = form["message"]
if not subject.endswith(title) or not message.splitlines()[0].endswith(title):
    sys.exit(f"wrong Pushover page for {unit}")
last = message.splitlines()[-1]
if last != f"Alert: {key}" and not last.startswith(f"Alert: {key} ("):
    sys.exit(f"wrong Pushover alert key for {unit}")
issue = json.loads(posted("/gh/repos/owner/repo/issues"))
if not issue["title"].endswith(title) or not issue["body"].startswith(head):
    sys.exit(f"wrong GitHub issue for {unit}")
prefix = "<!-- ti-alert-key:"
marker = prefix + hashlib.sha256(key.encode()).hexdigest() + " -->"
if issue["body"].count(prefix) != 1 or marker not in issue["body"].splitlines():
    sys.exit(f"wrong GitHub alert marker for {unit}")

state = delivery_record(path)
for field in ("sent", "repeats", "baselines"):
    if any(k.startswith("held:") for k in state.get(field, {})):
        sys.exit("a hold remains after paging")
keys = state["keys"]
sent = state.get("sent", {})
expected = {channel + "|" + key for channel in ("ntfy", "pushover", "github-issues")}
if len(keys) != 4 or len(set(keys)) != 4 or not expected.issubset(keys):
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

# pageRun stamps each delivery. With no send time remindRun treats a
# channel as due immediately (cmd/reporter/unitfailed.go).
times = [sent[channel] for channel in sorted(expected)]
for stamp in times:
    at, _ = instant(stamp, "channel send time")
    if not 0 <= time.time() - at.timestamp() < 3600:
        sys.exit("channel send time outside the drill")
print(json.dumps(times))
' "$record" "$key" "$class" "$unit" "$probe/posts.pages" "$posts0") || fail "invalid $class delivery for $key"
  if test "${4:-}" = recheck; then
    test "$times" = "$sent0" || fail "channel send times changed for $key"
    check_window_incident "$key"
  else
    sent0=$times
    writes0=$(wc -l <"$probe/posts.github") || fail "cannot count GitHub writes"
  fi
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
  rehearse_data_hold end
  rehearse_engine_window
  rehearse_window_expiry
}

# "Maintenance windows" in docs/manual/alerts-and-dashboard.md: capital-safety
# pages at once. A still-failed operational unit pages at the first firing
# after the window closes. If a decision straddles a session boundary, repeat
# with a fresh failure and fresh channel counts instead of guessing its class.
rehearse_engine_window() {
  local marker=/run/ti-maintenance/maintenance.json n
  local until_time attempt clock0 clock1 clock2 held hook_held key class writes0 sent0
  for attempt in 1 2; do
    if test "$attempt" = 2; then
      note "session boundary during the engine drill, retrying with a new failure"
      new_episode
    fi
    n=$(($(instances) + 1))
    window_baseline
    ti-maintenance start 10m >/dev/null || fail "ti-maintenance start failed"
    until_time=$(window_until "$marker") || fail "cannot read the engine window's end"
    runuser -u ti-trader -- test -r "$marker" || fail "the reporter's user cannot read the window's marker"
    ti-maintenance status | grep -q 'maintenance window open until' || fail "ti-maintenance status does not show the window"

    clock0=$(ny_clock)
    fail_engine
    wait_hook "$n" "$hook"
    clock1=$(ny_clock)
    key="unit-failed:$engine/$(run_of)"
    held=$(held_at "$key" "$until_time") || fail "cannot read the engine hook's record"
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
    held=$(held_at "$key" "$until_time") || fail "cannot read the reporter's record"
    ti-maintenance end >/dev/null || fail "ti-maintenance end failed"
    test ! -e "$marker" || fail "ti-maintenance end left the marker"
    class=$(engine_class --held "$held" "$clock1" "$clock2") || fail "cannot classify the reporter firing for $key"
    if test "$class" = retry; then
      check_reporter_retry_evidence "$hook_held" "$held"
      continue
    fi
    if test "$class" = capital-safety; then
      check_window_delivery "$engine" "$key" "$class" recheck
      pass "a session-near engine failure pages each channel immediately and only once inside maintenance"
      return
    fi

    check_window_pages 0 "off-session reporter inside maintenance"
    test -n "$held" || fail "the reporter lost the hold on $key"
    # Each failed-unit decision refreshes the hold (cmd/reporter/unitfailed.go),
    # so the hook's own timestamp is no evidence of the reporter's decision.
    test -z "$hook_held" || held_at "$key" "$until_time" "$hook_held" >/dev/null || fail "the reporter did not refresh the hook's hold on $key"
    systemctl start ti-reporter@boost.service || fail "the reporter's firing after the window failed"
    held=$(held_at "$key" "$until_time") || fail "cannot read the reporter's record after maintenance"
    test -z "$held" || fail "the reporter still held $key after maintenance"
    class=$(engine_class "$clock2" "$(ny_clock)") || fail "cannot classify the firing after maintenance for $key"
    if test "$class" = retry; then
      check_retry_evidence "" "firing after maintenance across a session boundary"
      continue
    fi
    check_window_delivery "$engine" "$key" "$class"
    systemctl start ti-reporter@boost.service || fail "the second reporter firing after the window failed"
    check_window_pages 1 "second firing after the window"
    check_window_delivery "$engine" "$key" "$class" recheck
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
      state=$(timeout --foreground --kill-after=1 "$((deadline - SECONDS > 0 ? deadline - SECONDS : 1))" systemctl show -p ActiveState --value "$unit") || fail "cannot query $unit state within the 15 seconds"
      case $state in
        inactive)
          result=$(timeout --foreground --kill-after=1 "$((deadline - SECONDS > 0 ? deadline - SECONDS : 1))" systemctl show -p Result --value "$unit") || fail "cannot query $unit result within the 15 seconds"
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

# The reporter logs no line of its own at the end of every firing (a clean
# firing may log nothing), so the rehearsal's drop-in on the reporter unit
# adds one: an ExecStopPost= that runs once the reporter has exited, in the
# same invocation, and prints this line (rehearse_data_hold). A second one
# then records that invocation ($INVOCATION_ID, systemd.exec(5)) in the file
# named by reporter_firing_id: a oneshot that has finished is unloaded, and
# systemctl show then reads its InvocationID back empty.
reporter_firing_end='rehearsal: reporter firing ended'
reporter_firing_id() { echo "$reports/reporter-firing"; }

check_data_journal() {
  awk '/resolve-only unit/ && index($0, "systemctl show ti-data.service") { exit 1 }' <<<"$1" ||
    fail "the second reporter firing could not sample ti-data.service or its journal scan failed: $1"
}

# A resolve-only sample error is soft (cmd/reporter/unitfailed.go, unitStep):
# cmd/reporter/main.go logs it and retries at the next firing.
# Silence counts only if this firing queried the same still-failed run, got
# an answer report.ParseSystemdShow accepts whole (each line trimmed, blank
# lines skipped, every other line a property name, '=' and a value, no
# property twice), and logged no sampling error for the data job. The
# absence of that error is read only from a journal that holds the firing's
# end line, waited for up to 5 seconds (queries included), and is then synced
# and read again. Fail closed (AGENTS.md rule 5): an empty or partly written
# journal proves nothing. A sampling error or failed scan in any reading
# fails the drill. Every journal command runs under timeout(1).
second_data_firing() {
  local run=$1 sample=$reports/data-sample firing='' log='' ended=no idfile deadline remaining
  idfile=$(reporter_firing_id)
  rm -f "$sample" "$idfile" || fail "cannot clear the previous reporter sample"
  systemctl start ti-reporter@boost.service || fail "the second reporter firing after maintenance failed"
  awk -v run="$run" '
    { line = $0; gsub(/^[[:space:]]+|[[:space:]]+$/, "", line) }
    line == "" { next }
    {
      eq = index(line, "=")
      key = substr(line, 1, eq - 1)
      if (eq == 0 || key !~ /^[A-Za-z_][A-Za-z0-9_]*$/ || key in props) { bad = 1; next }
      props[key] = substr(line, eq + 1)
    }
    END { exit !(!bad && props["ActiveState"] == "failed" && ("InvocationID" in props) && props["InvocationID"] == run) }
  ' "$sample" || fail "the second reporter firing did not sample failed ti-data.service/$run in an answer the reporter reads whole: $(cat "$sample")"
  deadline=$((SECONDS + 5))
  for _ in $(seq 10); do
    if test -z "$firing" && test -s "$idfile"; then
      firing=$(cat "$idfile") || fail "cannot read the second reporter firing's invocation"
      [[ $firing =~ ^[0-9a-f]{32}$ ]] || fail "invalid reporter invocation: $firing"
    fi
    if test -n "$firing"; then
      remaining=$((deadline - SECONDS))
      if (( remaining <= 0 )); then break; fi
      log=$(timeout --foreground --kill-after=1 "$remaining" journalctl -q _SYSTEMD_INVOCATION_ID="$firing" -o cat --no-pager) || fail "cannot read the second reporter firing's journal within 5 seconds"
      check_data_journal "$log"
      if grep -qxF "$reporter_firing_end" <<<"$log"; then
        if (( SECONDS < deadline )); then ended=yes; fi
        break
      elif [[ $? != 1 ]]; then
        fail "cannot scan the second reporter firing's journal for its end line"
      fi
    fi
    if (( SECONDS >= deadline )); then break; fi
    sleep 0.5
  done
  test -n "$firing" || fail "the second reporter firing recorded no invocation within 5 seconds"
  test "$ended" = yes || fail "the second reporter firing's journal has no end line within 5 seconds: $log"
  # The end line comes from its own process, and journald does not order
  # separate streams: sync it and read the firing's journal once more, so the
  # reporter's own lines are stored before their absence is trusted.
  timeout --foreground --kill-after=1 10 journalctl --sync || fail "cannot sync the journal after the second reporter firing"
  log=$(timeout --foreground --kill-after=1 10 journalctl -q _SYSTEMD_INVOCATION_ID="$firing" -o cat --no-pager) || fail "cannot read the second reporter firing's journal"
  check_data_journal "$log"
  grep -qxF "$reporter_firing_end" <<<"$log" || fail "the second reporter firing's journal lost its end line after the sync: $log"
}

# rehearse_data_hold: the data job's failure is operational at every hour
# (docs/manual/alerts-and-dashboard.md, the `<host>: <unit> failed` row), so a
# window holds it whatever the clock says: this is the hold rehearsed during
# a session too. A stand-in ti-data.service that refuses carries the real
# unit's OnFailure= line, as in inside-systemd.sh; the real unit is put back
# and the record cleared afterwards.
rehearse_data_hold() {
  local stand=/usr/local/lib/ti-data-probe dropin=/etc/systemd/system/ti-reporter@boost.service.d
  local ondata
  ondata=$(grep -x 'OnFailure=.*' /deploy/systemd/ti-data.service) || fail "the data job's unit names no OnFailure="
  cat >/etc/systemd/system/ti-data.service <<UNIT
[Unit]
Description=Stand-in data job (rehearsal): fails as the real one can
$ondata

[Service]
Type=oneshot
# systemd disables a oneshot's start timeout by default; bound it.
TimeoutStartSec=20s
ExecStart=/bin/sh -c 'echo "ti-data: HTTP 403 for session 2026-10-23, marker-W" >&2; exit 1'
UNIT
  install -D -m 0755 /deploy/rehearsal/data-sample.sh "$stand/systemctl"
  install -d "$dropin"
  cat >"$dropin/data-sample.conf" <<UNIT
[Service]
Environment=PATH=$stand:/usr/bin:/bin
ExecStopPost=/bin/echo $reporter_firing_end
ExecStopPost=/bin/sh -c 'echo "\$\$INVOCATION_ID" >$(reporter_firing_id)'
UNIT
  systemctl daemon-reload
  data_window "$1" /run/ti-maintenance/maintenance.json
  systemctl reset-failed ti-data.service
  rm -f "$dropin/data-sample.conf" "$stand/systemctl" "$reports/data-sample" "$(reporter_firing_id)"
  cp /deploy/systemd/ti-data.service /etc/systemd/system/ti-data.service
  rm -f "$reports/unit-failures.json"
  systemctl daemon-reload
  pass "the failed data job stays silent until maintenance $1 and pages each channel once"
}

# Exercise both ways a hold ends (docs/manual/alerts-and-dashboard.md,
# "Maintenance windows"). The expiry window outlasts the slowest start the
# drill accepts (the stand-in's TimeoutStartSec=, 20 seconds; a start that
# ends by that timeout is Result=timeout and fails the drill) plus the hook's
# full 15-second deadline, so the hook always holds inside it.
data_window() {
  local mode=$1 marker=$2 duration=10m before until_time data_run key held left original rc=0 result writes0 sent0
  if test "$mode" = expiry; then duration=40s; fi
  before=$(instances)
  window_baseline
  ti-maintenance start "$duration" >/dev/null || fail "ti-maintenance start failed"
  # The marker's bytes as written, kept whole: a $(cat) copy drops trailing
  # newlines and so would miss a reader that changed them.
  original=$(mktemp) || fail "cannot make a copy of the data window"
  cp "$marker" "$original" || fail "cannot read the data window"
  until_time=$(window_until "$marker") || fail "cannot read the data window's end"
  # The stand-in's own TimeoutStartSec= ends a stalled start inside 30 seconds;
  # only its refusal (Result=exit-code) is the failure rehearsed.
  # A timeout(1) error or signal leaves Result untrusted, even if a previous
  # invocation failed as expected (coreutils timeout, "Exit status").
  timeout --foreground --kill-after=1 30 systemctl start ti-data.service 2>/dev/null || rc=$?
  test "$rc" -ne 0 || fail "the stand-in data job did not fail"
  test "$rc" -lt 124 || fail "systemctl start ti-data.service failed with status $rc (30-second limit)"
  result=$(timeout --foreground --kill-after=1 5 systemctl show -p Result --value ti-data.service) || fail "cannot read the data job's result"
  test "$result" = exit-code || fail "the stand-in data job ended with Result=$result, not its refusal"
  wait_hook "$((before + 1))" ti-unit-failed@ti-data.service.service
  data_run=$(timeout --foreground --kill-after=1 5 systemctl show -p InvocationID --value ti-data.service) || fail "cannot read the data job invocation"
  [[ $data_run =~ ^[0-9a-f]{32}$ ]] || fail "invalid data job invocation: $data_run"
  key="unit-failed:ti-data.service/$data_run"
  check_window_pages 0 "data hook inside maintenance"
  held=$(held_at "$key" "$until_time") || fail "cannot read the data hook's record"
  test -n "$held" || fail "the hook did not hold $key"
  case $mode in
    end)
      systemctl start ti-reporter@boost.service || fail "the reporter's firing with the data job held failed"
      check_window_pages 0 "data reporter inside maintenance"
      held_at "$key" "$until_time" "$held" >/dev/null || fail "the reporter did not refresh the hold on $key"
      ti-maintenance end >/dev/null || fail "ti-maintenance end failed" ;;
    expiry)
      left=$(ti-maintenance left) || fail "cannot read time left in the window"
      [[ $left =~ ^[1-9][0-9]?$ && $left -le 40 ]] || fail "no open expiry window after the hold: $left"
      sleep "$((left + 1))"
      ti-maintenance status | grep -qx 'maintenance window closed' || fail "the window did not expire"
      check_window_pages 0 "before the first firing after expiry"
      cmp -s "$marker" "$original" || fail "a reader removed or changed the expired marker before the release firing" ;;
    *) fail "unknown maintenance drill: $mode" ;;
  esac
  systemctl start ti-reporter@boost.service || fail "the reporter's firing after maintenance failed"
  check_window_delivery ti-data.service "$key" operational
  second_data_firing "$data_run"
  check_window_pages 1 "second firing with the data job still failed"
  # The second firing posts nothing, and must keep the deliveries that stop
  # the next one paging again (cmd/reporter/unitfailed.go).
  check_window_delivery ti-data.service "$key" operational recheck
  if test "$mode" = expiry; then
    cmp -s "$marker" "$original" || fail "a reader removed or changed the expired marker"
  fi
  rm -f "$original"
}

# rehearse_window_expiry: a window that expires on its own: nobody ends it,
# and it holds nothing after, at any hour (with no window open, the failure
# pages either way).
rehearse_window_expiry() {
  local marker=/run/ti-maintenance/maintenance.json n
  new_episode
  rehearse_data_hold expiry
  n=$(($(instances) + 1))
  window_baseline
  fail_engine
  wait_hook "$n" "$hook"
  check_window_pages 1 "failure after maintenance expired"
  ti-maintenance status | grep -q 'maintenance window closed' || fail "ti-maintenance status calls the expired window open"
  test -e "$marker" || fail "the hook removed the expired marker: no reader removes one, so a start in flight is never undone"
  pass "a window that expires on its own holds nothing after its expiry, and no reader removes the marker"
}

# rehearse_capital_safety_in_window: the engine is Halted (the drill in
# first-day.sh); a reporter firing inside a window pages it all the same.
rehearse_capital_safety_in_window() {
  local push0 ntfy0
  push0=$(pushover_pages)
  ntfy0=$(ntfy_pages)
  ti-maintenance start 10m >/dev/null || fail "ti-maintenance start failed"
  systemctl start ti-reporter@boost.service || fail "the reporter's firing inside a window failed"
  ti-maintenance end >/dev/null || fail "ti-maintenance end failed"
  test "$(pushover_pages)" -gt "$push0" || fail "a Halted engine did not page Pushover inside a window"
  test "$(ntfy_pages)" -gt "$ntfy0" || fail "a Halted engine did not page ntfy inside a window"
  decoded_bodies | grep -qi 'halted' || fail "the pages inside the window do not say the engine is Halted; the last was: $(last_page)"
  pass "a Halted engine pages inside a maintenance window, as a capital-safety alert always does"
}
