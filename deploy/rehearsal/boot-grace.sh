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

# whole_uptime file: the uptime in whole seconds, or a failure naming what the
# file held.
whole_uptime() {
  local up=""
  read -r up _ <"$1" || test -n "$up" || fail "the host's uptime could not be read from $1"
  case ${up%%.*} in
    "" | *[!0-9]*) fail "the host's uptime in $1 is not a number: '$up'" ;;
  esac
  echo "${up%%.*}"
}

# wait_past_boot_grace [uptime-file [grace [sleep-command]]]: returns once the
# uptime is more than the grace, saying so while it waits. It waits at most
# the grace plus one second, then fails.
wait_past_boot_grace() {
  local file=${1:-/proc/uptime} grace=${2:-} nap=${3:-sleep} up step=0
  # fail() in a command substitution ends only that subshell, so its message
  # is passed on and the failure repeated here.
  if test -z "$grace"; then grace=$(boot_grace_seconds) || { echo "$grace"; exit 1; }; fi
  up=$(whole_uptime "$file") || { echo "$up"; exit 1; }
  if test "$up" -le "$grace"; then
    echo "waiting for the host's uptime (now ${up}s) to pass the network watchdog's ${grace}s boot grace"
  fi
  while test "$up" -le "$grace"; do
    step=$((step + 1))
    test "$step" -le "$((grace + 1))" || fail "the host's uptime did not pass ${grace}s: $up"
    "$nap" 1
    up=$(whole_uptime "$file") || { echo "$up"; exit 1; }
  done
}
