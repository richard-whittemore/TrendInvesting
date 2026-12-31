#!/bin/bash
# Tests for deploy/maintenance.sh (the server's `ti-maintenance`): the
# marker it writes, its default and its 30-minute maximum, `end`, `status`,
# and a marker that is past its expiry reading as closed and staying where it
# is (no reader removes a marker). The one canonical layout is judged over the
# fixtures that marker_test.go judges too.
# The marker is a temporary file and the time is fixed with
# TI_MAINTENANCE_NOW; no root, no systemd.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/../.." && pwd)
script=$repo/deploy/maintenance.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export TI_MAINTENANCE_FILE=$work/maintenance.json TI_MAINTENANCE_NO_ROOT=1
# The script needs flock(1); a machine without it (the Mac the tests run on)
# gets the stand-in beside this file.
if ! command -v flock >/dev/null 2>&1; then PATH=$here/stubs:$PATH; export PATH; fi
failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }
expect() { if test "$2" != "$3"; then fail "$1: want '$2', got '$3'"; fi; }
run() { TI_MAINTENANCE_NOW=$1 bash "$script" "${@:2}"; }
t0=1793200000 # a fixed instant
field() { sed -n 's/.*"'"$1"'":\([0-9]*\).*/\1/p' "$TI_MAINTENANCE_FILE"; }

# The rehearsal's independent engine classification (internal/report/paging_test.go,
# TestPagingSessionNear). A hook can record a hold in UTC just before the
# New York clock crosses 05:30 while systemd finishes the hook.
# shellcheck source=deploy/rehearsal/maintenance-window.sh
. "$here/maintenance-window.sh"
expect "trading day" capital-safety "$(engine_class 2026-10-30T10:00:00-04:00)"
expect "Christmas" operational "$(engine_class 2026-12-25T10:00:00-05:00)"
expect "Saturday" operational "$(engine_class 2026-10-31T08:00:00-04:00)"
expect "before 05:30" operational "$(engine_class 2026-10-30T05:29:59-04:00)"
expect "at 05:30" capital-safety "$(engine_class 2026-10-30T05:30:00-04:00)"
expect "early close" capital-safety "$(engine_class 2026-11-27T15:00:00-05:00)"
expect "nanosecond hold record" capital-safety "$(engine_class 2026-10-30T13:29:59.123456789Z)"
expect "at 16:00" operational "$(engine_class 2026-10-30T16:00:00-04:00)"
expect "crossing 05:30" retry "$(engine_class 2026-10-30T05:29:59-04:00 2026-10-30T09:29:59Z 2026-10-30T05:30:00-04:00)"
expect "crossing 05:30 after a valid hold" retry "$(engine_class --held 2026-10-30T09:29:59Z 2026-10-30T05:29:59-04:00 2026-10-30T05:30:00-04:00)"
expect "a stale hold cannot turn two near readings into a retry" capital-safety "$(engine_class --held 2026-10-30T09:29:59Z 2026-10-30T05:30:00-04:00 2026-10-30T05:30:01-04:00)"
if engine_class --held 2026-10-30T09:30:00Z 2026-10-30T05:29:59-04:00 2026-10-30T05:30:01-04:00 >"$work/out" 2>&1; then
  fail "a capital-safety hold was lost to a boundary retry"
fi
grep -q 'capital-safety hold' "$work/out" || fail "did not identify the forbidden hold"
expect "weekend beyond calendar" operational "$(engine_class 2099-01-04T15:00:00Z)"
expect "before hours beyond calendar" operational "$(engine_class 2099-01-05T10:29:59Z)"
expect "after hours beyond calendar" operational "$(engine_class 2099-01-05T21:00:00Z)"
if engine_class 2099-01-05T15:00:00Z >"$work/out" 2>&1; then fail "accepted an unavailable NYSE calendar"; fi
grep -q 'NYSE calendar unavailable' "$work/out" || fail "did not identify the unavailable calendar"
for bad in nonsense 2026-10-30T09:30:00; do
  if engine_class "$bad" >"$work/out" 2>&1; then fail "accepted invalid reading $bad"; fi
  if grep -q 'NYSE calendar unavailable' "$work/out"; then fail "blamed the calendar for $bad"; fi
done
# The record readers decode strictly (cmd/reporter/main.go, the strict state
# decoder): a duplicate member would hide a capital-safety hold behind an
# operational one, and a hold names its window's end (cmd/reporter/maintenance.go).
reports=$work/reports
mkdir -p "$reports"
hk='unit-failed:ti-engine@boost.service/abc'
printf '{"keys":[],"sent":{"held:2026-10-30T09:40:00Z|%s":"2026-10-30T09:30:00Z","held:2026-10-30T09:40:00Z|%s":"2026-10-30T09:29:59Z"}}' "$hk" "$hk" >"$reports/unit-failures.json"
if held_at "$hk" 2026-10-30T09:40:00Z >/dev/null 2>&1; then fail "held_at accepted a duplicate hold member"; fi
printf '{"keys":[],"sent":{"held:bad|%s":"2026-10-30T09:29:59Z"}}' "$hk" >"$reports/unit-failures.json"
if held_at "$hk" 2026-10-30T09:40:00Z >/dev/null 2>&1; then fail "held_at accepted a malformed window end"; fi
printf '{"keys":[],"sent":{"held:2026-10-30T09:40:00Z|%s":"2026-10-30T09:29:59Z"}}' "$hk" >"$reports/unit-failures.json"
if held_at "$hk" 2026-10-30T09:20:00Z >/dev/null 2>&1; then fail "held_at accepted another window's end"; fi

# A session boundary can discard the attempt only after the reporter could
# read the whole record (cmd/reporter/unitfailed.go, loadUnitRecord).
boundary_class() {
  local held
  held=$(held_at "$hk" 2026-10-30T09:40:00Z) || return 1
  engine_class --held "$held" 2026-10-30T05:29:59-0400 2026-10-30T05:30:00-0400
}
expect "boundary with a valid hold" retry "$(boundary_class)"
# The clocks alone give retry even if the reader drops the hold. Check the
# recorded time on both sides of 05:30 before judging the boundary crossing
# (docs/manual/alerts-and-dashboard.md, "What backs this").
check_fractional_hold() {
  local at=$1
  printf '{"keys":[],"sent":{"held:2026-10-30T09:40:00Z|%s":"%s"}}' "$hk" "$at" >"$reports/unit-failures.json"
  expect "held_at for $at" "$at" "$(held_at "$hk" 2026-10-30T09:40:00Z)"
}
for fraction in 1 12 123 1234 12345 123456 1234567 12345678 123456789; do
  check_fractional_hold "2026-10-30T09:29:59.${fraction}Z"
  expect "boundary hold with ${#fraction} fractional digits" retry "$(boundary_class)"
  capital_at=2026-10-30T09:30:00.${fraction}Z
  check_fractional_hold "$capital_at"
  if boundary_class >"$work/out" 2>&1; then fail "boundary retry accepted capital-safety hold at $capital_at"; fi
  expect "boundary refusal" "capital-safety hold at $capital_at" "$(cat "$work/out")"
