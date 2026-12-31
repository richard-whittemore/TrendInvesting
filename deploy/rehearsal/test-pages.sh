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
reset() { : >"$probe/posts.pages"; : >"$probe/posts"; : >"$probe/posts.bodies"; }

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

# Maintenance windows (docs/manual/alerts-and-dashboard.md). The stand-in
# logs issue creation and reminder comments separately from label changes.
# shellcheck source=deploy/rehearsal/maintenance-window.sh
. "$here/maintenance-window.sh"
reports=$probe
record=$reports/unit-failures.json
key="unit-failed:ti-data.service/0123456789abcdef0123456789abcdef"
issues='POST /gh/repos/owner/repo/issues'
comment="$issues/12/comments"
reset
# UnitFailedAlert supplies the ntfy and GitHub bodies, and pushoverPage
# leads with the title (internal/report/unit_failed.go, cmd/reporter/notify.go).
# page_records ntfy-body pushover-title pushover-message github-title github-body:
# the unit each part of the three pages names. Pushover's page ends with the
# alert key (cmd/reporter/notify.go, pushoverPage) and the issue's body holds
# the key's marker (cmd/reporter/issues.go, issueMarker): pkey and markers
# say which failed run each of them is keyed to.
marker_of() { python3 -I -c 'import hashlib, sys; print("<!-- ti-alert-key:" + hashlib.sha256(sys.argv[1].encode()).hexdigest() + " -->")' "$1"; }
older="unit-failed:ti-data.service/ffffffffffffffffffffffffffffffff"
right_marker=$(marker_of "$key")
older_marker=$(marker_of "$older")
pkey=$key
markers=$right_marker
page_records() {
  printf '["/rehearsal","The unit %s is failed as of now."]\n' "$1"
  printf '["/1/messages.json","title=host:+%s+failed&message=host:+%s+failed%%0A%%0AAlert%%3A+%s+%%28host%%29"]\n' "$2" "$3" "$pkey"
  printf '["/gh/repos/owner/repo/issues","{\\"title\\":\\"host: %s failed\\",\\"body\\":\\"The unit %s is failed as of now.\\\\n\\\\n%s\\"}"]\n' "$4" "$5" "$markers"
}
data=ti-data.service
right() { page_records "$data" "$data" "$data" "$data" "$data"; }
right >"$probe/posts.pages"
printf '%s\n' "$issues" "$comment" >"$probe/posts.github"
window_baseline
echo "$issues/12/labels" >>"$probe/posts.github"
(check_window_pages 0 "label change") || wrong "counted a label change"
echo "$comment" >>"$probe/posts.github"
if (check_window_pages 0 "hold") >/dev/null; then wrong "missed a comment during a hold"; fi
post /rehearsal "ti-data.service failed"
post /1/messages.json 'priority=2'
if (check_window_pages 1 "release") >/dev/null; then wrong "accepted a comment instead of an issue"; fi
echo "$issues" >>"$probe/posts.github"
if (check_window_pages 1 "repeat") >/dev/null; then wrong "missed a duplicate reminder"; fi
printf '%s\n' "$issues" "$comment" "$issues" >"$probe/posts.github"

# The stand-in omits a receipt, so keepReceipt records the noReceipt
# sentinel (cmd/reporter/receipts.go), stamped with the send time in Unix
# seconds. Only keys in the delivery list count.
channels="\"ntfy|$key\",\"pushover|$key\",\"github-issues|$key\""
stamp=$(date +%s)
receipt="receipt:pushover:-:$stamp:operational|$key"
delivery() {
  printf '%s\n' "$1" >"$record"
  check_window_delivery ti-data.service "$key" operational
}
sent_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
sent="\"ntfy|$key\":\"$sent_at\",\"pushover|$key\":\"$sent_at\",\"github-issues|$key\":\"$sent_at\""
valid="{\"keys\":[$channels,\"$receipt\"],\"sent\":{$sent}}"
held_entry="\"held:2026-10-30T10:00:00Z|$key\":\"2026-10-30T09:55:00Z\""
for target in ntfy pushover-title pushover github-title github; do
  right >"$probe/posts.pages"
  case $target in
    ntfy) page_records wrong.service "$data" "$data" "$data" "$data" ;;
    pushover-title) page_records "$data" wrong.service "$data" "$data" "$data" ;;
    pushover) page_records "$data" "$data" wrong.service "$data" "$data" ;;
    github-title) page_records "$data" "$data" "$data" wrong.service "$data" ;;
    github) page_records "$data" "$data" "$data" "$data" wrong.service ;;
  esac >>"$probe/posts.pages"
  if (delivery "$valid") >/dev/null 2>&1; then wrong "accepted a misdirected $target page"; fi
