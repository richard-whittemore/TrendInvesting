"""resolve-ended: a person's record of IBKR's end of an order whose end never reached the adapter.

docs/manual/ibkr-adapter.md, "An order that ended at IBKR with no report";
ADR 0019 (recovery records the missing event through a supported input) and
ADR 0022 (canceled covers an expired order). The order is sent and
acknowledged by the real loop against the fake gateway and the logging
engine stand-in. Synthetic figures only; nothing here reaches IBKR.
"""
import fcntl
import io
import json
import os
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

import test_loop as t
from engine_double import LoggedEngine, final_hash, run_approval
from fake_tws import ACCOUNT, FakeTWS, contract, execution, order
from test_connection import Clock, config
from cli import main
from loop import UNCHECKED, AdapterLoop, ReconcileIncomplete
from relay import OUTBOX_SUFFIX, HANDING_OVER, NEVER_SENT, SENT, Outbox, PendingInput
from reports import FILL_TYPE, LIFECYCLE_TYPE, UnreportableOrder

CID = "tw-paper-1"
EXEC_ID = "0001f4e8.paper.01.01"


class ResolveEndedTests(unittest.TestCase):
    def setUp(self):
        t.fail_on_thread_exceptions(self)
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        self.pending = str(self.folder / "pending.json")
        self.engine_log = str(self.folder / "run-1.log")
        self.config_path = self.folder / "adapter.json"
        self.write_config()
        self.held = {}  # the shares IBKR says the account holds, by symbol
        self.engine = self.new_engine({"session:1": [t.released_order()]})

    def new_engine(self, decisions, positions=None):
        """The engine's first run at engine_log, its Run approval stating the starting book."""
        return LoggedEngine(self.engine_log, decisions, approval=run_approval(
            ACCOUNT, starting_book=(positions or {}, 10000.0)))

    def write_config(self, **overrides):
        values = config(mode="paper", paper_sending_enabled=True, **overrides)._asdict()
        values["con_ids"] = dict(values["con_ids"])
        self.config_path.write_text(json.dumps(values))

    def loop(self, fake):
        clock = Clock()

        def sleep(seconds):
            clock.now += seconds
        loop = AdapterLoop(config(mode="paper", paper_sending_enabled=True), fake, self.engine, self.pending,
                           self.engine_log, now=lambda: t.RECEIVED, today=lambda: t.RECEIVED.date(), sleep=sleep,
                           monotonic=clock, poll=0, new_id=self.ids, engine_config=UNCHECKED)
        fake.server_clock = lambda: loop.conn.now_utc()
        self.addCleanup(loop.close)
        return loop

    ids = t.Ids()

    @staticmethod
    def steps(loop, count=60):
        for _ in range(count):
            loop.step()

    def sent(self, on_place="accept", filled=0):
        """The adapter sends the released order, records IBKR's answer, and stops; the gateway it spoke to."""
        self.ids = t.Ids()
        fake = t.PositionsWithheld(None)
        fake.summary = list(t.SUMMARY)

        def accept(order_id, contract_, order_):
            fake.accept(order_id, contract_, order_)
            if filled:
                fake.fill(order_id, shares=str(filled), price=401.25, exec_id=EXEC_ID, cum_qty=str(filled))
        fake.on_place = accept if on_place == "accept" else (getattr(fake, on_place) if on_place else None)
        loop = self.loop(fake)
        loop.start()
        loop.submit("market.session.closed", 1, {}, t.SESSION_CLOSED, input_id="session:1")
        self.steps(loop)
        self.assertEqual(len(fake.placed), 1)
        self.assertEqual(PendingInput(self.pending).handovers(), {})
        loop.close()
        if filled:
            self.held = {"SPY": filled}
        return fake

    def gateway(self):
        """IB Gateway showing nothing of the order (no open order, no execution today) and the shares held."""
        fake = FakeTWS()
        fake.positions = [(ACCOUNT, contract(con_id=900 + n, symbol=symbol), str(shares), 400.0)
                          for n, (symbol, shares) in enumerate(sorted(self.held.items()))]
        return fake

    def run_command(self, fake=None, cid=CID, log=None, omit=(), **options):
        values = {"state": "cancelled", "filled": "0", "ibkr-id": "0.4711", "source": "client-portal",
                  "by": "synthetic owner", "reason": "order history shows it cancelled"}
        values.update({k.replace("_", "-"): v for k, v in options.items()})
        args = ["resolve-ended", cid, "--config", str(self.config_path), "--pending", self.pending,
                "--engine-log", log or self.engine_log]
        for name, value in values.items():
            if name not in omit:
                args += ["--" + name, value]
        out, err = io.StringIO(), io.StringIO()
        self.fake = fake if fake is not None else self.gateway()
        self.seen_config = None

        def factory(cfg):
            self.seen_config = cfg
            return self.fake
        status = main(args, api_factory=factory, out=out, err=err, now=lambda: t.RECEIVED,
                      engine_connect=lambda *a: self.fail("the command connected to the engine"))
        self.assertLessEqual({c[0] for c in self.fake.calls},
                             {"connect", "req_all_open_orders", "req_executions", "req_positions", "cancel_positions",
                              "disconnect"}, "read only")
        self.assertEqual(self.fake.placed, [])
        return status, out.getvalue() + err.getvalue()

    def outbox(self):
        return Outbox(self.pending + OUTBOX_SUFFIX).load()

    def refused(self, *words, **options):
        before = self.outbox()
        status, output = self.run_command(**options)
        self.assertEqual(status, 1, output)
        self.assertIn("refused", output)
        for word in words:
            self.assertIn(word, output)
        self.assertEqual(self.outbox(), before, "nothing is recorded")
        self.assertNotIn(ACCOUNT, output)
        return output

    # -- what it records ------------------------------------------------------
    def test_a_cancelled_order_is_recorded_as_the_terminal_report_the_engine_reads(self):
        self.sent()
        acknowledged = self.engine.inputs(LIFECYCLE_TYPE)[-1]
        status, output = self.run_command()
        self.assertEqual(status, 0, output)
        entry, = self.outbox()
        self.assertEqual((entry["id"], entry["event_type"], entry["schema_version"]),
                         ("order-ended:" + CID, LIFECYCLE_TYPE, acknowledged["schema_version"]))
        same = {k: v for k, v in acknowledged["payload"].items() if k not in ("status", "occurred_at", "message")}
        payload = entry["payload"]
        self.assertEqual({k: v for k, v in payload.items() if k in same}, same, "the order as IBKR described it")
        self.assertEqual(set(payload), set(acknowledged["payload"]), "no new field")
        self.assertEqual(payload["status"], "canceled")
        self.assertEqual((payload["occurred_at"], entry["event_time"]), ("2026-10-17T13:30:00Z",) * 2)
        for evidence in ("synthetic owner", "cancelled", "0.4711", "client-portal", "filled 0",
                         "order history shows it cancelled", "not a report from IBKR's API"):
            self.assertIn(evidence, payload["message"])
        self.assertFalse(self.fake.connected)
        self.assertFalse(self.seen_config.paper_sending_enabled)

    def test_the_records_are_the_contract_file_the_engines_test_reads(self):
        # internal/event/order_reports_test.go reads testdata/paper_ended.json by the engine's own rule.
        self.sent()
        self.assertEqual(self.run_command()[0], 0)
        records = [{"event_type": e["type"], "schema_version": e["schema_version"], "payload": e["payload"]}
                   for e in self.engine.inputs(LIFECYCLE_TYPE)]
        records += [{k: e[k] for k in ("event_type", "schema_version", "payload")} for e in self.outbox()]
        self.assertEqual(records, json.loads((t.TESTDATA / "paper_ended.json").read_text()))

    def test_an_expired_order_is_recorded_as_canceled(self):
        # ADR 0022: canceled covers an order the venue expired.
        self.sent()
        self.assertEqual(self.run_command(state="expired")[0], 0)
        self.assertEqual(self.outbox()[0]["payload"]["status"], "canceled")
        self.assertIn("expired", self.outbox()[0]["payload"]["message"])

    def test_the_next_start_is_no_longer_an_order_due_and_the_engine_is_told_once(self):
        self.sent()
        fake = t.PositionsWithheld(10 ** 6)
        fake.summary = list(t.SUMMARY)
        stopped = self.loop(fake)
        with self.assertRaises(ReconcileIncomplete) as caught:
            stopped.start()
        self.assertIn(CID, str(caught.exception))
        stopped.close()
        self.assertEqual(self.run_command()[0], 0)
        fake = t.PositionsWithheld(3)
        fake.summary = list(t.SUMMARY)
        loop = self.loop(fake)
        loop.start()
        for _ in range(20000):
            if loop.ready() and not self.outbox():
                break
            loop.step()
        loop.close()
        ended = [e for e in self.engine.inputs(LIFECYCLE_TYPE) if e["payload"]["status"] == "canceled"]
        self.assertEqual([e["id"] for e in ended], ["order-ended:" + CID])
        self.assertEqual(fake.placed, [])
        # Once the engine has committed it, it is not recorded a second time.
        self.refused("already", "ended")

    def test_a_second_run_before_the_adapter_starts_records_nothing_more(self):
        self.sent()
        self.assertEqual(self.run_command()[0], 0)
        self.refused("already", "ended")
        self.assertEqual(len(self.outbox()), 1)

    def test_ibkrs_own_cancel_arriving_later_is_not_recorded_twice(self):
        fake = self.sent()
        order_id, rows = fake.placed[0][0], fake.open_orders
        self.assertEqual(self.run_command()[0], 0)
        fake.open_orders = []
        loop = self.loop(fake)
        loop.start()
        self.steps(loop)
        fake.callbacks.open_order(order_id, *rows[0][1:])
        fake.status(order_id, "Cancelled", 0, 9)
        self.steps(loop)
        ended = [e for e in self.engine.inputs(LIFECYCLE_TYPE) if e["payload"]["status"] == "canceled"]
        self.assertEqual([e["id"] for e in ended], ["order-ended:" + CID])

    def test_ibkr_showing_the_order_working_later_stops_the_adapter(self):
        fake = self.sent()
        self.assertEqual(self.run_command()[0], 0)
        with self.assertRaisesRegex(UnreportableOrder, "after reporting it canceled"):
            self.loop(fake).start()

    def test_a_trade_arriving_later_stops_the_adapter_and_is_never_a_fill(self):
        self.sent()
        self.assertEqual(self.run_command()[0], 0)
        fake = t.PositionsWithheld(None)
        fake.summary = list(t.SUMMARY)
        fake.executions = [(contract(), execution(exec_id=EXEC_ID, order_id=7, order_ref=CID, shares="9",
                                                  cum_qty="9", price=401.25))]
        fake.commissions = {EXEC_ID: SimpleNamespace(execId=EXEC_ID, commission=1.0, currency="USD")}
        loop = self.loop(fake)
        with self.assertRaises(UnreportableOrder) as caught:
            loop.start()
            self.steps(loop)
        self.assertIn("acknowledge-late-fill", str(caught.exception))
        self.assertEqual(self.engine.inputs(FILL_TYPE), [])

    # -- fills ----------------------------------------------------------------
    def test_a_part_filled_order_is_ended_when_every_fill_is_recorded(self):
        self.sent(filled=4)
        self.assertEqual(len(self.engine.inputs(FILL_TYPE)), 1)
        self.refused("4", "missing fill", filled="5")
        self.refused("4", filled="0")
        self.assertEqual(self.run_command(filled="4")[0], 0)

    def test_a_fractional_order_keeps_its_scale_and_version(self):
        # ADR 0026 D7-F: lifecycle version 4 and fill version 6, in ten-thousandths of a share.
        released = t.released_order()
        released["payload"].update(quantity=25000, quantity_scale=10000)
        self.engine_log = str(self.folder / "run-fractional.log")
        self.engine = self.new_engine({"s": [released]})
        self.held = {"SPY": "1.25"}
        Path(self.pending + ".lock").touch()
        self.commit("s", "market.session.closed", {})
        order_ = {"account_id": ACCOUNT, "client_order_id": CID, "instrument_id": "SPY", "side": "buy",
                  "quantity_scale": 10000}
        acknowledged = dict(order_, order_id="order:11:7", status="submitted", quantity=25000, limit_price=401.5,
                            occurred_at="2026-10-16T20:00:00Z", message="")
        self.commit("acknowledged", LIFECYCLE_TYPE, acknowledged, schema_version=4)
        self.commit("filled", FILL_TYPE, dict(order_, fill_id=EXEC_ID, quantity=12500, price=401.25, commission=1.0,
                                              filled_at="2026-10-16T20:00:00Z"), schema_version=6)
        self.refused("1.25", filled="12500")
        self.assertEqual(self.run_command(filled="1.25")[0], 0)
        entry, = self.outbox()
        self.assertEqual(entry["schema_version"], 4)
        self.assertEqual((entry["payload"]["quantity"], entry["payload"]["quantity_scale"]), (25000, 10000))

    def test_a_filled_order_is_refused_and_told_what_to_do(self):
        self.sent()
        output = self.refused("filled", "never recorded by hand", state="filled", filled="9")
        self.assertIn("docs/runbooks/reconciliation.md", output)
        self.assertEqual(self.fake.calls, [], "refused before any read")

    def test_an_execution_ibkr_shows_that_is_not_recorded_is_refused(self):
        self.sent()
        fake = self.gateway()
        fake.executions = [(contract(), execution(exec_id=EXEC_ID, order_id=7, order_ref=CID))]
        self.refused(EXEC_ID, fake=fake)

    def test_a_whole_fill_already_ended_the_order(self):
        self.sent(filled=9)
        self.refused("already", filled="9")

    # -- IBKR's live read -------------------------------------------------------
    def test_an_order_ibkr_still_shows_is_refused_in_every_state(self):
        fake = self.sent()
        order_id = fake.placed[0][0]
        for shown in ("Submitted", "PreSubmitted", "PendingCancel", "Cancelled"):
            for ref, number, client in ((CID, order_id, 11), ("", order_id, 11), (CID, 99, 0)):
                with self.subTest(shown=shown, ref=ref, number=number):
                    gateway = self.gateway()
                    gateway.open_orders = [(number, contract(), order(order_ref=ref, client_id=client),
                                            SimpleNamespace(status=shown))]
                    self.refused("still shows", fake=gateway)

    def test_another_order_at_ibkr_does_not_refuse_it(self):
        self.sent()
        gateway = self.gateway()
        gateway.open_orders = [(99, contract(), order(order_ref="tw-other-1"), SimpleNamespace(status="Submitted"))]
        self.assertEqual(self.run_command(fake=gateway)[0], 0)

    def test_a_read_that_is_missing_incomplete_or_unreadable_refuses(self):
        self.sent()

        def gateway(**values):
            fake = self.gateway()
            for name, value in values.items():
                setattr(fake, name, value)
            return fake
        unreadable = [(7, contract(), SimpleNamespace(), SimpleNamespace(status="Submitted"))]
        for name, fake in (("no link", gateway(connect_behaviours=["socket-error"])),
                           ("client ID in use", gateway(connect_behaviours=["client-id-in-use"])),
                           ("open orders never end", gateway(end_open_orders=False)),
                           ("executions never end", gateway(end_executions=False)),
                           ("executions refused", gateway(executions_error=(321, "synthetic refusal"))),
                           ("positions never end", gateway(end_positions=False)),
                           ("a position that is not a number", gateway(
                               positions=[(ACCOUNT, contract(symbol="QQQ", con_id=901), "some", 1.0)])),
                           ("two rows of one contract", gateway(
                               positions=[(ACCOUNT, contract(), "0", 1.0), (ACCOUNT, contract(), "40", 1.0)])),
                           ("not a stock", gateway(
                               positions=[(ACCOUNT, contract(sec_type="CFD"), "0", 1.0)])),
                           ("another login", gateway(managed_accounts=("DU0000009",))),
                           ("an unreadable order", gateway(open_orders=unreadable))):
            with self.subTest(name):
                self.refused("IBKR", fake=fake)
                self.assertFalse(fake.connected)

    # -- the position (ADR 0019) -------------------------------------------------
    def released(self, cid, **changes):
        order_ = t.released_order()
        order_["payload"].update(changes, client_order_id=cid)
        return order_

    def filled(self, cid, fill_id, quantity, side="buy", at="2026-10-16T20:05:00Z"):
        self.commit("fill:" + fill_id, FILL_TYPE, {
            "account_id": ACCOUNT, "client_order_id": cid, "instrument_id": "SPY", "side": side, "fill_id": fill_id,
            "quantity": quantity, "price": 400.0, "commission": 1.0, "filled_at": at}, schema_version=5)

    def book(self, name, positions, as_of="2026-10-19T20:00:00Z"):
        self.commit(name, "account.snapshot", {
            "account_id": ACCOUNT, "as_of": as_of, "net_liquidation": 10000.0,
            "positions": [{"instrument_id": s, "quantity": q} for s, q in positions.items()]}, schema_version=3)

    def test_shares_filled_on_an_earlier_day_and_never_recorded_are_refused(self):
        # 40 of 100 filled yesterday: today IBKR lists neither the order nor the trade.
        self.engine_log = str(self.folder / "run-hundred.log")
        self.engine = self.new_engine({"session:1": [self.released(CID, quantity=100)]})
        self.sent()
        self.held = {"SPY": 40}
        self.refused("holds 40", "come to 0", "docs/runbooks/reconciliation.md")

    def test_a_later_book_that_already_holds_the_unrecorded_shares_is_not_the_baseline(self):
        # IBKR's holdings read after the order was sent show the missing fill as if it were explained.
        self.sent()
        self.book("later", {"SPY": 4})
        for held in (4, 0):  # 0: sold again by hand since, so the position alone would agree
            with self.subTest(held=held):
                self.held = {"SPY": held}
                output = self.refused("later", "shows 4")
                self.assertNotIn("a record does not read", output)
                self.assertEqual(output.count("cannot be worked out"), 1, output)

    def test_the_position_is_the_last_book_before_the_order_and_the_fills_since(self):
        self.engine_log = str(self.folder / "run-fills.log")
        self.engine = self.new_engine({"session:0": [self.released("tw-old")], "session:1": [t.released_order()],
                                       "session:2": [self.released("tw-sale", side="sell", quantity=3)]})
        self.commit("session:0", "market.session.closed", {})
        self.filled("tw-old", "0001.old.01.01", 9, at="2026-10-15T14:00:00Z")
        self.book("before", {"SPY": 9, "QQQ": 2}, as_of="2026-10-15T20:00:00Z")
        self.sent(filled=4)
        self.commit("session:2", "market.session.closed", {})
        self.filled("tw-sale", "0001.sale.01.01", 3, side="sell")
        for held in (9, 4, 13, 0):
            with self.subTest(held=held):
                self.held = {"SPY": held, "QQQ": 2}
                self.refused("come to 10", filled="4")
        self.held = {"SPY": 10, "QQQ": 77}
        self.assertEqual(self.run_command(filled="4")[0], 0, "only the order's own instrument is compared")

    def test_a_fill_still_in_the_outbox_is_counted_once(self):
        self.sent(filled=4)
        fill = self.engine.inputs(FILL_TYPE)[0]
        later = dict(fill["payload"], fill_id="0001.later.01.01", quantity=2)
        outbox = Outbox(self.pending + OUTBOX_SUFFIX)
        for name, payload in (("again", fill["payload"]), ("later", later)):
            outbox.append_once({"id": name, "event_type": FILL_TYPE, "schema_version": fill["schema_version"],
                                "event_time": t.SESSION_CLOSED, "payload": payload})
        self.held = {"SPY": 4}
        self.refused("come to 6", filled="6")
        self.held = {"SPY": 6}
        self.assertEqual(self.run_command(filled="6")[0], 0)

    def test_the_baseline_is_found_in_the_run_before(self):
        before = str(self.folder / "run-0.log")
        LoggedEngine(before, approval=run_approval(ACCOUNT, starting_book=({"SPY": 5}, 10000.0)))
        self.engine_log = str(self.folder / "run-fresh.log")
        self.engine = LoggedEngine(self.engine_log, {"session:1": [t.released_order()]},
                                   approval=run_approval(ACCOUNT, "run-0.log", final_hash(before)))
        self.sent()
        self.refused("come to 5")
        self.held = {"SPY": 5}
        self.assertEqual(self.run_command()[0], 0)

    def test_an_earlier_log_that_breaks_its_hash_chain_keeps_its_own_refusal(self):
        before = str(self.folder / "run-0.log")
        LoggedEngine(before, approval=run_approval(ACCOUNT, starting_book=({"SPY": 5}, 10000.0)))
        self.engine_log = str(self.folder / "run-fresh.log")
        self.engine = LoggedEngine(self.engine_log, {"session:1": [t.released_order()]},
                                   approval=run_approval(ACCOUNT, "run-0.log", final_hash(before)))
        self.sent()
        self.held = {"SPY": 5}
        text = Path(before).read_text(encoding="utf-8")
        tampered = text.replace('"envelope_version":1,"schema_version":3', '"envelope_version":1,"schema_version":4')
        self.assertNotEqual(tampered, text, "setup: the approval's record")
        Path(before).write_text(tampered, encoding="utf-8")
        output = self.refused("breaks its record hash chain", "docs/runbooks/durable-log.md")
        self.assertNotIn("a record does not read", output)
        self.assertNotIn("docs/runbooks/reconciliation.md", output)

    def test_records_the_expected_position_cannot_be_derived_from_are_refused(self):
        def no_book():
            self.engine = LoggedEngine(self.engine_log, {"session:1": [t.released_order()]})
            self.sent()

        def earlier_order_fills_after_the_book():
            self.engine = self.new_engine({"session:0": [self.released("tw-old")],
                                           "session:1": [t.released_order()]})
            self.commit("session:0", "market.session.closed", {})
            self.book("before", {})
            self.sent()
            self.filled("tw-old", "0001.old.01.01", 9)
            self.held = {"SPY": 9}

        def fill_stamped_after_the_book_committed_before_it():
            self.engine = self.new_engine({"session:0": [self.released("tw-old")],
                                           "session:1": [t.released_order()]})
            self.commit("session:0", "market.session.closed", {})
            self.filled("tw-old", "0001.old.01.01", 9, at="2026-10-15T19:56:00Z")
            self.book("before", {}, as_of="2026-10-15T20:00:00Z")
            self.sent()

        def corporate_action():
            self.sent()
            self.commit("split", "market.corporate-action", {"instrument_id": "SPY"})

        def unreadable_book():
            self.engine = self.new_engine({"session:1": [t.released_order()]})
            self.commit("before", "account.snapshot", {"account_id": ACCOUNT, "as_of": "2026-10-15T20:00:00Z"})
            self.sent()

        def one_fill_recorded_two_ways():
            self.sent(filled=4)
            other = dict(self.engine.inputs(FILL_TYPE)[0]["payload"], quantity=5)
            self.commit("other", FILL_TYPE, other, schema_version=5)

        for case, filled in ((no_book, "0"), (earlier_order_fills_after_the_book, "0"),
                             (fill_stamped_after_the_book_committed_before_it, "0"), (corporate_action, "0"),
                             (unreadable_book, "0"), (one_fill_recorded_two_ways, "5")):
            with self.subTest(case.__name__):
                for left in self.folder.glob("pending.json*"):
                    left.unlink()
                self.held = {}
                self.engine_log = str(self.folder / (case.__name__ + ".log"))
                self.engine = self.new_engine({"session:1": [t.released_order()]}) if case in (
                    corporate_action, one_fill_recorded_two_ways) else None
                case()
                self.refused("cannot be worked out", filled=filled)

    # -- which order ------------------------------------------------------------
    def test_an_unknown_order_is_refused(self):
        self.sent()
        self.refused("did not release", cid="tw-unknown-1")
        self.assertEqual(self.fake.calls, [])

    def test_an_order_ibkr_never_acknowledged_is_refused(self):
        self.sent(on_place=None)
        self.refused("never acknowledged")

    def test_an_order_already_refused_by_ibkr_is_refused(self):
        self.sent(on_place="reject")
        self.refused("already")

    def test_an_order_still_marked_in_the_hand_over_record_is_settled_there(self):
        self.sent()
        for mark in (HANDING_OVER, "resend:2026-10-17", NEVER_SENT):
            with self.subTest(mark):
                PendingInput(self.pending).mark(CID, mark)
                self.refused("relay.py resolve")
        PendingInput(self.pending).mark(CID, SENT)
        self.assertEqual(self.run_command()[0], 0)

    def test_a_dry_run_order_never_left_the_adapter(self):
        released = t.released_order()
        released["payload"]["send"] = False
        self.engine = LoggedEngine(str(self.folder / "run-dry.log"), {"s": [released]})
        self.engine_log = str(self.folder / "run-dry.log")
        Path(self.pending + ".lock").touch()
        self.commit("s", "market.session.closed", {})
        self.refused("did not release")

    def commit(self, input_id, event_type, payload, schema_version=1):
        raw = json.dumps(payload, separators=(",", ":"))
        self.engine.decide({"id": input_id, "type": event_type, "envelope_version": 1,
                            "schema_version": schema_version, "event_time": t.SESSION_CLOSED,
                            "recorded_at": t.SESSION_CLOSED, "sequence": self.engine.next_sequence, "source": "ibkr",
                            "strategy_version": self.engine.strategy_version,
                            "configuration_hash": self.engine.configuration_hash,
                            "payload_hash": t.hashlib.sha256(raw.encode()).hexdigest(), "payload": payload})

    def test_an_order_the_owner_cleared_is_refused(self):
        # The engine refuses a report on a cleared order, and the run stops.
        self.sent()
        self.commit("clearance", "operator.rebalance.cleared", {"client_order_ids": [CID]})
        self.refused("clearance")

    def test_a_clearance_awaiting_its_reply_is_refused(self):
        self.sent()
        PendingInput(self.pending).save({"id": "clearance-pending", "type": "operator.rebalance.cleared",
                                          "schema_version": 1, "payload": {"client_order_ids": ["tw-x", CID]}})
        self.refused("clearance-pending")

    def test_a_clearance_in_the_outbox_is_refused(self):
        self.sent()
        Outbox(self.pending + OUTBOX_SUFFIX).append_once({
            "id": "clearance-outbox", "event_type": "operator.rebalance.cleared", "schema_version": 1,
            "event_time": t.SESSION_CLOSED, "payload": {"client_order_ids": ["tw-x", CID]}})
        self.refused("clearance-outbox")

    def test_a_clearance_committed_while_ibkr_is_read_is_refused(self):
        # The engine runs on during the read, and refuses a report on a cleared order.
        self.sent()
        fake = self.gateway()
        read = fake.req_positions

        def cleared_meanwhile():
            self.commit("clearance-during", "operator.rebalance.cleared", {"client_order_ids": [CID]})
            read()
        fake.req_positions = cleared_meanwhile
        self.refused("clearance-during", fake=fake)

    def test_records_that_disagree_on_the_order_are_refused(self):
        self.sent()
        other = dict(self.engine.inputs(LIFECYCLE_TYPE)[-1]["payload"], order_id="order:11:8")
        self.commit("other", LIFECYCLE_TYPE, other, schema_version=2)
        self.refused("disagree")

    def test_an_order_id_ibkr_gave_to_a_later_order_is_refused(self):
        self.sent()
        other = dict(self.engine.inputs(LIFECYCLE_TYPE)[-1]["payload"], client_order_id="tw-paper-2")
        self.commit("other", LIFECYCLE_TYPE, other, schema_version=2)
        self.refused("tw-paper-2")

    def test_an_earlier_runs_order_is_refused(self):
        self.sent()
        later = str(self.folder / "run-2.log")
        LoggedEngine(later, approval=run_approval(ACCOUNT, "run-1.log", final_hash(self.engine_log)))
        self.refused("did not release", log=later)
        # Nor may the ended run's log be named once a later run follows it.
        self.refused("run-2.log")

    def test_a_crash_resumes_log_is_the_one_to_name(self):
        self.sent()
        resumed = str(self.folder / "run-1b.log")
        LoggedEngine.resumed(self.engine_log, resumed)
        os.utime(self.engine_log, (1, 1))
        self.refused("run-1b.log")
        self.assertEqual(self.run_command(log=resumed)[0], 0)

    def test_a_terminal_report_held_for_a_commission_is_refused(self):
        self.sent()
        held = Path(self.pending + ".held")
        held.write_text(json.dumps([{"record": {"payload": {"client_order_id": CID}}}]))
        self.refused("held")
        held.write_text("{")
        self.refused("held")

    # -- who and when -----------------------------------------------------------
    def test_a_running_adapter_refuses_it(self):
        self.sent()
        fd = os.open(self.pending + ".lock", os.O_RDWR)
        self.addCleanup(os.close, fd)
        fcntl.flock(fd, fcntl.LOCK_EX)
        self.refused("stop it first")
        self.assertEqual(self.fake.calls, [], "the adapter's link is never displaced")

    def test_a_pending_file_no_adapter_used_is_refused_and_nothing_is_created(self):
        self.sent()
        self.pending = str(self.folder / "mistyped.json")
        self.refused("no adapter")
        self.assertEqual(list(self.folder.glob("mistyped*")), [])

    def test_another_user_or_root_is_refused(self):
        self.sent()
        for user in (0, os.geteuid() + 1):
            with mock.patch("relay._effective_user", return_value=user):
                self.refused("owner")

    def test_missing_or_malformed_evidence_is_refused(self):
        self.sent()
        for options in ({"reason": " "}, {"by": " "}, {"by": "adapter"}, {"ibkr_id": " "}, {"ibkr_id": "unknown"},
                        {"ibkr_id": CID}, {"filled": "some"}, {"filled": "-1"}, {"filled": "NaN"}):
            with self.subTest(options):
                self.refused(**options)
                self.assertEqual(self.fake.calls, [])
        for name in ("state", "filled", "ibkr-id", "source", "by", "reason"):
            with self.subTest(omit=name), mock.patch("sys.stderr", io.StringIO()), self.assertRaises(SystemExit):
                self.run_command(omit=(name,))

    def test_the_configured_account_must_be_the_orders(self):
        self.sent()
        self.write_config(account_id="DU0000009")
        self.refused("account")

    def test_an_unreadable_record_is_refused(self):
        self.sent()
        Path(self.pending + OUTBOX_SUFFIX).write_text("{")
        status, output = self.run_command()
        self.assertEqual(status, 1)
        self.assertIn("refused", output)
        self.assertEqual(self.fake.calls, [])

    def test_the_filled_quantity_is_compared_exactly(self):
        self.sent(filled=4)
        self.refused(filled="4.0000001")
        self.assertEqual(self.run_command(filled="4.0")[0], 0)


if __name__ == "__main__":
    unittest.main()
