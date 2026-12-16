"""The momentum decision and the missing-mark refusal the engine's tests journal (internal/targetweight/testdata/wire)
are read by the probe's check of the engine's log, which fails a start whose order was refused for a missing mark and
states the latest decision (docs/manual/ibkr-adapter.md; ADR 0015). Synthetic data only; no network."""
import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from probe import DECIDED, ORDER_REFUSED, Report, check_engine_log  # noqa: E402
from test_relay import chained, log_group, log_header  # noqa: E402

WIRE = Path(__file__).resolve().parents[3] / "internal" / "targetweight" / "testdata" / "wire"


def decision(name, event_type):
    """The fixture's type, schema version and payload as a log_group line.

    Those are what is held here: log_group gives the line its own id and event_time and no causation, and the probe
    reads only a decision's type and payload, taking its cause from the committed group it stands in.
    """
    record = json.loads((WIRE / name).read_text())
    assert record["type"] == event_type
    return "decision", record["type"], record["schema_version"], record["payload"]


class DecisionFixtures(unittest.TestCase):
    def read(self, *decisions):
        """The probe's report on a log whose one delivered input was answered by decisions."""
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "engine.log"
            path.write_text(chained([log_header()] + log_group(
                1, [("input", "market.session.closed", 1, {"period_end": "x"})] + list(decisions))))
            report = Report()
            check_engine_log(str(path), 4, "dry-run", report, False, ["e:1"])
        return report

    def test_the_probe_states_the_decision_the_fixture_holds(self):
        report = self.read(decision("targets-decided.json", DECIDED))
        self.assertEqual(report.failures, 0, report.lines)
        self.assertTrue(any("latest decision: session 2025-02-28T21:00:00Z decided with 3 target(s)" in line
                            for line in report.lines), report.lines)

    def test_the_probe_fails_on_the_refusal_the_fixture_holds(self):
        report = self.read(decision("order-refused.json", ORDER_REFUSED))
        self.assertEqual(report.failures, 1, report.lines)
        self.assertTrue(any("1 order(s) refused for a missing mark: BBB" in line for line in report.lines), report.lines)


if __name__ == "__main__":
    unittest.main()