done
for fields in '"baselines":{}' '"keys":["broken"]' '"keys":[],"baselines":null' '"keys":[],"repeats":{"runs|old":-1}'; do
  printf '{%s,"sent":{"held:2026-10-30T09:40:00Z|%s":"2026-10-30T09:29:59Z"}}' "$fields" "$hk" >"$reports/unit-failures.json"
  if boundary_class >/dev/null 2>&1; then fail "boundary retry discarded invalid record with $fields"; fi
done

# Even if the diagnostic times out, failed starts must reach the shared
# handler and report the original failure (AGENTS.md rule 5).
sed -n '/^fail() {$/,/^}/p' "$here/inside-systemd.sh" >"$work/diagnostic.sh"
cat >>"$work/diagnostic.sh" <<'STUB'
systemctl() { return 1; }
ti-maintenance() { :; }
pushover_pages() { echo 0; }
ntfy_pages() { echo 0; }
journalctl() { echo "unbounded journal"; }
timeout() {
  [[ $1 = --foreground && $2 = --kill-after=1 && $3 = 10 && $4 = journalctl ]] || exit 2
  echo "diagnostic timed out"
  return 124
}
STUB
check_diagnostic() {
  local rc=0
  bash -eu "$work/caller.sh" >"$work/out" 2>&1 || rc=$?
  expect "$1 diagnostic exit" 1 "$rc"
  grep -qxF "REHEARSAL FAIL: $1" "$work/out" || fail "lost original failure: $(cat "$work/out")"
  grep -qx 'diagnostic timed out' "$work/out" || fail "missing bounded diagnostic for $1"
}
for job in reporter "data job" "IRA data job"; do
  cp "$work/diagnostic.sh" "$work/caller.sh"
  sed -n "/^systemctl start .* || fail \"the $job's firing with no run.env failed/p" "$here/inside-systemd.sh" >>"$work/caller.sh"
  check_diagnostic "the $job's firing with no run.env failed"
done
cp "$work/diagnostic.sh" "$work/caller.sh"
sed -n '/^rehearse_capital_safety_in_window()/,/^}/p' "$here/maintenance-window.sh" >>"$work/caller.sh"
echo rehearse_capital_safety_in_window >>"$work/caller.sh"
check_diagnostic "the reporter's firing inside a window failed"

sed -n '/^check_data_journal()/,/^second_data_firing()/p' "$here/maintenance-window.sh" |
  grep -F 'AGENTS.md rule 5' >/dev/null || fail "journal check lacks its fail-closed source"