done
# A page that names the right unit but an earlier failed run is that run's.
for target in pushover-key github-marker github-two-markers; do
  right >"$probe/posts.pages"
  case $target in
    pushover-key) pkey=$older right ;;
    github-marker) markers=$older_marker right ;;
    github-two-markers) markers="$older_marker\\\\n$right_marker" right ;;
  esac >>"$probe/posts.pages"
  if (delivery "$valid") >/dev/null 2>&1; then wrong "accepted an earlier run's $target"; fi
done
right >"$probe/posts.pages"
if (delivery "$valid") >/dev/null 2>&1; then wrong "accepted only earlier bodies"; fi
right >>"$probe/posts.pages"
if ! (delivery "$valid"); then wrong "refused the stand-in receipt"; fi
# Go RFC3339Nano drops trailing zeroes (cmd/reporter/main.go, delivered).
nano=$(python3 -I -c 'import time; print(time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(time.time() - 1)))')
for fraction in 1 12 123 1234 12345 123456 1234567 12345678 123456789; do
  if ! (delivery "${valid//$sent_at/$nano.${fraction}Z}"); then wrong "refused a send time with ${#fraction} fractional digits"; fi
done
if ! (delivery "${valid/:-:/:abc123:}"); then wrong "refused an alphanumeric receipt"; fi
# Add one member to an otherwise valid delivery (cmd/reporter/state_test.go,
# TestUnreadableDeliveryStateStopsTheFiring). A repeat may name bookkeeping,
# and the alert part of a key may contain another pipe.
with_member() { delivery "{\"keys\":[$channels,\"$receipt\"],\"sent\":{$sent},$1}"; }
# The reporter uses json/v2, which requires paired UTF-16 escapes.
if ! (with_member '"repeats":{"runs|\ud83d\ude00":1}'); then wrong "refused a valid surrogate pair"; fi
for escape in '\ud800' '\udc00'; do
  if (with_member "\"repeats\":{\"runs|$escape\":1}") >/dev/null 2>&1; then wrong "accepted an unpaired surrogate in a member name"; fi
  printf '{"keys":["ntfy|%s"]}\n' "$escape" >"$record"
  if held_at "$key" 2026-10-30T10:00:00Z >/dev/null 2>&1; then wrong "accepted an unpaired surrogate in a delivery key"; fi
done
if ! (with_member '"baselines":{"ntfy":"0001-01-01T00:00:00Z"},"repeats":{"runs|old|run":1}'); then
  wrong "refused a zero baseline or a bookkeeping count"
fi
# Go time.Time accepts year zero and truncates fractions to nanoseconds.
for at in 0000-01-01T00:00:00Z 0000-02-29T00:00:00Z 2026-10-30T09:55:00.1234567890Z; do
  if ! (with_member "\"baselines\":{\"ntfy\":\"$at\"}"); then wrong "refused baseline $at"; fi
  if ! (delivery "{\"keys\":[$channels,\"$receipt\"],\"sent\":{$sent,\"observed|$key\":\"$at\"}}"); then wrong "refused bookkeeping time $at"; fi
done
if (with_member '"baselines":{"ntfy":"0000-02-30T00:00:00Z"}') >/dev/null 2>&1; then wrong "accepted an invalid year-zero date"; fi
# Go refuses hour 24; Python 3.15 would roll it over to the next midnight.
for at in 2026-10-30T24:00:00Z 2026-10-30T24:00:00.000000999Z; do
  if (with_member "\"baselines\":{\"ntfy\":\"$at\"}") >/dev/null 2>&1; then wrong "accepted baseline $at"; fi
  if (delivery "{\"keys\":[$channels,\"$receipt\"],\"sent\":{$sent,\"observed|$key\":\"$at\"}}") >/dev/null 2>&1; then wrong "accepted bookkeeping time $at"; fi
done
# refusedCount accepts zero and math.MaxInt-1.
for count in 0 9223372036854775806; do
  if ! (with_member "\"repeats\":{\"ntfy|old\":$count}"); then wrong "refused repeat count $count"; fi
