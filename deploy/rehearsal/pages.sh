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