# Only the resolve-only query made by the second firing counts
# (cmd/reporter/unitfailed.go, showUnit). A sample from the first is stale.
# The answer is judged whole, as report.ParseSystemdShow judges it (a repeated
# property or a line with no '=' voids it), and a sampling error the firing
# logged for the data job means it decided nothing (unitStep: soft).
sample_case() (
  local fault=$1 run=0123456789abcdef0123456789abcdef
  local reporter_run=fedcba9876543210fedcba9876543210
  local sample=$reports/data-sample
  # "id-bad": the firing records something that is no invocation ID, and the
  # journal would answer for it, so only the drill's own check can refuse it.
  if test "$fault" = id-bad; then reporter_run=not-an-invocation; fi
  fail() { echo "FAIL: $*" >&2; exit 1; }
  rm -f "$reports/reporter-firing"
  printf 'ActiveState=failed\nInvocationID=%s\n' "$run" >"$sample"
  # A finished oneshot is unloaded, so systemctl show reads its InvocationID
  # back empty; the firing's own ExecStopPost= records it instead
  # ("no-firing": it recorded nothing).
  systemctl() {
    case "$*" in
      "show -p InvocationID --value ti-reporter@boost.service") echo; return ;;
      "start ti-reporter@boost.service")
        case $fault in
          no-firing|id-late) ;;
          *) echo "$reporter_run" >"$reports/reporter-firing" ;;
        esac ;;
      *) fail "unexpected systemctl $*" ;;
    esac
    case $fault in
      skipped) return 0 ;;
      inactive) echo ActiveState=inactive >"$sample" ;;
      *) echo ActiveState=failed >"$sample" ;;
    esac
    case $fault in
      duplicate) printf 'SubState=failed\nSubState=dead\n' >>"$sample" ;;
      malformed) echo 'SubState failed' >>"$sample" ;;
      bad-name) echo 'Sub-State=failed' >>"$sample" ;;
      *) echo '  SubState=failed  ' >>"$sample" ;;
    esac
    if test "$fault" = other; then echo InvocationID=other; else echo "InvocationID=$run"; fi >>"$sample"
  }
  # The journal is read again, a bounded number of times, until the firing's
  # end line is there: "late" shows it only at the third read.
  # Each read runs in a command substitution, so the count is kept in a file.
  local naps=0 reads=$reports/journal-reads
  : >"$reads"
  # "id-late": the recorded ID appears only during the second wait.
  # "overrun": the first wait outlasts the 5 seconds.
  sleep() {
    naps=$((naps + 1)); test "$naps" -le 10 || fail "the journal wait is not bounded"
    if test "$fault" = overrun; then SECONDS=$((SECONDS + 6)); fi
    if test "$fault" = id-late && test "$naps" -eq 2; then echo "$reporter_run" >"$reports/reporter-firing"; fi
  }
  # "unsynced": the reporter's error is stored only once journald is synced,
  # after the end line was read. "sync-fails": the sync itself fails;
  # "reread-fails": the read after the sync fails.
  local synced=$reports/journal-synced
  rm -f "$synced"
  # Check the real budget, then shorten it for the TERM-resistant stand-in.
  # Only its own process may be stopped (docs/development.md, "Ending processes").
  timeout() {
    local stage=read
    [[ $1 = --foreground && $2 = --kill-after=1 && $4 = journalctl ]] || fail "unsafe journal timeout: $*"
    if test "$5" = --sync; then stage=sync; elif test -e "$synced"; then stage=reread; fi
    if test "$stage" = read; then
      [[ $3 =~ ^[1-5]$ ]] || fail "invalid polling budget: $*"
    else
      test "$3" = 10 || fail "invalid $stage budget: $*"
    fi
    if test "$fault" = "stall-$stage"; then
      command timeout "$1" "$2" 1 bash -c 'trap "" TERM; echo ready; exec sleep 6' >"$reports/stalled"
      return
    fi
    shift 3
    "$@"
  }
  # Called through the timeout stand-in above.
  # shellcheck disable=SC2329
  journalctl() {
    if test "$*" = --sync; then
      if test "$fault" = sync-fails; then return 1; fi
      : >"$synced"; return 0
    fi
    test "$*" = "-q _SYSTEMD_INVOCATION_ID=$reporter_run -o cat --no-pager" || fail "unexpected journalctl $*"
    echo >>"$reads"
    if test "$fault" = reread-fails && test -e "$synced"; then return 1; fi
    if test "$fault" = unsynced && test -e "$synced"; then
      echo "reporter: a resolve-only unit's (a job's or the Gateway port guard's) page or resolve could not be completed and is retried at the next firing: reporter: systemctl show ti-data.service failed or its answer was unreadable: exit status 1"
    fi
    if test "$fault" = empty; then return 0; fi
    # "emptied": the journal holds nothing after the sync. "soft-then-gone":
    # the error is read while waiting and is gone from the read after the sync.
    if test "$fault" = emptied && test -e "$synced"; then return 0; fi
    if test "$fault" = soft-before-end && test "$(wc -l <"$reads")" -eq 1; then
      echo "reporter: a resolve-only unit's page or resolve could not be completed: reporter: systemctl show ti-data.service failed"
      return 0
    fi
    if test "$fault" = soft-then-gone && ! test -e "$synced"; then
      echo "reporter: a resolve-only unit's page or resolve could not be completed: reporter: systemctl show ti-data.service failed"
    fi
    if test "$fault" = overrun && test "$(wc -l <"$reads")" -eq 1; then return 0; fi
    if test "$fault" = late && test "$(wc -l <"$reads")" -lt 3; then echo "reporter: heartbeat withheld"; return 0; fi
    if test "$fault" = soft; then
      echo "reporter: a resolve-only unit's (a job's or the Gateway port guard's) page or resolve could not be completed and is retried at the next firing: reporter: systemctl show ti-data.service failed or its answer was unreadable: exit status 1"
    fi
    if test "$fault" = journal; then return 1; fi
    echo "$reporter_firing_end"
  }
  # Fail only the journal scanner, leaving the systemctl sample parser intact.
  awk() {
    if [[ $fault = scanner && $* = *"resolve-only unit"* ]]; then return 2; fi
    command awk "$@"
  }
  # Only the first end-line scan errors. A late scan finds the line after the deadline.
  local scans=0
  grep() {
    scans=$((scans + 1))
    if test "$fault" = end-scan && test "$scans" = 1; then return 2; fi
    if test "$fault" = late-end; then SECONDS=$((SECONDS + 6)); fi
    command grep "$@"
  }
  second_data_firing "$run"
)
sample_case ok || fail "refused a fresh failed sample"
sample_case late || fail "refused a firing whose end line reached the journal late"
sample_case id-late || fail "refused a firing whose invocation was recorded late"
for fault in skipped inactive other duplicate malformed bad-name soft journal no-firing empty unsynced sync-fails reread-fails id-bad emptied soft-then-gone soft-before-end scanner end-scan late-end; do
  if sample_case "$fault" 2>/dev/null; then fail "accepted a second firing with sample $fault"; fi
done
for stage in read sync reread; do
  : >"$reports/stalled"
  began=$(date +%s)
  rc=0
  sample_case "stall-$stage" 2>/dev/null || rc=$?
  expect "journal $stage stall" ready "$(cat "$reports/stalled")"
  expect "journal $stage failure" 1 "$rc"
  test "$(($(date +%s) - began))" -le 4 || fail "stalled journal $stage outlasted timeout"
done

if sample_case overrun 2>/dev/null; then fail "accepted a late journal"; fi
expect "journal reads before timeout" 1 "$(awk 'END {print NR}' "$reports/journal-reads")"

# The reporter's PATH leads with the probe and then the real systemctl.
mkdir "$work/probe" "$work/real"
cat >"$work/real/systemctl" <<'STUB'
#!/bin/bash
printf 'ActiveState=failed\nSubState=failed\nInvocationID=abc\n'
exit "$result"
STUB
chmod +x "$work/real/systemctl"
sample_probe() {
  PATH="$work/probe:$work/real:$PATH" TI_REPORTS_DIR="$reports" result=$1 bash "$here/data-sample.sh" show -p ActiveState -p SubState -p InvocationID "$2" >"$work/answer"
}
rm -f "$reports/data-sample"
sample_probe 0 ti-data@trad-ira.service || fail "probe did not forward the IRA query"
if sample_probe 1 ti-data.service; then fail "probe masked a systemctl failure"; fi
test ! -e "$reports/data-sample" || fail "probe recorded a different unit or a failed query"
sample_probe 0 ti-data.service || fail "probe refused a good answer"
grep -qx 'InvocationID=abc' "$work/answer" || fail "probe omitted the invocation"
cmp -s "$work/answer" "$reports/data-sample" || fail "probe changed the answer"

