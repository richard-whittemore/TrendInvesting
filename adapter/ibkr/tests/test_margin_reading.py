"""The intraday margin reading: when one is read, what it states and when none is sent.

ADR 0026, point 6, note of 2026-12-15: every five minutes while the NYSE is
open the adapter reads Excess Liquidity and net liquidation for the margin
account's alarm. A reading is never made up, never repeated, never ahead of
a full broker snapshot still to be sent, and one that fails leaves nothing.
Synthetic figures only; nothing here reaches IBKR.
"""
import json
import sys
import tempfile
import unittest
from contextlib import closing
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path
from unittest import mock

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

import connection
import margin_reading
from engine_double import LoggedEngine, run_approval
from engine_client import EngineRejected
from fake_tws import ACCOUNT, FakeTWS, contract
from test_connection import Clock, config
from test_delivery import RUN, SPY_CON_ID, session_envelopes, write_stream
from test_scenarios import ScenarioTest
from test_loop import COMMISSION_WAIT, SUMMARY, Ids, Unanswered, released_order
from loop import UNCHECKED, AdapterLoop
from margin_reading import MARGIN_READING_TYPE, reads_margin, tick_at
from orders import NEW_YORK
import relay
from connection import NotConnected
from relay import EngineUnavailable
from snapshot import (BROKER_SNAPSHOT_TYPE, EXCESS, NET, OPEN_ORDERS, POSITIONS, RECONCILIATION_TYPE,
                      AccountReading, broker_snapshot_record, read_account)
from account import EXCESS_LIQUIDITY, NET_LIQUIDATION, Money, SnapshotIncomplete

VERSION = "boost/1.36.0+test"
# ibapi's marker for a figure IBKR left unset (sys.float_info.max), as its text gives it.
UNSET = "1.7976931348623157E308"
WEDNESDAY = date(2026, 12, 16)
HALF_DAY = date(2026, 12, 24)
CONFIGURATION = {
    "strategy_id": "boost", "account_id": ACCOUNT, "execution": {"max_snapshot_age_minutes": 30},
    "limits": {"excess_liquidity_warning": 0.4, "excess_liquidity_urgent": 0.2, "excess_liquidity_stale_minutes": 30}}


def ny(day, hour, minute=0, second=0):
    return datetime(day.year, day.month, day.day, hour, minute, second, tzinfo=NEW_YORK).astimezone(timezone.utc)


def stamp(at):
    return at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


class ScheduleTests(unittest.TestCase):
    def ticks(self, day):
        at, end, found = ny(day, 0), ny(day, 23, 59), []
        while at < end:
            tick = tick_at(at)
            if tick is not None and tick not in found:
                found.append(tick)
            at += timedelta(seconds=30)
        return found

    def test_78_ticks_on_a_full_day_and_42_on_a_half_day(self):
        full, half = self.ticks(WEDNESDAY), self.ticks(HALF_DAY)
        self.assertEqual((len(full), full[0], full[-1]), (78, ny(WEDNESDAY, 9, 30), ny(WEDNESDAY, 15, 55)))
        self.assertEqual((len(half), half[0], half[-1]), (42, ny(HALF_DAY, 9, 30), ny(HALF_DAY, 12, 55)))

    def test_no_tick_at_the_close_a_weekend_or_a_holiday(self):
        for at in (ny(WEDNESDAY, 9, 29, 59), ny(WEDNESDAY, 16), ny(HALF_DAY, 13), ny(date(2026, 12, 19), 11),
                   ny(date(2026, 12, 25), 11)):
            self.assertIsNone(tick_at(at), at)

    def test_a_tick_over_a_minute_old_is_missed(self):
        self.assertEqual(tick_at(ny(WEDNESDAY, 10, 5, 59)), ny(WEDNESDAY, 10, 5))
        self.assertIsNone(tick_at(ny(WEDNESDAY, 10, 6)))

    def test_a_year_the_calendar_does_not_know_has_no_tick(self):
        self.assertIsNone(tick_at(datetime(2199, 1, 2, 15, tzinfo=timezone.utc)))

    def test_only_boosts_engine_from_rules_1_36_0_reads_margin(self):
        for version in (VERSION, "boost/1.36.1+x", "boost/1.40.0+x", "boost/2.0.0+x"):
            self.assertTrue(reads_margin(version), version)
        for version in ("boost/1.35.0+x", "boost/1.9.0+x", "momentum/1.36.0+x", "boost", "boost/dev+x", "boost/1.36+x",
                        "boost/1.36.0", "", None):
            self.assertFalse(reads_margin(version), version)