done
for member in '"foo":1' '"baselines":null' '"baselines":[]' '"baselines":{"ntfy":null}' '"baselines":{"ntfy":"invalid"}' \
    '"repeats":null' '"repeats":[]' '"repeats":{"receipt:pushover:fixture:1|old":1}' \
    '"repeats":{"cancel:receipt:pushover:fixture:1|old":1}' '"repeats":{"ntfy-old":1}' \
    '"repeats":{"|old":1}' '"repeats":{"ntfy|":1}' '"repeats":{"ntfy|old":null}' \
    '"repeats":{"ntfy|old":"1"}' '"repeats":{"ntfy|old":true}' '"repeats":{"ntfy|old":9223372036854775808}' '"repeats":{"ntfy|old":-1}' '"repeats":{"ntfy|old":9223372036854775807}'; do
  if (with_member "$member") >/dev/null 2>&1; then wrong "accepted invalid delivery member $member"; fi
done
for bad in "${valid/ntfy|/other|}" "${valid/pushover|/other|}" "${valid/github-issues|/other|}" \
    "${valid/$sent_at/${sent_at%Z}.000000７８９Z}" \
    "${valid/keys/other}" "${valid/receipt:/cancel:receipt:}" "${valid/:-:/::}" "${valid/:-:/:bad!:}" \
    "${valid/:$stamp:/:bad:}" "${valid/:$stamp:/:9223372036854775808:}" "${valid/:$stamp:/:$((stamp * 1000)):}" "${valid/:$stamp:/:1600000000:}" \
    "${valid/operational/capital-safety}" "$valid trailing" \
    "{\"keys\":[$channels,\"$receipt-other\"],\"sent\":{$sent}}" "{\"keys\":[$channels],\"other\":\"$receipt\",\"sent\":{$sent}}" \
    "{\"keys\":[$channels,\"$receipt\"],\"sent\":{$sent,$held_entry}}" \
    "{\"keys\":[$channels,\"$receipt\"],\"sent\":{$sent},\"repeats\":{\"held:old|$key\":1}}"; do
  if (delivery "$bad") >/dev/null 2>&1; then wrong "accepted invalid delivery $bad"; fi
done
duplicate="{\"keys\":[$channels,\"$receipt\"],\"sent\":{$sent},\"sent\":{$sent}}"
if said=$(delivery "$duplicate" 2>&1); then wrong "accepted duplicate sent members"; fi
grep -qxF 'duplicate member in delivery record' <<<"$said" || wrong "wrong duplicate sent refusal: $said"

# loadUnitRecord refuses a FIFO without waiting for a writer. Bound just
# the reader process (docs/development.md, "Ending processes").
rm "$record"
mkfifo "$record"
check_fifo_refusal() {
  local said
  if said=$(
    # shellcheck disable=SC2329  # Called by the reader passed below.
    python3() { timeout --foreground --kill-after=1 2 python3 "$@"; }
    "$@" 2>&1
  ); then wrong "$1 accepted a FIFO"; fi
  grep -qxF 'delivery record is not a regular file' <<<"$said" || wrong "$1 timed out or failed for the wrong reason: $said"
}
check_fifo_refusal held_at "$key" 2026-10-30T10:00:00Z
check_fifo_refusal check_window_delivery ti-data.service "$key" operational
rm "$record"

# A reporter-stage boundary retry: the hook paged a near failure just
# before 16:00 and held nothing, then the reporter held the same run just
# after (cmd/reporter/unitfailed.go holds any still-failed run off-session
# inside a window). One page and a hold is then each decision correct for
# its own reading; a page alongside a hold the hook itself made is not.
reset
printf '' >"$probe/posts.github"
window_baseline
post /rehearsal "ti-engine@boost.service failed"
post /1/messages.json 'priority=2'
echo "$issues" >>"$probe/posts.github"
reporter_hold=2026-10-30T20:00:01Z
(check_reporter_retry_evidence "" "$reporter_hold") >/dev/null || wrong "refused a hook page followed by a reporter hold across 16:00"
if (check_reporter_retry_evidence 2026-10-30T19:59:59Z "$reporter_hold") >/dev/null; then wrong "accepted a page alongside the hook's own hold"; fi
post /rehearsal "ti-engine@boost.service failed"
if (check_reporter_retry_evidence "" "$reporter_hold") >/dev/null; then wrong "accepted two pages on a channel before a reporter-stage retry"; fi

