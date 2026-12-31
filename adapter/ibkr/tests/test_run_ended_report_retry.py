"""A report settlement must not replay an older status after a terminal one.

Exercise the owner command and restart against synthetic logs and the fake
gateway (docs/manual/redelivery.md, "Who runs the commands").
"""
import json
import sys
import unittest
from pathlib import Path
from unittest import mock

tests_dir = Path(__file__).resolve().parent
for folder in (tests_dir, tests_dir.parent):
    if str(folder) not in sys.path:
        sys.path.insert(0, str(folder))

import relay
import reports
import test_loop
from fake_tws import ACCOUNT, contract, order
from test_relay import fill_payload, lifecycle_payload
from test_relay_nan_refusal import snapshot, writers_watched

ORDER = "tw-paper-1"
OTHER = "tw-paper-2"
TODAY = test_loop.RECEIVED.date()


def lifecycle(ident, status, cid=ORDER, *, fractional=False):
    payload = lifecycle_payload(cid, status, ACCOUNT)
    if cid == OTHER:
        payload["order_id"] = "order:11:8"
    if fractional:
        payload.update(quantity_scale=10000, quantity=payload["quantity"] * 10000)
    return dict(id=ident, event_type=relay.LIFECYCLE_TYPE, schema_version=4 if fractional else 2,
                event_time=payload["occurred_at"], payload=payload)


