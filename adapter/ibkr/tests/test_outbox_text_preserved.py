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


class CommittedMoreThanOnceTests(unittest.TestCase):
    """More than one commit under an ID is never read as one (fail closed, AGENTS.md; ADR 0027 section 4)."""

    def commit(self, sequence, figure):
        return relay.CommittedInput(*(("margin", guard.MARGIN_READING_TYPE, 1, sequence,
                                      dict(guard.reading("margin", nl=figure)["payload"]))
                                     + (None,) * (len(relay.CommittedInput._fields) - 5)))

    def test_the_log_view_judges_every_commit_under_the_id(self):
        content = outbox_guard._content(guard.reading("margin", nl=100), "outbox")
        refusal = outbox_guard.Refusal("margin", "outbox", "why", content)
        same = {"margin": [self.commit(1, 100)]}
        self.assertEqual(outbox_guard._log_view(refusal, same), "committed, same content")
        for commits in ([self.commit(1, 7), self.commit(2, 100)], [self.commit(1, 100), self.commit(2, 100)]):
            with self.subTest(commits=len(commits)):
                self.assertEqual(outbox_guard._log_view(refusal, {"margin": commits}),
                                 "committed more than once, could not be judged against the engine log")
        self.assertEqual(outbox_guard._log_view(refusal, {}), "absent from the engine log on the first read")
        self.assertEqual(outbox_guard._log_view(refusal, None), "could not be judged against the engine log")

    def test_only_sequence_edges(self):
        log = mock.Mock(inputs=[self.commit(1, 1), self.commit(2, 1), mock.Mock(id="other", sequence=3)])
        self.assertIs(outbox_guard._only_sequence(log, "margin"), outbox_guard._MORE_THAN_ONE)
        self.assertEqual(outbox_guard._only_sequence(log, "other"), 3)
        self.assertIsNone(outbox_guard._only_sequence(log, "missing"))
        self.assertIsNone(outbox_guard._only_sequence(log, None))
        self.assertIsNone(outbox_guard._only_sequence(mock.Mock(inputs=[]), "margin"))

    def test_the_handover_check_sends_the_person_to_ibkr_for_an_id_committed_twice(self):
        site = guard.StartTests.fresh(self)
        envelope = guard.StartTests.waiting(self, guard.reading("margin"), committed=False)
        current = mock.Mock(inputs=[self.commit(1, 100)._replace(id=envelope["id"]),
                                    self.commit(2, 100)._replace(id=envelope["id"])], released=[])
        risk = outbox_guard._handover(site.pending, self.site.engine_log, current, Path(site.pending.path).read_text())
        self.assertIn("committed more than once in the engine log; " + outbox_guard._CHECK_ANY, risk)
        self.assertNotIn("released no orders", risk)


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

    def test_inexact_outbox_copy_still_reports_duplicate_commits(self):
        adapter = self.fresh()
        figure = guard.reading("margin", excess=0, nl=0.005)
        for _ in range(2):
            self.engine.committed.pop("margin", None)
            self.engine.decide(adapter._envelope(figure, relay.read_engine_log(self.site.engine_log)))
        adapter.outbox.append(figure)
        path = Path(adapter.outbox.path)
        data = path.read_bytes()
        self.assertEqual(data.count(b"0.005"), 1)
        path.write_bytes(data.replace(b"0.005", RAW))
        message = self.refused('"margin"', "zero rule",
                               "committed more than once, could not be judged against the engine log")
        self.assertNotIn("committed, same content", message)

    def test_an_exact_copy_of_the_commit_is_still_shown_as_committed(self):
        # Control: a refused copy stating the committed number exactly.
        adapter = self.fresh()
        figure = guard.reading("margin", excess=0.005)
        self.engine.decide(adapter._envelope(figure, relay.read_engine_log(self.site.engine_log)))
        adapter.outbox.append(self.shapes(adapter, figure)["run"])
        self.refused('"margin"', BATCHED, "committed, same content")

    def test_a_half_moved_entry_whose_copies_differ_only_in_decimal_text_is_refused(self):
        # A staged copy and its outbox copy that read as one float but state
        # different digits are not one input (docs/manual/redelivery.md,
        # "What can go wrong"); the start stops before resume strikes either.
        for raw in ("outbox", "staged"):
            with self.subTest(raw=raw):
                adapter = self.fresh()
                tail = guard.snapshot("tail", excess=0.005)
                encode = json.dumps if raw == "outbox" else (lambda e: json.dumps(e).replace("0.005", RAW.decode()))
                guard.stage(adapter, [tail], queued=0, encode=encode)
                adapter.outbox.append(tail)
                if raw == "outbox":
                    path = Path(adapter.outbox.path)
                    path.write_bytes(path.read_bytes().replace(b"0.005", RAW))
                refusals = outbox_guard.start_refusals(adapter.pending, adapter.outbox, adapter.delivery)[0]
                self.assertEqual([r.why for r in refusals], ["cannot be judged: its copies disagree"])

    def test_a_pending_copy_stating_a_field_twice_is_never_shown_as_committed(self):
        # A repeat stops before the zero rule or comparison with the commit
        # (docs/manual/ibkr-adapter.md, "The margin ratio").
        adapter = self.fresh()
        self.waiting(guard.reading("margin", excess=0, nl=0.005), committed=True)
        path = Path(adapter.pending.path)
        data = path.read_bytes()
        self.assertEqual(data.count(b'"net_liquidation"'), 1)
        path.write_bytes(data.replace(b'"net_liquidation"', b'"net_liquidation": 7, "net_liquidation"'))
        message = self.refused(str(path), 'states the field "net_liquidation" twice')
        self.assertNotIn("zero rule", message)
        self.assertNotIn("committed, same content", message)

    def test_changed_pending_stops_before_comparison_or_replay(self):
        for excess in (40, 0):
            with self.subTest(excess=excess):
                adapter = self.fresh()
                self.waiting(guard.reading("margin", excess=excess, nl=0.005), committed=True)
                path = Path(adapter.pending.path)
                original = path.read_bytes()
                replacement = original.replace(b'"excess_liquidity":40', b'"excess_liquidity":0')
                if excess == 0:
                    path.write_bytes(original.replace(b"0.005", RAW))
                self.assertNotEqual(path.read_bytes(), replacement)
                read = adapter.pending._read_input
                sent = list(self.engine.received)

                def replace_after_read(stream):
                    item = read(stream)
                    path.write_bytes(replacement)
                    return item

                with mock.patch.object(adapter.pending, "_read_input", side_effect=replace_after_read), \
                        mock.patch.object(outbox_guard, "_states_exactly") as compare, \
                        mock.patch.object(outbox_guard, "_trusted_log") as read_log, \
                        guard.no_effects(adapter), self.assertRaisesRegex(relay.OutboxInvalid, "changed") as caught:
                    adapter.start()
                compare.assert_not_called()
                read_log.assert_not_called()
                self.assertIn(guard.STOP, str(caught.exception))
                self.assertIn(outbox_guard._CHECK_ANY, str(caught.exception))
                self.assertNotIn("released no orders", str(caught.exception))
                self.assertEqual(path.read_bytes(), replacement)
                self.assertEqual(self.engine.received, sent)

    def test_an_ordinary_margin_reading_and_a_batched_snapshot_still_pass(self):
        # Control: only a margin reading's batch membership is refused.
        adapter = self.fresh()
        tail = guard.snapshot("tail")
        guard.stage(adapter, [tail], queued=0)
        adapter.outbox.extend([tail, guard.reading("margin")])
        self.assertEqual(outbox_guard.start_refusals(adapter.pending, adapter.outbox, adapter.delivery)[0], [])
        self.assertIsNone(outbox_guard._problem(guard.reading("margin"), "outbox"))
        self.assertIsNone(outbox_guard._problem(tail, "staged"))