# cmd/reporter/maintenance.go dates a hold by its value. The reporter
# must have advanced that time for the same failed invocation.
hook_at=2026-10-30T09:55:00.123456789Z
hold() {
  printf '{"keys":[],"sent":{"held:2026-10-30T10:00:00Z|%s":"%s"}}\n' "$1" "$2" >"$record"
}
hold "$key" "$hook_at"
expect "hook timestamp" "$hook_at" "$(held_at "$key" 2026-10-30T10:00:00Z)"
refreshed=2026-10-30T09:55:00.12345679Z
hold "$key" "$refreshed"
expect "nanosecond refresh" "$refreshed" "$(held_at "$key" 2026-10-30T10:00:00Z "$hook_at")"
for at in "$hook_at" 2026-10-30T09:55:00.1234567899Z 2026-10-30T09:55:00Z invalid; do
  hold "$key" "$at"
  if held_at "$key" 2026-10-30T10:00:00Z "$hook_at" >/dev/null 2>&1; then wrong "accepted a stale or invalid refresh at $at"; fi
done
hold "$key-other" 2026-10-30T09:55:01Z
if held_at "$key" 2026-10-30T10:00:00Z "$hook_at" >/dev/null 2>&1; then wrong "accepted a different invocation's refresh"; fi
hold "$key" 2026-10-30T09:55:01Z
if held_at "$key" 2026-10-30T10:01:00Z "$hook_at" >/dev/null 2>&1; then wrong "accepted a refresh in another window"; fi
expect "reporter refresh" 2026-10-30T09:55:01Z "$(held_at "$key" 2026-10-30T10:00:00Z "$hook_at")"

# A missing EnvironmentFile refuses both starts (lightsail-deployment.md,
# "What was rehearsed, and what was not"). Only the transition to failed
# starts a hook, and that hook must finish before the retry.
restart_case() (
  local fault=$1 engine=ti-engine@boost.service hook=ti-unit-failed@ti-engine@boost.service.service
  local starts=0 waited=no naps=0
  : >"$reports/hook-instances"
  : >"$reports/engine-shows"
  : >"$reports/hook-samples"
  : >"$reports/last-queries"
  # After the refused retry the hook is sampled over a settle period; a
  # "late-" fault shows a second hook only at the third sample.
  late() { test "$fault" = "late-$1" && test "$(awk "END {print NR}" "$reports/hook-samples")" -ge 3; }
  # Start three quarters of a second into a tick. Five 950 ms intervals
  # cross five whole seconds but leave 250 ms for the last two queries.
  # The final list-jobs takes no time, 100 ms, all 250 ms or 300 ms, which
  # ends past the limit. Each query gets only the time left (lightsail-deployment.md, "What was rehearsed, and what was not").
  settle_now() {
    if test "$fault" = clock-error && test "$naps" = 1; then return 1; fi
    if test "$fault" = overrun && test "$naps" = 1; then echo 6750000000; return; fi
    if test "$fault" = short-sleep && test "$naps" = 4; then echo 5650000000; return; fi
    if test "$fault" = at-limit && test -e "$reports/last-state"; then echo 5750000000; return; fi
    if test -s "$reports/last-queries"; then
      case $fault in
        budget) echo 5600000000; return ;;
        budget-spent) echo 5750000000; return ;;
        budget-overrun) echo 5800000000; return ;;
      esac
    fi
    echo $((750000000 + naps * 950000000))
  }
  rm -f "$reports/last-state"
  sleep() {
    if test "$fault" = short-sleep && test "$naps" = 4; then fail "slept with only 100 ms left"; fi
    naps=$((naps + 1))
    test "$naps" -le 10 || fail "the settle period is not bounded"
  }
  timeout() {
    if test "$naps" = 5; then echo "$5 $3" >>"$reports/last-queries"; fi
    [[ $1 = --foreground && $2 = --kill-after=1 ]] || exit 2
    [[ $3 =~ ^([0-4]\.[0-9]+|5\.0+)$ && ! $3 =~ ^0\.0+$ ]] || exit 2
    shift 3
    if [[ $fault = stall-jobs && $2 = list-jobs || $fault = stall-state && $2 = show ]]; then return 124; fi
    "$@"
  }
  instances() { awk "END {print NR}" "$reports/hook-instances"; }
  run_of() {
    if test "$fault" = stale; then printf '%032d\n' 1; else printf '%032d\n' "$starts"; fi
  }
  wait_hook() {
    test "$1 $2 $starts" = "1 $hook 1" || fail "wrong hook wait"
    waited=yes
  }
  systemctl() {
    case "$*" in
      "start $engine")
        starts=$((starts + 1))
        if test "$starts" = 1 || test "$fault" = repeat; then
          echo "$engine $(run_of)" >>"$reports/hook-instances"
        fi
        if test "$starts" = 2 && test "$fault" = accepted; then return 0; fi
        return 1 ;;
      "show -p ActiveState --value $engine")
        # A query that fails is no reading, whatever it printed.
        echo >>"$reports/engine-shows"
        if test "$fault" = "inactive-$starts"; then echo inactive; else echo failed; fi
        test "$fault" != "query-$(awk "END {print NR}" "$reports/engine-shows")" ;;
      "show -p ActiveState --value $hook")
        if test "$naps" = 5; then : >"$reports/last-state"; fi
        if late active; then echo activating; else echo inactive; fi
        test "$fault" != hook-query ;;
      "list-jobs --no-legend --no-pager $hook")
        echo >>"$reports/hook-samples"
        if late instance; then echo "$engine $(run_of)" >>"$reports/hook-instances"; fi
        if test "$fault" = queued || late job; then echo "17 $hook start waiting"; fi ;;
      *) fail "unexpected systemctl $*" ;;
    esac
  }
  rehearse_failed_restart "$engine" "$hook" "$reports" || exit 1
  test "$starts $waited" = "2 yes" || exit 1
  test "$fault" != ok || test "$(awk "END {print NR}" "$reports/hook-samples")" -ge 6 || fail "the hook was not sampled over the settle period"
)
restart_case ok || wrong "refused a second failed start without a new hook"
expect "final query budgets with no time taken" $'list-jobs 0.25\nshow 0.25' "$(sed 's/0*$//' "$reports/last-queries")"
restart_case budget || wrong "settle queries did not share the remaining budget"
expect "final query budgets" $'list-jobs 0.25\nshow 0.15' "$(sed 's/0*$//' "$reports/last-queries")"
# At or past the limit no show runs, with timeout or without it: the
# stand-in systemctl leaves last-state when the hook is shown.
for fault in budget-spent budget-overrun; do
  if said=$(restart_case "$fault"); then wrong "$fault: accepted a sample after list-jobs exhausted the budget"; fi
  expect "$fault: no bounded show" "list-jobs 0.25" "$(sed 's/0*$//' "$reports/last-queries")"
  test ! -e "$reports/last-state" || wrong "$fault: the hook was shown after list-jobs exhausted the budget"
  expect "$fault: refusal" "REHEARSAL FAIL: cannot query ti-unit-failed@ti-engine@boost.service.service state" "$said"
