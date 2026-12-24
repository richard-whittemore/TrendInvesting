"""Network watchdog seam: synthetic readings, no real command (docs/manual/server.md, "The network watchdog")."""
import importlib.util
import json
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[1] / "network_watchdog.py"
SYSTEMD = Path(__file__).resolve().parents[1] / "systemd"


def load():
    spec = importlib.util.spec_from_file_location("network_watchdog", SCRIPT)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class Host:
    """A stand-in host: one interface whose readings a test sets."""

    def __init__(self, name="net7"):
        self.name, self.setup, self.address, self.route = name, "configured", True, True
        self.links = f"  1 lo loopback carrier unmanaged\n  2 {name} ether routable {{setup}}\n  3 tailscale0 none routable unmanaged\n"
        self.broken, self.restarts, self.heals, self.clock, self.said = set(), 0, True, 10_000.0, []
        self.commands, self.restart_fails = [], False

    def run(self, *args, timeout=20):
        self.commands.append(args)
        if args[0] == "networkctl":
            if "networkctl" in self.broken:
                raise subprocess.TimeoutExpired(args, timeout)
            return self.links.format(setup=self.setup)
        if args[:4] == ("ip", "-j", "-4", "route"):
            return json.dumps([dict(dst="default", dev=self.name, metric=100)] if self.route else [])
        if args[:4] == ("ip", "-j", "-4", "addr"):
            if "addr" in self.broken:
                return "not json"
            return json.dumps([dict(ifname=self.name, addr_info=[dict(family="inet", scope="global")])]
                              if self.address else [{}])
        if args == ("systemctl", "restart", "systemd-networkd.service"):
            self.restarts += 1
            if self.restart_fails == "timeout":
                raise subprocess.TimeoutExpired(args, timeout)
            if self.restart_fails:
                raise subprocess.CalledProcessError(1, args)
            if self.heals:
                self.setup, self.address, self.route = "configured", True, True
            return ""
        raise AssertionError(f"unexpected command {args}")

    def sleep(self, seconds):
        self.clock += seconds

    def lose(self):
        self.setup, self.address, self.route = "failed", False, False


class NetworkWatchdogTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.state = Path(folder.name) / "state.json"
        self.host = Host()

    def fire(self, minutes=1):
        self.host.clock += 60 * minutes
        return load().watch(self.state, run=self.host.run, now=lambda: self.host.clock,
                            sleep=self.host.sleep, say=self.host.said.append)

    def test_a_healthy_interface_is_left_alone(self):
        self.assertEqual([self.fire() for _ in range(5)], [0] * 5)
        self.assertEqual(self.host.restarts, 0)

    def test_a_failed_interface_is_restarted_once_and_the_unit_fails_once_it_is_back(self):
        self.fire()
        self.host.lose()
        self.assertEqual(self.fire(), 0, "one bad reading is not acted on")
        self.assertEqual(self.host.restarts, 0)
        self.assertEqual(self.fire(), 1, "the recovery pages through OnFailure=")
        self.assertEqual(self.host.restarts, 1)
        self.assertIn("net7", self.host.said[-1])
        self.assertIn("is back", self.host.said[-1])
        # A page lost while the network settles is offered again in the same
        # episode, which pages each channel once; then the unit is well.
        self.assertEqual([self.fire() for _ in range(4)], [1, 1, 0, 0])
        self.assertEqual(self.host.restarts, 1)

    def test_a_failed_setup_is_acted_on_while_the_old_lease_still_holds(self):
        self.fire()
        self.host.setup = "failed"
        self.fire()
        self.assertEqual(self.fire(), 1)
        self.assertEqual(self.host.restarts, 1)

    def test_a_lost_address_alone_is_acted_on(self):
        self.fire()
        self.host.address = False
        self.fire()
        self.fire()
        self.assertEqual(self.host.restarts, 1)

    def test_one_bad_reading_that_clears_pages_nothing(self):
        self.fire()
        self.host.lose()
        self.fire()
        self.host.setup, self.host.address, self.host.route = "configured", True, True
        self.assertEqual([self.fire(), self.fire()], [0, 0])
        self.host.lose()
        self.fire()
        self.assertEqual(self.host.restarts, 0, "bad readings must be consecutive")

    def test_restarts_back_off_to_hourly_while_the_network_stays_down(self):
        self.fire()
        self.host.lose()
        self.host.heals = False
        times = []
        for _ in range(60 * 6):
            before = self.host.restarts
            self.assertEqual(self.fire(), 0, "nothing can be paged while the server is offline")
            if self.host.restarts > before:
                times.append(self.host.clock)
        gaps = [b - a for a, b in zip(times, times[1:])]
        self.assertGreaterEqual(min(gaps), 5 * 60)
        self.assertEqual(gaps, sorted(gaps))
        self.assertGreaterEqual(gaps[-1], 60 * 60)
        self.assertLessEqual(len(times), 10)

    def test_a_network_that_comes_back_later_pages_then(self):
        self.fire()
        self.host.lose()
        self.host.heals = False
        self.fire()
        self.assertEqual(self.fire(), 0)
        self.host.setup, self.host.address, self.host.route = "configured", True, True
        self.assertEqual(self.fire(), 1)
        self.assertIn("is back", self.host.said[-1])

    def test_a_flapping_interface_keeps_its_backoff(self):
        self.fire()
        for _ in range(30):
            self.host.lose()
            self.fire()
            self.fire()
        self.assertLessEqual(self.host.restarts, 4)

    def test_a_restart_that_does_not_help_pages_while_the_network_still_works(self):
        self.fire()
        self.host.setup, self.host.heals = "failed", False
        self.fire()
        self.assertEqual([self.fire(), self.fire()], [1, 1])
        self.assertEqual(self.host.restarts, 1)
        self.assertIn("still", self.host.said[-1])

    def test_an_unknown_reading_is_logged_and_changes_nothing(self):
        for broken in ({"addr"}, {"networkctl"}):
            with self.subTest(broken=broken):
                self.host = Host()
                self.fire()
                before = json.loads(self.state.read_text())
                self.host.broken = broken
                self.assertEqual([self.fire() for _ in range(5)], [0] * 5)
                self.assertEqual((self.host.restarts, json.loads(self.state.read_text())), (0, dict(before, unknown=5)))
                self.assertIn("unknown", self.host.said[-1])

    def test_the_interface_is_found_after_a_boot_with_no_route(self):
        self.host = Host("enp0s9")
        self.host.lose()
        self.fire()
        self.assertEqual(self.fire(), 1)
        self.assertEqual(self.host.restarts, 1)

    def test_an_ambiguous_interface_is_unknown(self):
        self.host.links += "  4 net8 ether no-carrier failed\n"
        self.host.lose()
        self.assertEqual([self.fire() for _ in range(3)], [0] * 3)
        self.assertEqual(self.host.restarts, 0)
        self.assertIn("unknown", self.host.said[-1])

    def test_an_interface_networkd_does_not_manage_is_left_alone(self):
        self.fire()
        self.host.setup, self.host.address = "unmanaged", False
        self.assertEqual([self.fire() for _ in range(3)], [0] * 3)
        self.assertEqual(self.host.restarts, 0)

    def test_an_unsaved_state_stops_the_restart(self):
        self.fire()
        self.host.lose()
        self.fire()
        self.state.unlink()
        self.state.mkdir()
        with self.assertRaises(OSError):
            self.fire()
        self.assertEqual(self.host.restarts, 0, "a restart that cannot be recorded cannot be bounded")

    def test_a_corrupt_state_waits_out_a_backoff_before_a_restart(self):
        self.state.write_text("{")
        self.host.lose()
        for _ in range(4):
            self.fire()
        self.assertEqual(self.host.restarts, 0)
        for _ in range(3):
            self.fire()
        self.assertEqual(self.host.restarts, 1)

    def test_a_wrongly_typed_state_waits_out_a_backoff_before_a_restart(self):
        fresh = dict(load().FRESH)
        for bad in (dict(down="x"), dict(down=True), dict(restarted=-1), dict(backoff=1.5), dict(page_runs=None),
                    dict(unknown=-1), dict(unknown="x"),
                    dict(since="x"), dict(since=float("nan")), dict(since=-1), dict(last_restart=True),
                    dict(last_restart=float("inf")), dict(backoff=1, last_restart=None),
                    dict(since=10**12), dict(since=10**400), dict(backoff=1, last_restart=10**12),
                    dict(backoff=1, last_restart=10**400),
                    dict(restarted=1, since=None), dict(down=1, since=None),
                    dict(attempts=-1), dict(attempts="x"), dict(attempts=1, since=None),
                    dict(attempts=1, restarted=2, since=1.0), dict(failed_interface=7),
                    dict(interface=7), dict(message=None)):
            with self.subTest(bad=bad):
                self.host = Host()
                self.state.write_text(json.dumps(dict(fresh, **bad)))
                self.host.lose()
                for _ in range(4):
                    self.fire()
                self.assertEqual(self.host.restarts, 0)
                for _ in range(3):
                    self.fire()
                self.assertEqual(self.host.restarts, 1)

    def test_nothing_is_done_in_the_first_three_minutes_after_boot(self):
        self.host.lose()
        self.host.clock = 0.0
        self.assertEqual([self.fire(), self.fire()], [0, 0])
        self.assertEqual((self.host.commands, self.state.exists()), ([], False))
        self.fire()
        self.assertEqual(self.host.restarts, 0, "the first reading is at three minutes")
        self.fire()
        self.assertEqual(self.host.restarts, 1)

    def test_an_unknown_reading_keeps_a_pending_page_open_without_using_a_run(self):
        self.fire()
        self.host.lose()
        self.fire()
        self.assertEqual(self.fire(), 1)
        before = json.loads(self.state.read_text())
        self.host.broken = {"addr"}
        self.assertEqual([self.fire(), self.fire()], [1, 1])
        self.assertEqual(json.loads(self.state.read_text()), dict(before, unknown=2))
        self.assertIn("is back", self.host.said[-1])
        self.host.broken = set()
        self.assertEqual([self.fire() for _ in range(3)], [1, 1, 0])

    def test_readings_that_never_work_fail_the_unit_until_one_does(self):
        self.fire()
        self.host.broken = {"networkctl"}
        self.assertEqual([self.fire() for _ in range(29)], [0] * 29)
        self.assertEqual([self.fire() for _ in range(3)], [1] * 3, "one episode, kept open")
        self.assertIn("no reading has worked for 32 runs", self.host.said[-1])
        self.assertIn("networkctl", self.host.said[-1])
        self.host.broken = set()
        self.assertEqual(self.fire(), 0)
        self.host.broken = {"addr"}
        self.assertEqual([self.fire() for _ in range(30)], [0] * 29 + [1], "the count starts again")
        self.assertEqual(self.host.restarts, 0)

    def test_an_hour_with_the_network_up_starts_the_waits_over(self):
        self.fire()
        self.host.lose()
        self.host.heals = False
        self.fire()
        self.fire()
        self.host.setup, self.host.address, self.host.route = "configured", True, True
        for _ in range(61):
            self.fire()
        self.host.lose()
        self.fire()
        self.fire()
        self.assertEqual(self.host.restarts, 2)
        for _ in range(5):
            self.fire()
        self.assertEqual(self.host.restarts, 3, "five minutes after the restart, not ten")

    def come_back(self):
        self.host.setup, self.host.address, self.host.route = "configured", True, True

    def saved(self):
        return json.loads(self.state.read_text())

    def test_one_up_reading_after_an_hour_down_does_not_start_the_waits_over(self):
        self.fire()
        self.host.lose()
        self.host.heals = False
        while self.host.restarts < 5:
            self.fire()
        last = self.host.clock - 60
        for _ in range(58):
            self.fire()
        self.assertEqual(self.host.restarts, 5)
        self.come_back()
        self.fire(minutes=2)
        self.assertEqual(self.host.clock - last, 61 * 60)
        self.host.lose()
        self.fire()
        self.fire()
        self.assertEqual(self.host.restarts, 6)
        for _ in range(58):
            self.fire()
        self.assertEqual(self.host.restarts, 6, "the next wait is an hour, not five minutes")

    def test_only_an_unbroken_hour_of_up_readings_starts_the_waits_over(self):
        def down():
            self.host.setup = "failed"

        def no_route():
            self.host.route = False

        def unknown():
            self.host.broken = {"addr"}
        for broken_by in (down, no_route, unknown):
            with self.subTest(broken_by=broken_by.__name__):
                self.host = Host()
                self.state.unlink(missing_ok=True)
                self.fire()
                self.host.lose()
                self.fire()
                self.fire()
                self.assertEqual((self.host.restarts, self.saved()["backoff"]), (1, 1))
                for _ in range(59):
                    self.fire()
                broken_by()
                self.fire()
                self.come_back()
                self.host.broken = set()
                for _ in range(60):
                    self.fire()
                    self.assertEqual(self.saved()["backoff"], 1)
                self.fire()
                self.assertEqual((self.host.restarts, self.saved()["backoff"]), (1, 0))

    def test_a_state_with_no_usable_up_time_keeps_its_waits_and_starts_the_hour_again(self):
        missing = object()
        for value in (missing, None, "x", True, -1, 0, float("nan"), float("-inf"), float("inf"), Host().clock + 61,
                      10**12, 10**400, [], {}):
            with self.subTest(value="missing" if value is missing else value):
                self.host = Host()
                state = dict(load().FRESH, interface="net7", backoff=5, last_restart=self.host.clock - 3600)
                state.pop("up_since", None)
                if value is not missing:
                    state["up_since"] = value
                self.state.write_text(json.dumps(state))
                for _ in range(60):
                    self.fire()
                    self.assertEqual(self.saved()["backoff"], 5)
                self.fire()
                self.assertEqual(self.saved()["backoff"], 0)

    def test_a_time_later_than_the_clock_is_not_used_and_one_equal_to_it_is(self):
        fresh, now = dict(load().FRESH), 10000.0
        for key in ("up_since", "since", "last_restart"):
            with self.subTest(key=key):
                kept = dict(fresh, **{key: now})
                self.state.write_text(json.dumps(kept))
                self.assertEqual(load().load(self.state, now), kept)
                self.state.write_text(json.dumps(dict(kept, **{key: now + 0.001})))
                self.assertNotEqual(load().load(self.state, now)[key], now + 0.001)

    def test_a_network_that_returns_soon_after_the_restart_pages_in_that_run(self):
        self.fire()
        self.host.lose()
        self.host.heals, polls = False, []

        def sleep(seconds):
            self.host.clock += seconds
            polls.append(seconds)
            if len(polls) == 2:
                self.host.setup, self.host.address, self.host.route = "configured", True, True
        self.host.sleep = sleep
        self.fire()
        self.assertEqual(self.fire(), 1)
        self.assertEqual(len(polls), 2)
        self.assertIn("is back", self.host.said[-1])

    def test_an_address_without_a_route_after_the_restart_is_not_back(self):
        self.fire()
        self.host.lose()
        self.host.heals = False

        def sleep(seconds):
            self.host.clock += seconds
            self.host.setup, self.host.address = "configured", True
        self.host.sleep = sleep
        self.fire()
        self.assertEqual(self.fire(), 0)
        self.assertEqual(self.host.restarts, 1)
        self.assertIn("is not back", self.host.said[-1])

    def test_equal_default_routes_on_two_interfaces_are_unknown(self):
        def run(*args, timeout=20):
            if args[:4] == ("ip", "-j", "-4", "route"):
                return json.dumps([dict(dst="default", dev=dev, metric=100) for dev in ("net7", "net8")])
            return Host.run(self.host, *args, timeout=timeout)
        self.host.run, self.host.setup = run, "failed"
        self.assertEqual([self.fire() for _ in range(3)], [0] * 3)
        self.assertEqual(self.host.restarts, 0)
        self.assertIn("tie", self.host.said[-1])

    def test_a_remembered_interface_that_is_gone_is_not_used(self):
        self.fire()
        self.host.links = self.host.links.replace("net7", "net9")
        self.host.lose()
        self.fire()
        self.assertEqual(json.loads(self.state.read_text())["interface"], "net9")

    def test_an_unknown_reading_between_down_readings_neither_counts_nor_clears(self):
        self.fire()
        self.host.lose()
        self.fire()
        self.host.broken = {"addr"}
        self.assertEqual(self.fire(), 0)
        self.assertEqual(self.saved()["down"], 1, "a reading that cannot be made does not clear the count")
        self.host.broken = set()
        self.fire()
        self.assertEqual(self.host.restarts, 1, "no good reading came between the two down readings")

    def test_down_readings_alternating_with_unknown_ones_still_restart(self):
        self.fire()
        self.host.lose()
        self.host.heals = False
        for _ in range(4):
            self.fire()
            self.host.broken = {"addr"}
            self.fire()
            self.host.broken = set()
        self.assertGreaterEqual(self.host.restarts, 1)

    def test_a_new_primary_interface_starts_the_down_count_again(self):
        self.fire()
        self.host.lose()
        self.fire()
        self.host.links = self.host.links.replace("net7", "net9")
        self.host.name = "net9"
        self.fire()
        self.assertEqual((self.saved()["interface"], self.saved()["down"]), ("net9", 1))
        self.assertEqual(self.host.restarts, 0, "one down reading of net7 and one of net9 are not two in a row")
        self.fire()
        self.assertEqual(self.host.restarts, 1)

    def test_an_interruption_keeps_the_backoff_and_the_incident(self):
        def unknown():
            self.host.broken = {"addr"}

        def new_interface():
            self.host.links = self.host.links.replace("net7", "net9")
            self.host.name = "net9"
        for interrupt in (unknown, new_interface):
            with self.subTest(interrupt=interrupt.__name__):
                self.host = Host()
                self.state.unlink(missing_ok=True)
                self.fire()
                self.host.lose()
                self.host.heals = False
                self.fire()
                self.fire()
                before = self.saved()
                self.assertEqual((before["attempts"], before["backoff"], before["down"]), (1, 1, 2))
                interrupt()
                self.fire()
                after = self.saved()
                self.assertEqual(after["down"], 2 if interrupt is unknown else 1)
                for key in ("attempts", "restarted", "backoff", "last_restart", "since", "page_runs", "message"):
                    self.assertEqual(after[key], before[key], key)

    def test_a_failed_restart_command_is_an_attempt_and_not_a_restart(self):
        self.fire()
        self.host.lose()
        self.host.heals, self.host.restart_fails = False, True
        self.fire()
        self.assertEqual(self.fire(), 0)
        self.assertEqual(self.host.restarts, 1)
        self.assertEqual((self.saved()["attempts"], self.saved()["restarted"]), (1, 0))
        self.come_back()
        self.assertEqual(self.fire(), 1, "the recovery still pages")
        self.assertIn("restarted 0 time(s) (1 of 1 restart command(s) failed or did not confirm in time) "
                      "and the network is back", self.host.said[-1])

    def test_a_restart_command_that_times_out_may_have_restarted(self):
        self.fire()
        self.host.lose()
        self.host.heals, self.host.restart_fails = False, "timeout"
        self.fire()
        self.fire()
        self.assertIn("network-watchdog: the restart command failed or did not confirm in time (TimeoutExpired); "
                      "the restart may or may not have happened", self.host.said)
        self.come_back()
        self.assertEqual(self.fire(), 1, "the recovery still pages")
        self.assertIn("(1 of 1 restart command(s) failed or did not confirm in time)", self.host.said[-1])

    def test_the_page_names_the_interface_the_incident_started_on(self):
        self.fire()
        self.host.lose()
        self.host.heals = False
        self.fire()
        self.fire()
        self.assertEqual(self.host.restarts, 1)
        self.host.links = self.host.links.replace("net7", "net9")
        self.host.name = "net9"
        self.come_back()
        self.assertEqual(self.fire(), 1)
        self.assertIn("network-watchdog: net7 had failed or had no address", self.host.said[-1])

    def test_a_successful_restart_is_counted_as_one(self):
        self.fire()
        self.host.lose()
        self.host.heals = False
        self.fire()
        self.fire()
        self.assertEqual((self.saved()["attempts"], self.saved()["restarted"]), (1, 1))
        self.come_back()
        self.assertEqual(self.fire(), 1)
        self.assertIn("restarted 1 time(s) and the network is back", self.host.said[-1])
        self.assertNotIn("failed)", self.host.said[-1])

    def test_still_failed_reports_the_route_it_saw_not_a_working_network(self):
        self.fire()
        self.host.setup, self.host.heals, self.host.restart_fails = "failed", False, True
        self.fire()
        self.assertEqual(self.fire(), 1)
        said = self.host.said[-1]
        self.assertIn("still failed after 1 restart attempt(s) of systemd-networkd, 0 of them confirmed", said)
        self.assertIn("still has the default route", said)
        self.assertNotIn("network works", said)

    def test_a_state_saved_before_attempts_were_counted_keeps_its_pending_page(self):
        message = "network-watchdog: net7 had failed; systemd-networkd was restarted 1 time(s) and the network is back"
        old = dict(load().FRESH, interface="net7", restarted=0, since=self.host.clock - 600, page_runs=2,
                   message=message)
        old.pop("attempts")
        old.pop("failed_interface")
        self.state.write_text(json.dumps(old))
        self.assertEqual([self.fire(), self.fire(), self.fire()], [1, 1, 0])
        self.assertEqual(self.host.restarts, 0)
        old = dict(old, restarted=1, page_runs=0, last_restart=self.host.clock - 60, backoff=1)
        self.state.write_text(json.dumps(old))
        self.assertEqual(self.fire(), 1, "the old restart count is taken as attempts, so the recovery pages")
        self.assertIn("net7 had failed", self.host.said[-1])
        self.assertIn("restarted 1 time(s) and the network is back", self.host.said[-1])

    def test_the_unit_is_confined_and_pages_through_the_existing_hook(self):
        unit = (SYSTEMD / "ti-network-watchdog.service").read_text()
        for line in ("OnFailure=ti-unit-failed@%n.service", "Type=oneshot", "Restart=no", "NoNewPrivileges=true",
                     "ProtectSystem=strict", "ProtectHome=true", "CapabilityBoundingSet=",
                     "RestrictAddressFamilies=AF_UNIX AF_NETLINK", "RuntimeDirectoryPreserve=yes"):
            self.assertIn(line, unit.splitlines())
        timer = (SYSTEMD / "ti-network-watchdog.timer").read_text()
        self.assertIn("Unit=ti-network-watchdog.service", timer)
        source = SCRIPT.read_text()
        for word in ("reboot", "poweroff", "ens5"):
            self.assertNotIn(word, source)


if __name__ == "__main__":
    unittest.main()
