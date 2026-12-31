"""An outbox append keeps every queued entry's own text, and the start guard's refusals stop before resume or cleanup.

See docs/manual/ibkr-adapter.md, "Never late" and "The margin ratio". Every
figure, ID and log here is synthetic.
"""
import copy
import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

import outbox_guard
import relay
import test_outbox_guard as guard
import test_start_cleanup_compare as start
from test_delivery import RUN

RAW = b"0.0049999999999999999999"
# Kept texts whose numbers no JSON writer of the adapter writes, beside one it does.
KEPT = {"raw decimal": RAW, "NaN": b"NaN", "exponent past a float": b"1e400"}
BATCHED = "a margin reading is never part of a stream batch"


def entry(ident, figure=1):
    return dict(id=ident, event_type="test.input", schema_version=1, event_time=guard.AT, payload={"figure": figure})


def retirement(ident="order-retired:tw-1"):
    return dict(entry(ident), event_type="execution.order.retired")


class OutboxWriterTests(unittest.TestCase):
    """Outbox.extend and append_once copy each kept entry as the file held it, as strike_all does."""

    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.box = relay.Outbox(str(Path(folder.name) / "outbox.json"))
        self.path = Path(self.box.path)

    def queued(self, number):
        """A file holding an ordinary entry, then one stating number as its figure, written as text."""
        self.path.unlink(missing_ok=True)
        self.box.extend([entry("first"), entry("held", 7)])
        data = self.path.read_bytes()
        self.assertEqual(data.count(b'"figure":7'), 1)
        self.path.write_bytes(data.replace(b'"figure":7', b'"figure":' + number))
        return [t.encode() for t in relay._element_texts(self.path.read_text())]

    def test_extend_keeps_each_queued_entry_as_the_file_held_it(self):
        for name, number in KEPT.items():
            with self.subTest(kept=name):
                texts = self.queued(number)
                new = entry("new")
                self.box.extend([new])
                self.assertEqual(self.path.read_bytes(), b"[" + b",".join(texts) + b"," +
                                 json.dumps(new, separators=(",", ":")).encode() + b"]")

    def test_append_once_keeps_each_queued_entry_as_the_file_held_it(self):
        for name, number in KEPT.items():
            with self.subTest(kept=name):
                texts = self.queued(number)
                gone = retirement()
                self.assertTrue(self.box.append_once(gone))
                self.assertEqual(self.path.read_bytes(), b"[" + b",".join(texts) + b"," +
                                 json.dumps(gone, separators=(",", ":")).encode() + b"]")
                held = self.path.read_bytes()
                self.assertFalse(self.box.append_once(gone))
                self.assertEqual(self.path.read_bytes(), held)

    def test_an_adapter_written_file_is_written_as_before(self):
        # Control: the same bytes as one write of the whole list.
        entries = [entry("a"), entry("b", 0.5), retirement()]
        self.box.extend(entries[:1])
        self.box.extend(entries[1:2])
        self.box.append_once(entries[2])
        self.assertEqual(self.path.read_bytes(), json.dumps(entries, separators=(",", ":")).encode())

    def test_a_new_entry_is_still_validated_and_encoded(self):
        # Control: only queued texts are copied; a new entry is refused as
        # before, with nothing recorded (fail closed, AGENTS.md).
        cases = {
            "not encodable": (entry("new", float("nan")), relay.FileNotEncodable),
            "not an entry": (dict(entry("new"), extra=1), relay.OutboxInvalid),
            "ID already queued": (entry("first"), relay.OutboxInvalid),
            "folding envelope": (dict(entry("new"), envelope=dict(
                id="new", type="test.input", TYPE="x", schema_version=1, event_time=guard.AT,
                payload={"figure": 1})), relay.OutboxInvalid),
        }
        for name, (new, error) in cases.items():
            for write in ("extend", "append_once"):
                with self.subTest(case=name, write=write):
                    self.queued(RAW)
                    held = self.path.read_bytes()
                    if write == "append_once" and name == "ID already queued":
                        self.assertFalse(self.box.append_once(new))
                    else:
                        with self.assertRaises(error):
                            getattr(self.box, write)([new] if write == "extend" else new)
                    self.assertEqual(self.path.read_bytes(), held)

    def test_extend_refuses_a_new_entry_repeating_one_in_the_same_write(self):
        self.queued(RAW)
        held = self.path.read_bytes()
        with self.assertRaises(relay.OutboxInvalid):
            self.box.extend([entry("new"), entry("new")])
        self.assertEqual(self.path.read_bytes(), held)


