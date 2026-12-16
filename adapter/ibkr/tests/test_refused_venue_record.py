"""After the engine refuses a venue record naming a margin alarm's sale back to 98%, the adapter stops for a person.

ADR 0019 allows one attempt of that sale per incident, and a retirement says
the order never left the adapter, so it frees the attempt (ADR 0026, point
2, "Boost"). A venue record the engine refused still says the sale may be at
IBKR. So no retirement of that sale may follow the refusal unless a person
steps in (docs/manual/order-lifecycle.md, "After a refused report").

The real engine (cmd/engine, built by the harness), its real refusal over
its socket and the adapter's real start command, on one clock against the
fake IB Gateway (docs/manual/scenario-tests.md). Synthetic figures only.
"""
import contextlib
import io
import sys
import unittest
from datetime import date
from decimal import Decimal
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

from scenario_harness import FILL, LIFECYCLE, RELEASED, RETIRED, SPY_CON_ID  # noqa: E402
import scenario_harness  # noqa: E402
from test_scenarios import ScenarioTest  # noqa: E402
import relay  # noqa: E402
import reports  # noqa: E402

MONDAY = date(2027, 1, 11)
TUESDAY = date(2027, 1, 12)
UNKNOWN_VERSION = 99
EXECUTED = "20270111 10:05:00 US/Eastern"


class LeveragedScenario(scenario_harness.Scenario):
    """The Boost paper account holding about 130% of its net liquidation, so an urgent margin alarm sells back to 98%."""

    START_CASH, START_HELD = Decimal("-450000.00"), 3000


