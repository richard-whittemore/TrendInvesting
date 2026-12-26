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
from test_relay import LOG_CHAIN, LOG_CONFIGURATION, chained, log_group, log_header  # noqa: E402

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


def header(strategy_version):
    """A durable log header stamped by an engine running strategy_version ("<strategy>/<rules>+<build>", ADR 0016)."""
    return json.dumps({"log_version": 1, "chain_algorithm": LOG_CHAIN, "configuration_hash": LOG_CONFIGURATION,
                       "strategy_version": strategy_version}, separators=(",", ":")) + "\n"


class NoDecisionYet(unittest.TestCase):
    """With no decision among this start's, the probe's note explains when the next is due by the strategy the
    engine's log header names: Momentum at a month's last session (docs/manual/momentum.md, "1. When"), Boost every
    session (docs/manual/boost.md, "The rule in plain words"), and neither when the header names another."""

    def note(self, strategy_version, queued=False, delivered=False):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "engine.log"
            path.write_text(chained([header(strategy_version)] + log_group(
                1, [("input", "market.session.closed", 1, {"period_end": "x"})])))
            report = Report()
            check_engine_log(str(path), 4, "dry-run", report, queued, ["e:1"], delivered=delivered)
        if not queued:
            self.assertEqual(report.failures, 0, report.lines)
        notes = [line for line in report.lines if line.startswith("probe: no decision yet")]
        self.assertEqual(len(notes), 1, report.lines)
        return notes[0]

    def test_momentum_names_the_month_end(self):
        self.assertEqual(self.note("momentum/1.48.0+abc"),
                         "probe: no decision yet: the first is made at the close of a month's last session, from the "
                         "morning delivery after it")

    def test_boost_names_every_session(self):
        self.assertEqual(self.note("boost/1.48.0+abc"),
                         "probe: no decision yet: Boost decides each session after its warm-up, after the close, "
                         "from the morning delivery after it")

    def test_a_batch_this_start_delivered_that_drew_no_decision_says_so_plainly(self):
        for version, rule in (("momentum/1.48.0+abc", "the first is made at the close of a month's last session, from "
                                                      "the morning delivery after it"),
                              ("boost/1.48.0+abc", "Boost decides each session after its warm-up, after the close, "
                                                   "from the morning delivery after it"),
                              ("unknown", None)):
            with self.subTest(version=version):
                self.assertEqual(self.note(version, queued=True, delivered=True),
                                 "probe: no decision yet: this start's batch drew no decision"
                                 + ("; " + rule if rule else ""))

    def test_another_strategy_is_not_given_either_rule(self):
        for version in ("target-weight-ira/1.0.0+test", "momentumx/1.0.0+a", "Boost/1.0.0+a", "unknown"):
            with self.subTest(version=version):
                self.assertEqual(self.note(version), "probe: no decision yet: this start recorded no target decision")


if __name__ == "__main__":
    unittest.main()