class AppendBeforeCleanupTests(unittest.TestCase):
    """An unrelated append between the guard and cleanup leaves a queued figure's text for cleanup to compare."""

    waiting = guard.StartTests.waiting
    prepare, commit, evidence = start.StartCleanupTests.prepare, start.StartCleanupTests.commit, \
        start.StartCleanupTests.evidence
    observe, verified = start.StartCleanupTests.observe, start.StartCleanupTests.verified

    def raw(self, entries):
        """Queue entries with the reconciliation's committed 0.005 stated as raw decimal text in the outbox."""
        entries[1]["payload"]["total_cash"] = 0.005
        self.commit(entries)
        self.loop.outbox.extend(entries)
        box = Path(self.loop.outbox.path)
        data = box.read_bytes()
        self.assertEqual(data.count(b"0.005"), 1)
        box.write_bytes(data.replace(b"0.005", RAW))
        return box

    def appended_then_refused(self, running):
        entries = self.prepare()
        if running:
            self.loop.start()
        box = self.raw(entries)
        self.observe([], error=relay.OutboxInvalid, reason=start.CONFLICT, running=running,
                     inject=lambda: self.loop.outbox.append(start.OTHER))
        self.verified()
        self.assertIn(RAW, box.read_bytes())
        self.assertEqual([e["id"] for e in self.loop.outbox.load()], [e["id"] for e in entries] + ["other"])
        self.assertIn(guard.STOP, self.message)

    def test_start_append_after_the_guard_keeps_the_text_and_cleanup_refuses(self):
        self.appended_then_refused(running=False)

    def test_running_append_after_the_guard_keeps_the_text_and_cleanup_refuses(self):
        self.appended_then_refused(running=True)

    def test_start_cleanup_refuses_number_damage_with_no_other_writer(self):
        # Control: with no other writer the start cleanup compares exact
        # numbers (docs/manual/ibkr-adapter.md, "Never late").
        for case in ("1 against 1.0", "raw decimal"):
            with self.subTest(case=case):
                entries = self.prepare()
                if case == "raw decimal":
                    box = self.raw(entries)
                    queued = []
                else:
                    recorded = copy.deepcopy(entries)
                    self.assertIs(type(entries[0]["payload"]["excess_liquidity"]), int)
                    recorded[0]["payload"]["excess_liquidity"] = float(entries[0]["payload"]["excess_liquidity"])
                    self.commit(recorded)
                    queued = entries
                self.observe(queued, error=relay.OutboxInvalid, reason=start.CONFLICT)
                self.verified()
                self.assertEqual([e["id"] for e in self.loop.outbox.load()], [e["id"] for e in entries])
                if case == "raw decimal":
                    self.assertIn(RAW, box.read_bytes())

    def test_start_stops_on_an_inexact_committed_number_before_cleanup(self):
        # Control: a committed record stating a number no float holds stops
        # the start at the log's first read, before resume or cleanup
        # (docs/manual/ibkr-adapter.md, "A number the engine would not write").
        entries = self.prepare()
        entries[1]["payload"]["total_cash"] = 0.005
        self.commit(entries)
        data = self.path.read_bytes()
        self.assertEqual(data.count(b"0.005"), 1)
        self.path.write_bytes(data.replace(b"0.005", RAW))
        self.observe(entries, error=relay.ResolveRefused, reason="cannot hold exactly", early=True)
        self.assertEqual(self.reads, [])
        self.assertEqual([e["id"] for e in self.loop.outbox.load()], [e["id"] for e in entries])


class GuardStopsFirstTests(unittest.TestCase):
    """A candidate the start guard refuses stops the start before resume or cleanup (no_effects)."""

    fresh, waiting, refused = guard.StartTests.fresh, guard.StartTests.waiting, guard.StartTests.refused

    def test_guard_refusals_stop_before_resume_and_cleanup(self):
        # Control (docs/manual/ibkr-adapter.md, "The margin ratio").
        for case in ("zero rule", "unclear urgent identity", "pending with no usable ID"):
            with self.subTest(case=case):
                adapter = self.fresh()
                adapter.outbox.extend(start.candidates())
                if case == "zero rule":
                    adapter.outbox.append(guard.reading("zero", excess=0.0))
                    words = ("zero rule",)
                elif case == "unclear urgent identity":
                    adapter.outbox.append(guard.urgent_ambiguities()["market_closed"])
                    words = ("cannot be judged",)
                else:
                    envelope = adapter._envelope(start.OTHER, relay.read_engine_log(self.site.engine_log))
                    Path(adapter.pending.path).write_text(json.dumps(dict(envelope, id="")))
                    words = ("the pending input has no usable ID",)
                with mock.patch.object(type(adapter), "_drop_unsent",
                                       side_effect=AssertionError("cleanup ran")) as cleanup:
                    self.refused(*words)
                cleanup.assert_not_called()


