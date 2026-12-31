"""A retry of a settled report's resolve --run-ended adds nothing to its settlement.

The restart journal seeds every settlement line's input before its outbox,
so a second line for a settled report would replay that report's status
after a later one. A retry that would list anything new is refused with
nothing changed, a stop for a person (docs/manual/redelivery.md, "Who runs
the commands"). Exercised against synthetic logs and the fake gateway.
"""
import contextlib
import io
import sys
import unittest
from pathlib import Path
from unittest import mock

tests_dir = Path(__file__).resolve().parent
for folder in (tests_dir, tests_dir.parent):
    if str(folder) not in sys.path:
        sys.path.insert(0, str(folder))

import relay
import test_loop
from fake_tws import ACCOUNT, contract, order
from test_relay import fill_payload, lifecycle_payload
from test_relay_nan_refusal import snapshot, writers_watched

ORDER = "tw-paper-1"
OTHER = "tw-paper-2"
TODAY = test_loop.RECEIVED.date()
# A Tuesday: the earlier run's Friday session is then before yesterday's, so
# run_logs leaves its log out once every order it released has ended.
TUESDAY = "2026-10-20T13:30:00.750000Z"


def lifecycle(ident, status, cid=ORDER, *, fractional=False):
    payload = lifecycle_payload(cid, status, ACCOUNT)
    if cid == OTHER:
        payload["order_id"] = "order:11:8"
    if fractional:
        payload.update(quantity_scale=10000, quantity=payload["quantity"] * 10000)
    return dict(id=ident, event_type=relay.LIFECYCLE_TYPE, schema_version=4 if fractional else 2,
                event_time=payload["occurred_at"], payload=payload)