class PendingFinancialTextTests(unittest.TestCase):
    """A pending financial input is read exactly and with one name per field at every depth, or the start stops.

    docs/manual/ibkr-adapter.md, "The margin ratio"; ADR 0015, ADR 0019; fail
    closed, AGENTS.md.
    """

    fresh, waiting, refused = guard.StartTests.fresh, guard.StartTests.waiting, guard.StartTests.refused

    def inputs(self):
        """Each financial input, with a figure (as its JSON text) the test rewrites and a field name no figure check reads.

        A judged figure's name in another case keeps its own refusal ("is
        stated in another case"); these names are below the envelope, the
        last one in a position row.
        """
        import test_outbox_guard_structure as structure
        return {"margin reading": (guard.reading("margin", nl=100.5), b"100.5", b'"account_id"'),
                "broker snapshot": (guard.snapshot("daily", nl=100.5), b"100.5", b'"account_id"'),
                "account snapshot": (guard.account("book", net_liquidation=100.5), b"100.5", b'"account_id"'),
                "reconciliation": (structure.reconciliation("r"), b"2500.0", b'"quantity"')}

    def rewritten(self, item, old, new):
        adapter = self.fresh()
        self.waiting(item)
        path = Path(adapter.pending.path)
        data = path.read_bytes()
        self.assertIn(old, data)
        path.write_bytes(data.replace(old, new))
        return path

    def test_an_inexact_pending_figure_stops_the_start(self):
        # The float reads as the figure, so the text alone shows the
        # difference a saved copy would round away.
        for kind, (item, figure, _) in self.inputs().items():
            with self.subTest(kind=kind):
                token = figure + b"0000000000000000001"
                path = self.rewritten(item, figure, token)
                message = self.refused(f"pending {path} states the number {token.decode()} that the adapter "
                                       "cannot hold exactly", outbox_guard._CHECK_ANY)
                self.assertNotIn("released no orders", message)

    def test_an_inexact_pending_whole_number_stops_the_start(self):
        # A whole number is read as a float too: 2**53 + 1 reads as 2**53. It
        # is stated in a field no figure check reads, beside the unjudged name.
        for kind, (item, _, name) in self.inputs().items():
            with self.subTest(kind=kind):
                path = self.rewritten(item, name, b'"note": 9007199254740993, ' + name)
                message = self.refused(f"pending {path} states the number 9007199254740993 that the adapter "
                                       "cannot hold exactly: as a float it reads as 9007199254740992.0",
                                       outbox_guard._CHECK_ANY)
                self.assertNotIn("released no orders", message)

    def test_a_small_pending_whole_number_still_passes_the_guard(self):
        for kind, (item, _, name) in self.inputs().items():
            with self.subTest(kind=kind):
                adapter = self.fresh()
                self.rewritten(item, name, b'"note": 5, ' + name)
                self.assertEqual(outbox_guard.start_refusals(adapter.pending, adapter.outbox, adapter.delivery)[0],
                                 [])

    def test_a_whole_number_past_a_floats_range_stops_the_start(self):
        # json keeps such a whole number exact, so no later write refuses it
        # as an infinity, but the engine cannot read it as a float64.
        token = "1" + "0" * 400
        for kind, (item, _, name) in self.inputs().items():
            with self.subTest(kind=kind):
                path = self.rewritten(item, name, b'"note": ' + token.encode() + b", " + name)
                self.refused(f"pending {path} states the number {token[:40]}\u2026 (401 characters) that the "
                             "adapter cannot hold exactly: as a float it reads as inf", outbox_guard._CHECK_ANY)

    def test_a_decimal_past_a_floats_range_is_left_to_the_queued_copy(self):
        # Read as its infinity here; its queued copy cannot be written
        # (relay.FileNotEncodable).
        self.assertIsNone(outbox_guard._exact_financial_text("p", '{"x": 1e400}'))

    def test_a_case_variant_of_a_nested_field_stops_the_start(self):
        for kind, (item, _, name) in self.inputs().items():
            with self.subTest(kind=kind):
                path = self.rewritten(item, name, name.upper() + b': "x", ' + name)
                message = self.refused(f"pending {path} ", "more than once under the engine's case-insensitive match",
                                       outbox_guard._CHECK_ANY)
                self.assertNotIn("zero rule", message)

    def test_an_exact_pending_financial_input_still_passes_the_guard(self):
        # Control: the adapter's own writing is exact and states each name once.
        for kind, (item, _, _) in self.inputs().items():
            with self.subTest(kind=kind):
                adapter = self.fresh()
                self.waiting(item)
                self.assertEqual(outbox_guard.start_refusals(adapter.pending, adapter.outbox, adapter.delivery)[0],
                                 [])


