"""Read the synthetic groups checked by Go (ADR 0030 §§1–5)."""
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
HELPER = "./cmd/state-check"
for folder in (ROOT / "adapter/ibkr", ROOT / "adapter/ibkr/tests"):
    if str(folder) not in sys.path:
        sys.path.insert(0, str(folder))

import account_state
import relay


class AccountStateTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        temp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(temp.cleanup)
        cls.directory = Path(temp.name)
        cls.helper = cls.directory / "state-check"
        subprocess.run(["go", "build", "-buildvcs=false", "-o", cls.helper, HELPER], cwd=ROOT, check=True)
        subprocess.run(["go", "test", "-count=1", HELPER, "-args", "-fixtures", cls.directory],
                       cwd=ROOT, check=True)

    def read_state(self, path, recording_format, input_sequence):
        before = path.read_bytes()
        try:
            return account_state.read_state(self.helper, recording_format, path, input_sequence)
        finally:
            self.assertEqual(path.read_bytes(), before)

    def checked_records(self, path, recording_format):
        """Check even schema zero independently of Go's envelope validation (ADR 0017, ADR 0027)."""
        header, *lines = path.read_bytes().splitlines()
        previous = hashlib.sha256(relay.engine_log.canonical_bytes(json.loads(header))).digest()
        records = []
        for sequence, record_kind in enumerate(("input", "input", "decision", "input", "decision"), 1):
            raw = lines.pop(0)
            parsed = json.loads(raw)
            record = parsed["record"] if recording_format == "log" else parsed
            self.assertEqual((record["sequence"], record["kind"]), (sequence, record_kind))
            envelope = record["envelope"]
            # The payload is the last envelope field, just before the record hash.
            payload = raw.partition(b'"payload":')[2].rpartition(b'},"record_hash":')[0]
            self.assertEqual(hashlib.sha256(payload).hexdigest(), envelope["payload_hash"])
            previous = relay.engine_log.chain_next(previous, record_kind, envelope, payload)
            self.assertEqual("sha256:" + previous.hex(), record["record_hash"])
            if recording_format == "log" and sequence in (1, 3, 5):
                self.assertEqual(json.loads(lines.pop(0)), {"commit": {
                    "sequence": sequence, "record_hash": record["record_hash"]}})
            records.append(envelope)
        self.assertEqual(lines, [])
        for index, seq in ((2, 2), (4, 3)):
            decision, switch = records[index], records[index - 1]
            self.assertEqual((decision["id"], decision["type"], decision["sequence"]),
                             (f"account-state:{seq}", "strategy.account.state", seq - 1))
            self.assertEqual((switch["type"], switch["sequence"]), ("operator.kill-switch", seq))
            self.assertEqual(decision["causation_id"], switch["id"])
            self.assertEqual(decision["correlation_id"], switch["id"])
            for key in ("event_time", "recorded_at"):
                self.assertEqual(decision[key], switch[key])
        return records

    def test_supported_state(self):
        for strategy in ("boost", "momentum"):
            for recording_format in ("log", "journal"):
                with self.subTest(strategy=strategy, recording_format=recording_format):
                    path = self.directory / f"{strategy}.{recording_format}"
                    records = self.checked_records(path, recording_format)
                    self.assertEqual([records[i]["schema_version"] for i in (2, 4)], [1, 1])
                    state = self.read_state(path, recording_format, 3)
                    self.assertEqual(state, records[4]["payload"])
                    self.assertEqual(state["strategy_id"], strategy)
                    self.assertEqual(state["input_sequence"], 3)
                    self.assertEqual(state["input_id"], "switch:3")
                    self.assertEqual(state["previous_state_id"], "account-state:2")
                    self.assertIsNone(state["start"])
                    self.assertIs(state["standing"][0]["kill_switch_engaged"], False)
                    self.assertEqual(state["standing"][0]["kill_switch_input_id"], "switch:3")

    def test_earlier_input(self):
        for strategy in ("boost", "momentum"):
            for recording_format in ("log", "journal"):
                for suffix, version in (("", 1), ("-record-5-v2", 2)):
                    with self.subTest(strategy=strategy, recording_format=recording_format, version=version):
                        path = self.directory / f"{strategy}{suffix}.{recording_format}"
                        records = self.checked_records(path, recording_format)
                        self.assertEqual(records[4]["schema_version"], version)
                        state = self.read_state(path, recording_format, 2)
                        self.assertEqual(state["input_sequence"], 2)
                        self.assertIs(state["standing"][0]["kill_switch_engaged"], True)
                        self.assertEqual(state, records[2]["payload"])

    def assert_refusal(self, at, version):
        for strategy in ("boost", "momentum"):
            for recording_format in ("log", "journal"):
                with self.subTest(strategy=strategy, recording_format=recording_format, record=at, version=version):
                    path = self.directory / f"{strategy}-record-{at}-v{version}.{recording_format}"
                    expected = self.checked_records(self.directory / f"{strategy}.{recording_format}", recording_format)
                    expected[at - 1]["schema_version"] = version
                    self.assertEqual(self.checked_records(path, recording_format), expected)
                    with self.assertRaises(relay.ResolveRefused) as caught:
                        self.read_state(path, recording_format, 3)
                    reason = (f"unsupported account state schema version {version}" if version
                              else "invalid event envelope: schema version must be positive")
                    self.assertIn(str(path), str(caught.exception))
                    self.assertIn(f"record {at}: {reason}", str(caught.exception))

    def test_state_must_end_group(self):
        for strategy in ("boost", "momentum"):
            for recording_format in ("log", "journal"):
                for at in (3, 5):
                    for case, reason in (("duplicate", "duplicate account state"),
                                         ("nonlast", "account state must be last in its group")):
                        path = self.directory / f"{strategy}-{case}-after-{at}.{recording_format}"
                        with self.subTest(path=path):
                            with self.assertRaises(relay.ResolveRefused) as caught:
                                self.read_state(path, recording_format, 3)
                            self.assertIn(f"{path}: record {at + 1}: {reason}", str(caught.exception))

    def test_group_refusals(self):
        cases = (
            ("missing-final", 3, 4, "missing account state"),
            ("missing-earlier", 3, 2, "missing account state"),
            ("missing-mark", 3, 3, "refusal mark mismatch"),
            ("two-marks", 3, 2, "more than one mark"),
            ("misplaced-mark", 3, 3, "immediately before account state"),
            ("failed-stop", 2, 2, "state needs investigation"),
            ("failed-with-state", 3, 2, "state needs investigation"),
            ("stopping-mark", 2, 2, "stopping refusal: state needs investigation"),
            ("stop-with-state", 3, 2, "stopping refusal: state needs investigation"),
            ("link-account", 3, 5, "account mismatch"),
            ("foreign-start", 3, 3, "start mismatch"),
        )
        for recording_format in ("log", "journal"):
            for name, sequence, record, reason in cases:
                path = self.directory / f"{name}.{recording_format}"
                with self.subTest(path=path):
                    with self.assertRaises(relay.ResolveRefused) as caught:
                        self.read_state(path, recording_format, sequence)
                    self.assertIn(f"{path}: record {record}: ", str(caught.exception))
                    self.assertIn(reason, str(caught.exception))

    def test_unknown_state_version_refused(self):
        for version in (2, 2**32 - 1):
            self.assert_refusal(5, version)

    def test_earlier_state_version_refused(self):
        for version in (2, 2**32 - 1):
            self.assert_refusal(3, version)

    def test_zero_state_version_refused(self):
        for at in (3, 5):
            self.assert_refusal(at, 0)


if __name__ == "__main__":
    unittest.main()
