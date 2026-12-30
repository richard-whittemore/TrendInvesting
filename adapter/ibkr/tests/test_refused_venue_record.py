"""After the engine refuses a venue record naming an order the adapter sent, the adapter stops for a person.

Two orders are traced: Boost's sale back to 98% on an urgent margin alarm,
and a Traditional IRA rebalance's buys.

ADR 0019 allows one attempt of that sale per incident, and a retirement says
the order never left the adapter, so it frees the attempt (ADR 0026, point
2, "Boost"). A venue record the engine refused still says the sale may be at
IBKR. So no retirement of that sale may follow the refusal unless a person
steps in (docs/manual/order-lifecycle.md, "After a refused report"). A
rebalance's order is held to the same: a retirement is only for an order no
venue has named.

The adapter's one pending file holds it at the refused record. Behind it, the
engine refuses the retirement too (docs/manual/engine.md, "A refused report
from IBKR, and the order it names"); these tests are of the adapter's stop.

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
from datetime import date, timedelta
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
from wire import kinds  # noqa: E402

MONDAY = date(2027, 1, 11)
TUESDAY = date(2027, 1, 12)
UNKNOWN_VERSION = 99
PAST = "2026-01-02T15:00:00Z"  # before the computer's clock on any day this runs


class Restartable:
    """What a scenario needs to end its engine and start another."""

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
        """The owner's approval of a fresh run after the ended one, with the account's book now, then that run's engine.

        The operator's tool reads the ended log and checks the book, as the owner types it. One field is the
        test's: the tool refuses a book approved later than the computer's own clock, and the scenario's days are,
        so it is asked at a past time and approved_at is then set to the scenario's. That one check is not run here
        (cmd/operator's own tests have it).
        """
        approval = self.work / (run + "-approval.json")
        self.as_of = self.clock.now()
        approved = subprocess.run(
            ["go", "run", "./cmd/operator", "approve", "-log", os.path.realpath(str(self.engine_log)), "-account",
             scenario_harness.ACCOUNT, "-by", "owner", "-out", str(approval), "-positions", "SPY={}".format(self.held),
             "-cash", str(self.cash), "-currency", "USD", "-at", PAST], cwd=str(scenario_harness.repo),
            capture_output=True, text=True, env=dict(os.environ, GOTOOLCHAIN="local"))
        if approved.returncode:
            raise AssertionError("the approval was refused: " + approved.stderr)
        stated = dict(json.loads(approval.read_text()), approved_at=scenario_harness.stamp(self.clock.now()))
        approval.write_text(json.dumps(stated))
        self.approval_said = approved.stdout
        (self.streams / self.INSTANCE / run).mkdir(parents=True)
        self.start_again(run, "-approval", str(approval))
        return stated


class LeveragedScenario(Restartable, scenario_harness.Scenario):
    """The Boost paper account holding about 130% of its net liquidation, so an urgent margin alarm sells back to 98%."""

    START_CASH, START_HELD = Decimal("-450000.00"), 3000


class RestartableIra(Restartable, scenario_harness.IraScenario):
    """The Traditional IRA's paper account."""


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


class RefusedRecords(ScenarioTest):
    """IBKR's reports on an order the adapter sent, the engine's refusal of one, and the adapter's stop at it."""

    def placed(self, order):
        """The order's IB order ID and whole shares as the adapter placed it."""
        return next((order_id, int(sent.totalQuantity)) for order_id, _, sent in self.s.gateway.placed
                    if sent.orderRef == order["client_order_id"])

    def report_fill(self, order, extra):
        order_id, shares = self.placed(order)
        now = self.s.clock.now().astimezone(scenario_harness.NEW_YORK)
        self.s.gateway.fill(order_id, shares=str(shares + extra), price=order["limit_price"],
                            exec_id="0001f4e8.refused.01.01", cum_qty=str(shares),
                            time=now.strftime("%Y%m%d %H:%M:%S") + " US/Eastern")

    def fill_past_its_shares(self, order):
        """IBKR reports the order filled for one share more than was ordered."""
        self.report_fill(order, 1)

    def fill(self, order):
        """IBKR reports the order filled whole."""
        self.report_fill(order, 0)

    def cancel(self, order):
        """IBKR lists the order, then reports it cancelled with nothing filled."""
        gateway = self.s.gateway
        order_id, shares = self.placed(order)
        listed = next(o for o in gateway.open_orders if o[0] == order_id)
        gateway.open_orders.remove(listed)
        gateway.callbacks.open_order(*listed)
        gateway.status(order_id, "Cancelled", filled="0", remaining=str(shares))

    def unreported(self, order_id, contract, order):
        """IBKR holds the placed order and says nothing of it yet."""
        gateway = self.s.gateway
        gateway.open_orders.append(
            (order_id, contract, gateway.echoed(order_id, order), SimpleNamespace(status="PreSubmitted")))

    def all_released(self):
        return [d["payload"] for i in self.s.inputs() for d in self.s.decisions(i["id"]) if d["type"] == RELEASED]

    def assert_refused(self, status, order):
        """The run, ended with status, stopped at the engine's refusal of IBKR's only word on any order, which
        names order; the refused input's ID."""
        s = self.s
        waiting = relay.PendingInput(str(s.pending)).load()
        self.assertIsNotNone(waiting, s.log_tail())
        self.assertEqual([i["id"] for i in s.inputs() if i["type"] in (FILL, LIFECYCLE)], [waiting["id"]],
                         "the refused record, kept in the engine's log, is IBKR's only word on an order")
        self.assertEqual(waiting["payload"]["client_order_id"], order["client_order_id"])
        self.assertIsNone(s.engine_process.poll(), "the engine keeps running")
        self.assertIn("the engine refused the input: decider_failed: targetweight: ", s.log_tail(1))
        self.assert_stopped(status, waiting["id"])
        return waiting["id"]

    def assert_stopped(self, status, refused_id):
        """The adapter stopped by itself at the refused record, which it keeps; no retirement was sent, and each
        released order was sent once."""
        s = self.s
        self.assertEqual(s.of(RETIRED), [], "a retirement reached the engine")
        self.assertEqual(status, 1, s.log_tail())
        self.assertEqual(sorted(o.orderRef for _, _, o in s.gateway.placed),
                         sorted(o["client_order_id"] for o in self.all_released()), "each order is sent once")
        self.assertEqual(relay.PendingInput(str(s.pending)).load()["id"], refused_id)

    def admitted_client(self):
        """A connection the engine is serving, shown by its answer to an empty envelope, which decides nothing.

        The engine serves one connection at a time and closes another at accept, before reading from it (ADR
        0025). It may not yet have let the adapter's last one go, so only that close is tried again: any other
        failure, a timeout or an unreadable answer, fails the test, and what is asked on the connection returned is
        asked once.
        """
        deadline = time.monotonic() + scenario_harness.ENGINE_TIMEOUT
        while True:
            self.assertIsNone(self.s.engine_process.poll(), "the engine keeps running")
            client = engine_client.EngineClient(self.s.socket, 5)
            self.addCleanup(client.close)
            try:
                client.decide({})
            except engine_client.EngineRejected as answer:
                self.assertEqual(answer.code, "invalid_envelope")
                return client
            except engine_client.EngineUnavailable as err:
                closed = str(err) == "the engine closed the connection mid-exchange" or isinstance(
                    err.__context__, (BrokenPipeError, ConnectionResetError))
                if not closed:
                    raise
                if time.monotonic() > deadline:
                    raise AssertionError("the engine admitted no connection: {}".format(err)) from None
            time.sleep(0.01)

    def assert_the_engine_refuses_again(self):
        """The engine, asked for the held record once on a connection it serves, refuses it and keeps running."""
        client = self.admitted_client()
        with self.assertRaises(engine_client.EngineRejected) as raised:
            client.decide(relay.PendingInput(str(self.s.pending)).load())
        self.assertEqual(raised.exception.code, "decider_failed")
        self.assertIsNone(self.s.engine_process.poll(), "the engine keeps running")

    def retirement_sent(self):
        return bool(self.s.of(RETIRED))

    def queued_retirements(self):
        outbox = relay.Outbox(str(self.s.pending) + relay.OUTBOX_SUFFIX)
        return [e["id"] for e in outbox.load() if e["event_type"] == RETIRED]

    def queue_retirement(self, order, refused_id):
        """The order's retirement written behind the refused record, as the relay queues one."""
        relay.retire_order(relay.PendingInput(str(self.s.pending)), order, relay.RETIRED_SESSION_OVER,
                           "its session is over", relay.RETIRED_BY_ADAPTER, self.s.clock.now(),
                           self.s.clock.today(), refused_id)

    def assert_owner_commands_refuse(self, order, refused_id):
        """relay.py retire and resolve --never-sent refuse the order and change nothing."""
        s, cid = self.s, order["client_order_id"]
        folder = Path(s.pending).parent
        before = {p.name: p.read_bytes() for p in folder.iterdir()}
        for args in (["retire", str(s.pending), cid, "--by", "owner", "--reason", "synthetic"],
                     ["resolve", str(s.pending), cid, "--never-sent", "--reason", "synthetic"]):
            with self.subTest(args[0]):
                err = io.StringIO()
                with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(err):
                    self.assertNotEqual(relay.main(args, today=s.clock.today()), 0)
                self.assertIn("recorded no refused order for the input awaiting its reply ({})".format(refused_id),
                              err.getvalue())
                self.assertEqual({p.name: p.read_bytes() for p in folder.iterdir()}, before)

    def settled_ended_run(self):
        """The engine stopped, then relay.py settle-ended-run: what it settled, kept and counted as sent."""
        s = self.s
        s.engine_ends()
        settled = relay.settle_ended_run(relay.PendingInput(str(s.pending)), str(s.engine_log), "owner", "synthetic",
                                         now=s.clock.now)
        return settled.settled, settled.kept, tuple(sorted(settled.sent))


class RefusedVenueRecordTests(RefusedRecords):
    def refused(self, report, **versions):
        """One adapter run on Monday at 10:00: the sale back to 98% is sent, IBKR's first word on it is report, and the engine refuses that record; the sale and the refused input's ID.

        An urgent margin reading fires the sale. IBKR says nothing of it before report, so the engine has read no
        venue record naming it. versions replace the schema versions the adapter records reports at (reports), from
        that report to the run's end.
        """
        with mock.patch("test_scenarios.Scenario", LeveragedScenario):
            s = self.begin(MONDAY)
        s.gateway.on_place = self.unreported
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
        return self.sale(), self.assert_refused(status, self.sale())

    def sale(self):
        """The one order the engine released: the sale back to 98%."""
        sales = [d["payload"] for i in self.s.inputs() for d in self.s.decisions(i["id"]) if d["type"] == RELEASED]
        self.assertEqual([(o["side"], o["instrument_id"]) for o in sales], [("sell", "SPY")])
        return sales[0]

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
        self.assert_the_engine_refuses_again()

    @each_record
    def test_a_fresh_run_starts_the_adapter_again_only_after_a_fill_past_its_shares(self, report, versions):
        """The owner's steps: the engine stopped, a fresh run approved with the book after the sale, the held
        record settled, the adapter started.

        `operator approve` says the run ended normal, and tells the owner to check IBKR first, naming the sale and
        the refused record. The approval itself still states nothing of the sale, which belongs to no incident
        (docs/manual/operator.md, "A refused report on a sale").

        They work for a record the adapter can read in the ended run's log. One at an unknown version stops the
        fresh run's adapter and the settlement of the held record alike: the ended run's log is read strictly, so no
        order's end is guessed (fail closed, AGENTS.md).
        """
        sale, refused_id = self.refused(report, **versions)
        s = self.s
        s.engine_ends()
        s.at(MONDAY, 12)
        if report != self.cancel:
            _, sold = self.placed(sale)
            s.held -= sold
            s.cash += Decimal(str(sale["limit_price"])) * sold - Decimal("1.00")
        s.book()
        approval = s.start_fresh_run("run-fresh")
        self.assertEqual([(p["instrument_id"], p["quantity"]) for p in approval["starting_book"]["positions"]],
                         [("SPY", s.held)])
        self.assertIn("; it ended normal\n", s.approval_said)
        self.assertIn("CHECK IBKR FIRST: ", s.approval_said)
        self.assertIn("  sale {} (".format(sale["client_order_id"]), s.approval_said)
        self.assertIn(" {}, refused: ".format(refused_id), s.approval_said)
        self.assertNotIn(sale["client_order_id"], json.dumps(approval), "the approval states nothing of the sale")
        readable = not versions
        # A queued fill at an unknown version stops the start at the outbox,
        # before the earlier runs' logs are read (docs/manual/ibkr-adapter.md,
        # "The book basis"); a status report still stops at the ended run's log.
        queued_fill = "FILL_VERSION" in versions
        at_start = ("pending.json.outbox cannot be read" if queued_fill
                    else "run-scenario.log cannot be read at line")
        self.assertEqual(s.adapter(self.retirement_sent), 1, s.log_tail())
        self.assertIn("EarlierRunInput" if readable else at_start, s.log_tail(1))
        err = io.StringIO()
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(err):
            status = relay.main(["resolve", str(s.pending), refused_id, "--run-ended", "--journal", str(s.engine_log),
                                 "--reason", "synthetic"], today=MONDAY)
        if readable:
            self.assertEqual(status, 0, err.getvalue())
            self.assertIsNone(relay.PendingInput(str(s.pending)).load())
        else:
            self.assertNotEqual(status, 0)
            # The start's stop at a queued fill shows its input ID masked, quoted and cut (relay._shown_id,
            # ADR 0028): a run of four digits in the ID's hex part reads as an account number. The order ID stays
            # whole for the lookup at IBKR.
            stop_id = relay._shown_id(refused_id) if queued_fill else refused_id
            for said, where, shown in ((err.getvalue(), "run-scenario.log cannot be read at line", refused_id),
                                       (s.log_tail(1), at_start, stop_id)):
                for part in (where, shown, sale["client_order_id"],
                             "version {}".format(UNKNOWN_VERSION), "Treat the order as sent"):
                    self.assertIn(part, said)
            self.assertEqual(relay.PendingInput(str(s.pending)).load()["id"], refused_id)
        steps = [0]

        def until():
            steps[0] += 1
            return steps[0] > 30
        self.assertEqual(s.adapter(until), 0 if readable else 1, s.log_tail())
        self.assertEqual(s.of(RETIRED), [])
        self.assertEqual(len(s.gateway.placed), 1, "the fresh run sends no order of the ended run")

    def test_a_fresh_run_goes_on_once_the_build_reads_the_records_version(self):
        """The way out of a report at an unknown version: the same steps, with an adapter that lists it.

        Its lists name the version beside the earlier ones; that stands in for installing another build. The
        sale is placed once in all, never retired, and the fresh run goes on.
        """
        for report, name, event_type in ((self.fill, "FILL_VERSION", FILL),
                                         (self.cancel, "LIFECYCLE_VERSION", LIFECYCLE)):
            with self.subTest(name):
                sale, refused_id = self.refused(report, **{name: UNKNOWN_VERSION})
                s = self.s
                s.engine_ends()
                s.at(MONDAY, 12)
                if report == self.fill:
                    _, sold = self.placed(sale)
                    s.held -= sold
                    s.cash += Decimal(str(sale["limit_price"])) * sold - Decimal("1.00")
                s.book()
                s.start_fresh_run("run-fresh")
                listed = {t: dict(scales) for t, scales in kinds.VENUE_REPORT_VERSIONS.items()}
                listed[event_type][0] += (UNKNOWN_VERSION,)
                with mock.patch.object(kinds, "VENUE_REPORT_VERSIONS", listed):
                    self.assertEqual(s.adapter(self.retirement_sent), 1, s.log_tail())
                    self.assertIn("EarlierRunInput", s.log_tail(1))
                    err = io.StringIO()
                    with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(err):
                        self.assertEqual(relay.main(
                            ["resolve", str(s.pending), refused_id, "--run-ended", "--journal", str(s.engine_log),
                             "--reason", "synthetic"], today=MONDAY), 0, err.getvalue())
                    steps = [0]

                    def until():
                        steps[0] += 1
                        return steps[0] > 30
                    self.assertEqual(s.adapter(until), 0, s.log_tail())
                self.assertEqual(s.of(RETIRED), [])
                self.assertEqual(len(s.gateway.placed), 1, "the sale is placed once in all")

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
        self.queue_retirement(sale, refused_id)
        for day, hour in ((MONDAY, 11), (TUESDAY, 6)):
            self.s.at(day, hour)
            self.assert_stopped(self.s.adapter(self.retirement_sent), refused_id)
            self.assertEqual(self.queued_retirements(), [relay.RETIRED_ID + sale["client_order_id"]])

    @each_record
    def test_no_owner_command_retires_the_sale_after_the_refusal(self, report, versions):
        """relay.py retire and resolve --never-sent refuse the sale and change nothing; nor does settling the ended run."""
        sale, refused_id = self.refused(report, **versions)
        self.assert_owner_commands_refuse(sale, refused_id)
        self.assertEqual(self.settled_ended_run(), ((), (), (sale["client_order_id"],)))


class RefusedIraRecordTests(RefusedRecords):
    """The Traditional IRA: the same stop for an order of a month's rebalance (docs/manual/momentum.md)."""

    def test_pending_snapshot_after_crash(self):
        """ADR 0027 sections 4 and 6. Only an unchanged cursor lets the pending snapshot reach Momentum."""
        from test_delivery import _envelope

        for advanced in (False, True):
            with self.subTest(flex_committed=advanced):
                day = date(2025, 1, 31)
                s = RestartableIra(scenario_harness.ny(day, 8, 0))
                self.addCleanup(s.close)
                s.start_engine(day)
                s.executions_proof()
                log = relay.read_engine_log(s.engine_log)
                at = scenario_harness.stamp(s.clock.now())
                snapshot = _envelope(scenario_harness.BROKER_SNAPSHOT, 1, "ibkr:account.broker.snapshot:pending", at,
                                     dict(account_id=scenario_harness.ACCOUNT, as_of=at, market_open=False,
                                          net_liquidation=10000, excess_liquidity=10000, positions=[],
                                          open_orders=[dict(broker_order_id="broker", client_order_id="tw-old",
                                                            instrument_id="AAA", side="buy", status="working",
                                                            remaining_quantity=1)]),
                                     log.next_sequence, s.run, log.configuration_hash, log.strategy_version)
                snapshot.update(source="ibkr", recorded_at=at)
                pending = relay.PendingInput(str(s.pending))
                pending.record_run(snapshot["id"], relay.run_identity(s.engine_log), str(s.engine_log))
                pending.save(snapshot)
                saved = (s.pending.read_bytes(), Path(pending.run_path).read_bytes())
                if advanced:
                    self.commit_flex_before_snapshot(s, snapshot)
                s.crash_and_resume_engine("run-retry")
                (s.streams / s.INSTANCE / s.run).mkdir(parents=True)
                before = s.engine_log.read_bytes()
                self.assertNotEqual(s.adapter(lambda: pending.load() is None), 0, s.log_tail())
                self.assertEqual((s.pending.read_bytes(), Path(pending.run_path).read_bytes()), saved)
                if advanced:
                    self.assertIn("non-contiguous sequence", s.log_tail())
                    self.assertEqual(s.engine_log.read_bytes(), before)
                    self.assertIsNone(s.engine_process.poll())
                else:
                    self.assertIn("this run has no release for tw-old", s.log_tail())
                    self.assertEqual([d["type"] for d in s.decisions(snapshot["id"])], ["strategy.input.refused"])

    def commit_flex_before_snapshot(self, s, snapshot):
        """Build the crash image from the real engine's committed prefix through the intervening Flex input."""
        original = s.engine_log
        s.engine_ends(crashed=True)
        Path(str(s.ledger) + ".status.json").write_text(json.dumps(
            dict(checked_at="2025-01-31T12:00:00Z", covered_to="20250130", state="read", written=0)))
        s.start_again("run-flex", "-resume", str(original), "-cash-ledger", str(s.ledger))
        with contextlib.closing(engine_client.EngineClient(s.socket, scenario_harness.ENGINE_TIMEOUT)) as client:
            try:
                client.decide(snapshot)
            except engine_client.EngineRejected as err:
                self.assertIn("this run has no release for tw-old", str(err))
        groups = scenario_harness.log_groups(s.engine_log)
        self.assertEqual(groups[-2][0]["sequence"], snapshot["sequence"])
        self.assertEqual(groups[-2][0]["type"], "account.flex-status")
        self.assertEqual(groups[-1][0]["id"], snapshot["id"])
        # Keep the full synthetic run separately. Only its prefix was durable at the simulated crash.
        if s.engine_process.poll() is None:
            s.engine_ends(crashed=True)
        full = s.engine_log.rename(s.work / "full.log")
        lines = full.read_bytes().splitlines(keepends=True)
        s.engine_log.write_bytes(b"".join(lines[:-(2 + len(groups[-1][1]))]))

    def refused(self, report, **versions):
        """A rebalance's buys are sent on Monday morning, IBKR's first word on any is report on one, and the engine
        refuses that record; the order and the refused input's ID."""
        last, morning = date(2025, 1, 31), date(2025, 2, 3)
        warm_end = "marketdata:session-closed:2025-01-30"
        s = self.s = RestartableIra(scenario_harness.ny(last, 8, 0))
        self.addCleanup(s.close)
        s.gateway.on_place = self.unreported
        s.start_engine(last)
        s.executions_proof()
        s.write_stream(None, warm_end, date(2025, 1, 30))
        s.at(last, 8, 20)
        self.assertEqual(s.adapter(lambda: s.committed(warm_end) and s.outbox_empty()), 0, s.log_tail())
        s.at(morning, 5, 30)
        s.executions_proof()
        s.at(morning, 6, 5)  # a reading after the open would not stand for the close; the report's hour decides nothing
        s.write_stream(warm_end, scenario_harness.close_id(last), last)
        reported = []

        def until():
            """Once every buy is sent, the report on the first."""
            orders = self.all_released() if s.gateway.placed and not reported else []
            if orders and len(s.gateway.placed) == len(orders):
                reported.append(orders[0])
                report(orders[0])
            return self.retirement_sent()
        recorded = reports.OrderReportJournal._record

        def at_version(mapper, event_type, version, payload):
            """The record the mapper makes, at the version given for its type: in D7-F units it writes its own."""
            record = recorded(mapper, event_type, version, payload)
            name = {FILL: "FILL_VERSION", LIFECYCLE: "LIFECYCLE_VERSION"}.get(event_type)
            return record._replace(schema_version=versions.get(name, record.schema_version))
        with mock.patch.object(reports.OrderReportJournal, "_record", at_version):
            status = s.adapter(until)
        self.assertTrue(reported, s.log_tail())
        return reported[0], self.assert_refused(status, reported[0])

    @each_record
    def test_no_restart_retires_a_rebalances_order_after_a_refused_fill_or_status_report(self, report, versions):
        """A restart the same day and one after the order's session each stop at the same refused record, with the
        order's retirement written behind it as well."""
        order, refused_id = self.refused(report, **versions)
        morning = self.s.clock.today()
        for day, hour in ((morning, 11), (morning + timedelta(days=1), 6)):
            self.s.at(day, hour)
            self.assert_stopped(self.s.adapter(self.retirement_sent), refused_id)
            self.assertEqual(self.queued_retirements(), [])
        self.queue_retirement(order, refused_id)
        self.assert_stopped(self.s.adapter(self.retirement_sent), refused_id)
        self.assertEqual(self.queued_retirements(), [relay.RETIRED_ID + order["client_order_id"]])

    @each_record
    def test_an_ira_engine_resumed_after_a_crash_repeats_the_refusal(self, report, versions):
        """The engine crashes and resumes the same run in a new log: the refusal stands, and the adapter stops again."""
        _, refused_id = self.refused(report, **versions)
        s = self.s
        crashed = s.engine_log
        s.engine_ends(crashed=True)
        s.start_again("run-resumed", "-resume", str(crashed))
        self.assert_stopped(s.adapter(self.retirement_sent), refused_id)
        self.assert_the_engine_refuses_again()

    @each_record
    def test_no_owner_command_retires_a_rebalances_order_after_the_refusal(self, report, versions):
        """relay.py retire and resolve --never-sent refuse the order; settling the ended run counts every buy as sent."""
        order, refused_id = self.refused(report, **versions)
        self.assert_owner_commands_refuse(order, refused_id)
        sent = tuple(sorted(o["client_order_id"] for o in self.all_released()))
        self.assertEqual(self.settled_ended_run(), ((), (), sent))


if __name__ == "__main__":
    unittest.main()