class MalformedReleaseTests(unittest.TestCase):
    """A committed release the adapter cannot read never yields a claim about what was released (ADR 0027 section 4)."""

    MALFORMED = {"payload not an object": ["tw-1"], "no send": {"client_order_id": "tw-1"},
                 "send not a boolean": {"send": 1, "client_order_id": "tw-1"},
                 "send without a text ID": {"send": True, "client_order_id": 7}}

    def risk(self, released):
        site = guard.StartTests.fresh(self)
        envelope = guard.StartTests.waiting(self, guard.reading("margin"), committed=False)
        commit = CommittedMoreThanOnceTests.commit(self, 1, 100)._replace(id=envelope["id"])
        current = mock.Mock(inputs=[commit], released=[relay.ReleasedOutput(1, p) for p in released])
        return outbox_guard._handover(site.pending, self.site.engine_log, current, Path(site.pending.path).read_text())

    def test_a_malformed_release_alone_is_never_read_as_no_orders(self):
        for name, payload in self.MALFORMED.items():
            with self.subTest(release=name):
                risk = self.risk([payload])
                self.assertIn(outbox_guard._CHECK_ANY, risk)
                self.assertNotIn("released no orders", risk)

    def test_a_malformed_release_beside_a_valid_one_sends_the_person_to_ibkr_for_any_order(self):
        for name, payload in self.MALFORMED.items():
            with self.subTest(release=name):
                risk = self.risk([{"send": True, "client_order_id": "tw-2"}, payload])
                self.assertIn(outbox_guard._CHECK_ANY, risk)

    def test_well_formed_releases_are_still_named(self):
        # Control: a dry-run release and a release to send are both readable.
        risk = self.risk([{"send": False}, {"send": True, "client_order_id": "tw-2"}])
        self.assertIn("released tw-2", risk)
        self.assertEqual(self.risk([{"send": False}]), 'pending input "margin" released no orders for sending')


if __name__ == "__main__":
    unittest.main()