# The stand-in numbers issues in creation order (github_standin.py).
# One older issue precedes this drill. Simulate a write and a resolved
# incident independently (docs/manual/alerts-and-dashboard.md, "Maintenance windows").
incident_fixture() {
  probe=$reports
  issues0=1
  posts0=0
  printf '%s\n' 'POST /gh/repos/owner/repo/issues' >"$probe/posts.github"
  python3() {
    if test "${2:-}" = /deploy/rehearsal/github_standin.py; then
      test "$*" = "-I /deploy/rehearsal/github_standin.py 2 $expected_key" && test "$fault" != resolved
    else
      command python3 "$@"
    fi
  }
}
incident_delivery() {
  echo 'POST /gh/repos/owner/repo/issues' >>"$probe/posts.github"
  # pageRun stamps all three channels, and remindRun uses those stamps
  # (cmd/reporter/unitfailed.go). Keep all four keys even if sent is lost.
  # The minute bound matters where fromisoformat normalises +00:99
  # (Python 3.9/3.10). Require the same diagnostic even where parsing raises.
  python3 -I - "$reports/unit-failures.json" "$probe/posts.pages" "$1" "$expected_key" "${2:-operational}" "${fault:-ok}" <<'PY'
from datetime import datetime, timedelta, timezone
import hashlib, json, sys, time
record, pages, unit, key, kind, fault = sys.argv[1:]
title = f"host: {unit} failed"
body = f"The unit {unit} is failed now."
marker = "<!-- ti-alert-key:" + hashlib.sha256(key.encode()).hexdigest() + " -->"
with open(pages, "w") as log:
    for row in [
        ["/rehearsal", body],
        ["/1/messages.json", f"title={title}&message={title}%0AAlert: {key}"],
        ["/gh/repos/owner/repo/issues", json.dumps({"title": title, "body": body + "\n" + marker})],
    ]:
        print(json.dumps(row), file=log)
channels = [name + "|" + key for name in ("ntfy", "pushover", "github-issues")]
receipt = f"receipt:pushover:-:{int(time.time())}:{kind}|{key}"
sent = datetime.now(timezone.utc).isoformat()
if fault == "bad-offset":
    sent = (datetime.now(timezone.utc) + timedelta(minutes=99)).strftime("%Y-%m-%dT%H:%M:%S+00:99")
# Bookkeeping can exist without a delivery key (cmd/reporter/main.go, sendBookkeeping).
with open(record, "w") as out:
    json.dump({"keys": channels + [receipt], "sent": dict.fromkeys(channels + ["observed|" + key], sent)}, out)
PY
}
incident_firing() {
  case $fault in
    discarded) : >"$reports/unit-failures.json" ;;
    lost-times|changed-time|bad-time|orphaned-send-time|receipt-time|cancel-time|null-observed|bad-run)
      python3 -I - "$reports/unit-failures.json" "$fault" "$expected_key" <<'PY'
from datetime import datetime, timedelta
import json, sys
path, fault, key = sys.argv[1:]
with open(path) as src:
    state = json.load(src)
if fault == "lost-times":
    del state["sent"]
elif fault == "null-observed":
    state["sent"]["observed|" + key] = None
elif fault == "bad-run":
    state["sent"]["run:abc|" + key] = "bad"
elif fault == "orphaned-send-time":
    state["sent"]["ntfy|" + key + "-other"] = state["sent"]["ntfy|" + key]
elif fault in ("receipt-time", "cancel-time"):
    receipt = state["keys"][-1]
    if fault == "cancel-time":
        receipt = receipt.replace("receipt:", "cancel:", 1)
    state["sent"][receipt] = state["sent"]["ntfy|" + key]
else:
    name = "ntfy|" + key
    state["sent"][name] = "bad" if fault == "bad-time" else (datetime.fromisoformat(state["sent"][name]) - timedelta(seconds=1)).isoformat()
with open(path, "w") as out:
    json.dump(state, out)
PY
      ;;
    patch) echo 'PATCH /gh/repos/owner/repo/issues/2' >>"$probe/posts.github" ;;
    label) echo 'POST /gh/repos/owner/repo/issues/2/labels' >>"$probe/posts.github" ;;
  esac
}

# Advance a fixed clock past a held failure, without ending the window
# (docs/manual/alerts-and-dashboard.md, "Maintenance windows").
expiry_case() (
  local fault=$1 clock=$t0 fired=0 silent_hook=no delivered=0
  local invocation=0123456789abcdef0123456789abcdef
  local marker=$TI_MAINTENANCE_FILE
  fail() { echo "FAIL: $*" >&2; exit 1; }
  rm -f "$marker" "$reports/unit-failures.json"
  ti-maintenance() {
    test "$1" != end || fail "expiry closed by hand"
    run "$clock" "$@"
  }
  local expected_key=unit-failed:ti-data.service/$invocation
  window_baseline() { incident_fixture; }
  instances() { echo 0; }
  systemctl() {
    case "$*" in
      # "slow": the start takes the stand-in unit's whole TimeoutStartSec= (20 s).
      "start ti-data.service")
        ti-maintenance is-open || fail "failure outside window"
        if test "$fault" = slow; then clock=$((clock + 20)); fi
        return 1 ;;
      "show -p Result --value ti-data.service")
        case $fault in timeout-*|stall-start) fail "read Result after a failed timeout" ;; esac
        if test "$fault" = timed-out; then echo timeout; else echo exit-code; fi
        test "$fault" != fail-Result ;;
      "show -p InvocationID --value ti-data.service")
        echo "$invocation"
        test "$fault" != fail-InvocationID ;;
      "start ti-reporter@boost.service")
        if ti-maintenance is-open; then fail "reporter fired before expiry"; fi
        fired=$((fired + 1))
        incident_delivery ti-data.service
        if test "$fault" = removed; then rm -f "$marker"; fi
        # A trailing newline is a changed marker; a $(cat) snapshot hides it.
        if test "$fault" = trailing; then printf '\n' >>"$marker"; fi ;;
      *) fail "unexpected systemctl $*" ;;
    esac
  }
  wait_hook() {
    test "$*" = "1 ti-unit-failed@ti-data.service.service" || fail "wrong hook"
    # The hook may take its whole 15-second deadline, and must hold inside the window.
    if test "$fault" = slow; then clock=$((clock + 15)); fi
    ti-maintenance is-open || fail "the window expired before the hook's deadline"
    if test "$fault" = missing; then echo '{"keys":[]}' >"$reports/unit-failures.json"; return; fi
    printf '{"keys":[],"sent":{"held:%s|unit-failed:ti-data.service/%s":"2026-10-28T15:06:41Z"}}' \
      "$(window_until "$marker")" "$invocation" >"$reports/unit-failures.json"
  }
  check_window_pages() {
    if test "$2" = "ti-data.service delivery"; then
      test "$fired" = 1 || fail "wrong release"
      delivered=$((delivered + 1))
    elif test "$1" = 0; then
      test "$fault" != paged || fail "hook paged before expiry"
      silent_hook=yes
    fi
  }
  sleep() {
    test "$silent_hook" = yes || fail "no silent hook before expiry"
    if test "$fault" != early; then clock=$((clock + $1)); fi
    if test "$fault" = touched; then printf '\n' >>"$marker"; fi
  }
  # Check the full budget, then shorten it for a systemctl that ignores TERM
  # (docs/development.md, "Ending processes").
  timeout() {
    case $fault in timeout-*) return "${fault#timeout-}" ;; esac
    local stage answer=''
    case "$*" in
      "--foreground --kill-after=1 30 systemctl start ti-data.service") stage=start ;;
      "--foreground --kill-after=1 5 systemctl show -p Result --value ti-data.service") stage=Result; answer=exit-code ;;
      "--foreground --kill-after=1 5 systemctl show -p InvocationID --value ti-data.service") stage=InvocationID; answer=$invocation ;;
      *) fail "unsafe data timeout: $*" ;;
    esac
    if test "$fault" = "stall-$stage"; then
      # Even a plausible answer is untrusted if the query never finishes.
      local began status=0
      began=$(date +%s)
      command timeout "$1" "$2" 1 bash -s -- "$reports/stalled" "$answer" <<'STUB' || status=$?
