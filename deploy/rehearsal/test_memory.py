"""Memory evidence seam, synthetic samples only (docs/live-trading/lessons-2026-10.md L1)."""
import contextlib
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone

SCRIPT = Path(__file__).resolve().parents[1] / "memory.py"
START = datetime(2026, 10, 19, tzinfo=timezone.utc)


class MemoryRecordTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.record = Path(folder.name) / "memory.jsonl"

    def samples(self, missing=None):
        rows = []
        for day in range(7):
            if day == missing:
                continue
            for minute, current in ((0, 100), (5, 300), (10, 500)):
                rows.append(dict(schema_version=1, week_start="2026-10-19",
                                 at=(START + timedelta(days=day, minutes=minute)).isoformat(),
                                 schedule={"ti-memory.timer": "OnCalendar=*-*-* *:0/5:00 UTC"},
                                 units={"ti-engine@roth-ira.service":
                                        dict(current_bytes=current, peak_bytes=600, active_state="active",
                                             load_state="loaded")},
                                 server=dict(total_bytes=2048, available_bytes=2048-current,
                                             used_bytes=current)))
        self.record.write_text("".join(json.dumps(row) + "\n" for row in rows))

    def report(self):
        return subprocess.run([sys.executable, str(SCRIPT), "report", "--record", str(self.record),
                               "--week-start", "2026-10-19"], capture_output=True, text=True)

    def test_full_week_peak_median_and_schedule_are_in_the_record(self):
        self.samples()
        result = self.report()
        self.assertEqual(result.returncode, 0, result.stderr)
        report = json.loads(result.stdout)
        self.assertEqual(report["server"]["peak_bytes"], 500)
        self.assertEqual(report["server"]["median_bytes"], 300)
        unit = report["units"]["ti-engine@roth-ira.service"]
        self.assertEqual((unit["peak_bytes"], unit["median_bytes"], unit["sampled_peak_bytes"]), (600, 300, 500))
        self.assertEqual(report["samples_per_day"], {f"2026-10-{day}": 3 for day in range(19, 26)})
        self.assertIn("OnCalendar=", report["schedules"][0]["schedule"]["ti-memory.timer"])

    def test_a_week_of_rows_the_sampler_wrote_is_accepted_by_the_report(self):
        spec = importlib.util.spec_from_file_location("memory", SCRIPT)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)

        def systemctl(*args):
            if args[0] == "cat":
                return "[Timer]\nOnCalendar=*-*-* *:0/5:00 UTC\n"
            if args[0] == "show":
                return "LoadState=loaded\nActiveState=active\nMemoryCurrent=512\nMemoryPeak=768\n"
            return ""

        proc = self.record.parent / "proc"
        proc.mkdir()
        (proc / "stat").write_text("cpu  90 0 0 0 0 0 0 10 0 0\n")
        meminfo = proc / "meminfo"
        meminfo.write_text("MemTotal: 2048 kB\nMemAvailable: 1024 kB\n")
        for day in range(7):
            module.sample(self.record, "2026-10-19", now=START + timedelta(days=day),
                          systemctl=systemctl, meminfo=meminfo, proc=proc)
        rows = [json.loads(line) for line in self.record.read_text().splitlines()]
        self.assertEqual([row["cpu"] for row in rows], [dict(total_ticks=100, steal_ticks=10)] * 7)
        result = self.report()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)["samples_per_day"],
                         {f"2026-10-{day}": 1 for day in range(19, 26)})

    def test_schedule_change_and_revert_keep_times_and_samples_after_sorting(self):
        self.samples()
        rows = [json.loads(line) for line in self.record.read_text().splitlines()]
        original = rows[0]["schedule"]
        changed = {"ti-memory.timer": "OnCalendar=*-*-* *:0/10:00 UTC"}
        for row in rows[2:5]:
            row["schedule"] = changed
        self.record.write_text("".join(json.dumps(row) + "\n" for row in reversed(rows)))
        result = self.report()
        self.assertEqual(result.returncode, 0, result.stderr)
        transitions = json.loads(result.stdout)["schedules"]
        self.assertEqual(transitions, [
            dict(since=rows[0]["at"], schedule=original, samples=2),
            dict(since=rows[2]["at"], schedule=changed, samples=3),
            dict(since=rows[5]["at"], schedule=original, samples=len(rows)-5),
        ])

    def test_duplicate_timestamp_refuses_report_including_equivalent_offsets(self):
        for at in (START.isoformat(), "2026-10-18T20:00:00-04:00"):
            with self.subTest(at=at):
                self.samples()
                row = json.loads(self.record.read_text().splitlines()[0])
                row["at"] = at
                with self.record.open("a") as stream:
                    stream.write(json.dumps(row) + "\n")
                result = self.report()
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("duplicate observation timestamp", result.stderr)
                self.assertEqual(result.stdout, "")

    def test_a_counter_beyond_64_bits_or_a_non_text_state_refuses_the_report(self):
        for key, value in (("current_bytes", 2**64), ("peak_bytes", 10**400), ("active_state", ["active"]),
                           # systemd's unavailable marker, and an active unit without a counter,
                           # are never measurements (the sampler records null or refuses).
                           ("peak_bytes", 2**64 - 1), ("current_bytes", None), ("peak_bytes", None),
                           ("load_state", ["loaded"])):
            with self.subTest(key=key):
                self.samples()
                rows = [json.loads(line) for line in self.record.read_text().splitlines()]
                rows[0]["units"]["ti-engine@roth-ira.service"][key] = value
                self.record.write_text("".join(json.dumps(row) + "\n" for row in rows))
                result = self.report()
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("invalid record line 1", result.stderr)
                self.assertEqual(result.stdout, "")
        self.samples()
        rows = [json.loads(line) for line in self.record.read_text().splitlines()]
        rows[0]["server"] = dict(total_bytes=2**64, available_bytes=0, used_bytes=2**64)
        self.record.write_text("".join(json.dumps(row) + "\n" for row in rows))
        result = self.report()
        self.assertIn("invalid record line 1", result.stderr)

    def test_a_wrong_typed_schema_version_or_schedule_refuses_the_report(self):
        for change in (dict(cpu=dict(total_ticks=4, steal_ticks=5)), dict(cpu=[]), dict(cpu=1.5),
                       dict(schema_version=True), dict(schema_version=1.0),
                       dict(schedule={"ti-memory.timer": None}), dict(schedule={"ti-memory.timer": ["x"]})):
            with self.subTest(change=change):
                self.samples()
                rows = [json.loads(line) for line in self.record.read_text().splitlines()]
                rows[0].update(change)
                self.record.write_text("".join(json.dumps(row) + "\n" for row in rows))
                result = self.report()
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("invalid record line 1", result.stderr)
                self.assertEqual(result.stdout, "")

    def test_the_sampler_refuses_server_memory_the_report_could_not_read(self):
        spec = importlib.util.spec_from_file_location("memory", SCRIPT)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)

        def systemctl(*args):
            if args[0] == "cat":
                return "[Timer]\nOnCalendar=*-*-* *:0/5:00 UTC\n"
            if args[0] == "show":
                return "LoadState=loaded\nActiveState=inactive\n"
            return ""

        meminfo = self.record.parent / "meminfo"
        meminfo.write_text(f"MemTotal: {2**54} kB\nMemAvailable: 1024 kB\n")
        self.record.write_text("earlier evidence\n")
        with self.assertRaises(ValueError):
            module.sample(self.record, "2026-10-19", now=START, systemctl=systemctl, meminfo=meminfo)
        self.assertEqual(self.record.read_text(), "earlier evidence\n")

    def test_a_line_nested_too_deep_refuses_the_report_with_its_number(self):
        self.samples()
        with self.record.open("a") as stream:
            stream.write("[" * 10**6 + "]" * 10**6 + "\n")
        result = self.report()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("invalid record line 22", result.stderr)
        self.assertEqual(result.stdout, "")

    def test_an_inactive_unit_without_counters_is_still_a_reading(self):
        self.samples()
        rows = [json.loads(line) for line in self.record.read_text().splitlines()]
        rows[0]["units"]["ti-engine@roth-ira.service"].update(current_bytes=None, peak_bytes=None,
                                                             active_state="inactive")
        self.record.write_text("".join(json.dumps(row) + "\n" for row in rows))
        result = self.report()
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_each_missing_day_fails_loudly(self):
        for day in range(7):
            with self.subTest(day=day):
                self.samples(missing=day)
                result = self.report()
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"missing samples for 2026-10-{19+day}", result.stderr)
                self.assertEqual(result.stdout, "", "never publish a partial week's report")

    def test_sampler_appends_actual_counters_server_total_and_schedule(self):
        spec = importlib.util.spec_from_file_location("memory", SCRIPT)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        calls = []

        def systemctl(*args):
            calls.append(args)
            if args[0] == "list-units":
                return "ti-engine@roth-ira.service loaded active running Engine\n"
            if args[0] == "list-unit-files":
                return "ti-memory.timer enabled enabled\n"
            if args[0] == "cat":
                return "[Timer]\nOnCalendar=*-*-* *:0/5:00 UTC\n"
            return "LoadState=loaded\nActiveState=active\nMemoryCurrent=512\nMemoryPeak=768\n"

        meminfo = self.record.parent / "meminfo"
        meminfo.write_text("MemTotal: 2048 kB\nMemAvailable: 1024 kB\n")
        for minute in (0, 5):
            module.sample(self.record, "2026-10-19", now=START + timedelta(minutes=minute),
                          systemctl=systemctl, meminfo=meminfo)
        rows = [json.loads(line) for line in self.record.read_text().splitlines()]
        self.assertEqual(len(rows), 2)
        self.assertEqual(rows[0]["server"]["used_bytes"], 1024 * 1024)
        self.assertEqual(rows[0]["units"]["ti-engine@roth-ira.service"]["peak_bytes"], 768)
        self.assertIn("ti-gateway.service", rows[0]["units"])
        self.assertIn("OnCalendar=", rows[0]["schedule"]["ti-memory.timer"])
        module.sample(self.record, "2026-10-19", now=START + timedelta(days=7),
                      systemctl=systemctl, meminfo=meminfo)
        self.assertEqual(len(self.record.read_text().splitlines()), 2, "week ends automatically")


