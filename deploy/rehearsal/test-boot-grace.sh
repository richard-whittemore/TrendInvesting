#!/bin/bash
# Tests for deploy/rehearsal/boot-grace.sh: the drill of the network watchdog
# waits until the host's uptime is past the watchdog's own boot grace, says
# so, reads the grace from the watchdog's own source, and is bounded. A
# stand-in uptime file and sleep; no Docker, no systemd.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# shellcheck source=deploy/rehearsal/boot-grace.sh
. "$here/boot-grace.sh"
failures=0
wrong() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }
fail() { echo "REHEARSAL FAIL: $*"; exit 1; }
expect() { if test "$2" != "$3"; then wrong "$1: want '$2', got '$3'"; fi; }

watchdog="$here/../network_watchdog.py"
grace=$(sed -n 's/^BOOT_GRACE_SECONDS = \([0-9][0-9]*\)$/\1/p' "$watchdog")
expect "the grace is read from the watchdog" "$grace" "$(boot_grace_seconds "$watchdog")"

uptime_file="$work/uptime"
naps="$work/naps"
# A sleep stand-in: one second of uptime per nap, and a record of the nap.
nap() { echo "$1" >>"$naps"; read -r up _ <"$uptime_file"; echo "$((${up%.*} + $1)).00 0.00" >"$uptime_file"; }

# A host that started a minute ago: waits, says so, and ends past the grace.
: >"$naps"
echo "60.25 100.00" >"$uptime_file"
out=$(wait_past_boot_grace "$uptime_file" "$grace" nap)
case $out in *waiting*) ;; *) wrong "a young host: the wait was not announced: $out" ;; esac
read -r up _ <"$uptime_file"
if test "${up%.*}" -le "$grace"; then wrong "a young host: the uptime ended at $up, not past $grace"; fi
if test ! -s "$naps"; then wrong "a young host: nothing was waited for"; fi

# An old host: no wait and no announcement.
: >"$naps"
echo "$((grace + 500)).00 0.00" >"$uptime_file"
out=$(wait_past_boot_grace "$uptime_file" "$grace" nap)
expect "an old host: output" "" "$out"
expect "an old host: naps" "" "$(cat "$naps")"

# An uptime exactly at the grace is still inside it (the watchdog acts only
# from the grace on, so one second more is safe).
echo "$grace.00 0.00" >"$uptime_file"
: >"$naps"
wait_past_boot_grace "$uptime_file" "$grace" nap >/dev/null
if test ! -s "$naps"; then wrong "an uptime at the grace did not wait"; fi

# Bounded: an uptime that never moves fails instead of waiting for ever.
echo "1.00 0.00" >"$uptime_file"
frozen() {
  echo x >>"$naps"
  # The stand-in's own limit, so a wait with no bound fails here, not hangs.
  if test "$(wc -l <"$naps")" -gt "$((grace + 60))"; then echo "no bound"; exit 1; fi
}
: >"$naps"
if said=$(wait_past_boot_grace "$uptime_file" "$grace" frozen); then wrong "a frozen uptime was accepted"; fi
case $said in *"REHEARSAL FAIL"*) ;; *) wrong "a frozen uptime: no failure message: $said" ;; esac
test "$(wc -l <"$naps" | tr -d " ")" -le "$((grace + 1))" || wrong "a frozen uptime waited $(wc -l <"$naps") times"

# An uptime that cannot be read as a number fails with a message: it is never
# taken as past the grace, and never ends the script without a word.
refused() {
  if said=$(wait_past_boot_grace "$2" "$grace" frozen 2>/dev/null); then wrong "$1: accepted"; fi
  case $said in *"REHEARSAL FAIL"*) ;; *) wrong "$1: no failure message: $said" ;; esac
}
: >"$naps"
for odd in "abc def" ".5 1" "-5.00 1" ""; do
  echo "$odd" >"$uptime_file"
  refused "an uptime of '$odd'" "$uptime_file"
done
: >"$uptime_file"
refused "an empty uptime file" "$uptime_file"
refused "a missing uptime file" "$work/none"

test "$failures" = 0 || { echo "$failures failure(s)" >&2; exit 1; }
echo "boot grace tests passed"
