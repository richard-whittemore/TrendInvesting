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
# Match each body to its own endpoint. The channels can post in either order.
last_post() {
  local line
  line=$(grep -nFx "$1" "$probe/posts" | tail -n 1 | cut -d: -f1) || true
  test -z "$line" || sed -n "${line}p" "$probe/posts.bodies"
}
last_page() { last_post /rehearsal; }

# check_unit_pages unit: require the detailed ntfy instructions and the
# short Pushover page, keeping journal evidence local (ADR 0028, manual
# "A failed unit"). Only the latest page on each channel counts.
check_unit_pages() {
  local unit=$1 page push row
  page=$(last_page)
  push=$(last_post /1/messages.json | python3 -c 'import sys, urllib.parse; print(urllib.parse.unquote_plus(sys.stdin.read()))')
  case "$page $push" in
    *marker-A*|*marker-D*|*marker-I*|*"HTTP 403"*|*"Failed with result"*|*"Failed to load environment files"*|*"No entries"*|*"last journal line:"*)
      fail "a phone page for $unit includes private journal text" ;;
  esac
  case $unit in
    ti-engine@*) row="docs/manual/engine.md, \"While it runs\", the row \"The engine's unit failed\"" ;;
    ti-data.service|ti-data@*) row='docs/manual/server.md, "What can go wrong, and what happens then", the row "The data job fails"' ;;
    *) fail "no expected manual row for $unit" ;;
  esac
  case $page in
    *"The unit $unit is failed as of "*"Its last journal line is on the server only."*"Read $row, then \`journalctl -u $unit\` on the server."*) ;;
    *) fail "missing redacted ntfy instructions for $unit" ;;
  esac
  case $push in
    *"message="*"$unit failed"*"Read the unit's row in its chapter"*"journalctl -u <unit>"*"&title="*"$unit failed"*) ;;
    *) fail "missing Pushover title or instructions for $unit" ;;
  esac
}

# Check the run's evidence on the host. For a silent run the reason
# comes from PID 1 for that invocation (manual "A failed unit").
check_failure_evidence() {
  local unit=$1 run=$2 expected=$3 reason
  test -n "$run" || fail "missing invocation for $unit"
  reason=$(journalctl -q "_SYSTEMD_UNIT=$unit" "_SYSTEMD_INVOCATION_ID=$run" -n 1 -o cat --no-pager) ||
    fail "could not read $unit invocation $run"
  if test -z "$reason"; then
    reason=$(journalctl -q _PID=1 "UNIT=$unit" "INVOCATION_ID=$run" -n 50 -o cat --no-pager | awk '/Failed/ && !found {print; found=1}') ||
      fail "could not read systemd evidence for $unit invocation $run"
  fi
  case $reason in
    *"$expected"*) ;;
    *) fail "missing local failure evidence for $unit invocation $run" ;;
  esac
}