class ReportRetryTests(unittest.TestCase):
    def left_by_an_earlier_run(self, version=2, *, sell=False, session=False):
        site = self.site = test_loop.LoopTests()
        self.addCleanup(site.doCleanups)
        site.setUp()
        site.fake.tws_connection_time = "20261017 09:30:00 US/Eastern"
        first, other = test_loop.released_order(), test_loop.released_order()
        other["payload"].update(client_order_id=OTHER, plan_id="order-planned:" + OTHER)
        if sell:
            first["payload"]["side"] = "sell"
        site.engine.decisions["session:1"] = [first] if sell else [first, other]
        site.committed_report("market.session.closed", 1, test_loop.CLOSE_PAYLOAD, "session:1")
        self.pending = relay.PendingInput(site.pending)
        self.outbox = relay.Outbox(site.pending + relay.OUTBOX_SUFFIX)
        if session:
            entry = dict(id="session:2", event_type="market.session.closed", schema_version=1,
                         event_time=test_loop.SESSION_CLOSED, payload=test_loop.CLOSE_PAYLOAD)
        elif version in (5, 6):
            payload = dict(fill_payload("e.1.01", ACCOUNT), client_order_id=ORDER)
            if version == 6:
                payload.update(quantity_scale=10000, quantity=payload["quantity"] * 10000)
            entry = dict(id="ibkr:report:9", event_type=relay.FILL_TYPE, schema_version=version,
                         event_time=payload["filled_at"], payload=payload)
        else:
            entry = lifecycle("ibkr:report:9", "canceled" if sell else "submitted", fractional=version == 4)
            if sell:
                entry["payload"]["side"] = "sell"
        self.outbox.append(entry)
        self.waiting = site.loop()._envelope(entry, site.engine)
        self.ident = entry["id"]
        self.pending.record_run(self.ident, relay.run_identity(site.engine_log), "engine.log")
        self.pending.save(self.waiting)
        if sell:
            # The terminal sell released a buy the adapter could not hand over
            # (ADR 0026, "The adapter"). The owner can still retire it after a stop.
            site.engine.decisions[self.ident] = [other]
            site.engine.decide(self.waiting)
            self.pending.record_refusal(self.ident, OTHER, "no IBKR contract", order=other["payload"])
        self.fresh = site.fresh_run("engine.log", "fresh.log")

    def resolve(self, *, aside=False):
        return relay.resolve_run_ended(self.pending, self.ident, "fresh run", str(self.fresh.path),
                                       today=TODAY, set_aside_malformed=aside)

    def interrupt(self, step, *, aside=False):
        owner = relay.Outbox if step in ("set_aside", "strike_all") else relay.PendingInput
        with mock.patch.object(owner, step, side_effect=OSError("interrupted")):
            with self.assertRaisesRegex(OSError, "interrupted"):
                self.resolve(aside=aside)
        self.assertEqual(self.pending.load(), self.waiting)

    def assert_refused_unchanged(self, *, aside=False):
        before = snapshot(self.site.dir.name)
        for _ in range(2):
            with writers_watched() as writes, self.assertRaises(relay.ResolveRefused) as caught:
                self.resolve(aside=aside)
            for part in ("this command changed nothing", self.ident, "already settled in .run-ended",
                         "this retry would list new entries"):
                self.assertIn(part, str(caught.exception))
            for write in writes:
                write.assert_not_called()
            self.assertEqual(snapshot(self.site.dir.name), before)

    def stopped_start(self):
        loop = self.site.loop(engine=self.fresh, engine_log=self.fresh.path)
        with self.assertRaises(relay.EarlierRunInput):
            loop.start()
        loop.close()
        self.assertEqual([e["type"] for e in self.fresh.received], ["operator.run.approved"])
        self.assertEqual(self.site.fake.placed, [])

    def test_a_first_report_settlement_writes_one_line_and_the_start_seeds_it_once(self):
        self.left_by_an_earlier_run()
        cancel = lifecycle("cancel", "canceled")
        self.outbox.append(cancel)
        self.resolve()
        [line] = self.pending.run_ended()
        self.assertEqual((line["input"], line["outbox"]), (self.waiting, [cancel]))
        self.assertIsNone(self.pending.load())
        self.assertEqual(self.outbox.load(), [])
        loop = self.site.loop(engine=self.fresh, engine_log=self.fresh.path)
        journal = reports.OrderReportJournal
        with mock.patch.object(journal, "_seed", autospec=True, side_effect=journal._seed) as seed:
            loop.start()
        self.assertEqual([call.args[1].payload for call in seed.call_args_list],
                         [self.waiting["payload"], cancel["payload"]])
        self.assertTrue(loop.reports._ended((11, 7)))

    def test_a_report_retry_with_nothing_new_writes_no_second_line(self):
        for stop in ("set_aside", "record_run_ended", "strike_all", "clear", "final check", "different journal"):
            with self.subTest(stop=stop):
                self.left_by_an_earlier_run()
                self.outbox.append(lifecycle("cancel", "canceled"))
                self.outbox.append(dict(id="order-retired:tw-bad", event_type=relay.RETIRED_TYPE,
                                        schema_version=99, event_time=test_loop.SESSION_CLOSED, payload={}))
                if stop == "final check":
                    read = self.pending.load_for_owner

                    def checked(inspected):
                        if not self.outbox.load():
                            raise ValueError("unreadable before removal")
                        return read(inspected)

                    with mock.patch.object(self.pending, "load_for_owner", checked):
                        with self.assertRaises(relay.SettledNotCleared):
                            self.resolve(aside=True)
                elif stop == "different journal":
                    self.interrupt("strike_all", aside=True)
                    self.fresh = self.site.fresh_run("fresh.log", "next.log")
                else:
                    self.interrupt(stop, aside=True)
                prior = self.pending.run_ended()
                self.assertEqual(len(prior), 0 if stop in ("set_aside", "record_run_ended") else 1)
                texts = self.resolve(aside=True)
                [line] = self.pending.run_ended()
                if prior:
                    self.assertEqual([line], prior)
                self.assertEqual(line["run"], relay.run_identity(self.site.engine_log))
                self.assertEqual(len(texts), 1)
                self.assertEqual(line["set_aside"], texts)
                self.assertEqual(self.outbox.set_aside_texts(), texts)
                self.assertIsNone(self.pending.load())
                self.assertEqual(self.outbox.load(), [])

    def test_a_report_retry_that_would_add_an_entry_is_refused_with_nothing_changed(self):
        for version in (2, 4, 5, 6):
            for stop in ("strike_all", "clear"):
                with self.subTest(version=version, stop=stop):
                    self.left_by_an_earlier_run(version)
                    fractional = version in (4, 6)
                    self.outbox.append(lifecycle("cancel", "canceled", fractional=fractional))
                    self.interrupt(stop)
                    self.outbox.append(lifecycle("unrelated", "submitted", OTHER, fractional=fractional))
                    self.assert_refused_unchanged()
                    self.stopped_start()

    def test_a_report_retry_that_would_add_a_retirement_or_set_aside_text_is_refused(self):
        for malformed in (False, True):
            with self.subTest(malformed=malformed):
                self.left_by_an_earlier_run(sell=True)
                self.interrupt("clear")
                relay.retire(self.pending, OTHER, "owner", "missing contract", now=lambda: test_loop.RECEIVED,
                             today=TODAY)
                [retirement] = self.outbox.load()
                self.assertEqual(retirement["event_type"], relay.RETIRED_TYPE)
                if malformed:
                    self.outbox._write([dict(retirement, schema_version=True)])
                self.assert_refused_unchanged(aside=malformed)

    def test_a_session_input_retry_still_lists_a_new_report(self):
        self.left_by_an_earlier_run(session=True)
        early, late = lifecycle("early", "submitted"), lifecycle("late", "canceled")
        self.outbox.append(early)
        self.interrupt("strike_all")
        self.outbox.append(late)
        self.resolve()
        self.assertEqual([(s["input"], s["outbox"]) for s in self.pending.run_ended()],
                         [(self.waiting, [early]), (self.waiting, [late])])
        self.assertIsNone(self.pending.load())
        self.assertEqual(self.outbox.load(), [])

    def test_a_stopped_start_repeats_only_the_settled_cancel_and_retry_writes_no_line(self):
        self.left_by_an_earlier_run()
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.interrupt("clear")
        before = Path(self.pending.run_ended_path).read_bytes()
        self.site.fake.client_id = 11
        self.site.fake.accept_unacknowledged(
            7, contract(), order(order_ref=ORDER, total_quantity="9", order_type="LMT", lmt_price=401.5),
            status="Cancelled")
        self.stopped_start()
        [again] = self.outbox.load()
        self.assertNotEqual(again["id"], "cancel")
        self.assertEqual(again["event_type"], relay.LIFECYCLE_TYPE)
        self.assertEqual((again["payload"]["client_order_id"], again["payload"]["status"]), (ORDER, "canceled"))
        self.resolve()
        self.assertEqual(Path(self.pending.run_ended_path).read_bytes(), before)
        self.assertIsNone(self.pending.load())
        self.assertEqual(self.outbox.load(), [])
        loop = self.site.loop(engine=self.fresh, engine_log=self.fresh.path)
        loop.start()
        self.assertTrue(loop.reports._ended((11, 7)))
        self.assertEqual(self.outbox.load(), [])

    def test_a_repeated_cancel_does_not_excuse_a_new_non_cancel(self):
        self.left_by_an_earlier_run()
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.interrupt("strike_all")
        self.outbox.append(lifecycle("repeat", "canceled"))
        self.outbox.append(lifecycle("new", "invalid"))
        self.assert_refused_unchanged()

    def test_a_cancel_for_an_order_still_working_in_the_settlement_is_refused(self):
        self.left_by_an_earlier_run()
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.outbox.append(lifecycle("working", "submitted", OTHER))
        self.interrupt("clear")
        self.outbox.append(lifecycle("new", "canceled", OTHER))
        self.assert_refused_unchanged()

    def test_cancels_can_repeat_the_terminal_status_of_the_waiting_input(self):
        self.left_by_an_earlier_run(sell=True)
        self.interrupt("strike_all")
        before = Path(self.pending.run_ended_path).read_bytes()
        for ident in ("repeat-1", "repeat-2"):
            cancel = lifecycle(ident, "canceled")
            cancel["payload"]["side"] = "sell"
            self.outbox.append(cancel)
        self.resolve()
        self.assertEqual(Path(self.pending.run_ended_path).read_bytes(), before)
        self.assertEqual(self.outbox.load(), [])
        self.assertIsNone(self.pending.load())

    def settled_cancel_then(self, *added, version=2):
        """A settled report input and its cancel, a stop before the clear, then added queued behind it."""
        self.left_by_an_earlier_run(version)
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.interrupt("clear")
        # Written as a hand edit would, so a malformed or NaN entry is queued as is.
        Path(self.outbox.path).write_text(json.dumps(self.outbox.load() + list(added)))

    def test_a_cancel_after_a_settled_invalid_is_refused(self):
        self.left_by_an_earlier_run()
        self.outbox.append(lifecycle("bad", "invalid"))
        self.interrupt("clear")
        self.outbox.append(lifecycle("repeat", "canceled"))
        self.assert_refused_unchanged()

    def test_a_fill_input_retry_with_only_a_repeated_cancel_writes_no_line(self):
        self.settled_cancel_then(lifecycle("repeat", "canceled"), version=5)
        before = Path(self.pending.run_ended_path).read_bytes()
        self.resolve()
        self.assertEqual(Path(self.pending.run_ended_path).read_bytes(), before)
        self.assertIsNone(self.pending.load())
        self.assertEqual(self.outbox.load(), [])

    def test_a_same_reference_cancel_of_a_different_order_is_refused(self):
        for field, value in (("order_id", "order:11:9"), ("instrument_id", "QQQ"), ("account_id", "DU7654321"),
                             ("side", "sell"), ("quantity", 8), ("limit_price", 400.0)):
            with self.subTest(field=field):
                other = lifecycle("repeat", "canceled")
                other["payload"][field] = value
                self.settled_cancel_then(other)
                self.assert_refused_unchanged()

    def test_a_repeated_cancel_at_a_different_quantity_scale_is_refused(self):
        self.settled_cancel_then(lifecycle("repeat", "canceled", fractional=True))
        self.assert_refused_unchanged()

    def test_matching_cancellations_without_a_valid_broker_order_id_are_refused(self):
        for broker_id in ("missing", None, 7, "", "  ", "order:11:bad", "order:11:²"):
            with self.subTest(broker_id=broker_id):
                self.left_by_an_earlier_run()
                cancel = lifecycle("cancel", "canceled")
                if broker_id == "missing":
                    del cancel["payload"]["order_id"]
                else:
                    cancel["payload"]["order_id"] = broker_id
                self.outbox.append(cancel)
                self.interrupt("clear")
                self.outbox.append(dict(cancel, id="repeat"))
                self.assert_refused_unchanged()

    def test_a_queued_report_without_a_usable_client_order_id_is_refused(self):
        for cid in ("missing", "", ["tw-paper-1"], 7, "  ", " " + ORDER, ORDER + "\t"):
            for beside in (False, True):
                with self.subTest(cid=cid, beside=beside):
                    bad = lifecycle("bad", "canceled")
                    if cid == "missing":
                        del bad["payload"]["client_order_id"]
                    else:
                        bad["payload"]["client_order_id"] = cid
                    added = [lifecycle("repeat", "canceled"), bad] if beside else [bad]
                    self.settled_cancel_then(*added)
                    self.assert_refused_unchanged()

    def test_a_changed_copy_under_the_waiting_report_id_is_refused(self):
        for change in ("status", "status and null client ID", "version type", "envelope source", "retirement"):
            with self.subTest(change=change):
                self.left_by_an_earlier_run()
                self.outbox.append(lifecycle("cancel", "canceled"))
                self.interrupt("strike_all")
                queued = self.outbox.load()
                copy = queued[0]
                self.assertEqual(copy["id"], self.ident)
                if change == "envelope source":
                    copy["envelope"] = dict(self.waiting, source="other")
                elif change == "retirement":
                    copy["event_type"] = relay.RETIRED_TYPE
                elif change == "version type":
                    copy["schema_version"] = 2.0
                else:
                    copy["payload"]["status"] = "invalid"
                    if change == "status and null client ID":
                        copy["payload"]["client_order_id"] = None
                self.outbox._write(queued + [lifecycle("repeat", "canceled")])
                self.assert_refused_unchanged()

    def test_a_queued_copy_with_reordered_payload_fields_still_finishes_the_retry(self):
        self.left_by_an_earlier_run()
        self.interrupt("strike_all")
        before = Path(self.pending.run_ended_path).read_bytes()
        [copy] = self.outbox.load()
        copy["payload"] = dict(reversed(list(copy["payload"].items())))
        self.outbox._write([copy])
        self.resolve()
        self.assertEqual(Path(self.pending.run_ended_path).read_bytes(), before)
        self.assertIsNone(self.pending.load())
        self.assertEqual(self.outbox.load(), [])

    def test_nan_or_an_infinity_in_a_repeated_cancel_is_refused_with_nothing_changed(self):
        for value in (float("nan"), float("inf"), float("-inf")):
            with self.subTest(value=value):
                repeat = lifecycle("repeat", "canceled")
                repeat["payload"]["message"] = value
                self.settled_cancel_then(repeat)
                before = snapshot(self.site.dir.name)
                with writers_watched() as writes, self.assertRaises(relay.FileNotEncodable) as caught:
                    self.resolve()
                self.assertIn("repeat", str(caught.exception))
                for write in writes:
                    write.assert_not_called()
                self.assertEqual(snapshot(self.site.dir.name), before)
