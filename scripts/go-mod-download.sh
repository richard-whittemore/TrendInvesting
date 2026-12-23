#!/bin/sh
# Fetches go.mod's modules, the pinned Go tools among them, before CI runs
# those tools: three tries, waiting 5 s and then 10 s, so one failed fetch does
# not fail the run (docs/development.md, "Retried downloads"). Each try ends
# after 300 s, and one that runs out of time counts as a failed try. An
# integrity failure is never tried again: go.sum decides what may be used.
set -u

for attempt in 1 2 3; do
  if output=$(timeout 300 go mod download 2>&1); then
    exit 0
  fi
  printf '%s\n' "$output" >&2
  case $output in
    *"checksum mismatch"* | *"checksum error"* | *"SECURITY ERROR"* | *"verifying "* | *go.sum*) exit 1 ;;
  esac
  if test "$attempt" -lt 3; then
    sleep $((attempt * 5))
  fi
done
exit 1