class BatchedMarginReadingTests(unittest.TestCase):
    """A margin reading is only ever queued as an ordinary entry (docs/manual/ibkr-adapter.md, "The margin ratio")."""

    fresh, waiting, refused = guard.StartTests.fresh, guard.StartTests.waiting, guard.StartTests.refused

    def shapes(self, adapter, reading=None):
        reading = reading or guard.reading("margin")
        envelope = adapter._envelope(reading, relay.read_engine_log(self.site.engine_log))
        return {"run": dict(reading, run=RUN),
                "envelope": dict(reading, envelope=dict(envelope, correlation_id=RUN))}

    def test_start_refuses_a_batched_margin_reading_before_resume(self):
        for shape in ("run", "envelope"):
            for where in ("outbox only", "staged only", "half-moved", "pending beside it"):
                with self.subTest(shape=shape, where=where):
                    adapter = self.fresh()
                    batched = self.shapes(adapter)[shape]
                    if where in ("staged only", "half-moved"):
                        guard.stage(adapter, [batched], queued=0)
                    if where != "staged only":
                        adapter.outbox.append(batched)
                    if where == "pending beside it":
                        self.waiting(guard.reading("margin"))
                    self.refused('"margin"', BATCHED)

    def test_running_check_refuses_a_batched_margin_reading(self):
        for shape in ("run", "envelope"):
            with self.subTest(shape=shape):
                adapter = self.fresh()
                adapter.start()
                adapter.outbox.append(self.shapes(adapter)[shape])
                before = guard.evidence(adapter)
                with self.assertRaisesRegex(outbox_guard.WhileRunningRefused, BATCHED):
                    outbox_guard.check_while_running(adapter.pending, adapter.outbox, adapter.delivery)
                self.assertEqual(guard.evidence(adapter), before)

    def test_a_refused_copy_whose_text_states_more_than_its_float_is_never_shown_as_committed(self):
        # The commit states 0.005; a saved copy stating RAW reads as the same
        # float, so only its text can tell them apart, as cleanup tells them
        # (docs/manual/ibkr-adapter.md, "Never late" and the stop table).
        for where in ("outbox", "staged only", "staged exact, outbox raw", "pending"):
            with self.subTest(where=where):
                adapter = self.fresh()
                if where == "pending":
                    figure = guard.reading("margin", excess=0, nl=0.005)
                    self.waiting(figure, committed=True)
                    files = [Path(adapter.pending.path)]
                    words = ("zero rule",)
                else:
                    figure = guard.reading("margin", excess=0.005)
                    self.engine.decide(adapter._envelope(figure, relay.read_engine_log(self.site.engine_log)))
                    batched = self.shapes(adapter, figure)["run"]
                    files = []
                    if where == "staged only":
                        # Staged as text, so its record names the digest of the RAW line.
                        guard.stage(adapter, [batched], queued=0,
                                    encode=lambda e: json.dumps(e).replace("0.005", RAW.decode()))
                    else:
                        if where.startswith("staged"):
                            guard.stage(adapter, [batched], queued=0)
                        adapter.outbox.append(batched)
                        files.append(Path(adapter.outbox.path))
                    words = (BATCHED,)
                for path in files:
                    data = path.read_bytes()
                    self.assertEqual(data.count(b"0.005"), 1)
                    path.write_bytes(data.replace(b"0.005", RAW))
                message = self.refused('"margin"', *words, "could not be judged against the engine log")
                self.assertNotIn("committed, same content", message)

    def test_an_exact_copy_of_the_commit_is_still_shown_as_committed(self):
        # Control: a refused copy stating the committed number exactly.
        adapter = self.fresh()
        figure = guard.reading("margin", excess=0.005)
        self.engine.decide(adapter._envelope(figure, relay.read_engine_log(self.site.engine_log)))
        adapter.outbox.append(self.shapes(adapter, figure)["run"])
        self.refused('"margin"', BATCHED, "committed, same content")

    def test_an_ordinary_margin_reading_and_a_batched_snapshot_still_pass(self):
        # Control: only a margin reading's batch membership is refused.
        adapter = self.fresh()
        tail = guard.snapshot("tail")
        guard.stage(adapter, [tail], queued=0)
        adapter.outbox.extend([tail, guard.reading("margin")])
        self.assertEqual(outbox_guard.start_refusals(adapter.pending, adapter.outbox, adapter.delivery)[0], [])
        self.assertIsNone(outbox_guard._problem(guard.reading("margin"), "outbox"))
        self.assertIsNone(outbox_guard._problem(tail, "staged"))


if __name__ == "__main__":
    unittest.main()
