#!/bin/sh
# Fetches go.mod's modules, the pinned Go tools among them, before CI runs
# those tools: three tries, waiting 5 s and then 10 s, so one failed fetch does
# not fail the run (docs/development.md, "Retried downloads"). Each try
# gets TERM after 300 s and KILL 10 s later if it is still running.
#
# Go's modfetch.checkSumDB also reports lookup failures as "verifying".
# Match the integrity diagnostics themselves so a sumdb timeout or 502
# gets another try. For public modules Go checks go.sum first, then consults
# the signed checksum database if the sum is missing.
set -u

for attempt in 1 2 3; do
  if output=$(timeout -k 10 300 go mod download 2>&1); then
    exit 0
  else
    case $? in
      124) printf 'go mod download: try %s timed out after 300 s\n' "$attempt" >&2 ;;
      137) printf 'go mod download: try %s killed (status 137)\n' "$attempt" >&2 ;;
    esac
  fi
  if test -n "$output"; then
    printf '%s\n' "$output" >&2
  fi
  case $output in
    *"checksum mismatch"* | *"checksum error"* | *"SECURITY ERROR"* | \
    *"missing go.sum entry"* | *"malformed go.sum"*) exit 1 ;;
  esac
  if test "$attempt" -lt 3; then
    sleep $((attempt * 5))
  fi
done
exit 1