trap "" TERM
echo ready >"$1"
if test -n "$2"; then echo "$2"; fi
exec sleep 6
STUB
      echo "$(($(date +%s) - began))" >"$reports/elapsed"
      return "$status"
    fi
    shift 3
    "$@"
  }
  second_data_firing() {
    test "$1" = "$invocation" || fail "wrong invocation"
    incident_firing
  }
  data_window expiry "$marker" || exit 1
  test "$delivered" = 2
)
expiry_case ok || fail "refused a held data failure released at expiry"
expiry_case slow || fail "refused a slow data job start and hook inside the expiry window"
for rc in 124 125 126 127 137; do
  if expiry_case "timeout-$rc" 2>"$work/out"; then fail "accepted start status $rc"; fi
  grep -Fq "systemctl start ti-data.service failed with status $rc" "$work/out" || fail "wrong start refusal for $rc: $(cat "$work/out")"
done
for stage in start Result InvocationID; do
  case $stage in
    start) reason="systemctl start ti-data.service failed with status" ;;
    Result) reason="cannot read the data job's result" ;;
    InvocationID) reason="cannot read the data job invocation" ;;
  esac
  if test "$stage" != start; then
    if expiry_case "fail-$stage" 2>"$work/out"; then fail "accepted a failed data $stage query"; fi
    grep -Fq "$reason" "$work/out" || fail "wrong $stage refusal: $(cat "$work/out")"
  fi
  : >"$reports/stalled"
  : >"$reports/elapsed"
  if expiry_case "stall-$stage" 2>"$work/out"; then fail "accepted a stalled data $stage"; fi
  expect "data $stage stall" ready "$(cat "$reports/stalled")"
  grep -Fq "$reason" "$work/out" || fail "wrong $stage stall refusal: $(cat "$work/out")"
  grep -qx '[0-4]' "$reports/elapsed" || fail "stalled data $stage outlasted timeout"
done
delivery_faults=(discarded patch label resolved lost-times changed-time bad-time bad-offset orphaned-send-time receipt-time cancel-time)
delivery_faults+=(null-observed bad-run)
check_refusal() {
  local reason
  case $2 in
    missing) reason="the hook did not hold" ;;
    paged) reason="hook paged before expiry" ;;
    early) reason="the window did not expire" ;;
    removed|trailing) reason="a reader removed or changed the expired marker" ;;
    touched) reason="a reader removed or changed the expired marker before the release firing" ;;
    timed-out) reason="ended with Result=timeout" ;;
    discarded|lost-times) reason="invalid ${3:-operational} delivery for" ;;
    patch|label) reason="the second firing wrote to GitHub" ;;
    resolved) reason="is missing, closed or resolved" ;;
    changed-time) reason="channel send times changed" ;;
    bad-time|bad-offset|null-observed|bad-run) reason="invalid channel send time" ;;
    orphaned-send-time) reason="send time without a matching delivery key" ;;
    receipt-time|cancel-time) reason="send time for a receipt or cancellation" ;;
  esac
  if "$@" 2>"$work/out"; then
    fail "accepted invalid $*"
  elif ! grep -Fq "$reason" "$work/out"; then
    fail "$*: expected '$reason', got $(cat "$work/out")"
  fi
}
for fault in missing paged early removed trailing touched timed-out "${delivery_faults[@]}"; do
  check_refusal expiry_case "$fault"
done
# The next firing must preserve delivery at the hook or on release
# (docs/manual/alerts-and-dashboard.md, "Maintenance windows").
engine_case() (
  local fault=$1 kind=$2 firings=0 record=$reports/unit-failures.json
  local engine=ti-engine@boost.service hook=ti-unit-failed@ti-engine@boost.service.service
  fail() { echo "FAIL: $*" >&2; exit 1; }
  note() { :; }
  pass() { :; }
  instances() { echo 0; }
  local expected_key=unit-failed:$engine/0123456789abcdef0123456789abcdef
  window_baseline() { incident_fixture; }
  ti-maintenance() { if test "$1" = status; then echo 'maintenance window open until then'; fi; }
  window_until() { echo 2026-10-28T15:21:40Z; }
  runuser() { :; }
  ny_clock() { echo 2026-10-31T08:00:00-04:00; }
  fail_engine() { :; }
  wait_hook() { if test "$kind" = capital-safety; then incident_delivery "$engine" "$kind"; fi; }
  run_of() { echo 0123456789abcdef0123456789abcdef; }
  engine_class() { echo "$kind"; }
  held_at() {
    if test "$kind" = operational && test "$firings" -lt 2; then echo "2026-10-28T15:06:4${firings}Z"; fi
  }
  systemctl() {
    test "$*" = "start ti-reporter@boost.service" || fail "unexpected systemctl $*"
    firings=$((firings + 1))
    case "$kind:$firings" in
      operational:2) incident_delivery "$engine" ;;
      operational:3|capital-safety:1) incident_firing ;;
    esac
  }
  check_window_pages() { :; }
  rm -f "$record"
  rehearse_engine_window || exit 1
  if test "$kind" = capital-safety; then test "$firings" = 1; else test "$firings" = 3; fi
)
for kind in operational capital-safety; do
  engine_case ok "$kind" || fail "refused a valid $kind engine delivery"
  for fault in "${delivery_faults[@]}"; do
    check_refusal engine_case "$fault" "$kind"
  done
done