class CpuStealTests(unittest.TestCase):
    """Synthetic /proc readings (docs/manual/server.md, "CPU steal")."""

    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.proc = Path(folder.name) / "proc"
        (self.proc / "sys/kernel/random").mkdir(parents=True)
        self.state = Path(folder.name) / "cpu-steal.json"
        self.steal_ticks = self.total = 0
        self.uptime, self.boot, self.said = 1000.0, "boot-a", []
        spec = importlib.util.spec_from_file_location("memory", SCRIPT)
        self.memory = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.memory)
        self.assertFalse(self.read(0))

    def write(self):
        user = self.total - self.steal_ticks
        # guest (the ninth field) is already inside user, so it is not added.
        (self.proc / "stat").write_text(f"cpu  {user} 0 0 0 0 0 0 {self.steal_ticks} {user} 0\ncpu0 1 2 3\n")
        (self.proc / "uptime").write_text(f"{self.uptime} 5.0\n")
        (self.proc / "sys/kernel/random/boot_id").write_text(self.boot + "\n")

    def check(self):
        return self.memory.steal(self.state, proc=self.proc, say=self.said.append)

    def read(self, percent, seconds=300):
        self.uptime += seconds
        self.total += seconds * 100
        self.steal_ticks += seconds * percent
        self.write()
        return self.check()

    def test_fifteen_minutes_above_thirty_percent_fails_until_it_is_low_again(self):
        self.assertEqual([self.read(58) for _ in range(4)], [False, False, True, True])
        self.assertIn("58.0%", self.said[-1])
        # A dip is the same episode; fifteen low minutes end it.
        self.assertEqual([self.read(p) for p in (5, 60, 5, 5, 5, 5)], [True, True, True, True, False, False])

    def test_a_timer_a_second_early_still_counts_as_fifteen_minutes(self):
        self.assertEqual([self.read(40, s) for s in (300, 299, 300)], [False, False, True])

    def test_the_threshold_itself_and_a_short_burst_do_not_page(self):
        self.assertEqual([self.read(p) for p in (30, 30, 30, 30, 90, 90, 10, 90, 90)], [False] * 9)

    def test_a_reset_counter_is_not_a_low_reading(self):
        for reboot in (False, True):
            with self.subTest(reboot=reboot):
                self.setUp()
                self.read(58), self.read(58)
                self.steal_ticks = self.total = 0
                if reboot:
                    self.boot, self.uptime = "boot-b", 0.0
                    self.total = 10**9
                self.uptime += 300
                self.write()
                self.assertFalse(self.check())
                self.assertIn("unknown", self.said[-1])
                self.assertTrue(self.read(58), "the two high readings before the reset still count")
                self.steal_ticks = self.total = 0
                self.uptime += 300
                self.write()
                self.assertTrue(self.check(), "a reset does not end an episode")

    def test_an_unreadable_counter_fails_visibly_and_changes_nothing(self):
        self.read(58), self.read(58)
        before = self.state.read_text()
        for text in ("", "cpu  1 2 3\n", "cpu  1 2 3 4 5 6 7 x\n"):
            (self.proc / "stat").write_text(text)
            with self.assertRaises(ValueError):
                self.check()
        self.assertEqual(self.state.read_text(), before)
        self.assertTrue(self.read(58))
        (self.proc / "stat").write_text("")
        self.assertTrue(self.check(), "an open episode stays open")

    def test_a_malformed_record_fails_until_steal_has_been_low_for_fifteen_minutes(self):
        good = json.loads(self.state.read_text())
        bad = [[], dict(good, last={}), dict(good, last=[]), dict(good, high_seconds="x"), dict(good, high_seconds=True),
               dict(good, low_seconds=-1), dict(good, low_seconds=float("nan")), dict(good, episode=1),
               # An integer too large for a float is corrupt, not a crash (OverflowError).
               dict(good, high_seconds=10**400), dict(good, low_seconds=10**400)]
        bad += [dict(good, last=dict(good["last"], **{key: value})) for key, value in
                (("boot", 1), ("uptime", "x"), ("uptime", float("nan")), ("uptime", 10**400), ("total_ticks", None),
                 ("total_ticks", 1.5), ("steal_ticks", True), ("steal_ticks", -1),
                 # More steal than all CPU time.
                 ("steal_ticks", 2**64),
                 ("steal_ticks", good["last"]["total_ticks"] + 1),
                 # No boot identity cannot establish a reboot.
                 ("boot", ""), ("boot", " "), ("boot", "boot-a "),
                 # Beyond the sum of eight 64-bit /proc counters.
                 ("total_ticks", 8 * 2**64))]
        # Steal is one 64-bit counter, and the other seven make up the rest.
        bad += [dict(good, last=dict(good["last"], total_ticks=2**64, steal_ticks=2**64)),
                dict(good, last=dict(good["last"], total_ticks=8 * (2**64 - 1), steal_ticks=0))]
        # Totals the writer never produces: both running at once, an open
        # episode already low for long enough to end, a closed one already high
        # for long enough to open.
        steal = self.memory.STEAL_SECONDS
        bad += [dict(good, high_seconds=60, low_seconds=60), dict(good, episode=True, low_seconds=steal),
                dict(good, episode=False, high_seconds=steal),
                # A run only ever adds a reading of at least STEAL_SHORTEST_SECONDS.
                dict(good, episode=True, low_seconds=30), dict(good, high_seconds=30),
                # Every record the check writes holds its last reading.
                dict(good, last=None), {k: v for k, v in good.items() if k != "last"}]
        for record in bad:
            with self.subTest(record=record):
                self.said.clear()
                self.state.write_text(json.dumps(record))
                self.assertTrue(self.read(5), "an episode may have been open, so it is taken as open")
                # The page carries the run's last line, so that line names the cause.
                self.assertIn("corrupt", self.said[-1])
                self.assertEqual([self.read(5) for _ in range(3)], [True, True, False])

    def test_a_tick_total_at_the_64_bit_maximum_is_still_a_reading(self):
        # The largest a single counter holds still round-trips as a reading.
        self.steal_ticks, self.total = 0, 2**64 - 1 - 60000
        self.read(0)
        self.said.clear()
        self.assertFalse(self.read(0))
        self.assertEqual(json.loads(self.state.read_text())["last"]["total_ticks"], 2**64 - 1)
        self.assertNotIn("corrupt", self.said[-1])
        # The next run reads the saved value back and accepts it.
        self.assertFalse(self.check())
        self.assertNotIn("corrupt", self.said[-1])

    def test_a_tick_total_above_the_64_bit_maximum_from_valid_counters_is_still_a_reading(self):
        # Each /proc counter fits 64 bits; their sum need not.
        largest = 2**64 - 1
        self.uptime += 300
        self.write()
        (self.proc / "stat").write_text(f"cpu  {largest} {largest} 0 0 0 0 0 0 0 0\n")
        self.state.unlink()
        self.assertFalse(self.check())
        self.assertEqual(json.loads(self.state.read_text())["last"]["total_ticks"], 2 * largest)
        self.said.clear()
        self.assertFalse(self.check())
        self.assertNotIn("corrupt", self.said[-1])

    def test_a_blank_boot_identity_is_an_unreadable_reading(self):
        self.read(58), self.read(58)
        before = self.state.read_text()
        for blank in ("", " "):
            self.boot = blank
            self.uptime += 300
            self.write()
            with self.assertRaises(ValueError):
                self.check()
            self.assertEqual(self.state.read_text(), before, "the last good baseline is kept")
        self.boot = "boot-a"
        self.assertTrue(self.read(58))
        self.boot = ""
        self.uptime += 300
        self.write()
        self.assertTrue(self.check(), "an open episode stays open")
        self.assertIn("unknown reading", self.said[-1])

    def test_an_impossible_live_reading_is_unreadable_and_never_saved(self):
        self.read(58), self.read(58)
        before = self.state.read_text()
        user = 2**64  # one /proc counter beyond 64 bits
        (self.proc / "stat").write_text(f"cpu  {user} 0 0 0 0 0 0 0 0 0\n")
        with self.assertRaises(ValueError):
            self.check()
        self.assertEqual(self.state.read_text(), before)
        for uptime in ("inf", "nan", "-5"):
            with self.subTest(uptime=uptime):
                self.uptime += 300
                self.write()
                (self.proc / "uptime").write_text(f"{uptime} 5.0\n")
                with self.assertRaises(ValueError):
                    self.check()
                self.assertEqual(self.state.read_text(), before)

    def test_a_record_nested_too_deep_to_decode_is_corrupt(self):
        depth = 10**6
        self.state.write_text("[" * depth + "]" * depth)
        self.assertTrue(self.read(5), "an episode may have been open, so it is taken as open")
        self.assertIn("corrupt", self.said[-1])
        self.assertEqual([self.read(5) for _ in range(3)], [True, True, False])

    def test_a_repeated_key_in_the_record_is_corrupt(self):
        self.read(58), self.read(58)
        self.assertTrue(self.read(58))
        self.assertTrue(self.read(5), "one low reading: open, low_seconds 300")
        good = json.loads(self.state.read_text())
        last = json.dumps(good["last"])
        texts = [json.dumps(good)[:-1] + ', "episode": false}',
                 json.dumps(dict(good, last=None)).replace('"last": null', '"last": ' + last[:-1]
                                                            + ', "boot": "boot-b"}')]
        for text in texts:
            with self.subTest(text=text):
                json.loads(text)  # well-formed JSON: only the repeated key is wrong
                self.state.write_text(text)
                self.assertTrue(self.read(5), "an episode may have been open, so it is taken as open")
                self.assertIn("corrupt", self.said[-1])

    def test_a_record_emptied_during_an_episode_does_not_end_it(self):
        self.read(58), self.read(58)
        self.assertTrue(self.read(58))
        self.state.write_text("")
        self.assertEqual([self.read(58) for _ in range(5)], [True] * 5)

    def test_a_corrupt_record_with_unreadable_counters_names_both(self):
        self.state.write_text("")
        (self.proc / "stat").write_text("")
        self.assertTrue(self.check())
        self.assertIn("corrupt", self.said[-1])
        self.assertIn("unavailable", self.said[-1])
        self.assertNotIn("episode of high steal", self.said[-1], "no high reading was taken")

    def run_main(self):
        """memory.py steal through main(): the exit status is the page."""
        def steal(record):
            return original(record, proc=self.proc, say=self.said.append)
        original, self.memory.steal = self.memory.steal, steal
        argv, sys.argv = sys.argv, ["memory.py", "steal", "--record", str(self.state)]
        try:
            with contextlib.redirect_stderr(io.StringIO()) as stderr:
                return self.memory.main(), stderr.getvalue()
        finally:
            self.memory.steal, sys.argv = original, argv

    def test_the_exit_status_is_the_page(self):
        self.uptime += 300
        self.total += 30000
        self.write()
        self.assertEqual(self.run_main(), (0, ""), "no episode: the unit succeeds")
        self.read(58), self.read(58), self.read(58)
        self.assertEqual(self.run_main()[0], 1, "an open episode fails the unit")
        (self.proc / "stat").write_text("")
        self.assertEqual(self.run_main()[0], 1, "an episode stays open when counters are unreadable")
        self.state.unlink()
        status, stderr = self.run_main()
        self.assertEqual(status, 1, "unreadable counters outside an episode fail the unit")
        self.assertIn("memory: FAIL", stderr)

    def test_a_manual_start_seconds_after_the_timer_is_not_a_reading(self):
        self.read(58), self.read(58)
        self.assertFalse(self.read(0, 2))
        self.assertTrue(self.read(58, 298))

    def test_the_weekly_record_keeps_the_raw_counters_and_null_when_unreadable(self):
        self.read(58)
        (self.proc / "meminfo").write_text("MemTotal: 2048 kB\nMemAvailable: 512 kB\n")
        record = self.proc.parent / "week.jsonl"

        def systemctl(*args):
            return "LoadState=loaded\nActiveState=inactive\n" if args[0] == "show" else ""
        for minute, text in ((0, None), (5, "cpu  broken\n")):
            if text:
                (self.proc / "stat").write_text(text)
            self.memory.sample(record, "2026-10-19", now=START + timedelta(minutes=minute), systemctl=systemctl,
                               meminfo=self.proc / "meminfo", proc=self.proc)
        rows = [json.loads(line) for line in record.read_text().splitlines()]
        self.assertEqual([row["cpu"] for row in rows],
                         [dict(total_ticks=self.total, steal_ticks=self.steal_ticks), None])

    def test_the_unit_runs_unattended_and_pages_through_the_existing_hook(self):
        systemd = SCRIPT.parent / "systemd"
        unit = (systemd / "ti-cpu-steal.service").read_text()
        for text in ("memory.py steal --record /var/lib/trend-investing/memory/cpu-steal.json",
                     "OnFailure=ti-unit-failed@%n.service", "User=ti-trader", "ProtectSystem=strict"):
            self.assertIn(text, unit)
        self.assertIn("OnCalendar=*-*-* *:0/5:00 UTC", (systemd / "ti-cpu-steal.timer").read_text())


if __name__ == "__main__":
    unittest.main()