class ReadingTests(unittest.TestCase):
    def setUp(self):
        held = tempfile.TemporaryDirectory()
        self.addCleanup(held.cleanup)
        root = Path(held.name)
        self.pending, self.engine_log = str(root / "pending.json"), str(root / (RUN + ".log"))
        self.streams = root / "streams"
        (self.streams / RUN).mkdir(parents=True)
        self.wall = ny(WEDNESDAY, 9, 31, 30)
        self.new_id = Ids()
        self.start_engine()
        self.fake = FakeTWS()
        self.fake.summary = list(SUMMARY)

    def start_engine(self, version=VERSION, configuration=CONFIGURATION, approval=None):
        Path(self.engine_log).unlink(missing_ok=True)
        self.engine = LoggedEngine(self.engine_log, strategy_version=version, configuration=configuration,
                                   approval=approval)

    def loop(self, engine=None, streams=None):
        clock = self.clock = Clock()

        def sleep(seconds):
            clock.now += seconds
        loop = AdapterLoop(config(mode="paper", paper_sending_enabled=True, commission_wait=COMMISSION_WAIT), self.fake,
                           engine or self.engine, self.pending, self.engine_log, now=lambda: self.wall, sleep=sleep,
                           monotonic=clock, poll=0, new_id=self.new_id, streams=streams, engine_config=UNCHECKED)
        self.fake.server_clock = lambda: self.wall
        self.addCleanup(loop.close)
        return loop

    def snapshot(self, loop, read_at=None, unread=(), mark=400.5):
        """Record a full broker snapshot read at read_at, as the delivery does."""
        reading = AccountReading(
            account_id=ACCOUNT, positions={} if POSITIONS in unread else {"SPY": 147},
            balances={NET_LIQUIDATION: Money(Decimal(1000), "USD"), EXCESS_LIQUIDITY: Money(Decimal(700), "USD")},
            open_orders=[], unread=frozenset(unread), as_of=read_at or self.wall)
        record = broker_snapshot_record(reading, False, marks={"SPY": mark} if mark else {}, why="synthetic")
        loop.submit(record.event_type, record.schema_version, record.payload, record.payload["as_of"])

    def started(self, **kw):
        """A started loop whose run holds a readable full snapshot, between two ticks."""
        loop = self.loop(**kw)
        loop.start()
        self.snapshot(loop, read_at=ny(WEDNESDAY, 9, 0))
        loop.step()
        return loop

    def at(self, loop, hour, minute, second=0, steps=2):
        self.move(ny(WEDNESDAY, hour, minute, second))
        for _ in range(steps):
            loop.step()

    def move(self, to):
        """Both of the adapter's clocks go on to to."""
        self.clock.now += max(0, (to - self.wall).total_seconds())
        self.wall = to

    def sent(self):
        return self.engine.inputs(MARGIN_READING_TYPE)

    def asked(self):
        return len(self.fake.called("req_account_updates"))

    # -- what is sent ------------------------------------------------------
    def test_a_tick_sends_one_reading_with_all_five_fields(self):
        loop = self.started()
        before = len(self.fake.called("req_positions"))
        self.at(loop, 9, 35, 2)
        envelope, = self.sent()
        self.assertEqual(envelope["payload"], {
            "account_id": ACCOUNT, "as_of": "2026-12-16T14:35:02Z", "currency": "USD",
            "net_liquidation": 100000.0, "excess_liquidity": 100000.0})
        self.assertEqual((envelope["schema_version"], envelope["event_time"], envelope["source"]),
                         (1, "2026-12-16T14:35:02Z", "ibkr"))
        self.assertEqual(len(self.fake.called("req_positions")), before, "no positions are asked for")
        self.at(loop, 9, 35, 40)
        self.assertEqual(len(self.sent()), 1, "one reading a tick")
        self.at(loop, 9, 40)
        self.assertEqual(len(self.sent()), 2)

    def test_the_record_is_the_one_the_engine_decodes(self):
        loop = self.started()
        self.at(loop, 9, 35)
        fixture = json.loads((tests_dir / "testdata" / "margin_reading.json").read_text())
        self.assertEqual(self.sent()[0]["payload"], fixture)

    def test_non_positive_net_and_finite_ratios_are_sent_as_read(self):
        loop = self.started()
        for n, net in enumerate(("0", "-12.50", "-1E-307", "1E-305", "1000")):
            with self.subTest(net=net):
                self.fake.summary = [(ACCOUNT, "NetLiquidation", net, "USD"), (ACCOUNT, "ExcessLiquidity", "-100", "USD")]
                self.at(loop, 9, 35 + 5 * n)
                payload = self.sent()[n]["payload"]
                self.assertEqual((payload["net_liquidation"], payload["excess_liquidity"]), (float(net), -100.0))

    # -- what is not -------------------------------------------------------
    def test_either_sign_at_the_unset_threshold_blocks_a_margin_reading(self):
        loop = self.started()
        for n, (net, excess) in enumerate((("1.7E308", "100"), ("-1.7E308", "100"),
                                           ("200", "1.7E308"), ("200", "-1.7E308"),
                                           ("200", "1.699999999999999999999999999999E308"),
                                           ("200", "1.699999999999999999E308"), ("-1.699999999999999999E308", "100"),
                                           ("1E-400", "100"), ("200", "-1E-400"), ("1.4E-323", "2.6E-324"))):
            with self.subTest(net=net, excess=excess):
                self.fake.summary = [(ACCOUNT, "NetLiquidation", net, "USD"), (ACCOUNT, "ExcessLiquidity", excess, "USD")]
                asked = self.asked()
                self.at(loop, 10, 5 * n)
                self.assertEqual(self.asked(), asked + 2)
                self.assertEqual(self.sent(), [])

    def test_a_non_finite_margin_ratio_misses_only_that_tick(self):
        loop = self.started()
        for n, (net, excess, why) in enumerate((("1E-307", "-100", "ExcessLiquidity its ratio"),
                                                 ("1E-307", "100", "ExcessLiquidity its ratio"),
                                                 # values.is_unset_figure refuses a non-zero figure below a
                                                 # normal float as it is read, before the margin check sees it.
                                                 ("1E-400", "1", "IBKR did not give both values in full"))):
            with self.subTest(net=net, excess=excess):
                self.fake.summary = [(ACCOUNT, "NetLiquidation", net, "USD"), (ACCOUNT, "ExcessLiquidity", excess, "USD")]
                with self.assertLogs("ibkr", level="WARNING") as log:
                    self.at(loop, 9, 35 + 5 * n)
                self.assertIn(why, " ".join(log.output))
                self.assertEqual(self.sent(), [])
                self.assertTrue(loop.ready())
        self.fake.summary = list(SUMMARY)
        self.at(loop, 9, 50)
        self.assertEqual(len(self.sent()), 1)

    def test_underflow_skips_the_tick_but_genuine_zero_excess_is_sent(self):
        loop = self.started()
        net = (ACCOUNT, "NetLiquidation", "100000", "USD")
        for n, excess in enumerate(("1E-320", "-1E-320", "1E-400", "-1E-400")):
            with self.subTest(excess=excess):
                self.fake.summary = [net, (ACCOUNT, "ExcessLiquidity", excess, "USD")]
                before = len(self.sent())
                self.at(loop, 9, 35 + 5 * n)
                self.assertEqual(len(self.sent()), before)
                self.assertTrue(loop.ready())
        self.fake.summary = [net, (ACCOUNT, "ExcessLiquidity", "0.00", "USD")]
        before = len(self.sent())
        self.at(loop, 9, 55)
        self.assertEqual(len(self.sent()), before + 1)
        self.assertEqual(self.sent()[-1]["payload"]["excess_liquidity"], 0)

    def test_a_missing_foreign_or_unparseable_value_sends_nothing_and_waits_for_the_next_tick(self):
        loop = self.started()
        net, excess = (ACCOUNT, "NetLiquidation", "100000.00", "USD"), (ACCOUNT, "ExcessLiquidity", "63000.00", "USD")
        for n, rows in enumerate((
                [net], [excess], [], [net, excess[:3] + ("EUR",)], [net[:3] + ("CAD",), excess],
                [net, excess[:2] + ("n/a", "USD")], [net, excess[:2] + ("", "USD")], [net, excess[:2] + ("NaN", "USD")],
                [net, excess, excess[:2] + ("62000.00", "USD")], [net, excess[:2] + ("1e999", "USD")],
                [net[:2] + ("1E1000000", "USD"), excess],
                [net, excess[:2] + (UNSET, "USD")], [net[:2] + (UNSET, "USD"), excess], [net, excess[:2] + ("-" + UNSET, "USD")],
                [net[:2] + (UNSET, "USD"), excess[:2] + (UNSET, "USD")])):
            with self.subTest(rows=rows):
                self.fake.summary, asked = rows, self.asked()
                self.at(loop, 10 + n // 12, 5 * (n % 12))
                self.assertEqual(self.asked(), asked + 2, "asked for once (and unsubscribed), not again before the next tick")
                self.assertEqual(self.sent(), [])
                self.assertTrue(loop.ready())
        self.fake.summary = [net, excess]
        self.at(loop, 12, 0)
        self.assertEqual(len(self.sent()), 1)

    def test_a_failed_read_is_no_incomplete_account_read_and_no_reconciliation(self):
        loop = self.started()
        reconciled = len(self.fake.called("req_all_open_orders"))
        with mock.patch("margin_reading._server_time", side_effect=SnapshotIncomplete(["server-time"])):
            self.at(loop, 9, 35)
        self.fake.summary_error = 2105
        self.at(loop, 9, 40)
        self.fake.summary_error, self.fake.end_summary = None, False
        self.at(loop, 9, 45)
        self.assertEqual(self.sent(), [])
        self.assertTrue(loop.ready())
        self.assertFalse(Path(self.pending + ".incomplete-read").exists())
        self.assertEqual(len(self.fake.called("req_all_open_orders")), reconciled)

    def test_an_unended_download_is_waited_for_by_no_reading(self):
        """The next full read settles the link (ADR 0025 point 5); a margin reading neither waits for it nor drops it."""
        loop = self.started()
        self.fake.end_summary = False
        self.at(loop, 9, 35)
        self.fake.end_summary = True
        asked = self.asked()
        self.at(loop, 9, 40)
        self.assertEqual((self.asked(), loop.ready(), len(self.fake.called("connect"))), (asked, True, 1))
        self.move(ny(WEDNESDAY, 9, 44, 59))
        self.fake.callbacks.account_download_end(ACCOUNT)
        loop.step()
        self.assertFalse(loop.conn.account_values_unended())
        deadline = self.clock() + connection.ACCOUNT_VALUES_QUIET
        # Judge successive ticks on either side of the late end's quiet deadline
        # (ADR 0025 point 5). A missed tick is never tried again (ADR 0026 point 6).
        self.wall = ny(WEDNESDAY, 9, 45)
        self.clock.now = deadline - 0.001
        loop.step()
        self.assertEqual(self.asked(), asked)
        self.assertEqual(self.sent(), [], "its late end was just taken: the link is not quiet yet")
        # Minutes pass on the wall but not on the monotonic clock: the quiet is
        # measured on the monotonic clock alone, so this tick is refused too.
        self.wall = ny(WEDNESDAY, 9, 50)
        loop.step()
        self.assertEqual((self.asked(), self.sent()), (asked, []), "the wall clock never ends the quiet")
        self.wall = ny(WEDNESDAY, 9, 55)
        self.clock.now = deadline + 0.001
        loop.step()
        self.assertEqual(self.fake.called("req_account_updates")[asked:],
                         [("req_account_updates", True, ACCOUNT), ("req_account_updates", False, ACCOUNT)])
        self.assertEqual(len(self.sent()), 1)

    def test_a_download_ibkr_never_ends_stops_readings_until_the_link_is_made_again(self):
        """Its late rows and end carry no request ID, so a reading behind it could take its old figures as new (ADR
        0025 point 5): none is asked for, the log says so, and the next full account read makes the link again."""
        loop = self.started()
        self.fake.end_summary = False
        self.at(loop, 9, 35)
        self.fake.end_summary = True
        asked = self.asked()
        for n in range(1, 49):
            self.move(ny(WEDNESDAY, 9, 35) + timedelta(minutes=5 * n))
            with self.assertLogs("ibkr", "WARNING") as said:
                loop.step()
            self.assertIn("no reading until", said.output[-1])
            self.assertIn("never ended", said.output[-1])
            self.assertNotIn("the next tick", said.output[-1])
        self.assertEqual((self.sent(), self.asked(), len(self.fake.called("connect")), loop.ready()),
                         ([], asked, 1, True))
        read_account(loop.conn)  # the next full account read: it waits for the end, then drops the link
        self.move(ny(WEDNESDAY, 13, 37))
        for _ in range(5):
            loop.step()
        self.assertEqual((len(self.fake.called("connect")), loop.ready()), (2, True))
        self.at(loop, 13, 40)
        self.assertEqual(len(self.sent()), 1)

    def test_late_rows_of_an_unended_download_are_never_sent_as_a_new_reading(self):
        loop = self.started()
        self.fake.end_summary = False
        self.at(loop, 9, 35)
        self.fake.end_summary = True

        def late():
            for tag in ("NetLiquidation", "ExcessLiquidity"):
                self.fake.callbacks.account_value(tag, "77777.00", "USD", ACCOUNT)
            self.fake.callbacks.account_download_end(ACCOUNT)
        self.fake.in_flight.append(late)  # lands behind the next subscription, as a Gateway's backlog would
        self.at(loop, 9, 40)
        self.assertEqual(self.sent(), [])

    def test_the_missed_line_says_what_ends_a_reason_that_lasts(self):
        loop = self.loop()
        loop.start()
        for minute, act, ends in (
                (35, lambda: None, "no reading until the run's first full account snapshot"),
                (40, lambda: self.snapshot(loop, read_at=ny(WEDNESDAY, 9, 36), unread=[POSITIONS]),
                 "no reading until a full snapshot that can be read"),
                (45, lambda: self.snapshot(loop, read_at=ny(WEDNESDAY, 9, 41), mark=None),
                 "no reading until that snapshot is stale or a later one has the mark"),
                (50, lambda: (self.snapshot(loop, read_at=ny(WEDNESDAY, 9, 46)), setattr(self.fake, "summary", [])),
                 "the next tick tries again")):
            act()
            self.move(ny(WEDNESDAY, 9, minute))
            with self.assertLogs("ibkr", "WARNING") as said:
                loop.step()
            line = next(o for o in said.output if "margin reading" in o)
            self.assertTrue(line.endswith(ends), line)
            self.assertEqual(line.count("the next tick"), int(minute == 50), line)

    def test_link_lost_during_the_read_sends_nothing(self):
        loop = self.started()
        self.fake.drop_during_summary = True
        self.at(loop, 9, 35, steps=1)
        self.fake.drop_during_summary = False
        self.assertEqual(self.sent(), [])
        self.at(loop, 9, 37, steps=3)
        self.assertTrue(loop.ready())
        self.at(loop, 9, 40)
        self.assertEqual(len(self.sent()), 1)

    def test_link_drop_skips_ticks_and_never_makes_them_up(self):
        loop = self.started()
        self.move(ny(WEDNESDAY, 9, 49, 59))
        self.fake.hold_connectivity()
        self.at(loop, 9, 50)
        self.assertFalse(loop.ready())
        self.assertEqual(self.sent(), [])
        self.move(ny(WEDNESDAY, 9, 50, 20))
        self.fake.restore_connectivity()
        for _ in range(5):
            loop.step()
        self.assertTrue(loop.ready())
        self.assertEqual(self.sent(), [])
        self.at(loop, 9, 55)
        self.assertEqual([e["payload"]["as_of"] for e in self.sent()], ["2026-12-16T14:55:00Z"])

    def test_older_engine_an_ira_and_another_account_get_no_reading(self):
        no_cushion = dict(CONFIGURATION, limits={"max_exposure": 1})
        for version, configuration in (("boost/1.35.0+test", CONFIGURATION), ("momentum/1.36.0+test", CONFIGURATION),
                                       (VERSION, no_cushion), (VERSION, dict(CONFIGURATION, account_id="DU0000009"))):
            with self.subTest(version=version, configuration=configuration):
                self.wall = ny(WEDNESDAY, 9, 31, 30)
                self.start_engine(version, configuration)
                loop = self.started()
                asked = self.asked()
                self.at(loop, 9, 35)
                self.assertEqual((self.sent(), self.asked()), ([], asked))
                loop.close()

    def test_a_run_that_reads_no_margin_logs_no_missed_reading_whatever_else_holds_it(self):
        no_cushion = dict(CONFIGURATION, limits={"max_exposure": 1})
        for version, configuration in (("boost/1.35.0+test", CONFIGURATION), ("momentum/1.36.0+test", no_cushion),
                                       (VERSION, no_cushion)):
            with self.subTest(version=version, configuration=configuration):
                self.wall = ny(WEDNESDAY, 9, 31, 30)
                self.start_engine(version, configuration)
                with closing(self.started()) as loop, self.assertLogs("ibkr", "INFO") as said:
                    with mock.patch.object(loop, "_margin_held", return_value="the link is not up and reconciled"):
                        self.at(loop, 9, 35)
                    self.snapshot(loop)
                    with mock.patch.object(loop, "_drain"):
                        self.at(loop, 9, 40)
                self.assertEqual([o for o in said.output if "missed" in o], [])
                self.assertEqual(sum("are not sent in this run" in o for o in said.output), 1)

    def test_the_run_log_is_read_at_most_once_a_tick_for_the_margin_reading(self):
        loop = self.started()
        with mock.patch("margin_reading.read_engine_log", wraps=margin_reading.read_engine_log) as read, \
                mock.patch.object(loop, "_margin_held", return_value="the link is not up and reconciled"):
            self.at(loop, 9, 35, steps=20)
            self.assertEqual(read.call_count, 1)
            self.at(loop, 9, 37, steps=20)
            self.assertEqual(read.call_count, 1, "none between ticks")

    def test_no_reading_before_the_runs_first_broker_snapshot(self):
        loop = self.loop()
        loop.start()
        asked = self.asked()
        self.at(loop, 9, 35)
        self.assertEqual((self.sent(), self.asked()), ([], asked))
        self.snapshot(loop)
        self.at(loop, 9, 40)
        self.assertEqual(len(self.sent()), 1)

    def test_no_reading_while_the_latest_full_snapshot_would_spend_the_sale_as_unreadable(self):
        loop = self.started()
        for n, unread in enumerate(([POSITIONS], [OPEN_ORDERS], [NET])):
            self.snapshot(loop, read_at=ny(WEDNESDAY, 9, 1 + n), unread=unread)
            self.at(loop, 9, 35 + 5 * n)
            self.assertEqual(self.sent(), [], unread)
        self.snapshot(loop, read_at=ny(WEDNESDAY, 9, 5), unread=[EXCESS])
        self.at(loop, 9, 50)
        self.assertEqual(len(self.sent()), 1, "Excess Liquidity alone unread sizes no sale")

    def test_a_fresh_snapshot_with_no_mark_holds_the_reading_back_and_a_stale_one_does_not(self):
        loop = self.started()
        self.snapshot(loop, read_at=ny(WEDNESDAY, 9, 20), mark=None)
        self.at(loop, 9, 50)
        self.assertEqual(self.sent(), [], "30 minutes old: fresh, so the sale would be withheld as unreadable")
        self.at(loop, 9, 55)
        self.assertEqual(len(self.sent()), 1, "stale: the sale waits with its attempt unspent")

    def test_a_snapshot_stale_by_this_clock_but_fresh_at_the_readings_own_time_holds_it_back(self):
        """The engine judges staleness at the reading's as_of, IBKR's time in whole seconds (internal/orderplan
        StaleDetail), and calls only a snapshot older than the maximum age stale."""
        for name, read_at, behind in (
                ("exactly the maximum age at the tick's second", ny(WEDNESDAY, 9, 5), timedelta()),
                ("IBKR's clock behind", ny(WEDNESDAY, 9, 5, 10), timedelta(seconds=40))):
            with self.subTest(name):
                self.wall = ny(WEDNESDAY, 9, 31, 30)
                self.start_engine()
                with closing(self.started()) as loop:
                    self.snapshot(loop, read_at=read_at, mark=None)
                    loop.step()
                    self.fake.server_clock = lambda behind=behind: self.wall - behind
                    self.move(ny(WEDNESDAY, 9, 35) + behind + timedelta(milliseconds=300))
                    asked = self.asked()
                    with self.assertLogs("ibkr", "WARNING") as said:
                        loop.step()
                    self.assertGreater(self.asked(), asked, "stale by the adapter's clock, so it was read")
                    self.assertEqual(self.sent(), [], "fresh at its own time: the sale would be withheld as unreadable")
                    self.assertIn("a holding with no mark", said.output[-1])
                    self.at(loop, 9, 40, behind.seconds)
                    self.assertEqual(len(self.sent()), 1, "stale by both")

    def test_a_snapshot_the_adapter_cannot_judge_holds_the_reading_back_and_never_stops_the_loop(self):
        """A reading is absent, never a stop (ADR 0026): a position that does not say whether it has a mark is found
        before the read, in a snapshot stale by this clock and fresh at the reading's own time."""
        loop = self.started()
        self.snapshot(loop, read_at=ny(WEDNESDAY, 9, 4, 50), mark=None)
        loop.step()
        real = margin_reading.read_engine_log

        built = []

        def unsaid(path, verify_chain=False):
            found = real(path, verify_chain=verify_chain)
            for record in found.inputs:
                if record.event_type == margin_reading.BROKER_SNAPSHOT_TYPE:
                    for position in record.payload["positions"]:
                        del position["mark_set"]
                        built.append(position)
            return found
        self.fake.server_clock = lambda: self.wall - timedelta(seconds=40)
        asked = self.asked()
        with mock.patch("margin_reading.read_engine_log", unsaid), self.assertLogs("ibkr", "WARNING") as said:
            self.at(loop, 9, 35)
        self.assertEqual((self.sent(), self.asked()), ([], asked))
        self.assertTrue(built, "the stand-in really built the malformed snapshot")
        self.assertIn("the engine's log could not be judged", said.output[-1])

    # -- times -------------------------------------------------------------
    def test_a_future_dated_reading_is_never_sent(self):
        loop = self.started()
        self.fake.server_clock = lambda: self.wall + timedelta(seconds=1)
        self.at(loop, 9, 35)
        self.assertEqual(self.sent(), [])
        self.fake.server_clock = lambda: self.wall
        self.at(loop, 9, 40)
        self.assertEqual(len(self.sent()), 1)

    def test_a_reading_stamped_at_or_after_the_close_is_never_sent(self):
        loop = self.started()
        self.move(ny(WEDNESDAY, 15, 55))

        def closed(conn, timeout):
            self.wall = ny(WEDNESDAY, 16)
            return int(self.wall.timestamp())
        with mock.patch("margin_reading._server_time", closed):
            loop.step()
        self.assertEqual((self.wall, self.sent()), (ny(WEDNESDAY, 16), []))

    def test_two_readings_never_share_a_second_across_a_restart(self):
        loop = self.started()
        self.at(loop, 9, 35)
        loop.close()
        again, asked = self.restarted(self.wall)
        with self.assertLogs("ibkr", "INFO") as said:
            again.step()
        self.assertEqual(self.asked(), asked, "caught before the read")
        self.assertIn("ibkr margin reading of 14:35 UTC is already in the engine's log; not read again", said.output[-1])
        self.assertEqual(len(self.sent()), 1, "the tick's second is already in the run's log")

    # -- a restart inside the grace minute -------------------------------------
    def restarted(self, at):
        """A new loop started at at, its start's quiet period over, and the account requests made so far."""
        self.move(at)
        again = self.loop()
        again.start()
        asked = self.asked()
        deadline = self.clock() + connection.ACCOUNT_VALUES_QUIET
        self.clock.now = deadline - 0.001
        self.assertFalse(again.conn.account_values_level())
        self.clock.now = deadline + 0.001
        self.assertTrue(again.conn.account_values_level())
        return again, asked

    def test_a_restart_inside_the_grace_minute_sends_no_second_reading_of_its_tick(self):
        loop = self.started()
        self.at(loop, 9, 35)
        self.assertEqual(len(self.sent()), 1)
        loop.close()
        again, asked = self.restarted(ny(WEDNESDAY, 9, 35, 20))
        with self.assertLogs("ibkr", "INFO") as said:
            again.step()
            again.step()
        self.assertEqual((len(self.sent()), self.asked()), (1, asked))
        self.assertEqual([o for o in said.output if "missed" in o], [])
        self.assertIn("ibkr margin reading of 14:35 UTC is already in the engine's log; not read again",
                      "\n".join(said.output))
        self.at(again, 9, 40)
        self.assertEqual(len(self.sent()), 2, "the next tick is read as usual")

    def test_a_reading_dropped_unsent_at_a_restart_leaves_its_tick_to_be_read_once(self):
        loop = self.started()
        with mock.patch.object(loop, "_drain"):
            self.at(loop, 9, 35, steps=1)
        loop.close()
        again, _ = self.restarted(ny(WEDNESDAY, 9, 35, 30))
        again.step()
        again.step()
        self.assertEqual(len(self.sent()), 1)

    def test_a_restart_after_a_failed_read_reads_the_tick_once(self):
        loop = self.started()
        with mock.patch.object(loop.margin, "_read", return_value=(None, "synthetic failure")):
            self.at(loop, 9, 35, steps=1)
        self.assertEqual(self.sent(), [])
        loop.close()
        again, _ = self.restarted(ny(WEDNESDAY, 9, 35, 30))
        again.step()
        again.step()
        self.assertEqual(len(self.sent()), 1)

    def test_a_committed_reading_with_an_input_pending_is_already_in_the_log(self):
        """The reading is committed and releases an order whose settlement IBKR's link cuts off (a recoverable hold,
        loop._hold): the reading stays awaiting its reply through a restart and the next tick's margin step."""
        decide = self.engine.decide

        def releasing(envelope):
            if envelope["type"] == MARGIN_READING_TYPE:
                self.engine.decisions[envelope["id"]] = [released_order()]
            return decide(envelope)
        cut = NotConnected("synthetic: the link went while IBKR's orders were read")
        with mock.patch.object(self.engine, "decide", releasing), \
                mock.patch.object(AdapterLoop, "_order_due_read", side_effect=cut) as read:
            loop = self.started()
            self.at(loop, 9, 35)
            self.assertEqual(len(self.sent()), 1, "committed")
            self.assertTrue(read.called, "its released order's settlement was cut off")
            self.assertEqual(loop.pending.load()["type"], MARGIN_READING_TYPE, "settlement held, the input awaits")
            loop.close()
            again, asked = self.restarted(ny(WEDNESDAY, 9, 35, 20))
            self.assertEqual(again.pending.load()["type"], MARGIN_READING_TYPE, "replayed at the start, still held")
            with self.assertLogs("ibkr", "INFO") as said:
                again.step()
        self.assertEqual(again.pending.load()["type"], MARGIN_READING_TYPE, "still awaiting its reply")
        self.assertEqual((len(self.sent()), self.asked()), (1, asked))
        self.assertEqual([o for o in said.output if "missed" in o], [])
        self.assertIn("is already in the engine's log; not read again", "\n".join(said.output))

    def test_a_committed_reading_later_than_the_tick_reads_nothing_and_warns(self):
        loop = self.started()
        self.at(loop, 9, 40, 10)
        self.assertEqual(len(self.sent()), 1)
        loop.close()
        self.wall = ny(WEDNESDAY, 9, 35, 10)  # the wall clock stepped back
        again, asked = self.restarted(self.wall)
        with self.assertLogs("ibkr", "WARNING") as said:
            again.step()
        self.assertEqual((len(self.sent()), self.asked()), (1, asked))
        self.assertIn("later than this tick", said.output[-1])
        self.assertNotIn("already in the engine's log", said.output[-1])

    def test_a_snapshot_read_inside_the_tick_does_not_count_as_its_reading(self):
        loop = self.started()
        self.snapshot(loop, read_at=ny(WEDNESDAY, 9, 35))
        self.at(loop, 9, 35, 5)
        self.assertEqual(len(self.sent()), 1)

    def test_a_chain_broken_after_start_costs_the_reading_unread(self):
        loop = self.started()
        path = Path(self.engine_log)
        data = path.read_text(encoding="utf-8")
        hashes = [json.loads(line)["record"]["record_hash"] for line in data.splitlines() if '"record"' in line[:10]]
        path.write_text(data.replace(hashes[1], "sha256:" + "a" * 64), encoding="utf-8")
        found = relay._committed_groups(self.engine_log)
        self.assertTrue(found.chain_break is not None and found.chain_break <= len(found.record_hashes))
        self.assertTrue(relay.read_engine_log(self.engine_log).inputs, "the log is whole as JSON")
        asked = self.asked()
        with self.assertLogs("ibkr", "WARNING") as said:
            self.at(loop, 9, 35, steps=1)
        self.assertEqual((self.sent(), self.asked()), ([], asked))
        self.assertIn("the engine's log could not be judged", said.output[-1])

    def test_a_committed_record_stating_a_name_twice_in_an_intact_chain_costs_the_reading_unread(self):
        """The chain hashes what the line parses to, so a repeated name with the same value keeps it intact; the
        record is still ambiguous, and the margin step's checked read refuses it."""
        for name, old, new in (("an envelope field", '"source":"ibkr",', '"source":"ibkr","source":"ibkr",'),
                               ("a commit field", '{"commit":{"sequence":2,', '{"commit":{"sequence":2,"sequence":2,')):
            with self.subTest(name):
                self.wall = ny(WEDNESDAY, 9, 31, 30)
                self.start_engine()
                with closing(self.started()) as loop:
                    path = Path(self.engine_log)
                    lines = path.read_text(encoding="utf-8").splitlines(keepends=True)
                    at, = (i for i, line in enumerate(lines) if old in line)
                    lines[at] = lines[at].replace(old, new, 1)
                    path.write_text("".join(lines), encoding="utf-8")
                    self.assertIsNone(relay._committed_groups(self.engine_log).chain_break, "the chain is intact")
                    asked = self.asked()
                    with self.assertLogs("ibkr", "WARNING") as said:
                        self.at(loop, 9, 35, steps=1)
                    self.assertEqual((self.sent(), self.asked()), ([], asked))
                    self.assertIn("the engine's log could not be judged", said.output[-1])

    def test_a_header_stating_a_name_twice_costs_the_reading_unread(self):
        loop = self.started()
        path = Path(self.engine_log)
        head, rest = path.read_text(encoding="utf-8").split("\n", 1)
        path.write_text("{" + json.dumps("strategy_version") + ":" + json.dumps(VERSION) + "," + head[1:] + "\n" + rest,
                        encoding="utf-8")
        asked = self.asked()
        with self.assertLogs("ibkr", "WARNING") as said:
            self.at(loop, 9, 35, steps=1)
        self.assertEqual((self.sent(), self.asked()), ([], asked))
        self.assertIn("the engine's log could not be judged", said.output[-1])

    def test_ibkrs_time_outside_the_tick_is_never_sent(self):
        loop = self.started()
        self.fake.server_clock = lambda: self.wall - timedelta(seconds=1)
        self.move(ny(WEDNESDAY, 9, 35) + timedelta(milliseconds=500))
        with self.assertLogs("ibkr", "WARNING") as said:
            loop.step()
        self.assertEqual(self.sent(), [])
        self.assertIn("IBKR's time 14:34:59 is outside the tick it was read for", said.output[-1])
        self.fake.server_clock = lambda: self.wall
        self.move(ny(WEDNESDAY, 9, 40, 10))

        def slow(conn, timeout):
            self.wall = ny(WEDNESDAY, 9, 45)
            return int(self.wall.timestamp())
        with mock.patch("margin_reading._server_time", slow), self.assertLogs("ibkr", "WARNING") as said:
            loop.step()
        self.assertEqual(self.sent(), [])
        self.assertIn("IBKR's time 14:45:00 is outside the tick it was read for", said.output[-1])

    def test_ibkrs_time_outside_the_calendar_is_missed_never_a_stop(self):
        """A zero time from IBKR falls in no year the calendar knows: the tick check refuses it before the session
        check could raise."""
        loop = self.started()
        self.move(ny(WEDNESDAY, 9, 35))
        with mock.patch("margin_reading._server_time", return_value=0), \
                self.assertLogs("ibkr", "WARNING") as said:
            loop.step()
        self.assertEqual(self.sent(), [])
        self.assertIn("IBKR's time 00:00:00 is outside the tick it was read for", said.output[-1])
        self.at(loop, 9, 40)
        self.assertEqual(len(self.sent()), 1, "the loop goes on")

    def test_a_lagging_stamp_on_the_opening_tick_names_the_tick_not_the_session(self):
        self.wall = ny(WEDNESDAY, 9, 29)
        loop = self.started()
        self.fake.server_clock = lambda: self.wall - timedelta(seconds=1)
        self.move(ny(WEDNESDAY, 9, 30) + timedelta(milliseconds=500))
        with self.assertLogs("ibkr", "WARNING") as said:
            loop.step()
        self.assertEqual(self.sent(), [])
        self.assertIn("IBKR's time 14:29:59 is outside the tick it was read for", said.output[-1])

    def test_a_reading_not_after_the_last_full_snapshots_read_is_not_sent(self):
        loop = self.started()
        self.snapshot(loop, read_at=ny(WEDNESDAY, 9, 35))
        self.at(loop, 9, 35)
        self.assertEqual(self.sent(), [])

    # -- order with everything else waiting ----------------------------------
    def test_nothing_is_read_with_an_input_waiting_or_a_reconciliation_owed(self):
        loop = self.started()
        asked = self.asked()
        loop._reconciliation_due = True
        with mock.patch.object(loop, "_send_reconciliation", return_value=False), mock.patch.object(loop, "_drain"):
            self.at(loop, 9, 35)
        loop._reconciliation_due = False
        self.snapshot(loop)
        with mock.patch.object(loop, "_drain"):
            self.at(loop, 9, 40)
        self.assertEqual((self.sent(), self.asked()), ([], asked))

    def test_a_report_recorded_during_the_read_discards_it(self):
        loop = self.started()
        read = loop.margin._read

        def reported(conn):
            values = read(conn)
            self.snapshot(loop)
            return values
        with mock.patch.object(loop.margin, "_read", reported):
            self.at(loop, 9, 35, steps=1)
        self.assertEqual(self.sent(), [])

    def test_a_refused_reading_stops_the_adapter_and_keeps_the_input(self):
        loop = self.started()
        decide = self.engine.decide

        def refuse(envelope):
            if envelope["type"] == MARGIN_READING_TYPE:
                raise EngineRejected("invalid", "synthetic refusal")
            return decide(envelope)
        with mock.patch.object(self.engine, "decide", refuse), self.assertRaises(EngineRejected):
            self.at(loop, 9, 35, steps=1)
        self.assertEqual(loop.pending.load()["type"], MARGIN_READING_TYPE)
        self.assertEqual(self.sent(), [])

    def test_a_reading_left_queued_is_dropped_never_sent_late(self):
        loop = self.started()
        with mock.patch.object(loop, "_drain"):
            self.at(loop, 9, 35, steps=1)
        self.assertEqual([e["event_type"] for e in loop.outbox.load()], [MARGIN_READING_TYPE])
        loop.close()
        again = self.loop()
        again.start()
        self.at(again, 9, 37)
        self.assertEqual((self.sent(), again.outbox.load()), ([], []))

    def test_a_reading_awaiting_its_reply_is_asked_for_again_as_it_was(self):
        for commits, minute in ((True, 35), (False, 40)):
            with self.subTest(commits=commits):
                loop = self.started()
                before = len(self.sent())
                loop.close()
                cut = self.loop(engine=Unanswered(self.engine, commits))
                cut.start()
                with self.assertRaises(EngineUnavailable):
                    self.at(cut, 9, minute)
                cut.close()
                again = self.loop()
                again.start()
                self.assertEqual(len(self.sent()), before + 1)
                self.assertEqual(again.outbox.load(), [])
                asked = self.asked()
                self.move(ny(WEDNESDAY, 9, minute, 30))  # past the start's quiet period, inside the grace minute
                again.step()
                self.assertEqual((len(self.sent()), self.asked()), (before + 1, asked), "the tick is in the log")
                again.close()

    def test_a_reading_left_queued_is_dropped_before_the_link_is_back(self):
        """Left in the outbox it would be paged as a delivery waiting behind an incomplete read (ADR 0025, 2026-12-14)."""
        loop = self.started()
        with mock.patch.object(loop, "_drain"):
            self.at(loop, 9, 35, steps=1)
        self.fake.drop()
        self.fake.end_positions = False
        loop.step()
        self.assertFalse(loop.ready())
        self.assertEqual(loop.outbox.load(), [])

    def test_a_reading_a_stop_left_queued_is_dropped_before_the_starts_first_read(self):
        loop = self.started()
        with mock.patch.object(loop, "_drain"):
            self.at(loop, 9, 35, steps=1)
        loop.close()
        self.fake.end_positions = False
        again = self.loop()
        again.start()
        self.assertFalse(again.ready())
        self.assertEqual(again.outbox.load(), [])

    def test_a_queued_reading_from_an_earlier_run_is_dropped(self):
        loop = self.started()
        with mock.patch.object(loop, "_drain"):
            self.at(loop, 9, 35, steps=1)
        loop.close()
        self.start_engine()
        again = self.loop()
        again.start()
        self.at(again, 9, 35, 5)
        self.assertEqual((self.sent(), again.outbox.load()), ([], []))

    def test_no_full_snapshot_is_sent_after_a_later_read_margin_reading(self):
        self.start_engine(approval=run_approval(ACCOUNT, starting_book=({"SPY": 147}, 100000.0)))
        self.fake.positions = [(ACCOUNT, contract(), Decimal("147"), 312.5)]
        self.fake.marks = {SPY_CON_ID: 401.17}
        loop = self.loop(streams=str(self.streams))
        loop.start()
        for n, session in enumerate((date(2026, 12, 14), date(2026, 12, 15))):
            write_stream(self.streams / RUN, session, session_envelopes([session], strategy_version=VERSION))
            for minute in range(3):
                self.at(loop, 10, 10 * n + minute, steps=10)
            self.at(loop, 10, 10 * n + 5, steps=3)
        order = [(e["type"], e["payload"].get("read_at") or e["payload"]["as_of"]) for e in self.engine.inputs()
                 if e["type"] in (MARGIN_READING_TYPE, BROKER_SNAPSHOT_TYPE)]
        self.assertEqual({t for t, _ in order}, {MARGIN_READING_TYPE, BROKER_SNAPSHOT_TYPE})
        self.assertGreaterEqual(sum(t == BROKER_SNAPSHOT_TYPE for t, _ in order), 2)
        self.assertEqual([at for _, at in order], sorted(at for _, at in order))

    def test_no_reading_while_a_delivery_is_part_sent(self):
        loop = self.started(streams=str(self.streams))
        for state, queued, entries in (("queuing", 0, 1), ("queued", 1, 2)):
            batch = {"state": state, "run": RUN, "staged": {"entries": entries, "queued": queued}}
            with mock.patch.object(loop.delivery.record, "load", return_value=[batch]), \
                    mock.patch.object(loop.delivery, "deliver"):
                self.at(loop, 9, 35 if state == "queuing" else 40)
            self.assertEqual(self.sent(), [], state)

    # -- never killing the loop ----------------------------------------------
    def test_an_unreadable_log_or_a_full_disk_costs_only_the_reading(self):
        loop = self.started()
        with mock.patch("margin_reading.read_engine_log", side_effect=ValueError("synthetic")):
            self.at(loop, 9, 35, steps=1)
        with mock.patch.object(loop.margin, "_submit", side_effect=OSError("synthetic disk full")):
            self.at(loop, 9, 40, steps=1)
        self.assertEqual(self.sent(), [])
        self.at(loop, 9, 45)
        self.assertEqual(len(self.sent()), 1)

    def test_a_full_session_adds_under_100_kilobytes_to_the_log(self):
        self.wall = ny(WEDNESDAY, 9, 20)
        loop = self.started()
        before = Path(self.engine_log).stat().st_size
        for n in range(78):
            self.move(ny(WEDNESDAY, 9, 30) + timedelta(minutes=5 * n, seconds=1))
            loop.step()
        self.assertEqual(len(self.sent()), 78)
        added = Path(self.engine_log).stat().st_size - before
        self.assertLess(added, 100_000)


# Adapter steps a scenario keeps taking after its last expected effect.
SETTLE_STEPS = 200


class MarginScenarioTest(ScenarioTest):
    def read_ticks(self, ticks, *, sale=False):
        """Advance after the start's reconciliation and each committed reading (ADR 0025 point 5, ADR 0026 point 6)."""
        s = self.s
        reconciled = len(s.of(RECONCILIATION_TYPE))
        clock = Clock()
        settled = [0]

        def sleep(seconds):
            clock.now += seconds

        def make_loop(*args, **kwargs):
            # The CLI supplies a stop event, so Connection waits on it instead of sleeping.
            kwargs["stop_event"].wait = sleep
            return AdapterLoop(*args, monotonic=clock, sleep=sleep, **kwargs)

        def until():
            if not s.outbox_empty() or len(s.of(RECONCILIATION_TYPE)) == reconciled:
                return False
            committed = len(s.of(MARGIN_READING_TYPE))
            self.assertLessEqual(committed, len(ticks), "a margin reading was committed beyond the expected ticks")
            if committed == len(ticks):
                if sale and not (s.gateway.placed and self.accepted()):
                    return False
                # Keep stepping after the last expected effect, so a second or a
                # late sale in the same session is still seen by the caller.
                settled[0] += 1
                return settled[0] > SETTLE_STEPS
            at, values = ticks[committed]
            if s.clock.now() < at:
                clock.now += connection.ACCOUNT_VALUES_QUIET + 0.001
                s.gateway.summary = values
                s.clock.set(at)
            return False

        with mock.patch("cli.AdapterLoop", make_loop):
            self.assertEqual(s.adapter(until), 0, s.log_tail())


class RealEngineTests(MarginScenarioTest):
    """The adapter's start command and the real engine, built here, on one clock (docs/manual/scenario-tests.md)."""

    def test_readings_move_the_real_engines_alarm_and_leave_the_sale_unspent(self):
        """Monday 10:00 an urgent reading, 10:05 a healthy one, 10:10 a genuine zero, the latest full snapshot being Friday's close."""
        monday = date(2027, 1, 11)
        s = self.begin(monday)
        s.at(monday, 9, 59)
        healthy = list(s.gateway.summary)
        net = float(next(value for _, tag, value, _ in healthy if tag == "NetLiquidation"))

        def balances(excess):
            return [(a, t, excess if t == "ExcessLiquidity" else v, c) for a, t, v, c in healthy]

        self.read_ticks([(ny(monday, 10), balances(str(net / 10))), (ny(monday, 10, 5), balances(str(net))),
                         (ny(monday, 10, 10), balances("0.00"))])
        urgent, clear, zero = s.of(MARGIN_READING_TYPE)
        self.assertEqual(urgent["payload"]["net_liquidation"], net)
        self.assertEqual([(d["type"], d["payload"].get("level") or d["payload"].get("reason"))
                          for d in s.decisions(urgent["id"])],
                         [("risk.margin.alarm", "urgent"), ("risk.sale.withheld", "stale-broker-snapshot")])
        self.assertEqual([(d["type"], d["payload"].get("level") or d["payload"].get("reason"))
                          for d in s.decisions(clear["id"])],
                         [("risk.margin.alarm", "clear"), ("risk.sale.withheld", "lapsed")])
        # A fresh zero is sent in the turn that read it, so no running check
        # judges it, and the real engine makes it urgent
        # (docs/manual/states-and-kill-switch.md, "The margin-cushion alarm").
        self.assertEqual(zero["payload"]["excess_liquidity"], 0.0)
        self.assertIn(("risk.margin.alarm", "urgent"),
                      [(d["type"], d["payload"].get("level")) for d in s.decisions(zero["id"])])
        self.assertEqual(s.gateway.placed, [])
