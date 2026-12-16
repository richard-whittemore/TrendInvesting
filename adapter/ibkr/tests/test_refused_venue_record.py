"""After the engine refuses a venue record naming a margin alarm's sale back to 98%, the adapter stops for a person.

ADR 0019 allows one attempt of that sale per incident, and a retirement says
the order never left the adapter, so it frees the attempt (ADR 0026, point
2, "Boost"). A venue record the engine refused still says the sale may be at
IBKR. So no retirement of that sale may follow the refusal unless a person
steps in (docs/manual/order-lifecycle.md, "After a refused report").

That protection is the adapter's one pending file: the engine itself would
still accept the retirement.

The real engine (cmd/engine, built by the harness), its real refusal over
its socket and the adapter's real start command, on one clock against the
fake IB Gateway (docs/manual/scenario-tests.md). Synthetic figures only.
"""
import contextlib
import functools
import io
import json
import os
import subprocess
import sys
import time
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
import engine_client  # noqa: E402
import relay  # noqa: E402
import reports  # noqa: E402

MONDAY = date(2027, 1, 11)
TUESDAY = date(2027, 1, 12)
UNKNOWN_VERSION = 99
EXECUTED = "20270111 10:05:00 US/Eastern"


class LeveragedScenario(scenario_harness.Scenario):
    """The Boost paper account holding about 130% of its net liquidation, so an urgent margin alarm sells back to 98%."""

    START_CASH, START_HELD = Decimal("-450000.00"), 3000

    def engine_ends(self, crashed=False):
        """The one engine process this scenario started stops cleanly, or crashes."""
        process = self.engine_process
        (process.kill if crashed else process.terminate)()
        process.wait(timeout=scenario_harness.ENGINE_TIMEOUT)

    def start_again(self, run, *options):
        """The engine started on a new durable log named run, with options (-resume or -approval and its file)."""
        self.run, self.engine_log = run, self.engines / (run + ".log")
        out = self.work / (run + ".out")
        with open(out, "w") as sink:
            self.engine_process = subprocess.Popen(
                [scenario_harness.engine_binary(), "-mode", "paper", "-config", str(self.config), "-as-of",
                 scenario_harness.stamp(self.as_of), "-socket", self.socket, "-log", str(self.engine_log), "-out",
                 str(self.work / (run + ".journal")), *options], stdout=sink, stderr=subprocess.STDOUT)
        deadline = time.monotonic() + scenario_harness.ENGINE_TIMEOUT
        while "listening on" not in out.read_text():
            if self.engine_process.poll() is not None or time.monotonic() > deadline:
                raise AssertionError("the engine did not start: " + out.read_text())
            time.sleep(0.02)

    def start_engine(self, first_decided):
        self.as_of = self.clock.now()
        super().start_engine(first_decided)

    def start_fresh_run(self, run):
        """The owner's approval of a fresh run after the ended one, with the book read at IBKR, then that run's engine."""
        approval = self.work / (run + "-approval.json")
        self.as_of = self.clock.now()
        approved = subprocess.run(
            ["go", "run", "./cmd/operator", "approve", "-log", str(self.engine_log), "-account",
             scenario_harness.ACCOUNT, "-by", "owner", "-out", str(approval), "-at",
             scenario_harness.stamp(self.clock.now())], cwd=str(scenario_harness.repo), capture_output=True, text=True,
            env=dict(os.environ, GOTOOLCHAIN="local"))
        if approved.returncode:
            raise AssertionError("the approval was refused: " + approved.stderr)
        # The tool refuses a starting book read later than the real now, and the scenario's days are: the book is added.
        stated = dict(json.loads(approval.read_text()), starting_book=self.approval_state()["starting_book"])
        approval.write_text(json.dumps(stated))
        self.approval_said = approved.stdout
        (self.streams / self.INSTANCE / run).mkdir(parents=True)
        self.start_again(run, "-approval", str(approval))
        return json.loads(approval.read_text())


