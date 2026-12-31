#!/bin/bash
# The pages the systemd rehearsal's stand-in channels recorded, sourced by
# inside-systemd.sh and test-pages.sh. The caller sets probe and fail(). The
# stand-in appends one line per message to each of two files, in one order:
# its path to $probe/posts and its body to $probe/posts.bodies.
: "${probe:?must name the stand-in folder}"
ntfy_pages() { grep -c '^/rehearsal$' "$probe/posts" || true; }
# Pushover's messages are form posts: the pages are the posts to its endpoint,
# and the text of a page is its form decoded.
pushover_pages() { grep -c '^/1/messages.json$' "$probe/posts" || true; }
decoded_bodies() { python3 -c 'import sys, urllib.parse; sys.stdout.write(urllib.parse.unquote_plus(sys.stdin.read()))' <"$probe/posts.bodies"; }
# last_page: the latest ntfy message, whole and alone; empty when there is none.
# ntfy's plain-text page carries the failed run's reason; Pushover's short page
# does not (docs/manual/alerts-and-dashboard.md).
last_page() {
  local line
  line=$(grep -n '^/rehearsal$' "$probe/posts" | tail -n 1 | cut -d: -f1) || true
  test -z "$line" || sed -n "${line}p" "$probe/posts.bodies"
}
# check_silent_run_page text: the page of a run that wrote nothing gives
# systemd's line about that run, never an earlier run's line
# (docs/manual/server.md, "A failed unit").
check_silent_run_page() {
  case $1 in
    *marker-A*) fail "the second page's reason is the first run's line" ;;
    *"No entries"*) fail "the second page's reason is journalctl's own notice: $1" ;;
    *"Failed with result 'exit-code'"*) ;;
    *) fail "the second page's reason is not systemd's line about its run: $1" ;;
  esac
}
# check_ira_data_page ira page: the page of a failed IRA data job names that
# account's own unit, gives the failed run's own line and the data job's manual
# row (docs/manual/server.md, "The data job fails"). The page is the latest
# one alone, so another account's page cannot satisfy the check.
check_ira_data_page() {
  case $2 in
    *"The unit ti-data@$1.service is failed"*) ;;
    *) fail "the page does not name ti-data@$1.service: $2" ;;
  esac
  case $2 in
    *marker-I*) ;;
    *) fail "the page's reason is not the failed IRA data job's own line: $2" ;;
  esac
  case $2 in
    *"The data job fails"*) ;;
    *) fail "the IRA data job's page does not give the data job's manual row: $2" ;;
  esac
}

# Use a monotonic clock so neither a clock step nor rounding to whole
# seconds changes the five-second limit (lightsail-deployment.md,
# "What was rehearsed, and what was not").
settle_now() { python3 -IS -c 'import time; print(time.monotonic_ns())'; }

settle_remaining() {
  local now remaining
  now=$(settle_now) || return 1
  [[ $now =~ ^[0-9]+$ ]] || return 1
  remaining=$(($1 - now))
  # A zero duration disables timeout. Leave time for a query after any sleep.
  (( remaining > ${2:-0} && remaining <= 5000000000 )) || return 1
  printf '%d.%09d' "$((remaining / 1000000000))" "$((remaining % 1000000000))"
}

# Signal only systemctl (docs/development.md, "Ending processes").
settle_query() {
  local remaining
  remaining=$(settle_remaining "$1") || return 1
  shift
  timeout --foreground --kill-after=1 "$remaining" systemctl "$@"
}

# Start twice with the stand-in engine's EnvironmentFile missing
# (docs/runbooks/lightsail-deployment.md, "What was rehearsed, and what was not").
# The caller resets the episode only before the first start.
rehearse_failed_restart() {
  local engine=$1 hook=$2 reports=$3 first second n jobs state i start deadline
  n=$(($(instances) + 1))
  if systemctl start "$engine" 2>/dev/null; then fail "$engine started without its environment file"; fi
  # Each state is read by a checked assignment: a failed query is no reading.
  state=$(systemctl show -p ActiveState --value "$engine") || fail "cannot query $engine state after the first start"
  test "$state" = failed || fail "$engine did not enter failed"
  first=$(run_of) || fail "cannot read the first refused invocation"
  [[ $first =~ ^[0-9a-f]{32}$ ]] || fail "invalid first refused invocation: $first"
  wait_hook "$n" "$hook"
  test "$(sed -n "${n}p" "$reports/hook-instances")" = "$engine $first" || fail "wrong hook for $engine $first"
  state=$(systemctl show -p ActiveState --value "$engine") || fail "cannot query $engine state before retry"
  test "$state" = failed || fail "$engine was no longer failed before retry"

  if systemctl start "$engine" 2>/dev/null; then fail "the already-failed $engine started"; fi
  state=$(systemctl show -p ActiveState --value "$engine") || fail "cannot query $engine state after retry"
  test "$state" = failed || fail "$engine did not stay failed"
  second=$(run_of) || fail "cannot read the second refused invocation"
  [[ $second =~ ^[0-9a-f]{32}$ && $second != "$first" ]] || fail "no fresh refused invocation: $second"
  # A queued or activating hook may not yet have written its ExecStartPre line,
  # and systemd may queue one a moment after the refused start returns, so
  # the hook is sampled six times half a second apart (about 3 seconds) and
  # every sample must show no job, an inactive hook and no new instance.
  # Allow five seconds in all, including the queries and the five sleeps.
  start=$(settle_now) && [[ $start =~ ^[0-9]+$ ]] || fail "cannot read the settle clock"
  deadline=$((start + 5000000000))
  for i in 1 2 3 4 5 6; do
    jobs=$(settle_query "$deadline" list-jobs --no-legend --no-pager "$hook") || fail "cannot check jobs for $hook"
    test -z "$jobs" || fail "another hook was queued: $jobs"
    state=$(settle_query "$deadline" show -p ActiveState --value "$hook") || fail "cannot query $hook state"
    test "$state" = inactive || fail "$hook is not inactive"
    test "$(instances)" -eq "$n" || fail "the already-failed $engine started another hook"
    settle_remaining "$deadline" "$((i == 6 ? 0 : 500000000))" >/dev/null || fail "cannot confirm $hook within 5 seconds after retry"
    test "$i" = 6 || sleep 0.5
  done
}
