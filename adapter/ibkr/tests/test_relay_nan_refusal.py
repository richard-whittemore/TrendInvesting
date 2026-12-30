"""The adapter's refusal to write NaN or an infinity names the file and the input (docs/manual/ibkr-adapter.md, "Every stop").

JSON cannot carry NaN or an infinity, so the outbox, the pending file and the
records beside them refuse to write one. The refusal is a stop (fail closed,
AGENTS.md), leaves the file as it was, and never says nothing was sent: an
order may have gone out earlier in the session. relay.py resolve refuses a
pending file hand-edited to hold one with a single line and changes nothing.
All values are synthetic.
"""
import contextlib
import io
import json
import os
import sys
import tempfile
import unittest
from pathlib import Path

adapter_dir = str(Path(__file__).resolve().parents[1])
if adapter_dir not in sys.path:
    sys.path.insert(0, adapter_dir)

import relay
import test_loop
from relay import Outbox, PendingInput

ENTRY = {"id": "tick:1", "event_type": "t", "schema_version": 1, "event_time": "2027-01-14T21:00:00Z",
         "payload": {"x": 1}}
BAD = {"nan": float("nan"), "infinity": float("inf"), "negative infinity": float("-inf")}


def snapshot(folder):
    """Every file in folder with its bytes, so a test can tell a file written from one left alone."""
    return {name: (Path(folder) / name).read_bytes() for name in sorted(os.listdir(folder))}


class WriteRefusalTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.pending = str(Path(self.dir.name) / "pending.json")

    def assert_refusal_names(self, caught, path, input_id=None):
        message = str(caught.exception)
        self.assertIn(path, message)
        if input_id is not None:
            self.assertIn(input_id, message)
        self.assertNotIn("not JSON compliant", message)
        self.assertNotIn("nothing was sent", message.lower())
        self.assertNotIn("not sent", message.lower())
        self.assertNotIn("\n", message)

    def test_the_outbox_names_itself_and_the_input_it_refused(self):
        outbox = Outbox(self.pending + ".outbox")
        outbox.append(ENTRY)
        before = snapshot(self.dir.name)
        for label, value in BAD.items():
            with self.subTest(label), self.assertRaises(ValueError) as caught:
                outbox.append(dict(ENTRY, id="tick:2", payload={"x": value}))
            self.assert_refusal_names(caught, outbox.path, "tick:2")
            self.assertEqual(snapshot(self.dir.name), before, "the outbox is left as it was")

    def test_an_extend_names_the_refused_input_among_several(self):
        outbox = Outbox(self.pending + ".outbox")
        outbox.append(dict(ENTRY, id="tick:0"))
        before = snapshot(self.dir.name)
        with self.assertRaises(ValueError) as caught:
            outbox.extend([dict(ENTRY, id="tick:1"), dict(ENTRY, id="tick:2", payload={"x": float("nan")})])
        self.assert_refusal_names(caught, outbox.path, "tick:2")
        self.assertNotIn("tick:1", str(caught.exception))
        self.assertEqual(snapshot(self.dir.name), before)

    def test_the_pending_file_names_itself_and_the_input_it_refused(self):
        pending = PendingInput(self.pending)
        pending.save({"id": "session:1", "payload": {"x": 1}})
        before = snapshot(self.dir.name)
        with self.assertRaises(ValueError) as caught:
            pending.save({"id": "session:2", "payload": {"x": float("inf")}})
        self.assert_refusal_names(caught, self.pending, "session:2")
        self.assertEqual(snapshot(self.dir.name), before, "the pending file is left as it was")

    def test_a_record_beside_the_pending_file_names_itself_and_its_input(self):
        pending = PendingInput(self.pending)
        with self.assertRaises(ValueError) as caught:
            pending.record_refusal("session:1", "tw-1", "a reason", order={"limit": float("nan")})
        self.assert_refusal_names(caught, pending.refused_path, "session:1")
        self.assertEqual(snapshot(self.dir.name), {})

    def test_the_run_ended_record_names_itself_and_the_input(self):
        pending = PendingInput(self.pending)
        with self.assertRaises(ValueError) as caught:
            pending.record_run_ended({"input": {"id": "session:1", "payload": {"x": float("nan")}}})
        self.assert_refusal_names(caught, pending.run_ended_path, "session:1")
        self.assertEqual(snapshot(self.dir.name), {})

    def test_saved_settlement_refuses_integer_overflow_at_any_depth(self):
        pending = PendingInput(self.pending)
        path = Path(pending.run_ended_path)
        for field in ("input", "outbox"):
            for sign in (1, -1):
                with self.subTest(field=field, sign=sign):
                    entry = dict(ENTRY, payload={"rows": [{"amount": sign * 10 ** 400}]})
                    record = dict(input={"id": "session:1"}, outbox=[], unsent=[], refused=relay.RUN_ENDED,
                                  run="earlier", reason="fresh run", at=ENTRY["event_time"], session_date="2027-01-14")
                    if field == "input":
                        record["input"]["payload"] = entry["payload"]
                    else:
                        record["outbox"] = [entry]
                    path.write_text("\n" + json.dumps(record) + "\n")
                    before = snapshot(self.dir.name)
                    with self.assertRaisesRegex(relay.HandoverRecordInvalid, "integer outside the finite float range") as caught:
                        pending.settled_orders()
                    self.assertIn(f"{path} line 2", str(caught.exception))
                    self.assertNotIn("is not JSON", str(caught.exception))
                    self.assertEqual(snapshot(self.dir.name), before)

    def test_the_never_sent_file_names_itself(self):
        pending = PendingInput(self.pending)
        with self.assertRaises(ValueError) as caught:
            pending.write_never_sent([{"input_id": "session:1", "x": float("nan")}])
        self.assert_refusal_names(caught, pending.never_sent_path, "session:1")
        self.assertEqual(snapshot(self.dir.name), {})

    def test_the_refusal_is_still_a_stop_for_the_adapter(self):
        self.assertTrue(issubclass(relay.FileNotEncodable, ValueError))