def each_record(test):
    """Run test once for each kind of refused record, given IBKR's report and the versions it is recorded at."""
    @functools.wraps(test)
    def run(self):
        for name, report, versions in (
                ("a fill past its shares", self.fill_past_its_shares, {}),
                ("a fill at an unknown version", self.fill, {"FILL_VERSION": UNKNOWN_VERSION}),
                ("a status report at an unknown version", self.cancel, {"LIFECYCLE_VERSION": UNKNOWN_VERSION})):
            with self.subTest(name):
                test(self, report, versions)
    return run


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

    @each_record
    def test_no_restart_retires_the_sale_after_a_refused_fill_or_status_report(self, report, versions):
        """The same run, a restart the same day and one after the sale's session each stop at the same refused record."""
        _, refused_id = self.refused(report, **versions)
        for day, hour in ((MONDAY, 11), (TUESDAY, 6)):
            self.s.at(day, hour)
            self.assert_stopped(self.s.adapter(self.retirement_sent), refused_id)
            self.assertEqual(self.queued_retirements(), [])

    @each_record
    def test_an_engine_resumed_after_a_crash_repeats_the_refusal(self, report, versions):
        """The engine crashes and resumes the same run in a new log: the refusal stands, and the adapter stops again."""
        _, refused_id = self.refused(report, **versions)
        s = self.s
        crashed = s.engine_log
        s.engine_ends(crashed=True)
        s.start_again("run-resumed", "-resume", str(crashed))
        self.assert_stopped(s.adapter(self.retirement_sent), refused_id)
        if not versions:
            self.assertIn("the engine refused the input: decider_failed: targetweight: ", s.log_tail(1))
        with self.assertRaises(engine_client.EngineRejected) as raised:
            client = engine_client.EngineClient(s.socket, 5)
            self.addCleanup(client.close)
            client.decide(relay.PendingInput(str(s.pending)).load())
        self.assertEqual(raised.exception.code, "decider_failed")

    @each_record
    def test_a_fresh_run_starts_the_adapter_again_only_after_a_fill_past_its_shares(self, report, versions):
        """The owner's steps: the engine stopped, a fresh run approved, the held record settled, the adapter started.

        They work for a record the adapter can read in the ended run's log. One at an unknown version stops the
        fresh run's adapter and the settlement of the held record alike: the ended run's log is read strictly, so no
        order's end is guessed (fail closed, AGENTS.md).
        """
        _, refused_id = self.refused(report, **versions)
        s = self.s
        s.engine_ends()
        s.at(MONDAY, 12)
        s.start_fresh_run("run-fresh")
        readable = not versions
        self.assertEqual(s.adapter(self.retirement_sent), 1, s.log_tail())
        self.assertIn("EarlierRunInput" if readable else "run-scenario.log cannot be read at line", s.log_tail(1))
        err = io.StringIO()
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(err):
            status = relay.main(["resolve", str(s.pending), refused_id, "--run-ended", "--journal", str(s.engine_log),
                                 "--reason", "synthetic"], today=MONDAY)
        if readable:
            self.assertEqual(status, 0, err.getvalue())
            self.assertIsNone(relay.PendingInput(str(s.pending)).load())
        else:
            self.assertNotEqual(status, 0)
            self.assertIn("run-scenario.log cannot be read at line", err.getvalue())
            self.assertEqual(relay.PendingInput(str(s.pending)).load()["id"], refused_id)
        steps = [0]

        def until():
            steps[0] += 1
            return steps[0] > 30
        self.assertEqual(s.adapter(until), 0 if readable else 1, s.log_tail())
        self.assertEqual(s.of(RETIRED), [])
        self.assertEqual(len(s.gateway.placed), 1, "the fresh run sends no order of the ended run")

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

    @each_record
    def test_a_retirement_already_queued_behind_the_refused_record_is_never_sent(self, report, versions):
        """The worst saved state: the outbox holds the sale's retirement, as the relay queues one, behind the record.

        The relay queues none for an order it sent, so one is written here by hand; the adapter never gets past the
        refused record to send it.
        """
        sale, refused_id = self.refused(report, **versions)
        relay.retire_order(relay.PendingInput(str(self.s.pending)), sale, relay.RETIRED_SESSION_OVER,
                           "its session is over", relay.RETIRED_BY_ADAPTER, self.s.clock.now(), MONDAY, refused_id)
        for day, hour in ((MONDAY, 11), (TUESDAY, 6)):
            self.s.at(day, hour)
            self.assert_stopped(self.s.adapter(self.retirement_sent), refused_id)
            self.assertEqual(self.queued_retirements(), [relay.RETIRED_ID + sale["client_order_id"]])

    @each_record
    def test_no_owner_command_retires_the_sale_after_the_refusal(self, report, versions):
        """relay.py retire and resolve --never-sent refuse the sale and change nothing; nor does settling the ended run."""
        sale, refused_id = self.refused(report, **versions)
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
        s.engine_ends()
        settled = relay.settle_ended_run(relay.PendingInput(str(s.pending)), str(s.engine_log), "owner", "synthetic",
                                         now=s.clock.now)
        self.assertEqual((settled.settled, settled.kept, settled.sent), ((), (), (cid,)))


if __name__ == "__main__":
    unittest.main()
