#!/bin/bash
# The wait before the network watchdog's drill, sourced by network-watchdog.sh
# and test-boot-grace.sh. The watchdog does nothing until its host has been up
# for BOOT_GRACE_SECONDS (deploy/network_watchdog.py); in a container
# /proc/uptime is the Docker VM's, which can be younger than that. The caller
# defines fail().

# boot_grace_seconds [watchdog.py]: the watchdog's own limit, read from its
# source so the number lives in one place.
boot_grace_seconds() {
  local grace
  grace=$(sed -n 's/^BOOT_GRACE_SECONDS = \([0-9][0-9]*\)$/\1/p' "${1:-/deploy/network_watchdog.py}")
  test -n "$grace" || fail "the watchdog's boot grace could not be read from ${1:-/deploy/network_watchdog.py}"
  echo "$grace"
}

# wait_past_boot_grace [uptime-file [grace [sleep-command]]]: returns once the
# uptime is more than the grace, saying so while it waits. It waits at most
# the grace plus ten steps of one second, then fails.
wait_past_boot_grace() {
  local file=${1:-/proc/uptime} grace nap=${3:-sleep} up _ step=0
  grace=${2:-$(boot_grace_seconds)}
  read -r up _ <"$file"
  while test "${up%.*}" -le "$grace"; do
    if test "$step" = 0; then
      echo "waiting for the host's uptime (now ${up%.*}s) to pass the network watchdog's ${grace}s boot grace"
    fi
    step=$((step + 1))
    test "$step" -le "$((grace + 10))" || fail "the host's uptime did not pass ${grace}s: $up"
    "$nap" 1
    read -r up _ <"$file"
  done
}
