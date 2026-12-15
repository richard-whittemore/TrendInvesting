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
        self.commands = []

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
                before = self.state.read_text()
                self.host.broken = broken
                self.assertEqual([self.fire() for _ in range(5)], [0] * 5)
                self.assertEqual((self.host.restarts, self.state.read_text()), (0, before))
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
                    dict(since="x"), dict(since=float("nan")), dict(since=-1), dict(last_restart=True),
                    dict(last_restart=float("inf")), dict(backoff=1, last_restart=None),
                    dict(restarted=1, since=None), dict(down=1, since=None), dict(interface=7), dict(message=None)):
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
        before = self.state.read_text()
        self.host.broken = {"addr"}
        self.assertEqual([self.fire(), self.fire()], [1, 1])
        self.assertEqual(self.state.read_text(), before)
        self.assertIn("is back", self.host.said[-1])
        self.host.broken = set()
        self.assertEqual([self.fire() for _ in range(3)], [1, 1, 0])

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
