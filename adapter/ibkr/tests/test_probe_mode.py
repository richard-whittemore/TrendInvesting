"""The same-day probe always compares the start's mode with the one the
operator states (docs/manual/ibkr-adapter.md, "The same-day probe"): no
default mode, and an empty or unknown mode fails the start check instead of
skipping it."""
import inspect
import sys
import unittest
from pathlib import Path

folder = Path(__file__).resolve().parents[1]
if str(folder) not in sys.path:
    sys.path.insert(0, str(folder))

import probe  # noqa: E402

START = "ibkr adapter starting mode=paper client_id=12 sending=on ibapi=10.51.01"


class ProbeModeTests(unittest.TestCase):
    def test_run_has_no_default_mode(self):
        self.assertIs(inspect.signature(probe.run).parameters["mode"].default, inspect.Parameter.empty)

    def test_an_empty_or_unknown_mode_fails_the_start_check(self):
        for mode in ("", None, "Paper", "sim"):
            with self.subTest(mode=mode):
                report = probe.Report()
                probe.check_journal([START], 12, mode, report)
                self.assertTrue(any(line.startswith("probe: FAIL the adapter started") for line in report.lines),
                                report.lines)

    def test_a_valid_but_different_stated_mode_fails_the_start_check(self):
        for mode in ("dry-run", "live"):
            with self.subTest(mode=mode):
                report = probe.Report()
                probe.check_journal([START], 12, mode, report)
                self.assertTrue(any(line.startswith("probe: FAIL the adapter started") for line in report.lines),
                                report.lines)

    def test_the_stated_mode_still_passes_a_matching_start(self):
        report = probe.Report()
        probe.check_journal([START], 12, "paper", report)
        self.assertTrue(any(line.startswith("probe: ok the adapter started") for line in report.lines), report.lines)


if __name__ == "__main__":
    unittest.main()