done
if said=$(restart_case short-sleep); then wrong "accepted a fifth sample with only 100 ms left"; fi
expect "insufficient time for the fifth sleep" "REHEARSAL FAIL: cannot confirm ti-unit-failed@ti-engine@boost.service.service within 5 seconds after retry" "$said"
for fault in overrun at-limit clock-error stall-jobs stall-state inactive-1 inactive-2 accepted stale repeat queued query-1 query-2 query-3 hook-query late-job late-active late-instance; do
  if restart_case "$fault" >/dev/null; then wrong "accepted invalid failed restart: $fault"; fi
done

# The oneshot can fail after writing its record (ti-unit-failed@.service).
instances() { echo 1; }
# An executable stand-in, since wait_hook bounds each query with timeout(1).
mkdir "$probe/bin"
cat >"$probe/bin/systemctl" <<'STUB'
#!/bin/bash
# Keep the stand-in in one process (docs/development.md, "Ending processes").
case "$*" in
  "show -p ActiveState --value test.service") answer=$stub_state ;;
  "show -p Result --value test.service") answer=$stub_result ;;
  *) exit 1 ;;
esac
if test "$answer" = stall; then
  trap '' TERM
  exec sleep 20
fi
echo "$answer"
STUB
chmod +x "$probe/bin/systemctl"
PATH=$probe/bin:$PATH
export stub_state=inactive stub_result=success
if ! (wait_hook 1 test.service); then wrong "refused a successful hook"; fi
if (stub_state=failed wait_hook 1 test.service) >/dev/null; then wrong "accepted a failed hook"; fi
for query in state result; do
  stub_state=inactive stub_result=success
  if test "$query" = state; then stub_state=stall; else stub_result=stall; fi
  start=$(date +%s)
  rc=0
  said=$(wait_hook 1 test.service) || rc=$?
  expect "$query stall exit" 1 "$rc"
  expect "$query stall" "REHEARSAL FAIL: cannot query test.service $query within the 15 seconds" "$said"
  test "$(($(date +%s) - start))" -le 17 || wrong "a stalled $query query outlasted the 15-second deadline"
done
stub_result=exit-code
if (wait_hook 1 test.service) >/dev/null; then wrong "ignored a failed hook result"; fi

test "$failures" = 0 || { echo "$failures failure(s)" >&2; exit 1; }
echo "pages tests passed"
