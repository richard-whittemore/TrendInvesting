"""Starting after an interrupted report settlement (ADR 0025, docs/manual/redelivery.md)."""
import sys
import unittest
from contextlib import ExitStack
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))

import loop
import relay
import test_loop
from fake_tws import ACCOUNT
from test_relay import fill_payload

STATUS = "ibkr:execution.order.lifecycle:" + "abcd" * 8
FILL = "ibkr:execution.fill:" + "0123" * 8


class SettledReportStartTests(unittest.TestCase):
    setUp = test_loop.LoopTests.setUp
    gateway = test_loop.LoopTests.gateway
    loop = test_loop.LoopTests.loop
    fresh_run = test_loop.LoopTests.fresh_run
    approve_run = test_loop.LoopTests.approve_run
    final_hash = test_loop.LoopTests.final_hash
    lifecycle_entry = test_loop.LoopTests.lifecycle_entry
    save_pending_entry = test_loop.LoopTests.save_pending_entry
    envelope_of = test_loop.LoopTests.envelope_of
    settle_as_resolve_does = test_loop.LoopTests.settle_as_resolve_does

    def prepare(self, ident=STATUS, *, earlier_report=None):
        first = self.loop()
        close = dict(id="session:1", event_type="market.session.closed", schema_version=1,
                     event_time=test_loop.SESSION_CLOSED, payload=test_loop.CLOSE_PAYLOAD)
        self.engine.decide(self.envelope_of(first, close))
        if earlier_report is not None:
            self.engine.decide(self.envelope_of(first, earlier_report))
        self.files, self.queue = first.pending, first.outbox
        status = self.lifecycle_entry()
        self.cancel = dict(status, id="cancel", payload=dict(status["payload"], status="canceled"))
        entry = dict(status, id=ident)
        if ident == FILL:
            payload = dict(fill_payload("later.01", ACCOUNT), client_order_id="tw-paper-1")
            entry = dict(id=ident, event_type=relay.FILL_TYPE, schema_version=5,
                         event_time=payload["filled_at"], payload=payload)
        self.waiting = self.save_pending_entry(first, entry)
        self.queue.extend([entry, self.cancel])
        self.current = self.fresh_run("engine.log", "run-2.log")
        folder = Path(self.dir.name) / "streams"
        (folder / self.current.path.stem).mkdir(parents=True)
        self.adapter = self.loop(engine=self.current, engine_log=self.current.path, streams=str(folder))

    def interrupt(self, *, before_clear=False, aside=False):
        target, method = (self.files, "clear") if before_clear else (relay.Outbox, "strike_all")
        with mock.patch.object(target, method, side_effect=OSError("interrupted")), self.assertRaisesRegex(
                OSError, "interrupted"):
            relay.resolve_run_ended(self.files, self.waiting["id"], "fresh run", str(self.current.path),
                                    today=test_loop.SESSION, set_aside_malformed=aside)
        line = self.files.run_ended()[0]
        self.assertEqual(line["input"], self.waiting)
        self.assertEqual(line["outbox"], [self.cancel])
        self.assertEqual(self.files.load(), self.waiting)

    def evidence(self):
        return {p: p.read_bytes() for p in Path(self.dir.name).rglob("*") if p.is_file()}

    def assert_refused(self, refusal):
        """The start raises refusal before any book refresh, write, delivery or IBKR contact."""
        before = self.evidence()
        adapter = self.adapter
        with ExitStack() as stack:
            spies = [stack.enter_context(mock.patch.object(obj, name, wraps=getattr(obj, name)))
                     for obj, name in ((adapter, "_check_book_basis"), (adapter, "_check_pending_fill"),
                                       (adapter.delivery, "resume"), (adapter, "_drop_unsent"),
                                       (loop, "OrderReportJournal"), (adapter, "reconcile"))]
            with self.assertRaises(refusal) as stop:
                adapter.run(lambda: True)
        for spy in spies:
            spy.assert_not_called()
        self.assertEqual(self.evidence(), before)
        self.assertFalse(self.fake.connect_timeouts)
        self.assertFalse(self.fake.placed)
        self.assertEqual([i["type"] for i in self.current.received], ["operator.run.approved"])
        return stop.exception

    def assert_stopped(self, shown, number=1):
        stop = self.assert_refused(relay.EarlierRunInput)
        self.assertEqual(stop.ended.input_id, self.waiting["id"])
        # The stop examines no earlier log, so what the earlier run did is unknown.
        self.assertIsNone(stop.ended.committed)
        self.assertIsNone(stop.ended.unsent)
        message = str(stop)
        self.assertIn(f"line {number} of .run-ended already settles input {shown}", message)
        self.assertIn("settlement stopped part way", message)
        self.assertIn("nothing was recorded, struck or sent", message)
        self.assertIn("IBKR was not contacted", message)
        self.assertIn("stop for a person", message.lower())
        self.assertIn("docs/manual/redelivery.md", message)
        for command in ("retry", "resolve", "--set-aside-malformed", "resume"):
            self.assertNotIn(command, message.lower())
        return message

    def test_status_settlement_before_strike_stops_without_creating_the_book_basis(self):
        self.prepare()
        self.interrupt()
        self.assertFalse(Path(self.pending + ".basis").exists())
        self.assert_stopped(STATUS)

    def test_fill_settlement_before_clear_stops_without_replacing_the_book_basis(self):
        self.prepare(FILL)
        self.interrupt(before_clear=True)
        self.assertEqual(self.queue.load(), [])
        Path(self.pending + ".basis").write_bytes(b"previous basis")
        self.assert_stopped(FILL)

    def test_set_aside_stop_names_the_physical_line(self):
        self.prepare()
        self.queue.append(dict(self.cancel, id="bad-retirement", event_type=relay.RETIRED_TYPE, schema_version=99))
        Path(self.files.run_ended_path).write_text("\n  \n", encoding="utf-8")
        self.interrupt(aside=True)
        self.assertTrue(self.files.run_ended()[0]["set_aside"])
        self.assert_stopped(STATUS, number=3)

    def test_a_later_set_aside_line_identifies_the_interruption(self):
        self.prepare()
        self.interrupt()
        self.queue.append(dict(self.cancel, id="bad-retirement", event_type=relay.RETIRED_TYPE, schema_version=99))
        self.interrupt(aside=True)
        first, later = self.files.run_ended()
        self.assertNotIn("set_aside", first)
        self.assertTrue(later["set_aside"])
        self.assert_stopped(STATUS, number=2)

    def test_the_settlement_copy_alone_can_identify_the_report(self):
        self.prepare()
        self.interrupt()
        self.files.save(dict(self.waiting, type="account.cost"))
        self.assert_stopped(STATUS)

    def test_non_generated_id_is_masked_and_escaped(self):
        self.prepare("saved-" + ACCOUNT + "\nline")
        self.interrupt()
        message = self.assert_stopped(r'"saved-<account>\nline"')
        self.assertNotIn(ACCOUNT, message)
        self.assertNotIn("\n", message)

    def record_settlement(self, report):
        # As with an interrupted resolve, its lock file already exists at startup.
        Path(self.files.lock_path).touch()
        self.settle_as_resolve_does(report, run=self.files.run_of()["run"])

    def test_an_unreadable_earlier_report_cannot_replace_the_settlement_stop(self):
        earlier = dict(self.lifecycle_entry(), id="history-" + ACCOUNT + "\ninjected", schema_version=99)
        self.prepare("saved-" + ACCOUNT, earlier_report=earlier)
        self.record_settlement(self.waiting)
        message = self.assert_stopped('"saved-<account>"')
        for text in (ACCOUNT, "\n", "history-", "injected", "version 99", "install", "fresh run"):
            self.assertNotIn(text, message)

    def test_an_unsupported_settlement_version_cannot_replace_the_stop(self):
        self.prepare("saved-" + ACCOUNT + "\nline")
        self.record_settlement(dict(self.waiting, schema_version=99))
        message = self.assert_stopped(r'"saved-<account>\nline"')
        for text in (ACCOUNT, "\n", "version 99", "install", "fresh run"):
            self.assertNotIn(text, message)

    def test_a_report_id_shaped_like_a_client_order_id_is_masked(self):
        self.prepare("tw-123456781234567812345678")
        self.interrupt()
        message = self.assert_stopped('"tw-<account>"')
        self.assertNotIn(self.waiting["id"], message)

    def test_an_input_committed_in_the_running_log_is_current(self):
        self.prepare()
        earlier, _ = relay._classify_run(self.files, self.current.path, self.current.received[0])
        self.assertFalse(earlier)

    def test_a_run_record_naming_the_running_run_is_current(self):
        self.prepare()
        earlier, _ = relay._classify_run(self.files, self.engine_log, self.waiting)
        self.assertFalse(earlier)

    def test_an_uncommitted_input_without_a_run_record_is_earlier(self):
        self.prepare()
        Path(self.files.run_path).unlink()
        earlier, sent_to = relay._classify_run(self.files, self.current.path, self.waiting)
        self.assertTrue(earlier)
        self.assertIsNone(sent_to)

    def assert_ordinary_stop(self):
        with self.assertRaisesRegex(relay.EarlierRunInput, "awaits its reply from an earlier engine run") as stop:
            self.adapter.start()
        self.assertTrue(self.adapter.ready())
        self.assertIn("resolve --run-ended", str(stop.exception))

    def test_unsettled_report_still_stops_after_reconciliation(self):
        self.prepare()
        self.assert_ordinary_stop()

    def test_a_report_only_listed_in_the_outbox_is_not_a_settled_input(self):
        self.prepare()
        self.interrupt()
        self.save_pending_entry(self.adapter, self.cancel)
        self.assert_ordinary_stop()

    def assert_unsafe_id_refused(self):
        stop = self.assert_refused(relay.HandoverRecordInvalid)
        message = str(stop)
        self.assertIn("engine would read", message)
        self.assertIn("Stop for a person", message)
        self.assertIn("docs/manual/redelivery.md", message)
        self.assertIn("IBKR was not contacted", message)
        self.assertNotIn(ACCOUNT, message)
        self.assertNotIn("\n", message)

    def test_an_unsafe_waiting_id_stops_before_the_book_check(self):
        # Go reads a lone surrogate as U+FFFD, so the two name one input there.
        self.prepare("saved-" + ACCOUNT + "\ud800")
        self.record_settlement(dict(self.waiting, id="saved-" + ACCOUNT + "\ufffd"))
        self.assert_unsafe_id_refused()

    def test_an_unsafe_settled_report_id_stops_before_the_book_check(self):
        self.prepare("saved-" + ACCOUNT + "\ufffd")
        self.record_settlement(dict(self.waiting, id="saved-" + ACCOUNT + "\ud800"))
        self.assert_unsafe_id_refused()

    def test_an_unsafe_waiting_report_id_stops_with_no_settlement_line(self):
        for written in (None, "", "\n  \n"):
            with self.subTest(run_ended=written):
                self.setUp()
                self.prepare("saved-" + ACCOUNT + "\ud800")
                path = Path(self.files.run_ended_path)
                if written is None:
                    self.assertFalse(path.exists())
                else:
                    path.write_text(written, encoding="utf-8")
                # The start may create the lock file, as with the other stops for a person.
                Path(self.files.lock_path).touch()
                self.assert_unsafe_id_refused()

    def test_an_unsafe_line_after_a_set_aside_match_stops(self):
        self.prepare()
        self.queue.append(dict(self.cancel, id="bad-retirement", event_type=relay.RETIRED_TYPE, schema_version=99))
        self.interrupt(aside=True)
        line = self.files.run_ended()[0]
        self.assertTrue(line["set_aside"])
        later = dict(line, input=dict(self.cancel, id="other-" + ACCOUNT + "\ud800"), outbox=[])
        del later["set_aside"]
        with open(self.files.run_ended_path, "a", encoding="utf-8") as f:
            f.write(relay.json.dumps(later, sort_keys=True) + "\n")
        self.assert_unsafe_id_refused()

    def test_a_run_record_stating_a_field_twice_stops_before_the_book_check(self):
        self.prepare()
        self.interrupt()
        sent_to = self.files.run_of()
        # The last "run" names the running run, the first the run it was sent to.
        text = '{{"input_id": {}, "log": {}, "run": {}, "run": {}}}'.format(
            *(relay.json.dumps(v) for v in (sent_to["input_id"], sent_to["log"], sent_to["run"],
                                              relay.run_identity(self.current.path))))
        Path(self.files.run_path).write_text(text, encoding="utf-8")
        stop = self.assert_refused(relay.HandoverRecordInvalid)
        self.assertIn("states the field", str(stop))
        self.assertIn("twice", str(stop))

    def test_the_settlement_stop_leaves_what_the_earlier_run_did_unknown(self):
        self.prepare()
        self.interrupt()
        self.assert_stopped(STATUS)
