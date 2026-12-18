# shellcheck shell=bash
# shellcheck disable=SC2154  # reports is inside-systemd.sh's
# The network watchdog under systemd, sourced by inside-systemd.sh
# (docs/manual/server.md, "The network watchdog"). The real unit, with its own
# confinement, asks systemd for the restart. Only the container's readings (ip,
# networkctl) and its systemd-networkd are stand-ins.

rehearse_network_watchdog() {
  local unit=ti-network-watchdog.service hook_unit=ti-unit-failed@ti-network-watchdog.service.service
  # Not under /run, which the container mounts noexec.
  local stand=/usr/local/lib/ti-netstand before pages run
  rm -rf "$stand"
  install -d -m 0755 "$stand/bin"
  install -D -m 0755 /deploy/network_watchdog.py /usr/local/libexec/trend-investing/network_watchdog.py
  cp "/deploy/systemd/$unit" /etc/systemd/system/
  install -d "/etc/systemd/system/$unit.d"
  printf '[Service]\nEnvironment=PATH=%s/bin:/usr/sbin:/usr/bin:/sbin:/bin\n' "$stand" >"/etc/systemd/system/$unit.d/rehearsal.conf"
  cat >"$stand/bin/networkctl" <<STAND
#!/bin/sh
if test -e $stand/down; then setup=failed; else setup=configured; fi
echo "  1 lo   loopback carrier  unmanaged"
echo "  2 net7 ether    routable \$setup"
STAND
  cat >"$stand/bin/ip" <<STAND
#!/bin/sh
if test -e $stand/down; then echo '[]'; exit 0; fi
case "\$*" in
  *route*) echo '[{"dst":"default","dev":"net7","metric":100}]' ;;
  *) echo '[{"ifname":"net7","addr_info":[{"family":"inet","scope":"global"}]}]' ;;
esac
STAND
  chmod 0755 "$stand/bin/networkctl" "$stand/bin/ip"
  cat >/etc/systemd/system/systemd-networkd.service <<UNIT
[Unit]
Description=Stand-in network (rehearsal): a restart brings it back

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'echo started >>$stand/starts; rm -f $stand/down'
UNIT
  : >"$stand/starts"
  systemctl daemon-reload
  rm -f "$reports/unit-failures.json"
  before=$(instances)
  pages=$(pushover_pages)

  # The watchdog does nothing in its first minutes after a boot, and the
  # container's uptime is the Docker VM's.
  wait_past_boot_grace

  # Healthy: left alone, however often it is checked.
  for run in 1 2 3; do
    systemctl start "$unit" || fail "the watchdog failed on a healthy interface (run $run): $(journalctl -u "$unit" --no-pager -o cat | tail -n 5)"
  done
  test ! -s "$stand/starts" || fail "the watchdog restarted a healthy network"
  test "$(instances)" = "$before" || fail "the watchdog paged for a healthy network"

  # Failed: one reading waits, the second restarts it once and pages.
  touch "$stand/down"
  systemctl start "$unit" || fail "the watchdog failed on a first bad reading"
  test ! -s "$stand/starts" || fail "the watchdog acted on one bad reading"
  if systemctl start "$unit" 2>/dev/null; then fail "the watchdog did not report the recovered network: $(journalctl -u "$unit" --no-pager -o cat | tail -n 5)"; fi
  test "$(wc -l <"$stand/starts")" = 1 || fail "the network was restarted $(wc -l <"$stand/starts") times, want once"
  for _ in $(seq 150); do
    if test "$(instances)" -gt "$before" && test "$(systemctl show -p ActiveState --value "$hook_unit")" != activating; then break; fi
    sleep 0.1
  done
  test "$(pushover_pages)" = "$((pages + 1))" || fail "the restarted network did not page once"
  # The phone is told which unit failed; its journal line stays on the host
  # (ADR 0028; manual server, "The network watchdog").
  decoded_bodies | grep -q "$unit failed" || fail "no channel named $unit as failed"
  if decoded_bodies | grep -q 'net7 had failed'; then fail "a phone page includes the watchdog's journal line"; fi
  check_failure_evidence "$unit" "$(systemctl show -p InvocationID --value "$unit")" "the network is back"

  # The repeats of the same news page nobody twice, then the unit is well.
  for run in 1 2; do systemctl start "$unit" 2>/dev/null || true; done
  sleep 2
  systemctl start "$unit" || fail "the watchdog is still failed after its repeats"
  test "$(pushover_pages)" = "$((pages + 1))" || fail "one episode paged more than once"
  test "$(wc -l <"$stand/starts")" = 1 || fail "the network was restarted again after it came back"

  systemctl stop systemd-networkd.service
  rm -rf "/etc/systemd/system/$unit.d" "/etc/systemd/system/$unit" /etc/systemd/system/systemd-networkd.service "$stand"
  rm -f "$reports/unit-failures.json"
  systemctl daemon-reload
  pass "the network watchdog leaves a healthy interface alone; a failed one is restarted once, by the confined unit, and pages once when it is back"
}
