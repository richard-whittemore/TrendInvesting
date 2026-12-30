# shellcheck shell=bash
# shellcheck disable=SC2154  # reports and engine are inside-systemd.sh's
# Sourced by inside-systemd.sh (and first-day.sh) in the rehearsal container
# in which systemd is PID 1. The maintenance window as the owner meets it
# (docs/manual/alerts-and-dashboard.md, "Maintenance windows"; ADR 0019,
# "Alerting"): the real ti-maintenance, the real OnFailure hook unit and the
# real reporter unit, with the stand-in channels of inside-systemd.sh.
# Needs its helpers: fail, pass, new_episode, fail_engine, wait_hook,
# instances, run_of, ntfy_pages, pushover_pages, decoded_bodies.

# bodies_since k: the decoded text of every message the stand-in channels took
# after the first k (k from posts_count), so an earlier step's page cannot
# satisfy a check of this one's.
posts_count() { wc -l <"$probe/posts.bodies"; }
bodies_since() { tail -n "+$(($1 + 1))" "$probe/posts.bodies" | python3 -c 'import sys, urllib.parse; sys.stdout.write(urllib.parse.unquote_plus(sys.stdin.read()))'; }

# weekday_session_clock reading: whether a New York reading (%u%H%M, from
# ny_clock) falls Monday to Friday, 05:30 to 15:59, the hours in which a
# trading day's session is near (docs/manual/alerts-and-dashboard.md, "Paging
# invariant"). The shell keeps no holiday table, so this is only an upper
# bound on session-near: a holiday is a weekday here and off-session to the
# reporter.
ny_clock() { TZ=America/New_York date +%u%H%M; }
weekday_session_clock() {
  local day=${1:0:1} hm=$((10#${1:1}))
  test "$day" -ge 1 && test "$day" -le 5 && test "$hm" -ge 530 && test "$hm" -le 1559
}

# rehearse_maintenance_window: off-session, a unit that fails inside a window
# and stays failed is recorded and pages once, at the firing after the window
# closes (a release inside a window is exactly this: ti-release opens and
# closes the window around its install, and deploy/rehearsal/inside.sh
# rehearses that); while a session is near, the engine's failure inside a
# window pages at once as capital-safety; a window that expires on its own
# stops holding by itself.
rehearse_maintenance_window() {
  local marker=/run/ti-maintenance/maintenance.json n push0 ntfy0 posts0 clock0 clock1 clock2
  /deploy/release.sh --install >/dev/null || fail "release.sh --install failed"
  test -x /usr/local/sbin/ti-maintenance || fail "release.sh --install did not install ti-maintenance"
  rehearse_data_hold

  # A window opened by the owner (root), read by the hook and the reporter as
  # ti-trader, with no permission changed on any other directory.
  new_episode
  n=$(($(instances) + 1))
  ntfy0=$(ntfy_pages)
  push0=$(pushover_pages)
  posts0=$(posts_count)
  ti-maintenance start 10m >/dev/null || fail "ti-maintenance start failed"
  runuser -u ti-trader -- test -r "$marker" || fail "the reporter's user cannot read the window's marker"
  ti-maintenance status | grep -q 'maintenance window open until' || fail "ti-maintenance status does not show the window"

  # The engine fails inside the window. Which of two outcomes is right
  # depends on the hour (docs/manual/alerts-and-dashboard.md, the
  # `<host>: <unit> failed` row: capital-safety for the engine, adapter and
  # Gateway services while a session is near; "Maintenance windows":
  # capital-safety takes precedence over maintenance), and every unit the
  # reporter monitors is one of those, so the step takes its branch from what
  # the hook decided: off-session it records the failure and pages no one;
  # while a session is near it pages each channel at once. The New York clock
  # either side of the failure checks one way only: a page with neither
  # reading on a weekday 05:30-15:59 is an operational failure paged inside a
  # window, the bug this step guards; a hold is accepted whatever the clock
  # says, since a holiday is off-session to the reporter but a weekday here.
  clock0=$(ny_clock)
  fail_engine
  wait_hook "$n"
  clock1=$(ny_clock)
  if test "$(ntfy_pages)" != "$ntfy0" || test "$(pushover_pages)" != "$push0"; then
    weekday_session_clock "$clock0" || weekday_session_clock "$clock1" ||
      fail "the failed unit's hook paged inside a window off-session (New York $clock0 to $clock1, %u%H%M)"
    { test "$(ntfy_pages)" = "$((ntfy0 + 1))" && test "$(pushover_pages)" = "$((push0 + 1))"; } ||
      fail "the engine's failure inside a window while a session is near did not page each channel once (ntfy $(ntfy_pages) from $ntfy0, Pushover $(pushover_pages) from $push0)"
    bodies_since "$posts0" | grep -q "$engine failed" || fail "the page inside the window does not name $engine"
    ! grep -q 'held:' "$reports/unit-failures.json" 2>/dev/null || fail "the hook paged and also recorded a hold: $(cat "$reports/unit-failures.json")"
    # A reporter firing inside the window finds the failure already paged and does not page it again.
    systemctl start ti-reporter@boost.service || fail "the reporter's firing inside a window failed: $(journalctl -u ti-reporter@boost.service --no-pager -o cat | tail -n 5)"
    { test "$(ntfy_pages)" = "$((ntfy0 + 1))" && test "$(pushover_pages)" = "$((push0 + 1))"; } || fail "the reporter paged the engine's failure again inside a window"
    ti-maintenance end >/dev/null || fail "ti-maintenance end failed"
    test ! -e "$marker" || fail "ti-maintenance end left the marker"
    pass "a session-near engine failure inside a window pages each channel at once, once, as capital-safety (docs/manual/alerts-and-dashboard.md, \"Maintenance windows\"); the hold itself is rehearsed off-session"
    rehearse_window_expiry
    return
  fi
  # Off-session: the hook paged no one and recorded the failure as held.
  grep -q 'held:' "$reports/unit-failures.json" || fail "the hook did not record the failure with the window noted: $(cat "$reports/unit-failures.json")"
  # A reporter firing inside the window still finds the unit failed and pages
  # no one, unless a session became near since the hold: then the firing
  # releases it and pages at once ("Maintenance windows"), accepted only when
  # the New York clock after the hold was not a weekday 05:30-15:59 and the
  # clock after the firing is.
  systemctl start ti-reporter@boost.service || fail "the reporter's firing inside a window failed: $(journalctl -u ti-reporter@boost.service --no-pager -o cat | tail -n 5)"
  clock2=$(ny_clock)
  if test "$(ntfy_pages)" != "$ntfy0" || test "$(pushover_pages)" != "$push0"; then
    { ! weekday_session_clock "$clock1" && weekday_session_clock "$clock2"; } ||
      fail "the hook held a failure while a session was near, or the reporter paged a failed unit inside a window off-session (New York $clock1 after the hold, $clock2 after the firing, %u%H%M)"
    { test "$(ntfy_pages)" = "$((ntfy0 + 1))" && test "$(pushover_pages)" = "$((push0 + 1))"; } ||
      fail "the hold released as a session became near did not page each channel once (ntfy $(ntfy_pages) from $ntfy0, Pushover $(pushover_pages) from $push0)"
    bodies_since "$posts0" | grep -q "$engine failed" || fail "the page at the hold's release does not name $engine"
    ti-maintenance end >/dev/null || fail "ti-maintenance end failed"
    pass "a held engine failure is released and paged once, as capital-safety, by the first firing after a session became near (docs/manual/alerts-and-dashboard.md, \"Maintenance windows\")"
    rehearse_window_expiry
    return
  fi

  # The window closes with the unit still failed: the next firing pages once.
  ti-maintenance end >/dev/null || fail "ti-maintenance end failed"
  test ! -e "$marker" || fail "ti-maintenance end left the marker"
  systemctl start ti-reporter@boost.service || fail "the reporter's firing after the window failed"
  # Each channel takes the page, once, and the close sends no message of its own.
  { test "$(ntfy_pages)" = "$((ntfy0 + 1))" && test "$(pushover_pages)" = "$((push0 + 1))"; } ||
    fail "the unit still failed at the window's close did not page each channel once (ntfy $(ntfy_pages) from $ntfy0, Pushover $(pushover_pages) from $push0)"
  bodies_since "$posts0" | grep -q "$engine failed" || fail "the page at the window's close does not name $engine"
  systemctl start ti-reporter@boost.service || fail "the second reporter firing after the window failed"
  { test "$(ntfy_pages)" = "$((ntfy0 + 1))" && test "$(pushover_pages)" = "$((push0 + 1))"; } || fail "the unit paged again at the next firing"
  pass "a unit that fails inside a window and stays failed is recorded, not paged, and pages once at the firing after the window closes"
  rehearse_window_expiry
}

# rehearse_data_hold: the data job's failure is operational at every hour
# (docs/manual/alerts-and-dashboard.md, the `<host>: <unit> failed` row), so a
# window holds it whatever the clock says: this is the hold rehearsed during
# a session too. A stand-in ti-data.service that refuses carries the real
# unit's OnFailure= line, as in inside-systemd.sh; the real unit is put back
# and the record cleared afterwards.
rehearse_data_hold() {
  local data_hook=ti-unit-failed@ti-data.service.service ondata before push0 ntfy0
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
  rm -f "$reports/unit-failures.json"
  before=$(instances)
  ntfy0=$(ntfy_pages)
  push0=$(pushover_pages)
  ti-maintenance start 10m >/dev/null || fail "ti-maintenance start failed"
  systemctl start ti-data.service 2>/dev/null && fail "the stand-in data job did not fail"
  for _ in $(seq 150); do
    if test "$(instances)" -gt "$before" && test "$(systemctl show -p ActiveState --value "$data_hook")" != activating; then break; fi
    sleep 0.1
  done
  test "$(instances)" -gt "$before" || fail "systemd did not start $data_hook when ti-data failed inside a window"
  { test "$(ntfy_pages)" = "$ntfy0" && test "$(pushover_pages)" = "$push0"; } || fail "the data job's hook paged inside a window"
  grep -qE 'held:[^"|]*\|unit-failed:ti-data\.service/' "$reports/unit-failures.json" ||
    fail "the data job's hook did not record its failure as held: $(cat "$reports/unit-failures.json" 2>/dev/null)"
  ti-maintenance end >/dev/null || fail "ti-maintenance end failed"
  systemctl reset-failed ti-data.service
  cp /deploy/systemd/ti-data.service /etc/systemd/system/ti-data.service
  rm -f "$reports/unit-failures.json"
  systemctl daemon-reload
  pass "a data job that fails inside a window is recorded as held and pages no one, at any hour"
}

# rehearse_window_expiry: a window that expires on its own: nobody ends it,
# and it holds nothing after, at any hour (with no window open, the failure
# pages either way).
rehearse_window_expiry() {
  local marker=/run/ti-maintenance/maintenance.json n push0
  new_episode
  n=$(($(instances) + 1))
  push0=$(pushover_pages)
  ti-maintenance start 2s >/dev/null || fail "ti-maintenance start 2s failed"
  sleep 4
  fail_engine
  wait_hook "$n"
  test "$(pushover_pages)" = "$((push0 + 1))" || fail "a failure after a window expired on its own was held"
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
