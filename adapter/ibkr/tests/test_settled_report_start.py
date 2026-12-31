"""Interrupted report settlements under a fresh run (ADR 0025, docs/manual/redelivery.md)."""
import fcntl
import json
import shlex
import sys
import unittest
from contextlib import ExitStack
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))

import loop
import relay
import test_loop
from fake_tws import ACCOUNT, contract, order
from masking import mask_accounts
from test_loop import SESSION, released_order, replay_execution
from test_outbox_guard import reading
from test_relay import fill_payload

WAITING = "ibkr:execution.order.lifecycle:" + "abcd" * 8
CANCEL = "ibkr:execution.order.lifecycle:canceled"
TRADE = "later.01"


def fill_entry(version=5):
    payload = dict(fill_payload(TRADE, ACCOUNT), client_order_id="tw-paper-2")
    if version == 6:
        payload.update(quantity_scale=10000, quantity=40000)
    return dict(id="ibkr:execution.fill:waiting", event_type=relay.FILL_TYPE, schema_version=version,
                event_time=payload["filled_at"], payload=payload)


class SettledReportStartTests(unittest.TestCase):
    setUp = test_loop.LoopTests.setUp
    gateway = test_loop.LoopTests.gateway
    loop = test_loop.LoopTests.loop
    settle = test_loop.LoopTests.settle
    fresh_run = test_loop.LoopTests.fresh_run
    approve_run = test_loop.LoopTests.approve_run
    final_hash = test_loop.LoopTests.final_hash
    lifecycle_entry = test_loop.LoopTests.lifecycle_entry
    save_pending_entry = test_loop.LoopTests.save_pending_entry
    envelope_of = test_loop.LoopTests.envelope_of
    release_another_order = test_loop.LoopTests.release_another_order

    def prepare(self, entry=None, *, refused=False):
        first = self.loop()
        self.release_another_order(first, "session:1")
        self.files, self.queue = first.pending, first.outbox
        submitted = dict(self.lifecycle_entry(), id=WAITING)
        self.cancel = dict(submitted, id=CANCEL, payload=dict(submitted["payload"], status="canceled"))
        self.entry = entry or submitted
        self.waiting = self.save_pending_entry(first, self.entry)
        self.ident = self.entry["id"]
        self.queue.extend([self.entry, self.cancel])
        if refused:
            release = released_order()
            release["payload"].update(client_order_id="tw-unsent", plan_id="order-planned:tw-unsent")
            self.engine.decisions[self.ident] = [release]
            self.engine.decide(self.waiting)
            self.files.record_refusal(self.ident, "tw-unsent", "no contract", order=release["payload"])
        self.current = self.fresh_run("engine.log", "run-2.log")

    def adapter(self):
        folder = Path(self.dir.name) / "streams"
        (folder / self.current.path.stem).mkdir(parents=True, exist_ok=True)
        return self.loop(engine=self.current, engine_log=self.current.path, streams=str(folder))

    def replay(self):
        # A bare status describes no order to this client (reports.OrderReportJournal._on_status).
        row = order(order_ref="tw-paper-1", total_quantity="9", order_type="LMT", lmt_price=401.5, perm_id=9007)
        self.fake.open_orders = [(7, contract(), row, SimpleNamespace(status="Cancelled"))]
        self.fake.order_statuses[7] = (7, "Cancelled", "0", "9", 0.0, 9007, 0, 0.0, 11, "", 0.0)
        replay_execution(self.fake, TRADE)

    def resolve(self, aside=False):
        return relay.resolve_run_ended(self.files, self.ident, "fresh run", str(self.current.path),
                                       today=SESSION, set_aside_malformed=aside)

    def interrupt(self, *, before_clear=False, aside=False):
        target, method = (self.files, "clear") if before_clear else (relay.Outbox, "strike_all")
        with mock.patch.object(target, method, side_effect=OSError("interrupted")), self.assertRaisesRegex(
                OSError, "interrupted"):
            self.resolve(aside)
        [line] = self.files.run_ended()
        self.assertEqual(line["input"], self.waiting)
        self.assertEqual(line["outbox"], [self.cancel])
        self.assertEqual(self.files.load(), self.waiting)

    def evidence(self):
        root = Path(self.dir.name)
        ignored = {Path(self.files.lock_path), Path(self.pending + ".incomplete-read")}
        return {p.relative_to(root): p.read_bytes() for p in root.rglob("*") if p.is_file() and p not in ignored}

    def test_a_start_after_a_finished_report_settlement_goes_on_as_before(self):
        self.prepare()
        self.queue.append(fill_entry())
        self.resolve()
        self.assertEqual(self.files.run_ended()[0]["outbox"], [self.cancel, fill_entry()])
        self.replay()
        adapter = self.adapter()
        adapter.start()
        self.assertTrue(adapter.ready())
        self.settle(adapter)
        self.assertEqual(self.queue.load(), [])
        self.assertEqual([i["type"] for i in self.current.received], ["operator.run.approved"])
        self.assertFalse(self.fake.placed)

    def test_an_earlier_run_report_never_settled_still_stops_after_reconcile(self):
        self.prepare()
        self.replay()
        adapter = self.adapter()
        with self.assertRaisesRegex(relay.EarlierRunInput, "awaits its reply from an earlier engine run") as stop:
            adapter.start()
        self.assertIn("resume a crashed run", str(stop.exception))
        self.assertTrue(adapter.ready())
        adapter.close()
        queued = self.queue.load()
        # Without a settlement the queued cancellation follows the waiting input in the seed.
        self.assertEqual([e["id"] for e in queued], [WAITING, CANCEL, "ibkr:execution.fill:1"])
        self.assertEqual(queued[2]["payload"]["fill_id"], TRADE)
        self.resolve()
        self.assertEqual(self.files.run_ended()[0]["outbox"], queued[1:])
        self.assertEqual(self.queue.load(), [])

    def assert_stopped(self, *, number=1, aside=False, episode=False):
        adapter = self.adapter()
        if episode:
            adapter._incomplete.record("positions missing", [], "")
            self.assertIsNotNone(test_loop.read_episode(self.pending + ".incomplete-read"))
        before = self.evidence()
        with ExitStack() as stack:
            spies = [stack.enter_context(mock.patch.object(obj, name, wraps=getattr(obj, name)))
                     for obj, name in ((adapter, "_check_book_basis"), (adapter, "_check_pending_fill"),
                                       (adapter.delivery, "resume"), (adapter, "_drop_unsent"),
                                       (loop, "OrderReportJournal"), (adapter, "reconcile"))]
            for cls, method in ((loop.Connection, "connect_with_backoff"), (relay.Relay, "exchange")):
                spies.append(stack.enter_context(mock.patch.object(cls, method, autospec=True,
                                                                   side_effect=getattr(cls, method))))
            with self.assertRaises(relay.EarlierRunInput) as stop:
                adapter.run(lambda: True)
        for spy in spies:
            spy.assert_not_called()
        self.assertEqual(self.evidence(), before)
        self.assertFalse(Path(self.pending + ".incomplete-read").exists())
        self.assertFalse(self.fake.connect_timeouts)
        self.assertFalse(self.fake.placed)
        self.assertEqual([i["type"] for i in self.current.received], ["operator.run.approved"])
        message = str(stop.exception)
        page = "adapter stopped: EarlierRunInput: " + mask_accounts(message, ACCOUNT)
        self.assertIn(f"line {number} of .run-ended already settles input", page[:300])
        self.assertIn(self.ident, page[:300])
        # The stop recommends no retry: a retry strikes the queued copies
        # before any start's saved-fill and execution checks read them.
        self.assertIn("do not rerun resolve --run-ended", page[:400])
        self.assertIn("reconcile the account by hand", message)
        self.assertNotIn("sudo -u ti-trader", message)
        self.assertNotIn("resume", message)
        self.assertNotIn("cancel at IBKR", message)
        self.assertIn("nothing was recorded, struck or sent", message)
        self.assertIn("IBKR was not contacted", message)
        return message

    def finish(self, *, aside=False, remaining=()):
        line = Path(self.files.run_ended_path)
        original = line.read_bytes()
        self.resolve(aside)
        self.assertEqual(line.read_bytes(), original)
        self.assertIsNone(self.files.load())
        self.assertEqual(self.queue.load(), list(remaining))

    def after_settlement(self):
        adapter = self.adapter()
        adapter.start()
        self.assertTrue(adapter.ready())
        [trade] = self.queue.load()
        self.assertEqual(trade["id"], "ibkr:execution.fill:1")
        self.assertEqual(trade["payload"]["fill_id"], TRADE)
        self.assertEqual(trade["payload"]["client_order_id"], "tw-paper-2")
        self.settle(adapter)
        adapter.close()
        self.assertEqual([e["type"] for e in self.current.received], ["operator.run.approved", relay.FILL_TYPE])
        self.assertEqual(self.queue.load(), [])
        return self.current.received[-1]

    def test_a_start_after_a_settlement_stopped_before_its_strike_changes_nothing_and_the_retry_finishes(self):
        self.prepare()
        self.interrupt()
        self.replay()
        self.assert_stopped(episode=True)
        self.assertEqual([e["id"] for e in self.queue.load()], [WAITING, CANCEL])
        self.finish()
        after_retry = self.after_settlement()

        # The double observes delivery. The fresh engine refuses fills on orders
        # it never released (docs/manual/paper-trading.md, "What can go wrong").
        self.setUp()
        self.prepare()
        self.resolve()
        self.replay()
        self.assertEqual(self.after_settlement(), after_retry)

    def test_a_start_after_a_settled_but_uncleared_report_stops_before_resume_for_lifecycle_and_fill(self):
        for entry in (None, fill_entry(5), fill_entry(6)):
            with self.subTest(entry=entry):
                self.setUp()
                self.prepare(entry)
                self.interrupt(before_clear=True)
                self.assertEqual(self.queue.load(), [])
                self.assert_stopped()
                self.finish()
                adapter = self.adapter()
                adapter.start()
                self.assertTrue(adapter.ready())
                self.assertFalse(self.queue.load())
                adapter.close()

    def test_repeated_starts_and_a_second_interruption_each_stop_with_nothing_written(self):
        self.prepare()
        self.interrupt()
        self.replay()
        message = self.assert_stopped()
        self.assertEqual(self.assert_stopped(), message)
        self.interrupt(before_clear=True)
        self.assertEqual(self.assert_stopped(), message)
        self.finish()

    def test_a_changed_waiting_copy_of_a_settled_report_stops_the_start_and_the_retry_refuses(self):
        for change in ("payload", "recorded_at", "only line is report", "only pending is report"):
            with self.subTest(change=change):
                self.setUp()
                entry = self.lifecycle_entry()
                if change == "only pending is report":
                    entry = dict(entry, event_type="account.cost")
                self.prepare(entry)
                self.interrupt()
                changed = self.files.load()
                if change == "payload":
                    changed["payload"]["message"] = "changed"
                elif change == "recorded_at":
                    changed["recorded_at"] = "2026-10-17T13:30:02Z"
                else:
                    changed["type"] = relay.LIFECYCLE_TYPE if change == "only pending is report" else "account.cost"
                self.files.save(changed)
                self.assert_stopped()
                before = self.evidence()
                with self.assertRaisesRegex(relay.ResolveRefused, "does not match the settlement record"):
                    self.resolve()
                self.assertEqual(self.evidence(), before)

    def test_interrupted_report_settlement_neither_creates_nor_replaces_the_book_basis(self):
        for saved in (False, True):
            with self.subTest(saved=saved):
                self.setUp()
                self.prepare()
                self.interrupt()
                basis = Path(self.pending + ".basis")
                if saved:
                    basis.write_bytes(b"previous basis")
                self.assert_stopped()
                self.assertEqual(basis.read_bytes() if basis.exists() else None, b"previous basis" if saved else None)

    def test_retire_refuses_under_the_owner_lock_until_the_report_settlement_finishes(self):
        self.prepare(refused=True)
        self.interrupt()
        self.assertEqual(self.files.run_ended()[0]["unsent"], ["tw-unsent"])
        before = self.evidence()
        read = self.files.run_ended

        def under_lock(**kwargs):
            with open(self.files.lock_path, "r+") as other, self.assertRaises(BlockingIOError):
                fcntl.flock(other, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return read(**kwargs)

        with mock.patch.object(relay, "earlier_run", side_effect=AssertionError("retire knows no log")), \
                mock.patch.object(self.files, "run_ended", side_effect=under_lock) as checked, \
                self.assertRaises(relay.ResolveRefused) as stop:
            relay.retire(self.files, "tw-unsent", "owner", "missing contract", today=SESSION)
        checked.assert_called()
        self.assertEqual(self.evidence(), before)
        self.assertIn("do not rerun resolve --run-ended", str(stop.exception))
        self.assertIn("Nothing was retired", str(stop.exception))
        self.assertNotIn("sudo -u ti-trader", str(stop.exception))
        self.finish()
        self.assertIsNone(self.files.refusal())

    def test_interrupted_set_aside_names_the_flag_and_physical_line_and_copies_once(self):
        self.prepare()
        self.queue.append(dict(self.cancel, id="bad-retirement", event_type=relay.RETIRED_TYPE, schema_version=99))
        path = Path(self.files.run_ended_path)
        path.write_text("\n  \n", encoding="utf-8")
        self.interrupt(aside=True)
        self.assert_stopped(number=3, aside=True)
        before = self.evidence()
        with self.assertRaisesRegex(relay.HandoverRecordInvalid, "--set-aside-malformed"):
            self.resolve()
        self.assertEqual(self.evidence(), before)
        self.finish(aside=True)
        self.assertEqual(self.queue.set_aside_texts(), self.files.run_ended()[0]["set_aside"])
        self.assertEqual(len(self.queue.set_aside_texts()), 1)

    def test_third_run_names_its_own_log_and_finishes_the_same_settlement(self):
        self.prepare()
        self.interrupt()
        self.current = self.fresh_run("run-2.log", "run-3.log")
        message = self.assert_stopped()
        self.assertNotIn("run-2.log", message)
        self.finish()

    def test_interrupted_report_precedes_cleanup_and_retry_leaves_margin_reading_queued(self):
        self.prepare()
        self.interrupt()
        margin = reading()
        self.queue.append(margin)
        self.assert_stopped()
        self.finish(remaining=[margin])

    def test_start_preserves_an_extra_report_already_queued_by_an_older_build(self):
        self.prepare()
        self.interrupt()
        self.queue.append(fill_entry())
        self.assert_stopped()
        self.assertEqual(self.queue.load(), [self.entry, self.cancel, fill_entry()])

    def test_a_settled_report_the_new_check_does_not_cover_stops_where_it_did(self):
        for current in (True, False):
            with self.subTest(current=current):
                self.setUp()
                self.prepare()
                self.interrupt()
                if current:
                    # Contradictory evidence only. A resume can continue only the
                    # latest run (ADR 0027, docs/runbooks/durable-log.md).
                    self.current = self.engine
                else:
                    self.files.save(self.envelope_of(self.loop(), self.cancel))
                    self.files.record_run(CANCEL, relay.run_identity(self.engine_log), "engine.log")
                adapter = self.adapter()
                if current:
                    with self.assertRaisesRegex(relay.HandoverRecordInvalid, "is in .run-ended: replay stopped") as stop:
                        adapter.start()
                    self.assertNotIn("resolve", str(stop.exception))
                else:
                    with self.assertRaisesRegex(relay.EarlierRunInput, "awaits its reply from an earlier engine run"):
                        adapter.start()
                self.assertTrue(adapter.ready())
                adapter.close()
                if not current:
                    with self.assertRaisesRegex(relay.ResolveRefused, "does not match the settlement record"):
                        relay.resolve_run_ended(self.files, CANCEL, "fresh run", str(self.current.path), today=SESSION)

    def test_a_reader_refusal_on_two_lines_precedes_any_advice_to_retry(self):
        self.prepare()
        self.interrupt()
        # This repeat adds nothing and is already invalid. The broader
        # single-line rule belongs to the reader (ADR 0025, note of 2026-12-31).
        self.files.record_run_ended(dict(self.files.run_ended()[0], outbox=[]))
        before = self.evidence()
        with self.assertRaisesRegex(relay.HandoverRecordInvalid, "repeats the settlement") as stop:
            self.adapter().run(lambda: True)
        self.assertNotIn("resolve --run-ended", str(stop.exception))
        self.assertFalse(self.fake.connect_timeouts)
        with self.assertRaisesRegex(relay.HandoverRecordInvalid, "repeats the settlement"):
            relay.retire(self.files, "tw-unsent", "owner", "missing contract", today=SESSION)
        self.assertEqual(self.evidence(), before)

    def test_earlier_run_error_is_propagated_before_resume(self):
        self.prepare()
        self.interrupt()
        self.files.save(dict(self.waiting, recorded_at="unreadable"))
        before = self.evidence()
        with self.assertRaisesRegex(relay.ResolveRefused, "has no recorded_at that can be read"):
            self.adapter().run(lambda: True)
        self.assertEqual(self.evidence(), before)
        self.assertFalse(self.fake.connect_timeouts)

    def test_an_unusable_pending_id_still_reaches_the_existing_replay_refusal(self):
        self.prepare()
        self.interrupt()
        ident = "invalid-\ud800"
        changed = dict(self.waiting, id=ident)
        self.files.save(changed)
        path = Path(self.files.run_ended_path)
        path.write_text(json.dumps(dict(self.files.run_ended()[0], input=changed)) + "\n", encoding="utf-8")
        with self.assertRaisesRegex(relay.HandoverRecordInvalid, "pending input ID must be nonempty UTF-8 text"):
            self.adapter().run(lambda: True)
        self.assertTrue(self.fake.connect_timeouts)

    def test_a_later_line_naming_a_set_aside_entry_supplies_the_retry_flag(self):
        # Until the reader refuses all repeated report inputs, an older file
        # can name the set-aside text on a later line (docs/manual/redelivery.md).
        self.prepare()
        self.interrupt()
        self.queue.append(dict(self.cancel, id="bad-retirement", event_type=relay.RETIRED_TYPE, schema_version=99))
        with mock.patch.object(relay.Outbox, "strike_all", side_effect=OSError("interrupted")), \
                self.assertRaisesRegex(OSError, "interrupted"):
            self.resolve(aside=True)
        first, later = self.files.run_ended()
        self.assertNotIn("set_aside", first)
        self.assertTrue(later["set_aside"])
        self.assert_stopped(number=2, aside=True)

    def test_retire_refuses_a_settled_report_whose_pending_id_holds_a_lone_surrogate(self):
        self.prepare()
        self.interrupt()
        ident = "invalid-\ud800"
        changed = dict(self.waiting, id=ident)
        self.files.save(changed)
        path = Path(self.files.run_ended_path)
        path.write_text(json.dumps(dict(self.files.run_ended()[0], input=changed)) + "\n", encoding="utf-8")
        release = released_order()
        release["payload"].update(client_order_id="tw-unsent", plan_id="order-planned:tw-unsent")
        self.files.record_refusal(ident, "tw-unsent", "no contract", order=release["payload"])
        before = self.evidence()
        with self.assertRaisesRegex(relay.ResolveRefused, "no ID the adapter can use") as stop:
            relay.retire(self.files, "tw-unsent", "owner", "missing contract", today=SESSION)
        self.assertEqual(self.evidence(), before)
        self.assertNotIn(ident, str(stop.exception))

    def test_the_retry_refuses_a_queued_copy_of_the_input_that_differs_from_the_settled_one(self):
        self.prepare(fill_entry())
        self.interrupt()
        other = dict(self.entry, payload=dict(self.entry["payload"], account="DU7654321"))
        self.queue.strike_all([self.ident, CANCEL])
        self.queue.extend([other, self.cancel])
        before = self.evidence()
        with self.assertRaisesRegex(relay.ResolveRefused, "does not match the input awaiting its reply"):
            self.resolve()
        self.assertEqual(self.evidence(), before)

    def test_retire_refuses_cleanly_a_pending_input_with_no_exact_text_id(self):
        # A missing, non-text or engine-unsafe pending ID beside a settlement
        # line is refused by name, never a traceback, and changes nothing.
        self.prepare()
        self.interrupt()
        for ident in (None, 7, "", "invalid-\ud800"):
            with self.subTest(ident=ident):
                changed = dict(self.waiting)
                if ident is None:
                    del changed["id"]
                else:
                    changed["id"] = ident
                self.files.save(changed)
                before = self.evidence()
                with self.assertRaisesRegex(relay.ResolveRefused, "no ID the adapter can use"):
                    relay.retire(self.files, "tw-unsent", "owner", "missing contract", today=SESSION)
                self.assertEqual(self.evidence(), before)

    def retry_with_an_enveloped_copy(self, account=None):
        # A report is never a stream entry, so an enveloped copy under the
        # input's ID refuses whether or not its fields match.
        self.prepare(fill_entry())
        self.interrupt()
        payload = dict(self.entry["payload"])
        if account:
            payload["account"] = account
        other = dict(self.entry, payload=payload, envelope={
            "id": self.entry["id"], "type": self.entry["event_type"],
            "schema_version": self.entry["schema_version"],
            "event_time": self.entry["event_time"], "payload": payload})
        self.queue.strike_all([self.ident, CANCEL])
        self.queue.extend([other, self.cancel])
        before = self.evidence()
        with self.assertRaisesRegex(relay.ResolveRefused, "does not match the input awaiting its reply"):
            self.resolve()
        self.assertEqual(self.evidence(), before)

    def test_the_retry_refuses_an_enveloped_queued_copy_for_another_account(self):
        self.retry_with_an_enveloped_copy("DU7654321")

    def test_the_retry_refuses_an_enveloped_queued_copy_even_when_its_fields_match(self):
        self.retry_with_an_enveloped_copy()

    def test_the_stop_never_prints_a_saved_id_it_did_not_generate_or_a_retry_command(self):
        for ident in ("bad\nline", "x" * 200, "acctDU1234567x", WAITING):
            with self.subTest(ident=ident):
                for log in (None, "/srv/engine.log"):
                    message = relay._report_retry_message((1, True), "/srv/pending.json", ident, log)
                    if ident != WAITING:
                        self.assertNotIn(ident, message)
                    self.assertNotIn("\n", message)
                    self.assertNotIn("sudo -u ti-trader", message)
                    self.assertNotIn("--set-aside-malformed", message)
                    self.assertIn("do not rerun resolve --run-ended", message)
                    self.assertIn("docs/runbooks/reconciliation.md", message)