class ReportRetryTests(unittest.TestCase):
    def left_by_an_earlier_run(self, version=2, *, sell=False, session=False, only=False, recorded_at=None,
                               change=None):
        """An earlier run released ORDER (and OTHER unless sell or only) and left a report input awaiting its reply.

        change, if given, is applied to the waiting report's payload before it is queued.
        """
        site = self.site = test_loop.LoopTests()
        self.addCleanup(site.doCleanups)
        site.setUp()
        site.fake.tws_connection_time = "20261017 09:30:00 US/Eastern"
        first, other = test_loop.released_order(), test_loop.released_order()
        other["payload"].update(client_order_id=OTHER, plan_id="order-planned:" + OTHER)
        if sell:
            first["payload"]["side"] = "sell"
        site.engine.decisions["session:1"] = [first] if sell or only else [first, other]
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
        if change:
            change(entry["payload"])
        self.outbox.append(entry)
        self.waiting = site.loop()._envelope(entry, site.engine)
        if recorded_at:
            self.waiting["recorded_at"] = recorded_at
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
        """A first settlement stopped by an error at step, the input still waiting."""
        owner = relay.Outbox if step in ("set_aside", "strike_all") else relay.PendingInput
        with mock.patch.object(owner, step, side_effect=OSError("interrupted")):
            with self.assertRaisesRegex(OSError, "interrupted"):
                self.resolve(aside=aside)
        self.assertEqual(self.pending.load(), self.waiting)

    def interrupt_as_an_earlier_build(self, step, *, aside=False):
        """interrupt, by a build that recorded a settlement without reading each report's order identity."""
        with mock.patch.object(relay, "_report_identity_problem", return_value=None, create=True):
            self.interrupt(step, aside=aside)

    def assert_refused_unchanged(self, *, aside=False, cause="this retry would list new entries", settled=True):
        """The command refuses before any write, twice, with every file byte for byte as it was.

        settled: the refusal names the input as already settled in .run-ended.
        """
        before = snapshot(self.site.dir.name)
        for _ in range(2):
            with writers_watched() as writes, self.assertRaises(relay.ResolveRefused) as caught:
                self.resolve(aside=aside)
            parts = ["this command changed nothing", cause, "Leave the adapter stopped"]
            if settled:
                parts += [self.ident, "already settled in .run-ended"]
            for part in parts:
                self.assertIn(part, str(caught.exception))
            for write in writes:
                write.assert_not_called()
            self.assertEqual(snapshot(self.site.dir.name), before)

    def stopped_start(self):
        """A start with the input still waiting stops before it sends anything to the fresh run."""
        loop = self.site.loop(engine=self.fresh, engine_log=self.fresh.path)
        with self.assertRaises(relay.EarlierRunInput):
            loop.start()
        loop.close()
        self.assertEqual([e["type"] for e in self.fresh.received], ["operator.run.approved"])
        self.assertEqual(self.site.fake.placed, [])

    def test_a_new_working_report_for_an_order_the_settlement_ended_is_refused_past_the_log_search(self):
        # The first settlement's own cancellation ends the only order the
        # earlier run released, so the bounded log search leaves that run's
        # log out on the retry; the settlement itself still names the order.
        self.left_by_an_earlier_run(only=True, recorded_at=TUESDAY)
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.interrupt("clear")
        [line] = self.pending.run_ended()
        self.assertEqual([e["id"] for e in line["outbox"]], ["cancel"])
        self.assertEqual(relay._earlier_logs(self.pending, str(self.fresh.path), self.waiting), [])
        self.outbox.append(lifecycle("late", "submitted"))
        self.assert_refused_unchanged()

    def test_a_new_report_naming_a_settled_order_by_its_broker_order_id_alone_is_refused(self):
        # The report journal keys an order by its IBKR order ID, not its
        # client order ID (reports.OrderReportJournal._seed).
        self.left_by_an_earlier_run(only=True, recorded_at=TUESDAY)
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.interrupt("clear")
        self.outbox.append(lifecycle("late", "submitted", "tw-paper-9"))
        self.assert_refused_unchanged()

    def test_a_cancellation_a_stopped_start_recorded_before_the_retry_is_refused(self):
        self.left_by_an_earlier_run()
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.interrupt("clear")
        self.site.fake.client_id = 11
        self.site.fake.accept_unacknowledged(
            7, contract(), order(order_ref=ORDER, total_quantity="9", order_type="LMT", lmt_price=401.5),
            status="Cancelled")
        self.stopped_start()
        [again] = self.outbox.load()
        self.assertNotEqual(again["id"], "cancel")
        self.assertEqual((again["payload"]["client_order_id"], again["payload"]["status"]), (ORDER, "canceled"))
        self.assert_refused_unchanged()
        self.stopped_start()

    def test_a_repeated_cancellation_is_refused_too(self):
        for stop in ("strike_all", "clear"):
            with self.subTest(stop=stop):
                self.left_by_an_earlier_run()
                self.outbox.append(lifecycle("cancel", "canceled"))
                self.interrupt(stop)
                self.outbox.append(lifecycle("repeat", "canceled"))
                self.assert_refused_unchanged()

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

    def test_a_retry_leaves_a_report_on_an_order_no_settlement_or_earlier_log_names_queued(self):
        # As before this check: such a report may be the fresh run's, so it
        # is neither settled nor refused (fail closed, AGENTS.md rule 5).
        self.left_by_an_earlier_run(only=True)
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.interrupt("clear")
        before = Path(self.pending.run_ended_path).read_bytes()
        unrelated = lifecycle("unrelated", "submitted", OTHER)
        self.outbox.append(unrelated)
        self.resolve()
        self.assertEqual(Path(self.pending.run_ended_path).read_bytes(), before)
        self.assertIsNone(self.pending.load())
        self.assertEqual(self.outbox.load(), [unrelated])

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

    def test_a_changed_copy_under_the_settled_inputs_id_is_refused(self):
        # One ID, one input (ADR 0027, the restart model): a queued entry
        # under the input's ID that is not the settled report is never struck.
        def changed_status(entry):
            entry["payload"]["status"] = "filled"

        def changed_fill(entry):
            entry["payload"]["quantity"] += 1

        def changed_type(entry):
            entry["schema_version"] = float(entry["schema_version"])

        for version, change in ((2, changed_status), (2, changed_type), (5, changed_fill), (5, changed_type)):
            for stop in ("strike_all", "clear"):
                with self.subTest(version=version, change=change.__name__, stop=stop):
                    self.left_by_an_earlier_run(version)
                    self.outbox.append(lifecycle("cancel", "canceled"))
                    original = self.outbox.load()[0]
                    self.assertEqual(original["id"], self.ident)
                    self.interrupt(stop)
                    copy = dict(original, payload=dict(original["payload"]))
                    change(copy)
                    self.outbox._write([e for e in self.outbox.load() if e["id"] != self.ident] + [copy])
                    self.assert_refused_unchanged(cause="does not match the settled input")

    def test_an_unchanged_copy_under_the_settled_inputs_id_is_still_struck(self):
        self.left_by_an_earlier_run(5)
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.interrupt("strike_all")
        self.resolve()
        self.assertIsNone(self.pending.load())
        self.assertEqual(self.outbox.load(), [])

    def test_a_queued_report_with_an_unreadable_broker_order_id_is_refused(self):
        # The log search leaves the earlier run's log out and the client order
        # ID is another; an IBKR order ID that cannot be read may still name a
        # settled order, so it counts as one (fail closed, AGENTS.md rule 5).
        for order_id in ("order:11:bad", None, 7, ["order:11:7"], {"order": 7}):
            with self.subTest(order_id=order_id):
                self.left_by_an_earlier_run(only=True, recorded_at=TUESDAY)
                self.outbox.append(lifecycle("cancel", "canceled"))
                self.interrupt("clear")
                late = lifecycle("late", "submitted", "tw-paper-9")
                late["payload"]["order_id"] = order_id
                self.outbox.append(late)
                self.unreadable_identity()

    def test_a_settlement_holding_an_unreadable_broker_order_id_refuses_a_retry_with_a_queued_report(self):
        # The settlement's own cancellation states an IBKR order ID that
        # cannot be read, so which order it names is unknown: a queued report
        # on any order may be on that one (fail closed, AGENTS.md rule 5).
        self.left_by_an_earlier_run(only=True, recorded_at=TUESDAY)
        cancel = lifecycle("cancel", "canceled")
        cancel["payload"]["order_id"] = "order:11:8x"
        self.outbox.append(cancel)
        self.interrupt_as_an_earlier_build("clear")
        late = lifecycle("late", "submitted", "tw-paper-9")
        late["payload"]["order_id"] = "order:11:8"
        self.outbox.append(late)
        self.assert_refused_unchanged(cause="cannot be read")

    def test_a_queued_lifecycle_report_with_no_broker_order_id_is_refused(self):
        # Every lifecycle report states its IBKR order ID (reports
        # LIFECYCLE_FIELDS), so one without it cannot be told from a report
        # on a settled order (fail closed, AGENTS.md rule 5).
        self.left_by_an_earlier_run(only=True, recorded_at=TUESDAY)
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.interrupt("clear")
        late = lifecycle("late", "submitted", "tw-paper-9")
        del late["payload"]["order_id"]
        self.outbox.append(late)
        self.unreadable_identity()

    def test_a_queued_fill_on_an_unnamed_order_still_stays_queued(self):
        # A fill states no IBKR order ID, so its absence names nothing.
        self.left_by_an_earlier_run(only=True, recorded_at=TUESDAY)
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.interrupt("clear")
        payload = dict(fill_payload("e.9.01", ACCOUNT), client_order_id="tw-paper-9")
        self.assertNotIn("order_id", payload)
        fill = dict(id="fill-9", event_type=relay.FILL_TYPE, schema_version=5, event_time=payload["filled_at"],
                    payload=payload)
        self.outbox.append(fill)
        self.resolve()
        self.assertIsNone(self.pending.load())
        self.assertEqual(self.outbox.load(), [fill])

    def test_a_settlement_with_an_unreadable_or_missing_broker_order_id_refuses_any_retry(self):
        # Which order that report is on is unknown, so no retry can show it
        # adds nothing for that order, whatever is queued (fail closed,
        # AGENTS.md rule 5).
        for order_id in ("order:11:8x", None, "missing"):
            for stop in ("strike_all", "clear"):
                with self.subTest(order_id=order_id, stop=stop):
                    self.left_by_an_earlier_run(only=True, recorded_at=TUESDAY)
                    cancel = lifecycle("cancel", "canceled")
                    if order_id == "missing":
                        del cancel["payload"]["order_id"]
                    else:
                        cancel["payload"]["order_id"] = order_id
                    self.outbox.append(cancel)
                    self.interrupt_as_an_earlier_build(stop)
                    if stop == "strike_all":
                        # Still queued, so it is read as every queued report is.
                        self.unreadable_identity()
                    else:
                        self.assert_refused_unchanged(cause="cannot be read")

    def unreadable_identity(self, *, aside=False):
        """The command refuses a report whose order cannot be told, twice, writing nothing, whatever the flag."""
        # A first run's lock is not a change it makes to the input's files.
        Path(self.pending.lock_path).touch()
        self.assert_refused_unchanged(aside=aside, cause="cannot be set aside with --set-aside-malformed",
                                      settled=False)

    def test_a_queued_report_with_an_unreadable_broker_order_id_under_another_settlements_id_is_refused(self):
        # The ID another settlement lists says nothing of which order the
        # report is on (fail closed, AGENTS.md rule 5).
        for stop in ("strike_all", "clear"):
            with self.subTest(stop=stop):
                self.left_by_an_earlier_run(only=True, recorded_at=TUESDAY)
                self.outbox.append(lifecycle("cancel", "canceled"))
                self.interrupt(stop)
                [line] = self.pending.run_ended()
                elsewhere = lifecycle("elsewhere", "canceled", "tw-paper-9")
                elsewhere["payload"]["order_id"] = "order:11:9"
                self.pending.record_run_ended(dict(line, input=dict(line["input"], id="ibkr:report:other"),
                                                   outbox=[elsewhere]))
                late = lifecycle("elsewhere", "submitted", "tw-paper-9")
                late["payload"]["order_id"] = 7
                self.outbox.append(late)
                self.unreadable_identity()

    def test_a_set_aside_status_report_with_no_broker_order_id_is_refused(self):
        # Named as a retirement, so the first settlement set its text aside;
        # still queued after a stop, it is a status report whose order cannot
        # be told (fail closed, AGENTS.md rule 5).
        self.left_by_an_earlier_run()
        self.outbox.append(lifecycle("cancel", "canceled"))
        odd = lifecycle(relay.RETIRED_ID + "tw-odd", "submitted", "tw-paper-9")
        del odd["payload"]["order_id"]
        self.outbox.append(odd)
        self.interrupt_as_an_earlier_build("strike_all", aside=True)
        [line] = self.pending.run_ended()
        self.assertEqual(len(line["set_aside"]), 1)
        self.unreadable_identity(aside=True)

    def test_a_queued_fill_with_no_client_order_id_or_one_that_is_not_text_is_refused(self):
        # A fill names its order only by its client order ID
        # (internal/event TargetWeightFillPayload), so one without a usable
        # one cannot be told from a fill on a settled order.
        for value in ("missing", "", None, ["tw-paper-9"]):
            for stop in ("strike_all", "clear"):
                with self.subTest(value=value, stop=stop):
                    self.left_by_an_earlier_run(only=True, recorded_at=TUESDAY)
                    self.outbox.append(lifecycle("cancel", "canceled"))
                    self.interrupt(stop)
                    payload = fill_payload("e.9.01", ACCOUNT)
                    if value == "missing":
                        payload.pop("client_order_id", None)
                    else:
                        payload["client_order_id"] = value
                    self.outbox.append(dict(id="fill-9", event_type=relay.FILL_TYPE, schema_version=5,
                                            event_time=payload["filled_at"], payload=payload))
                    self.unreadable_identity()

    def test_a_settled_fill_with_no_client_order_id_refuses_any_retry(self):
        # Which order the settled fill is on is unknown, so no retry can show
        # it adds nothing for that order (fail closed, AGENTS.md rule 5).
        for value in ("missing", ["tw-paper-1"]):
            def change(payload):
                if value == "missing":
                    del payload["client_order_id"]
                else:
                    payload["client_order_id"] = value

            for stop in ("strike_all", "clear"):
                with self.subTest(value=value, input=True, stop=stop):
                    # The waiting input is read on every run.
                    self.left_by_an_earlier_run(5, only=True, recorded_at=TUESDAY, change=change)
                    self.outbox.append(lifecycle("cancel", "canceled"))
                    self.interrupt_as_an_earlier_build(stop)
                    self.unreadable_identity()
            with self.subTest(value=value, input=False):
                # A fill an earlier build listed with the settlement.
                self.left_by_an_earlier_run(only=True, recorded_at=TUESDAY)
                self.outbox.append(lifecycle("cancel", "canceled"))
                self.interrupt("clear")
                [line] = self.pending.run_ended()
                payload = dict(fill_payload("e.1.01", ACCOUNT), client_order_id=ORDER)
                change(payload)
                fill = dict(id="fill-1", event_type=relay.FILL_TYPE, schema_version=5,
                            event_time=payload["filled_at"], payload=payload)
                Path(self.pending.run_ended_path).write_text("")
                self.pending.record_run_ended(dict(line, outbox=line["outbox"] + [fill]))
                self.assert_refused_unchanged(cause="cannot be read")

    def test_a_first_settlement_with_a_report_whose_order_cannot_be_told_writes_nothing(self):
        # Refused before the first write, so no settlement is recorded that a
        # retry would then have to refuse (fail closed, AGENTS.md rule 5).
        def no_order_id(payload):
            del payload["order_id"]

        def bad_order_id(payload):
            payload["order_id"] = "order:11:8x"

        def no_client_order_id(payload):
            del payload["client_order_id"]

        cases = [(2, no_order_id, None), (2, bad_order_id, None), (5, no_client_order_id, None),
                 (2, None, no_order_id), (2, None, bad_order_id)]
        for version, waiting, queued in cases:
            with self.subTest(version=version, waiting=waiting and waiting.__name__,
                              queued=queued and queued.__name__):
                self.left_by_an_earlier_run(version, change=waiting)
                cancel = lifecycle("cancel", "canceled")
                if queued:
                    queued(cancel["payload"])
                self.outbox.append(cancel)
                self.unreadable_identity()
                self.assertEqual(self.pending.run_ended(), [])

    def test_a_retirement_named_status_report_with_a_client_order_id_not_text_cannot_be_set_aside(self):
        # The owner's --set-aside-malformed remedy does not apply: the
        # command refuses either way, with the same message.
        for aside in (False, True):
            with self.subTest(aside=aside):
                self.left_by_an_earlier_run()
                odd = lifecycle(relay.RETIRED_ID + "tw-odd", "submitted")
                odd["payload"]["client_order_id"] = ["tw-paper-1"]
                self.outbox.append(odd)
                self.unreadable_identity(aside=aside)
                self.assertEqual(self.pending.run_ended(), [])

    def test_a_report_with_a_client_order_id_that_is_not_text_is_refused_with_the_notices(self):
        for value in (["tw-paper-1"], {"id": "tw-paper-1"}):
            with self.subTest(value=value):
                self.left_by_an_earlier_run()
                self.outbox.append(lifecycle("cancel", "canceled"))
                self.outbox.append(dict(id="order-retired:tw-bad", event_type=relay.RETIRED_TYPE,
                                        schema_version=99, event_time=test_loop.SESSION_CLOSED, payload={}))
                self.interrupt("clear", aside=True)
                late = lifecycle("late", "submitted")
                late["payload"]["client_order_id"] = value
                self.outbox.append(late)
                printed, error = self.command()
                self.assertIn("client_order_id that is not text", error)
                self.assertIn("set aside outbox entry order-retired:tw-bad", printed)

    def test_an_earlier_refusal_of_a_retry_still_shows_what_the_settlement_set_aside(self):
        def unsupported_version(self):
            self.outbox.append(dict(lifecycle("late", "submitted", OTHER), schema_version=99))
            return "this build reads only versions"

        def changed_listed_copy(self):
            self.outbox._write([dict(e, payload=dict(e["payload"], status="filled")) if e["id"] == "cancel" else e
                                for e in self.outbox.load()])
            return "does not match the settlement record"

        for change, stop in ((unsupported_version, "clear"), (changed_listed_copy, "strike_all")):
            with self.subTest(change=change.__name__):
                self.left_by_an_earlier_run()
                self.outbox.append(lifecycle("cancel", "canceled"))
                self.outbox.append(dict(id="order-retired:tw-bad", event_type=relay.RETIRED_TYPE,
                                        schema_version=99, event_time=test_loop.SESSION_CLOSED, payload={}))
                self.interrupt(stop, aside=True)
                cause = change(self)
                printed, error = self.command()
                self.assertIn(cause, error)
                self.assertIn("set aside outbox entry order-retired:tw-bad", printed)

    def test_a_set_aside_id_no_terminal_can_print_still_leaves_the_refusal_and_every_notice(self):
        self.left_by_an_earlier_run()
        self.outbox.append(lifecycle("cancel", "canceled"))
        for ident in ("order-retired:tw-bad\ud800", "order-retired:tw-bad2"):
            self.outbox.append(dict(id=ident, event_type=relay.RETIRED_TYPE, schema_version=99,
                                    event_time=test_loop.SESSION_CLOSED, payload={}))
        self.interrupt("clear", aside=True)
        self.outbox.append(lifecycle("unrelated", "submitted", OTHER))
        raw = io.BytesIO()
        printed = io.TextIOWrapper(raw, encoding="utf-8", write_through=True)
        error = io.StringIO()
        with contextlib.redirect_stdout(printed), contextlib.redirect_stderr(error):
            status = relay.main(["resolve", "--run-ended", self.site.pending, self.ident, "--journal",
                                 str(self.fresh.path), "--reason", "fresh run", "--set-aside-malformed"])
        self.assertEqual(status, 1)
        self.assertIn("this retry would list new entries", error.getvalue())
        out = raw.getvalue().decode("utf-8")
        self.assertEqual(out.count("set aside outbox entry"), 2)
        self.assertIn("order-retired:tw-bad2", out)

    def command(self):
        """The owner's resolve --run-ended, refused: (printed, error) with every file as it was."""
        before = snapshot(self.site.dir.name)
        printed, error = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(printed), contextlib.redirect_stderr(error):
            self.assertEqual(relay.main(["resolve", "--run-ended", self.site.pending, self.ident, "--journal",
                                         str(self.fresh.path), "--reason", "fresh run", "--set-aside-malformed"]), 1)
        self.assertEqual(snapshot(self.site.dir.name), before)
        return printed.getvalue(), error.getvalue()

    def test_the_command_refusing_an_addition_still_shows_what_the_settlement_set_aside(self):
        self.left_by_an_earlier_run()
        self.outbox.append(lifecycle("cancel", "canceled"))
        self.outbox.append(dict(id="order-retired:tw-bad", event_type=relay.RETIRED_TYPE, schema_version=99,
                                event_time=test_loop.SESSION_CLOSED, payload={"account_id": ACCOUNT}))
        self.interrupt("clear", aside=True)
        [line] = self.pending.run_ended()
        [text] = line["set_aside"]
        self.outbox.append(lifecycle("unrelated", "submitted", OTHER))
        before = snapshot(self.site.dir.name)
        printed, error = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(printed), contextlib.redirect_stderr(error):
            self.assertEqual(relay.main(["resolve", "--run-ended", self.site.pending, self.ident, "--journal",
                                         str(self.fresh.path), "--reason", "fresh run", "--set-aside-malformed"]), 1)
        self.assertIn("this retry would list new entries", error.getvalue())
        for part in ("set aside outbox entry order-retired:tw-bad", "by hand", relay.mask_account_numbers(text)):
            self.assertIn(part, printed.getvalue())
        self.assertNotIn(ACCOUNT, printed.getvalue(), "printed masked (ADR 0028)")
        self.assertEqual(snapshot(self.site.dir.name), before)


if __name__ == "__main__":
    unittest.main()