rm -f "$TI_MAINTENANCE_FILE"
rm -rf "$reports"
unset reports

# The window drills begin from a Boost Flex reader that has begun a reading
# now (internal/event/flex.go, DecodeFlexStatus: a known state, checked_at in
# whole seconds), so the reporter's missing-reading alert
# (docs/manual/reconciliation.md, "When no reading ran") is not one of the
# pages the drills count.
flex_status_now >"$work/flex-status.json" || fail "flex_status_now failed"
python3 - "$work/flex-status.json" <<'PY2' || fail "flex_status_now does not write a reading begun now: $(cat "$work/flex-status.json")"
import json, sys
from datetime import datetime, timezone
status = json.load(open(sys.argv[1]))
assert set(status) == {"state", "checked_at"}, status
assert status["state"] == "running", status
assert status["checked_at"].endswith("Z") and "." not in status["checked_at"], status
at = datetime.fromisoformat(status["checked_at"].replace("Z", "+00:00"))
assert 0 <= (datetime.now(timezone.utc) - at).total_seconds() < 60, status
PY2

# The default is 15 minutes.
run $t0 start --replace >"$work/out" 2>&1 || fail "start with no duration failed: $(cat "$work/out")"
expect "default expiry" $((t0 + 900)) "$(field until_unix)"
expect "opened" "$t0" "$(field opened_unix)"
grep -q '"until":"' "$TI_MAINTENANCE_FILE" || fail "the marker has no until time"
expect "window end for the hold" 2026-10-28T15:21:40Z "$(window_until "$TI_MAINTENANCE_FILE")"
# The marker is read by the reporter user, which is not the writer.
perm=$(stat -c %a "$TI_MAINTENANCE_FILE" 2>/dev/null || stat -f %Lp "$TI_MAINTENANCE_FILE")
expect "marker mode" 644 "$perm"
# The status says it is open, and until when.
run $((t0 + 60)) status >"$work/out"
grep -q 'maintenance window open until' "$work/out" || fail "status does not say it is open: $(cat "$work/out")"
# Durations: minutes, seconds, a bare number of minutes; 30 minutes is the most.
run $t0 start --replace 10m >/dev/null; expect "10m" $((t0 + 600)) "$(field until_unix)"
run $t0 start --replace 90s >/dev/null; expect "90s" $((t0 + 90)) "$(field until_unix)"
run $t0 start --replace 7 >/dev/null; expect "7 minutes" $((t0 + 420)) "$(field until_unix)"
run $t0 start --replace 30m >/dev/null; expect "30m" $((t0 + 1800)) "$(field until_unix)"
for bad in 31m 1801s 45 0 0m -5m abc 10x 1h "" 18446744073709551617 18446744073709551617s 99999999999999999999m 000000000000000000045; do
  rm -f "$TI_MAINTENANCE_FILE"
  if run $t0 start --replace "$bad" >"$work/out" 2>&1; then fail "start '$bad' was accepted"; fi
  test ! -e "$TI_MAINTENANCE_FILE" || fail "start '$bad' wrote a marker"