class ResolveRefusalTests(unittest.TestCase):
    def setUp(self):
        self.loops = test_loop.LoopTests("setUp")
        self.loops.setUp()
        self.addCleanup(self.loops.doCleanups)

    def hand_edit_to_hold_nan(self):
        path = Path(self.loops.pending)
        text = path.read_text()
        self.assertTrue(text.endswith("}"))
        path.write_text(text[:-1] + ',"pad":NaN}')

    def check_integer_overflow_refused(self, location, sign):
        second = self.loops.left_waiting_by_the_first_run("session:1", commits=True)
        path = Path(self.loops.pending)
        nested = [{"amount": sign * 10 ** 400}]
        if location == "pending":
            path.write_text(json.dumps(dict(json.loads(path.read_text()), pad=nested)))
        else:
            path = Path(self.loops.pending + relay.OUTBOX_SUFFIX)
            path.write_text(json.dumps([dict(ENTRY, id="fill:tw-paper-1:1", event_type=relay.FILL_TYPE,
                                             schema_version=relay.FILL_VERSION,
                                             payload={"client_order_id": "tw-paper-1", "pad": nested})]))
        before = snapshot(path.parent)
        if location == "outbox":
            with self.assertRaises(relay.HandoverRecordInvalid) as caught:
                relay.resolve_run_ended(PendingInput(self.loops.pending), "session:1", "fresh run", str(second.path))
            self.assertIn(str(path), str(caught.exception))
            self.assertIn("fill:tw-paper-1:1", str(caught.exception))
            self.assertNotIn("is not JSON", str(caught.exception))
        with contextlib.redirect_stderr(io.StringIO()) as err:
            code = relay.main(["resolve", "--run-ended", self.loops.pending, "session:1",
                               "--journal", str(second.path), "--reason", "fresh run"])
        self.assertEqual(code, 1)
        self.assertIn(str(path), err.getvalue())
        self.assertIn("an integer outside the finite float range", err.getvalue())
        self.assertNotIn("in settlement", err.getvalue())
        self.assertEqual(snapshot(path.parent), before)

    def test_integer_overflow_in_pending_refuses_settlement(self):
        self.check_integer_overflow_refused("pending", 1)

    def test_integer_overflow_in_outbox_report_refuses_settlement(self):
        self.check_integer_overflow_refused("outbox", -1)

    def test_finite_integer_keeps_its_type_and_value_through_settlement(self):
        second = self.loops.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.loops.pending)
        value = 2 ** 53 + 1
        pending.save(dict(pending.load(), pad=value))
        relay.resolve_run_ended(pending, "session:1", "fresh run", str(second.path))
        stored = pending.run_ended()[0]["input"]["pad"]
        self.assertIs(type(stored), int)
        self.assertEqual(stored, value)

    def test_resolve_run_ended_refuses_a_pending_file_holding_nan_in_one_line_and_changes_nothing(self):
        second = self.loops.left_waiting_by_the_first_run("session:1", commits=True)
        self.hand_edit_to_hold_nan()
        folder = Path(self.loops.pending).parent
        before = snapshot(folder)
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            code = relay.main(["resolve", "--run-ended", self.loops.pending, "session:1", "--journal",
                               str(second.path), "--reason", "a fresh run after a reboot"])
        self.assertEqual(code, 1)
        lines = err.getvalue().splitlines()
        self.assertEqual(len(lines), 1, err.getvalue())
        self.assertTrue(lines[0].startswith("refused: "))
        self.assertIn(self.loops.pending + ": it holds", lines[0])
        self.assertIn("session:1", lines[0])
        self.assertEqual(snapshot(folder), before, "nothing on disk changed")

    def test_a_refused_resolve_sets_no_malformed_entry_aside(self):
        # The settlement is encoded before anything is set aside, so a refused
        # resolve copies no entry into the set-aside file (fail closed,
        # AGENTS.md).
        def bool_version(e):
            e["schema_version"] = True

        second, _ = self.loops.damaged_retirement_left_by_the_first_run(bool_version)
        self.hand_edit_to_hold_nan()
        folder = Path(self.loops.pending).parent
        before = snapshot(folder)
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            code = relay.main(["resolve", "--run-ended", self.loops.pending, "session:1", "--journal",
                               str(second.path), "--reason", "a fresh run after a reboot",
                               "--set-aside-malformed"])
        self.assertEqual(code, 1)
        self.assertTrue(err.getvalue().startswith("refused: "), err.getvalue())
        self.assertEqual(snapshot(folder), before, "nothing on disk changed, no .set-aside file")

    def test_nan_in_a_struck_outbox_report_does_not_blame_the_waiting_input(self):
        second = self.loops.left_waiting_by_the_first_run("session:1", commits=True)
        outbox_path = Path(self.loops.pending + ".outbox")
        outbox_path.write_text(json.dumps([{
            "id": "fill:tw-paper-1:1", "event_type": relay.FILL_TYPE, "schema_version": relay.FILL_VERSION,
            "event_time": "2027-01-14T21:00:00Z",
            "payload": {"client_order_id": "tw-paper-1", "price": float("nan")}}]))
        folder = Path(self.loops.pending).parent
        before = snapshot(folder)
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            code = relay.main(["resolve", "--run-ended", self.loops.pending, "session:1", "--journal",
                               str(second.path), "--reason", "a fresh run after a reboot"])
        self.assertEqual(code, 1)
        self.assertEqual(len(err.getvalue().splitlines()), 1, err.getvalue())
        self.assertIn(str(outbox_path), err.getvalue())
        self.assertIn("fill:tw-paper-1:1", err.getvalue())
        self.assertNotIn("session:1", err.getvalue())
        self.assertEqual(snapshot(folder), before)

    def test_a_retry_met_by_a_pending_file_holding_nan_says_the_file_holds_it(self):
        self.loops.left_waiting_by_the_first_run("session:1", commits=True)
        self.hand_edit_to_hold_nan()
        pending = PendingInput(self.loops.pending)
        with self.assertRaises(ValueError) as caught:
            relay._canonical(pending.load(), self.loops.pending)
        self.assertIn(self.loops.pending, str(caught.exception))
        self.assertIn("holds", str(caught.exception))
        self.assertNotIn("cannot write", str(caught.exception))
        self.assertIn("it holds or would hold", str(caught.exception))


if __name__ == "__main__":
    unittest.main()