class RefusedVenueRecordTests(ScenarioTest):
    def refused(self, report, **versions):
        """One adapter run on Monday at 10:00: the sale back to 98% is sent, IBKR's first word on it is report, and the engine refuses that record; the sale and the refused input's ID.

        An urgent margin reading fires the sale. IBKR says nothing of it before report, so the engine has read no
        venue record naming it. versions replace the schema versions the adapter records reports at (reports), from
        that report to the run's end.
        """
        with mock.patch("test_scenarios.Scenario", LeveragedScenario):
            s = self.begin(MONDAY)
        s.gateway.on_place = lambda order_id, contract, order: s.gateway.open_orders.append(
            (order_id, contract, s.gateway.echoed(order_id, order), SimpleNamespace(status="PreSubmitted")))
        s.gateway.marks = {SPY_CON_ID: 650.0}
        s.at(MONDAY, 9, 59)
        net = next(v for _, tag, v, _ in s.gateway.summary if tag == "NetLiquidation")
        steps, reported = [0], []
        replaced = mock.patch.multiple(reports, **versions) if versions else None

        def until():
            """Once the start's reads are over, 10:00 and the urgent figure; once the sale is sent, the report on it."""
            steps[0] += 1
            if steps[0] == 30:
                s.gateway.summary = [(a, t, str(float(net) / 10) if t == "ExcessLiquidity" else v, c)
                                     for a, t, v, c in s.gateway.summary]
                s.at(MONDAY, 10)
            if s.gateway.placed and not reported:
                reported.append(True)
                if replaced is not None:
                    replaced.start()
                    self.addCleanup(mock.patch.stopall)
                report(self.sale())
            return self.retirement_sent()
        status = s.adapter(until)
        if replaced is not None:
            replaced.stop()
        waiting = relay.PendingInput(str(s.pending)).load()
        self.assertIsNotNone(waiting, s.log_tail())
        self.assertEqual([i["id"] for i in s.inputs() if i["type"] in (FILL, LIFECYCLE)], [waiting["id"]],
                         "the refused record, kept in the engine's log, is IBKR's only word on the sale")
        self.assertEqual(waiting["payload"]["client_order_id"], self.sale()["client_order_id"])
        self.assertIsNone(s.engine_process.poll(), "the engine keeps running")
        self.assertIn("the engine refused the input: decider_failed: targetweight: ", s.log_tail(1))
        self.assert_stopped(status, waiting["id"])
        return self.sale(), waiting["id"]

    def sale(self):
        """The one order the engine released: the sale back to 98%."""
        sales = [d["payload"] for i in self.s.inputs() for d in self.s.decisions(i["id"]) if d["type"] == RELEASED]
        self.assertEqual([(o["side"], o["instrument_id"]) for o in sales], [("sell", "SPY")])
        return sales[0]

    def fill_past_its_shares(self, sale):
        """IBKR reports the sale filled for one share more than was ordered."""
        quantity = sale["quantity"]
        self.s.gateway.fill(self.s.gateway.placed[0][0], shares=str(quantity + 1), price=sale["limit_price"],
                            exec_id="0001f4e8.refused.01.01", cum_qty=str(quantity), time=EXECUTED)

    def fill(self, sale):
        """IBKR reports the sale filled whole."""
        quantity = sale["quantity"]
        self.s.gateway.fill(self.s.gateway.placed[0][0], shares=str(quantity), price=sale["limit_price"],
                            exec_id="0001f4e8.refused.01.01", cum_qty=str(quantity), time=EXECUTED)

    def cancel(self, sale):
        """IBKR lists the sale, then reports it cancelled with nothing filled."""
        gateway = self.s.gateway
        listed = gateway.open_orders.pop()
        gateway.callbacks.open_order(*listed)
        gateway.status(listed[0], "Cancelled", filled="0", remaining=str(sale["quantity"]))

    def assert_stopped(self, status, refused_id):
        """The adapter stopped by itself at the refused record, which it keeps; no retirement was sent and no second order."""
        s = self.s
        self.assertEqual(s.of(RETIRED), [], "a retirement reached the engine")
        self.assertEqual(status, 1, s.log_tail())
        self.assertEqual(len(s.gateway.placed), 1, "the sale is sent once")
        self.assertEqual(relay.PendingInput(str(s.pending)).load()["id"], refused_id)

    def test_no_restart_retires_the_sale_after_a_refused_fill_or_status_report(self):
        """The same run, a restart the same day and one after the sale's session each stop at the same refused record."""
        for name, report, versions in (
                ("a fill past its shares", self.fill_past_its_shares, {}),
                ("a fill at an unknown version", self.fill, {"FILL_VERSION": UNKNOWN_VERSION}),
                ("a status report at an unknown version", self.cancel, {"LIFECYCLE_VERSION": UNKNOWN_VERSION})):
            with self.subTest(name):
                _, refused_id = self.refused(report, **versions)
                for day, hour in ((MONDAY, 11), (TUESDAY, 6)):
                    self.s.at(day, hour)
                    self.assert_stopped(self.s.adapter(self.retirement_sent), refused_id)
                    self.assertEqual(self.queued_retirements(), [])

    def retirement_sent(self):
        return bool(self.s.of(RETIRED))

    def queued_retirements(self):
        outbox = relay.Outbox(str(self.s.pending) + relay.OUTBOX_SUFFIX)
        return [e["id"] for e in outbox.load() if e["event_type"] == RETIRED]

    def test_a_reconnect_before_the_record_is_sent_stops_at_the_same_refusal(self):
        """The link drops as IBKR fills the sale: the adapter reconnects, reconciles, sends the record and stops."""
        connects = []

        def drop_and_report(sale):
            connects.append(len(self.s.gateway.called("connect")))
            self.s.gateway.drop()
            self.fill_past_its_shares(sale)
        self.refused(drop_and_report)
        self.assertEqual(len(self.s.gateway.called("connect")), connects[0] + 1, "reconnected once")
        self.assertEqual(self.queued_retirements(), [])

    def test_a_retirement_already_queued_behind_the_refused_record_is_never_sent(self):
        """The worst saved state: the outbox holds the sale's retirement, as the relay queues one, behind the record.

        The relay queues none for an order it sent, so one is written here by hand; the adapter never gets past the
        refused record to send it.
        """
        sale, refused_id = self.refused(self.fill_past_its_shares)
        relay.retire_order(relay.PendingInput(str(self.s.pending)), sale, relay.RETIRED_SESSION_OVER,
                           "its session is over", relay.RETIRED_BY_ADAPTER, self.s.clock.now(), MONDAY, refused_id)
        for day, hour in ((MONDAY, 11), (TUESDAY, 6)):
            self.s.at(day, hour)
            self.assert_stopped(self.s.adapter(self.retirement_sent), refused_id)
            self.assertEqual(self.queued_retirements(), [relay.RETIRED_ID + sale["client_order_id"]])

    def test_no_owner_command_retires_the_sale_after_the_refusal(self):
        """relay.py retire and resolve --never-sent refuse the sale and change nothing; nor does settling the ended run."""
        sale, refused_id = self.refused(self.fill_past_its_shares)
        s, cid = self.s, sale["client_order_id"]
        folder = Path(s.pending).parent
        before = {p.name: p.read_bytes() for p in folder.iterdir()}
        for args in (["retire", str(s.pending), cid, "--by", "owner", "--reason", "synthetic"],
                     ["resolve", str(s.pending), cid, "--never-sent", "--reason", "synthetic"]):
            with self.subTest(args[0]):
                err = io.StringIO()
                with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(err):
                    self.assertNotEqual(relay.main(args, today=MONDAY), 0)
                self.assertIn("recorded no refused order for the input awaiting its reply ({})".format(refused_id),
                              err.getvalue())
                self.assertEqual({p.name: p.read_bytes() for p in folder.iterdir()}, before)
        s.engine_process.terminate()
        s.engine_process.wait(timeout=scenario_harness.ENGINE_TIMEOUT)
        settled = relay.settle_ended_run(relay.PendingInput(str(s.pending)), str(s.engine_log), "owner", "synthetic",
                                         now=s.clock.now)
        self.assertEqual((settled.settled, settled.kept, settled.sent), ((), (), (cid,)))


if __name__ == "__main__":
    unittest.main()