done
rm -f "$TI_MAINTENANCE_FILE"
run $t0 start --replace 31m >"$work/out" 2>&1 || true
grep -q 'at most 30 minutes' "$work/out" || fail "the refusal does not say the maximum: $(cat "$work/out")"
# An expired marker reads as closed and is left in place.
run $t0 start --replace 5m >/dev/null
run $((t0 + 301)) status >"$work/out"
grep -q 'maintenance window closed' "$work/out" || fail "an expired marker was reported open: $(cat "$work/out")"
test -e "$TI_MAINTENANCE_FILE" || fail "status removed an expired marker: a reader never removes one, so a start in flight is never undone"
# end removes it, and ending nothing is not an error.
run $t0 start --replace 5m >/dev/null
run $t0 end >/dev/null
test ! -e "$TI_MAINTENANCE_FILE" || fail "end left the marker"
run $t0 end >/dev/null || fail "end with no window failed"
# start never overwrites a window that is open: it refuses (status 3) and says
# which, unless asked to --replace it; an expired one is replaced freely.
run $t0 start --replace 10m >"$work/out"
id=$(sed -n 's/^id //p' "$work/out")
set +e; run $((t0 + 1)) start 5m >"$work/out" 2>&1; rc=$?; set -e
expect "start over an open window" 3 "$rc"
grep -q "already open" "$work/out" || fail "the refusal does not say a window is open: $(cat "$work/out")"
grep -q "\"id\":\"$id\"" "$TI_MAINTENANCE_FILE" || fail "the refused start replaced the open window"
run $((t0 + 700)) start 5m >/dev/null || fail "start over an expired window was refused"
# left says how many seconds remain, 0 when none.
run $t0 start --replace 10m >/dev/null
expect "seconds left" 590 "$(run $((t0 + 10)) left)"
expect "seconds left when expired" 0 "$(run $((t0 + 700)) left)"
rm -f "$TI_MAINTENANCE_FILE"
expect "seconds left with no marker" 0 "$(run $t0 left)"
# end --id and a start that arrives between its check and its removal: the
# lock makes the start wait, so the new window is not the one removed. The
# hook (test mode only) starts it in the background right after the check.
run $t0 start --replace 10m >"$work/out"
id=$(sed -n 's/^id //p' "$work/out")
TI_MAINTENANCE_AFTER_CHECK="( TI_MAINTENANCE_NOW=$t0 bash '$script' start --replace 20m >/dev/null 2>&1 & ); sleep 1" run $t0 end --id "$id" >/dev/null || fail "end --id failed"
sleep 2
test -e "$TI_MAINTENANCE_FILE" || fail "a window started while end --id ran was removed by it"
expect "the new window's length" $((t0 + 1200)) "$(field until_unix)"
if grep -q "\"id\":\"$id\"" "$TI_MAINTENANCE_FILE"; then fail "the old window is still there"; fi
rm -f "$TI_MAINTENANCE_FILE"
# The lock has a time limit: a command that cannot get it in time says so and
# fails, so a stalled holder never blocks ti-release's cleanup for ever.
run $t0 start --replace 5m >/dev/null
( exec 9>>"$work/.lock"; flock 9; sleep 3 ) &
holder=$!
sleep 0.5
set +e; TI_MAINTENANCE_LOCK_WAIT=1 run $t0 end >"$work/out" 2>&1; rc=$?; set -e
test "$rc" -ne 0 || fail "end got the lock while another command held it"
grep -q "maintenance lock busy" "$work/out" || fail "a lock timeout does not say so: $(cat "$work/out")"
test -e "$TI_MAINTENANCE_FILE" || fail "end removed the marker without the lock"
wait "$holder"
# A window's expiry counts from when the lock is got, not from when the
# command began: the clock is the real one here, and the holder keeps the lock
# for 2 seconds.
rm -f "$TI_MAINTENANCE_FILE"
( exec 9>>"$work/.lock"; flock 9; sleep 2 ) &
holder=$!
sleep 0.3
began=$(date +%s)
TI_MAINTENANCE_NOW='' bash "$script" start --replace 1m >/dev/null || fail "start after waiting for the lock failed"
wait "$holder"
[[ $(sed -n 's/.*"opened_unix":\([0-9]*\).*/\1/p' "$TI_MAINTENANCE_FILE") -ge $((began + 1)) ]] || fail "the window opened before the lock was got: $(cat "$TI_MAINTENANCE_FILE")"
rm -f "$TI_MAINTENANCE_FILE"
# Without flock the script refuses and says what is missing; it has no fallback.
bash_bin=$(command -v bash)
set +e; TI_MAINTENANCE_FLOCK=no-such-flock "$bash_bin" "$script" status >"$work/out" 2>&1; rc=$?; set -e
{ test "$rc" -ne 0 && grep -q "flock" "$work/out"; } || fail "a missing flock is not refused with a message: $(cat "$work/out")"
# status with no marker at all (after end, or before the first start) says
# closed and succeeds; is-open agrees by its exit status.
rm -f "$TI_MAINTENANCE_FILE"
run $t0 status >"$work/out" 2>&1 || fail "status with no marker failed: $(cat "$work/out")"
grep -q 'maintenance window closed' "$work/out" || fail "status with no marker does not say closed: $(cat "$work/out")"
if run $t0 is-open >/dev/null 2>&1; then fail "is-open succeeded with no marker"; fi
run $t0 start --replace 5m >/dev/null
run $((t0 + 10)) is-open >/dev/null || fail "is-open failed inside a window"
if run $((t0 + 400)) is-open >/dev/null 2>&1; then fail "is-open succeeded past the expiry"; fi
run $t0 end >/dev/null
# status judges a marker as the reporter does: the same files, the same answers
# (internal/maintenance/testdata/markers, read by marker_test.go too).
for f in "$repo"/internal/maintenance/testdata/markers/*.json; do
  cp "$f" "$TI_MAINTENANCE_FILE"
  run 1793214000 status >"$work/out" 2>&1 || fail "status failed on $(basename "$f"): $(cat "$work/out")"
  case $(basename "$f") in
    open-*) grep -q 'maintenance window open until' "$work/out" || fail "status calls $(basename "$f") closed: $(cat "$work/out")" ;;
    *) grep -q 'maintenance window closed' "$work/out" || fail "status calls $(basename "$f") open: $(cat "$work/out")" ;;
  esac
  case $(basename "$f") in
    open-*) run 1793214000 is-open >/dev/null 2>&1 || fail "is-open calls $(basename "$f") closed" ;;
    *) if run 1793214000 is-open >/dev/null 2>&1; then fail "is-open calls $(basename "$f") open"; fi ;;
  esac
done
# A read that fails part-way is not a snapshot to trust: a cat that prints a
# whole open marker and then fails reads as no window (the failure is not
# masked by whatever runs after the read).
mkdir "$work/badcat"
printf '#!/bin/bash\n/bin/cat "$@"\nexit 1\n' >"$work/badcat/cat"
chmod +x "$work/badcat/cat"
cp "$repo/internal/maintenance/testdata/markers/open-valid.json" "$TI_MAINTENANCE_FILE"
PATH=$work/badcat:$PATH run 1793214000 status >"$work/out" 2>&1 || fail "status failed on a failing read: $(cat "$work/out")"
grep -q 'maintenance window closed' "$work/out" || fail "status trusts a marker whose read failed: $(cat "$work/out")"
if PATH=$work/badcat:$PATH run 1793214000 is-open >/dev/null 2>&1; then fail "is-open trusts a marker whose read failed"; fi
# A readable folder at the marker cannot be read as a file: no window.
rm -f "$TI_MAINTENANCE_FILE"; mkdir "$TI_MAINTENANCE_FILE"
run 1793214000 status >"$work/out" 2>&1 || fail "status failed on a folder at the marker: $(cat "$work/out")"
grep -q 'maintenance window closed' "$work/out" || fail "status trusts a folder at the marker: $(cat "$work/out")"
rmdir "$TI_MAINTENANCE_FILE"
rm -f "$TI_MAINTENANCE_FILE"
# No half-written marker is left behind.
run $t0 start --replace 5m >/dev/null
for f in "$work"/.maintenance.*; do test ! -e "$f" || fail "a half-written marker was left: $f"; done
# The marker is written by root into a folder only root can write, with no
# chown, chmod or install -m on a path another user could swap, and the file
# is created exclusively with the mode the umask gives.
if grep -v "^ *#" "$script" | grep -Eq 'chown|chmod|install -m|install .*-m '; then fail "maintenance.sh changes the owner or mode of a path by name"; fi
perm=$(stat -c %a "$TI_MAINTENANCE_FILE" 2>/dev/null || stat -f %Lp "$TI_MAINTENANCE_FILE")
expect "marker mode from the umask" 644 "$perm"
# The marker is the canonical layout, byte for byte, and names a window.
run $t0 start --replace 5m >"$work/out"
expect "the marker's layout" "{\"id\":\"$(sed -n 's/^id //p' "$work/out")\",\"opened\":\"2026-10-28T15:06:40Z\",\"until\":\"2026-10-28T15:11:40Z\",\"opened_unix\":$t0,\"until_unix\":$((t0 + 300))}" "$(cat "$TI_MAINTENANCE_FILE")"
id=$(sed -n 's/^id //p' "$work/out")
[[ $id =~ ^[0-9a-f]{16}$ ]] || fail "start did not print a 16-digit hexadecimal id: $(cat "$work/out")"
# end --id ends only the window with that id.
run $t0 end --id 0000000000000000 >/dev/null || fail "end --id of another window failed"
test -e "$TI_MAINTENANCE_FILE" || fail "end --id of another window ended this one"
run $t0 end --id "$id" >/dev/null || fail "end --id failed"
test ! -e "$TI_MAINTENANCE_FILE" || fail "end --id left its own window"
run $t0 end --id "$id" >/dev/null || fail "end --id with no window failed"
if run $t0 end --id >/dev/null 2>&1; then fail "end --id with no id was accepted"; fi
# end --id closes a window only when it can confirm the marker
# (docs/manual/server.md, "Installing a release"). The case table:
#   marker entry                      lookup        exit  message
#   regular file, this id             ok            0     window closed
#   regular file, another id/layout   ok            0     left as it is
#   none, folder there                not found     0     left as it is
#   none, folder missing too          not found     0     left as it is
#   symlink, folder, FIFO, other      ok            1     could not look up ... to close window
#   regular file, unreadable          ok            1     could not read ... to close window
#   anything                          other error   1     could not look up ... to close window
# Each refused case leaves the entry exactly where it was.
refused() { # refused NAME FILE: end --id must exit 1 with the refusal and touch nothing
  local s=0
  TI_MAINTENANCE_FILE=$2 run $t0 end --id "$id" >"$work/out" 2>&1 || s=$?
  expect "$1: end --id exit status" 1 "$s"
  grep -q "could not look up .* to close window $id" "$work/out" || fail "$1: the refusal does not say it could not look up the marker: $(cat "$work/out")"
}
run $t0 start --replace 5m >"$work/out"
id=$(sed -n 's/^id //p' "$work/out")
# A link to a marker for this very window is not the marker: refused, and kept.
mv "$TI_MAINTENANCE_FILE" "$work/linked"
ln -s "$work/linked" "$TI_MAINTENANCE_FILE"
refused "a symlink at the marker" "$TI_MAINTENANCE_FILE"
test -L "$TI_MAINTENANCE_FILE" || fail "end --id removed a symlink at the marker"
test -s "$work/linked" || fail "end --id removed the file a symlink at the marker points to"
rm -f "$TI_MAINTENANCE_FILE" "$work/linked"
# A folder at the marker: refused, and kept.
mkdir "$TI_MAINTENANCE_FILE"
refused "a folder at the marker" "$TI_MAINTENANCE_FILE"
test -d "$TI_MAINTENANCE_FILE" || fail "end --id removed a folder at the marker"
rmdir "$TI_MAINTENANCE_FILE"
# A FIFO at the marker: refused without being opened. The stand-in writer
# below opens the FIFO once per reader, so a script that does read it still
# finishes; afterwards this shell opens it read-write (which never blocks) so
# the writer's pending open completes and it ends by itself. No signal is sent
# (docs/development.md, "Ending processes").
mkfifo "$TI_MAINTENANCE_FILE"
( while ! test -e "$work/fifo-done"; do : >"$TI_MAINTENANCE_FILE"; done ) &
writer=$!
refused "a FIFO at the marker" "$TI_MAINTENANCE_FILE"
test -p "$TI_MAINTENANCE_FILE" || fail "end --id removed a FIFO at the marker"
: >"$work/fifo-done"
exec 7<>"$TI_MAINTENANCE_FILE"
wait "$writer"
exec 7<&-
rm -f "$TI_MAINTENANCE_FILE" "$work/fifo-done"
# A lookup that fails for any reason but "not found" confirms nothing: a loop
# of links in the path (ELOOP), a name too long (ENAMETOOLONG), a file where
# the folder should be (ENOTDIR) and a folder this user may not search
# (EACCES; root may search any folder, so that case runs only as another user).
ln -s "$work/loop" "$work/loop"
refused "a loop of links in the marker's path" "$work/loop/maintenance.json"
rm -f "$work/loop"
refused "a marker name too long to look up" "$work/$(printf 'm%.0s' {1..300}).json"
: >"$work/notdir"
refused "a file where the marker's folder should be" "$work/notdir/maintenance.json"
rm -f "$work/notdir"
if test "$(id -u)" -ne 0; then
  mkdir "$work/shut"
  : >"$work/shut/maintenance.json"
  chmod 000 "$work/shut"
  refused "a marker folder that cannot be searched" "$work/shut/maintenance.json"
  chmod 755 "$work/shut"
  test -e "$work/shut/maintenance.json" || fail "end --id removed a marker it could not look up"
  rm -rf "$work/shut"
  # A regular marker that cannot be read (EACCES on the file itself) is
  # refused too, and kept: it confirms no id.
  run $t0 start --replace 5m >"$work/out"
  rid=$(sed -n 's/^id //p' "$work/out")
  chmod 000 "$TI_MAINTENANCE_FILE"
  s=0
  run $t0 end --id "$rid" >"$work/out" 2>&1 || s=$?
  chmod 644 "$TI_MAINTENANCE_FILE"
  expect "an unreadable marker: end --id exit status" 1 "$s"
  grep -q "could not read .* to close window $rid" "$work/out" || fail "an unreadable marker: the refusal does not say it could not read the marker: $(cat "$work/out")"
  test -f "$TI_MAINTENANCE_FILE" || fail "end --id removed a marker it could not read"
  rm -f "$TI_MAINTENANCE_FILE"
fi
# A missing marker, or a missing marker folder, is proof there is no marker:
# nothing to close, and nothing is created.
s=0
run $t0 end --id "$id" >"$work/out" 2>&1 || s=$?
expect "end --id with no marker" 0 "$s"
s=0
TI_MAINTENANCE_FILE=$work/gone/maintenance.json run $t0 end --id "$id" >"$work/out" 2>&1 || s=$?
expect "end --id when the marker's folder is missing" 0 "$s"
if grep -q "could not look up" "$work/out"; then fail "a missing marker folder was called a failed lookup: $(cat "$work/out")"; fi
test ! -e "$work/gone" || fail "end --id created the missing marker folder"
run $t0 start --replace 5m >/dev/null
# A new marker is always in a folder that exists afterwards.
rm -rf "$work/sub"
TI_MAINTENANCE_FILE=$work/sub/maintenance.json run $t0 start 5m >/dev/null || fail "start did not make the marker's folder"
test -s "$work/sub/maintenance.json" || fail "start made no marker in a new folder"
# Not root and not the test escape: refused.
if env -u TI_MAINTENANCE_NO_ROOT bash "$script" start 5m >/dev/null 2>&1 && test "$(id -u)" -ne 0; then fail "start ran without root"; fi
test "$failures" -eq 0 || { echo "$failures failure(s)" >&2; exit 1; }
echo "test-maintenance: ok"
