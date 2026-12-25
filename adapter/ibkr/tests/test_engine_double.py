"""The engine stand-in resumes a crashed run as cmd/engine -resume does: from the committed prefix alone (ADR 0027).

internal/journal RecoverLog reads a durable log's header and its committed
groups; a crash's torn tail (complete records of a group with no commit,
then at most one fragment with no newline) is reported and left out, so
the resumed log holds the committed groups alone, under the crashed log's
header, and the adapter sends the torn input again
(docs/manual/restart.md). Everything here is synthetic.
"""
import hashlib
import json
import sys
import tempfile
import unittest
from pathlib import Path

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

from engine_double import EngineRefused, LoggedEngine
from relay import read_engine_log

OTHER_CONFIGURATION = "sha256:" + "2" * 64
OTHER_STRATEGY = "target-weight-momentum/2.0.0+rehearsal"
RELEASED = "risk.order.released"
# A released order in whole shares and one in a fraction of a share; the
# fractional release is schema version 4 (internal/event
# OrderReleasedFractionalVersion), the whole-share one version 3
# (OrderReleasedSafetyVersion). Synthetic instrument and quantities.
WHOLE = {"type": RELEASED, "schema_version": 3, "payload": {"instrument_id": "AAA", "quantity": 7, "send": True}}
FRACTIONAL = {"type": RELEASED, "schema_version": 4,
              "payload": {"instrument_id": "AAA", "quantity": 35000, "quantity_scale": 10000, "send": True}}


def envelope(engine, ident, sequence=None):
    """A synthetic input of engine's run under ident, at engine's next sequence unless sequence is given."""
    payload = {"input": ident}
    raw = json.dumps(payload, separators=(",", ":"))
    return {"id": ident, "type": "test.input", "envelope_version": 1, "schema_version": 1,
            "event_time": "2027-01-14T22:05:00Z", "recorded_at": "2027-01-14T22:05:00Z",
            "sequence": engine.next_sequence if sequence is None else sequence, "source": "engine",
            "configuration_hash": engine.configuration_hash, "strategy_version": engine.strategy_version,
            "payload": payload, "payload_hash": hashlib.sha256(raw.encode()).hexdigest()}


class ResumedTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.root = Path(self.dir.name)
        self.crashed = str(self.root / "run-a.log")
        self.resumed_log = str(self.root / "run-c.log")

    def crashed_run(self, **kwargs):
        """A run that committed its configuration and two inputs, then crashed."""
        engine = LoggedEngine(self.crashed, **kwargs)
        engine.decide(envelope(engine, "input-1"))
        engine.decide(envelope(engine, "input-2"))
        return engine

    def test_a_torn_last_line_is_left_out_of_the_resumed_log(self):
        self.crashed_run()
        committed = Path(self.crashed).read_bytes()
        with open(self.crashed, "ab") as f:
            f.write(b'{"record":{"sequence":4,"kind":"input","envelope":{"id":"inp')
        resumed = LoggedEngine.resumed(self.crashed, self.resumed_log)
        self.assertEqual(Path(self.resumed_log).read_bytes(), committed)
        self.assertEqual(resumed.next_sequence, 4)
        resumed.decide(envelope(resumed, "input-3"))
        self.assertEqual([i.id for i in read_engine_log(self.resumed_log).inputs][-1], "input-3")

    def test_an_uncommitted_group_is_left_out_and_its_input_is_committed_when_sent_again(self):
        engine = self.crashed_run()
        committed = Path(self.crashed).read_bytes()
        torn = envelope(engine, "input-3")
        engine.decide(torn)
        lines = Path(self.crashed).read_bytes().splitlines(keepends=True)
        self.assertTrue(lines[-1].startswith(b'{"commit"'))
        Path(self.crashed).write_bytes(b"".join(lines[:-1]))
        resumed = LoggedEngine.resumed(self.crashed, self.resumed_log)
        self.assertEqual(Path(self.resumed_log).read_bytes(), committed)
        self.assertNotIn("input-3", resumed.copied)
        resumed.decide(torn)
        self.assertEqual([i.id for i in read_engine_log(self.resumed_log).inputs][-1], "input-3")
        self.assertEqual(Path(self.resumed_log).read_bytes(), Path(engine.path).read_bytes() + lines[-1])

    def test_the_resumed_run_keeps_the_crashed_logs_header_identity(self):
        self.crashed_run(configuration_hash=OTHER_CONFIGURATION, strategy_version=OTHER_STRATEGY)
        resumed = LoggedEngine.resumed(self.crashed, self.resumed_log)
        self.assertEqual((resumed.configuration_hash, resumed.strategy_version),
                         (OTHER_CONFIGURATION, OTHER_STRATEGY))
        self.assertEqual(resumed.copied["input-2"][1]["configuration_hash"], OTHER_CONFIGURATION)
        resumed.decide(envelope(resumed, "input-3"))
        log = read_engine_log(self.resumed_log)
        self.assertEqual((log.configuration_hash, log.strategy_version), (OTHER_CONFIGURATION, OTHER_STRATEGY))

    def test_an_existing_log_is_continued_under_its_own_header_identity(self):
        self.crashed_run(configuration_hash=OTHER_CONFIGURATION, strategy_version=OTHER_STRATEGY)
        again = LoggedEngine(self.crashed)
        self.assertEqual((again.configuration_hash, again.strategy_version), (OTHER_CONFIGURATION, OTHER_STRATEGY))

    def test_an_existing_log_of_another_run_is_refused(self):
        self.crashed_run(configuration_hash=OTHER_CONFIGURATION, strategy_version=OTHER_STRATEGY)
        with self.assertRaises(EngineRefused):
            LoggedEngine(self.crashed, strategy_version="target-weight-boost/9.9.9")

    def test_a_copied_reply_keeps_each_decisions_schema_version_fractional_included(self):
        engine = LoggedEngine(self.crashed, decisions={"input-1": [WHOLE, FRACTIONAL]})
        sent = envelope(engine, "input-1")
        first = engine.decide(sent)
        resumed = LoggedEngine.resumed(self.crashed, self.resumed_log)
        again = resumed.decide(sent)
        self.assertEqual([(d["type"], d["schema_version"]) for d in again["payload"]["decisions"]],
                         [(RELEASED, 3), (RELEASED, 4)])
        self.assertEqual(again, first)

    def test_a_damaged_committed_record_is_refused_not_copied(self):
        self.crashed_run()
        lines = Path(self.crashed).read_text(encoding="utf-8").splitlines(keepends=True)
        lines[3] = lines[3].replace('"input-1"', '"input-X"', 1)
        Path(self.crashed).write_text("".join(lines), encoding="utf-8")
        with self.assertRaises(EngineRefused):
            LoggedEngine.resumed(self.crashed, self.resumed_log)
        self.assertFalse(Path(self.resumed_log).exists())

    def stop_mark(self):
        """The mark a clean stop leaves after the log's last commit, with no newline (ADR 0027, amended 2026-12-15)."""
        last = json.loads(Path(self.crashed).read_text(encoding="utf-8").splitlines()[-1])["commit"]
        return '{{"stopped":{{"sequence":{},"record_hash":"{}"}}}}'.format(last["sequence"], last["record_hash"]).encode()

    def test_a_cleanly_stopped_log_is_not_resumed(self):
        self.crashed_run()
        mark = self.stop_mark()
        with open(self.crashed, "ab") as f:
            f.write(mark)
        with self.assertRaises(EngineRefused):
            LoggedEngine.resumed(self.crashed, self.resumed_log)
        self.assertFalse(Path(self.resumed_log).exists())

    def test_bytes_after_a_clean_stops_mark_are_damage(self):
        self.crashed_run()
        mark = self.stop_mark()
        with open(self.crashed, "ab") as f:
            f.write(mark + b'{"rec')
        with self.assertRaises(EngineRefused):
            LoggedEngine.resumed(self.crashed, self.resumed_log)
        self.assertFalse(Path(self.resumed_log).exists())

    def test_a_carriage_return_inside_a_committed_line_ends_no_line(self):
        # JSON whitespace may hold a carriage return; only a newline ends a
        # line of the durable log, as internal/journal reads it.
        self.crashed_run()
        lines = Path(self.crashed).read_bytes().splitlines(keepends=True)
        first_commit = next(i for i, line in enumerate(lines) if line.startswith(b'{"commit"'))
        lines[first_commit] = lines[first_commit].replace(b'{"commit":', b'{"commit":\r', 1)
        Path(self.crashed).write_bytes(b"".join(lines))
        resumed = LoggedEngine.resumed(self.crashed, self.resumed_log)
        self.assertEqual(sorted(resumed.copied)[-2:], ["input-1", "input-2"])
        self.assertEqual(Path(self.resumed_log).read_bytes(), b"".join(lines))

    def test_a_decision_envelope_without_a_positive_schema_version_is_refused(self):
        # internal/event Envelope.Validate: the schema version must be positive.
        engine = LoggedEngine(self.crashed, decisions={"input-1": [dict(WHOLE, schema_version=0)]})
        engine.decide(envelope(engine, "input-1"))
        with self.assertRaises(EngineRefused):
            LoggedEngine.resumed(self.crashed, self.resumed_log)
        self.assertFalse(Path(self.resumed_log).exists())


if __name__ == "__main__":
    unittest.main()
