"""The post-close reading counts as the close: the owner's decision of 2026-10-18 (ADR 0019, ADR 0025 point 5, ADR 0026 point 1, amended).

After a session's close and before the next open, with no order working or
pending at IBKR for the account, no execution since the close, and the
holdings and cash those of the previous close adjusted by the run's fills
(the cash within the drift bound), the account does not change, so one
account read is the account as of that close, valued at the close: each
holding at the bar's official close and the net liquidation the cash plus
those holdings, IBKR's own net liquidation beside it (one price basis per
rule). From that one read the adapter delivers, ahead of the day's stream
lines: the engine's account.snapshot stamped as of the close, then the
broker snapshot with the close as its as-of time and the true read time
beside it as evidence; then the file's lines, with market.mark.recorded for
each instrument the last session delivers a bar for, from that bar's
official close (IBKR's last price beside it), just before that session's
close.

When a condition fails, both snapshots are stamped at the true read time,
IBKR's own reading, and the broker snapshot says why, so the engine
withholds the session as stale (ADR 0019's snapshot rule) and the owner is
paged with the reason.

Every batch carries a reconciliation of the same read (ADR 0025 point 5,
ADR 0019): in a run's first batch behind its account snapshot, the engine
having no book before it; in every later one ahead of its snapshots, so the
engine classifies the reading against the book it holds before the batch
replaces it. Once the engine holds an account snapshot, the adapter also
records a reconciliation at every start and reconnect, only once every
replayed execution's fill is recorded.

Synthetic figures only; nothing here reaches IBKR.
"""
import itertools
import json
import logging
import os
import sys
import tempfile
import threading
import unittest
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

from engine_double import LoggedEngine, final_hash, run_approval
from fake_tws import ACCOUNT, OTHER_ACCOUNT, FakeTWS, contract, execution, order
from test_connection import Clock, config
from test_delivery import BAR, CLOSED, FRIDAY, RUN, SPY_CON_ID, commit, session_envelopes, write_stream
from test_loop import COMMISSION_WAIT, RECEIVED, SUMMARY, Ids
from book_basis import Basis
from delivery import SnapshotRefused, nyse_calendar
from incomplete_read import read_episode
import loop as loop_module
from orders import AccountNotNamed
from loop import UNCHECKED, AdapterLoop, ReconcileIncomplete
from orders import BrokerOrdersIncomplete
from relay import OUTBOX_SUFFIX, RELEASED, ResolveRefused, read_engine_log
from reports import FILL_TYPE, FILL_VERSION
from snapshot import BROKER_SNAPSHOT_TYPE
from sender import SESSION_ZONE

ACCOUNT_SNAPSHOT = "account.snapshot"
MARK = "market.mark.recorded"
RECONCILIATION = "account.reconciliation"
# FRIDAY's close (4 p.m. New York, 21:00 UTC in January) and IBKR's clock an
# hour and five minutes after it, the evening the data job has run.
CLOSE = "2027-01-14T21:00:00Z"
EVENING = int(datetime(2027, 1, 14, 22, 5, tzinfo=timezone.utc).timestamp())
# The bar's official close in session_envelopes, and IBKR's last price.
OFFICIAL = 400.5
IBKR_LAST = 401.17
# The account valued at that close: its $100,000 cash and 147 SPY at the
# official close (ADR 0019, amended 2026-10-18: one price basis per rule);
# IBKR's own net liquidation at the read is SUMMARY's $100,000.
AT_CLOSE = 100000 + 147 * OFFICIAL
THURSDAY = date(2027, 1, 13)
# The book the owner confirmed the account's first run starts from: what
# the fake shows (ADR 0019 and ADR 0027, amended 2026-10-18).
STARTING_BOOK = ({"SPY": 147}, 100000.0)


class PostCloseTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        root = Path(self.dir.name)
        self.pending = str(root / "pending.json")
        self.engine_log = str(root / (RUN + ".log"))
        self.streams = root / "streams"
        self.folder = self.streams / RUN
        self.folder.mkdir(parents=True)
        self.engine = LoggedEngine(self.engine_log, approval=run_approval(ACCOUNT, starting_book=STARTING_BOOK))
        self.fake = FakeTWS()
        self.fake.summary = list(SUMMARY)
        self.fake.positions = [(ACCOUNT, contract(), Decimal("147"), 312.5)]
        self.fake.marks = {SPY_CON_ID: IBKR_LAST}
        self.fake.server_time = EVENING
        self.new_id = Ids()
        # The server's own clock (AdapterLoop's now); IBKR's is the fake's server_time.
        self.wall = RECEIVED

    def release_in_session(self, loop, at):
        """The day's order released by an input recorded at at, within its session's regular hours, and placed.

        An order reaching the sender at or after its session's close is
        retired, never sent (ADR 0026, amended 2026-12-05), so a test that
        needs an order working at IBKR across the evening releases it during
        the session.
        """
        released = json.loads((tests_dir / "testdata" / "paper_released.json").read_text())
        # The market.session.closed input below is only the key the fake
        # engine answers with this release; no real session closes here.
        self.engine.decisions = {"in-session-release": [{"type": RELEASED, "payload": released}]}
        self.fake.server_time = int(at.timestamp())
        when = at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        loop.submit("market.session.closed", 1, {"period_end": when, "instrument_ids": ["SPY"]}, when,
                    input_id="in-session-release")
        for _ in range(10):
            loop.step()
        self.assertEqual(len(self.fake.placed), 1, "setup: the order is placed within its session's hours")

    def restart_engine(self, approval):
        """The run's engine begun afresh, its first run approved with approval (none when None)."""
        Path(self.engine_log).unlink()
        self.engine = LoggedEngine(self.engine_log, approval=approval)

    def loop(self, engine=None, streams_folder=True, **settings):
        clock = Clock()

        def sleep(seconds):
            clock.now += seconds
        settings.setdefault("account_snapshot_version", getattr(self, "snapshot_version", 3))
        loop = AdapterLoop(config(mode="paper", paper_sending_enabled=True, commission_wait=COMMISSION_WAIT,
                                  **settings),
                           self.fake, engine or self.engine, self.pending, self.engine_log,
                           now=lambda: self.wall, today=lambda: loop._now().astimezone(SESSION_ZONE).date(),
                           sleep=sleep, monotonic=clock, poll=0,
                           new_id=self.new_id, streams=str(self.streams) if streams_folder else None,
                           cash_ledger=getattr(self, "ledger", None), engine_config=UNCHECKED)
        self.addCleanup(loop.close)
        return loop

    def deliver(self, sessions=(FRIDAY,)):
        write_stream(self.folder, sessions[-1], session_envelopes(list(sessions)))
        loop = self.loop()
        loop.start()
        for _ in range(40):
            loop.step()
        return loop

    def sent(self, event_type):
        return [e for e in self.engine.inputs() if e["type"] == event_type]

    def test_the_post_close_reading_is_the_account_as_of_the_close(self):
        self.deliver()
        self.assertEqual([e["type"] for e in self.engine.inputs()],
                         [ACCOUNT_SNAPSHOT, BROKER_SNAPSHOT_TYPE, RECONCILIATION, BAR, MARK, CLOSED])
        account, broker = self.sent(ACCOUNT_SNAPSHOT)[0], self.sent(BROKER_SNAPSHOT_TYPE)[0]
        self.assertEqual((account["schema_version"], account["event_time"]), (3, CLOSE))
        self.assertEqual(account["payload"], {"account_id": ACCOUNT, "as_of": CLOSE, "net_liquidation": AT_CLOSE,
                                              "currency": "USD",
                                              "positions": [{"instrument_id": "SPY", "quantity": 147}]})
        payload = broker["payload"]
        self.assertEqual(broker["schema_version"], 2)
        self.assertEqual((payload["as_of"], payload["read_at"], payload["as_of_close"], payload["not_as_of_close"]),
                         (CLOSE, "2027-01-14T22:05:03Z", True, ""), "IBKR's clock after the start's read and both of this one's")
        self.assertIs(payload["market_open"], False)
        # The holding's mark is the delivered bar's official close, not
        # IBKR's last price.
        self.assertEqual(payload["positions"], [{"instrument_id": "SPY", "quantity": 147, "mark": OFFICIAL,
                                                 "mark_set": True}])

    def test_a_reading_as_of_the_close_is_valued_at_the_official_close(self):
        self.deliver()
        account = self.sent(ACCOUNT_SNAPSHOT)[0]["payload"]
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[0]["payload"]
        self.assertEqual((account["net_liquidation"], broker["net_liquidation"]), (AT_CLOSE, AT_CLOSE),
                         "cash plus each holding times the bar's official close, the marks' own basis")
        self.assertEqual((broker["read_net_liquidation"], broker["excess_liquidity"], broker["cash_drift"]),
                         (100000.0, 100000.0, 0), "IBKR's own figures at the read, beside it")

    def test_a_reading_at_its_read_time_is_ibkrs_own_valuation(self):
        self.fake.server_time = int(datetime(2027, 1, 15, 8, 0, tzinfo=timezone.utc).timestamp())
        self.deliver()
        account = self.sent(ACCOUNT_SNAPSHOT)[0]["payload"]
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[0]["payload"]
        self.assertFalse(broker["as_of_close"])
        self.assertEqual((account["net_liquidation"], broker["net_liquidation"], broker["read_net_liquidation"]),
                         (100000.0, 100000.0, 100000.0))
        self.assertEqual(broker["positions"][0]["mark"], IBKR_LAST, "marked at IBKR's price at the read, its basis")

    def test_a_non_positive_net_liquidation_at_the_read_stamps_the_read_time(self):
        # The margin alarm divides by IBKR's own net liquidation at the read;
        # one not positive is IBKR's own reading, stamped at the read time,
        # where the engine's alarm reads it as the most alarming (ADR 0019).
        self.fake.summary = [(a, t, "-10.00" if t == "NetLiquidation" else v, c) for a, t, v, c in self.fake.summary]
        self.deliver()
        self.assert_stamped_at_read_time("net liquidation", "-10")

    # -- the account since the previous close (ADR 0019, amended 2026-10-18) --
    def two_closes(self, between=lambda loop: None, before=lambda loop: None):
        """THURSDAY's batch read that evening, then FRIDAY's that evening, with before run on THURSDAY before its
        close and between run in the day between."""
        envelopes = session_envelopes([THURSDAY, FRIDAY])
        write_stream(self.folder, THURSDAY, [dict(e, sequence=n) for n, e in enumerate(envelopes[:2], 1)])
        self.fake.server_time = EVENING - 86400
        loop = self.loop()
        before(loop)
        loop.start()
        for _ in range(40):
            loop.step()
        self.assertTrue(self.sent(BROKER_SNAPSHOT_TYPE)[0]["payload"]["as_of_close"], "setup: THURSDAY as of its close")
        between(loop)
        self.fake.server_time = EVENING
        write_stream(self.folder, FRIDAY, [dict(e, sequence=n) for n, e in enumerate(envelopes[2:], 1)])
        for _ in range(40):
            loop.step()
        return loop

    def cash(self, amount):
        self.fake.summary = [(a, t, amount if t == "TotalCashValue" else v, c) for a, t, v, c in self.fake.summary]

    def test_an_account_unchanged_since_the_previous_close_is_as_of_this_close(self):
        self.two_closes()
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["as_of_close"], broker["cash_drift"]), (CLOSE, True, 0))

    def test_holdings_that_no_fill_of_this_run_explains_stamp_the_read_time(self):
        # Shares that arrive with no execution this adapter can see: another
        # client's trade under a client ID that is not the Master API client
        # ID, a transfer, or a split booked overnight.
        def transferred(loop):
            self.fake.positions = [(ACCOUNT, contract(), Decimal("150"), 312.5)]
        self.two_closes(transferred)
        why = self.assert_stamped_at_read_time("SPY", "150", "147")
        self.assertIn("previous close", why)

    def test_a_fill_of_this_run_explains_the_holdings_and_the_cash(self):
        def filled(loop):
            payload = {"account_id": ACCOUNT, "client_order_id": "tw-synthetic", "fill_id": "0001f4e8.t.01.01",
                       "instrument_id": "SPY", "side": "buy", "quantity": 9, "price": 401.25, "commission": 1.0,
                       "filled_at": "2027-01-14T15:00:00Z"}
            loop.submit(FILL_TYPE, FILL_VERSION, payload, payload["filled_at"])
            self.fake.positions = [(ACCOUNT, contract(), Decimal("156"), 312.5)]
            self.cash("96387.75")
        self.two_closes(filled)
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["cash_drift"]), (CLOSE, 0), broker["not_as_of_close"])

    def test_a_small_cash_posting_is_recorded_as_drift(self):
        # A day's interest: no order, no execution, within the bound.
        self.two_closes(lambda loop: self.cash("100012.50"))
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["cash_drift"]), (CLOSE, 12.5), broker["not_as_of_close"])

    def test_cash_beyond_the_drift_bound_stamps_the_read_time(self):
        # 1% of the close's net liquidation is about $1,589 here.
        self.two_closes(lambda loop: self.cash("98400.00"))
        why = self.assert_stamped_at_read_time("cash", "-1600")
        self.assertIn("1%", why)

    def test_a_dividend_within_one_percent_is_drift_not_a_refusal(self):
        # SPY's largest quarterly dividend on a holding at 147% of net
        # liquidation is more than 0.5% of it; the bound is 1%.
        self.two_closes(lambda loop: self.cash("101500.00"))
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["cash_drift"]), (CLOSE, 1500), broker["not_as_of_close"])

    # -- a transfer the Flex reader journalled (ADR 0019, amended 2026-10-21) --
    def journal_transfer(self, transaction_id, amount, as_of):
        """A deposit (amount > 0) or withdrawal in the instance's Flex ledger, as the reader writes it."""
        self.ledger = str(Path(self.dir.name) / "cash-movements.jsonl")
        payload = {"amount": amount, "as_of": as_of, "currency": "USD", "equity_before": 158873.5,
                   "transaction_id": transaction_id}
        record = {"event_time": as_of, "id": "ibkr-flex:" + transaction_id, "payload": payload, "schema_version": 2,
                  "source": "ibkr-flex", "type": "account.cash-movement"}
        with open(self.ledger, "a", encoding="utf-8") as f:
            f.write(json.dumps(record, sort_keys=True) + "\n")

    def test_a_journalled_deposit_is_subtracted_before_the_drift_bound(self):
        # $5,000 in, dated by day alone on FRIDAY's session day (midnight New
        # York): beyond the 1% bound on its own, but the reader has it.
        self.journal_transfer("T1", 5000.0, "2027-01-14T05:00:00Z")
        self.two_closes(lambda loop: self.cash("105000.00"))
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["cash_drift"], broker["unexplained_cash"]), (CLOSE, 0, 0),
                         broker["not_as_of_close"])

    def test_a_transfer_the_previous_close_holds_is_not_subtracted_again(self):
        # Dated the evening of THURSDAY's close, read after it: THURSDAY's
        # reading holds it, so FRIDAY's cash is the same and nothing drifts.
        self.journal_transfer("T2", 5000.0, "2027-01-13T23:00:00Z")
        self.two_closes()
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["cash_drift"]), (CLOSE, 0), broker["not_as_of_close"])

    def test_a_ledger_that_cannot_be_read_fails_the_cash_check(self):
        self.journal_transfer("T1", 5000.0, "2027-01-14T05:00:00Z")

        def broken(loop):
            with open(self.ledger, "a", encoding="utf-8") as f:
                f.write("not a record\n")
            self.cash("105000.00")
        self.two_closes(broken)
        why = self.assert_stamped_at_read_time("Flex ledger")
        self.assertIn("line 2", why)

    def test_a_ledger_not_utf8_fails_the_cash_check(self):
        self.journal_transfer("T1", 5000.0, "2027-01-14T05:00:00Z")

        def broken(loop):
            with open(self.ledger, "ab") as f:
                f.write(b"\xff\n")
            self.cash("105000.00")
        self.two_closes(broken)
        self.assertIn("UTF-8", self.assert_stamped_at_read_time("Flex ledger"))

    # -- a cost the Flex reader journalled (ADR 0019, amended 2026-12-04) --
    def journal_cost(self, transaction_id, kind, amount, as_of, restatement=0):
        """A commission, fee or broker-interest posting in the costs ledger beside the instance's Flex ledger, as the
        reader writes it (amount as IBKR states it: money in positive); restatement n is its nth restatement."""
        self.ledger = str(Path(self.dir.name) / "cash-movements.jsonl")
        Path(self.ledger).touch()
        record = {"event_time": as_of, "id": "ibkr-flex:" + transaction_id, "schema_version": 1, "source": "ibkr-flex",
                  "type": "account.cost", "payload": {"amount": amount, "as_of": as_of, "currency": "USD",
                                                      "kind": kind, "transaction_id": transaction_id}}
        if restatement:
            record["id"] += ":restated:{}".format(restatement)
            record["note"] = "restated: was an earlier value"
        with open(str(Path(self.dir.name) / "costs.jsonl"), "a", encoding="utf-8") as f:
            f.write(json.dumps(record, sort_keys=True) + "\n")

    def test_a_journalled_interest_credit_is_subtracted_like_a_transfer(self):
        # A month's interest, 12.50, credited on FRIDAY's session day: the reader has it, so nothing drifts.
        self.journal_cost("C1", "interest-received", 12.5, "2027-01-14T05:00:00Z")
        self.two_closes(lambda loop: self.cash("100012.50"))
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["cash_drift"], broker["unexplained_cash"]), (CLOSE, 0, 0),
                         broker["not_as_of_close"])

    def test_a_restated_cost_counts_at_its_latest_value_and_a_fee_subtracts(self):
        self.journal_cost("C1", "interest-received", 10.0, "2027-01-14T05:00:00Z")
        self.journal_cost("C1", "interest-received", 12.5, "2027-01-14T05:00:00Z", restatement=1)
        self.journal_cost("C2", "fee", -2.5, "2027-01-14T05:00:00Z")
        self.two_closes(lambda loop: self.cash("100010.00"))
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["cash_drift"], broker["unexplained_cash"]), (0, 0), broker["not_as_of_close"])

    def test_a_commission_posting_that_is_a_fills_own_is_not_subtracted_again(self):
        self.journal_cost("0001f4e8.t.01.01", "commission", -1.0, "2027-01-14T15:00:00Z")

        def filled(loop):
            payload = {"account_id": ACCOUNT, "client_order_id": "tw-synthetic", "fill_id": "0001f4e8.t.01.01",
                       "instrument_id": "SPY", "side": "buy", "quantity": 9, "price": 401.25, "commission": 1.0,
                       "filled_at": "2027-01-14T15:00:00Z"}
            loop.submit(FILL_TYPE, FILL_VERSION, payload, payload["filled_at"])
            self.fake.positions = [(ACCOUNT, contract(), Decimal("156"), 312.5)]
            self.cash("96387.75")
        self.two_closes(filled)
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["cash_drift"]), (CLOSE, 0), broker["not_as_of_close"])

    def test_a_later_commission_posting_for_a_fill_the_previous_close_holds_is_not_subtracted(self):
        # The fill is THURSDAY's, so THURSDAY's close holds it; IBKR posts its
        # commission dated FRIDAY under the execution's correction. The engine
        # matches it against every fill the run has journalled, not only those
        # since the previous close, so the adapter does too: nothing drifts.
        def filled(loop):
            payload = {"account_id": ACCOUNT, "client_order_id": "tw-synthetic", "fill_id": "0001f4e8.t.01.01",
                       "instrument_id": "SPY", "side": "buy", "quantity": 9, "price": 401.25, "commission": 1.0,
                       "filled_at": "2027-01-13T15:00:00Z"}
            loop.submit(FILL_TYPE, FILL_VERSION, payload, payload["filled_at"])
            self.fake.positions = [(ACCOUNT, contract(), Decimal("156"), 312.5)]
            self.cash("96387.75")
        self.journal_cost("0001f4e8.t.01.02", "commission", -1.0, "2027-01-14T15:00:00Z")
        self.two_closes(before=filled)
        thursday, friday = [e["payload"] for e in self.sent(BROKER_SNAPSHOT_TYPE)]
        self.assertEqual((thursday["as_of"], thursday["cash_drift"]), ("2027-01-13T21:00:00Z", 0),
                         "setup: " + thursday["not_as_of_close"])
        self.assertEqual((friday["as_of"], friday["cash_drift"]), (CLOSE, 0), friday["not_as_of_close"])

    def test_each_cost_is_rounded_to_the_cent_before_the_costs_are_added(self):
        # Two commission adjustments of half a cent each: the engine books each
        # at a cent, rounded half away from zero, so 2 cents in all, not 1.
        self.journal_cost("900000106", "commission", -0.005, "2027-01-14T05:00:00Z")
        self.journal_cost("900000107", "commission", -0.005, "2027-01-14T05:00:00Z")
        self.two_closes(lambda loop: self.cash("99999.98"))
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["cash_drift"], broker["unexplained_cash"]), (CLOSE, 0, 0),
                         broker["not_as_of_close"])

    def test_a_costs_ledger_that_cannot_be_read_fails_the_cash_check(self):
        self.journal_cost("C1", "interest-received", 12.5, "2027-01-14T05:00:00Z")

        def broken(loop):
            with open(str(Path(self.dir.name) / "costs.jsonl"), "a", encoding="utf-8") as f:
                f.write("not a record\n")
        self.two_closes(broken)
        why = self.assert_stamped_at_read_time("costs ledger")
        self.assertIn("line 2", why)

    # -- a cost IBKR dates by day alone (ADR 0019, amended 2026-12-04, "A cost dated by day alone") --
    # The reader stamps it at 00:00 New York on its day; IBKR posts it with that day's end-of-day processing, so it
    # counts after a basis stamped at its reading time on that day, and stays in a basis stamped at that day's close,
    # as the engine's reconcile.countedFrom places it.
    MIDNIGHT = "2027-01-14T05:00:00Z"
    NEXT_CLOSE = datetime(2027, 1, 15, 21, 0, tzinfo=timezone.utc)

    def subtracted(self, since):
        """What the post-close cash check subtracts from a basis as of since up to the next close."""
        total, refused = self.loop()._transfers(since, self.NEXT_CLOSE)
        self.assertIsNone(refused)
        return total

    def test_a_day_only_cost_counts_after_a_read_time_basis_of_its_day(self):
        # A post-close reading withheld for its drift, stamped when it was read, 20 minutes after the close.
        self.journal_cost("C1", "interest-received", 12.5, self.MIDNIGHT)
        self.assertEqual(self.subtracted(datetime(2027, 1, 14, 21, 20, tzinfo=timezone.utc)), Decimal("12.50"))

    def test_a_day_only_cost_counts_after_a_starting_book_stated_on_its_day(self):
        # The owner's approval at 10:00 New York states the starting book: read before the day's business.
        self.journal_cost("F1", "fee", -2.5, self.MIDNIGHT)
        self.assertEqual(self.subtracted(datetime(2027, 1, 14, 15, 0, tzinfo=timezone.utc)), Decimal("-2.50"))

    def test_a_day_only_cost_is_in_a_close_stamped_basis_of_its_day(self):
        self.journal_cost("C1", "interest-received", 12.5, self.MIDNIGHT)
        self.assertEqual(self.subtracted(datetime(2027, 1, 14, 21, 0, tzinfo=timezone.utc)), Decimal(0))

    def test_only_a_day_only_cost_of_the_basis_own_day_is_placed_after_it(self):
        # A cost IBKR timed before the read-time basis, and a day-only cost of the day before, are in the basis.
        self.journal_cost("C2", "interest-received", 12.5, "2027-01-14T14:00:00Z")
        self.journal_cost("C3", "interest-received", 12.5, "2027-01-13T05:00:00Z")
        self.assertEqual(self.subtracted(datetime(2027, 1, 14, 21, 20, tzinfo=timezone.utc)), Decimal(0))

    def test_the_unexplained_cash_adds_up_the_drift_since_the_owners_book(self):
        # The owner's starting cash, 99,990, is the last cash explained: the
        # engine compares no cash against a Boost book. THURSDAY's reading
        # drifts 10 from it, FRIDAY's 12.50 from THURSDAY's.
        self.restart_engine(run_approval(ACCOUNT, starting_book=({"SPY": 147}, 99990.0)))
        self.two_closes(lambda loop: self.cash("100012.50"))
        thursday, friday = [e["payload"] for e in self.sent(BROKER_SNAPSHOT_TYPE)]
        self.assertEqual((thursday["cash_drift"], thursday["unexplained_cash"]), (10, 10))
        self.assertEqual((friday["cash_drift"], friday["unexplained_cash"]), (12.5, 22.5))

    # -- a fresh run's first batch (ADR 0019, ADR 0027, amended 2026-10-18) --
    def fresh_run(self, between=lambda: None, starting_book=None):
        """THURSDAY's batch in the first run, then a fresh run approved after it, whose first batch is FRIDAY's.

        starting_book is the book the fresh run's approval states, None when it states none.
        """
        envelopes = session_envelopes([THURSDAY])
        write_stream(self.folder, THURSDAY, envelopes)
        self.fake.server_time = EVENING - 86400
        loop = self.loop()
        loop.start()
        for _ in range(40):
            loop.step()
        loop.close()
        self.assertTrue(self.sent(BROKER_SNAPSHOT_TYPE)[0]["payload"]["as_of_close"], "setup: THURSDAY as of its close")
        between()
        fresh_name = RUN + "-2"
        self.engine_log = str(Path(self.dir.name) / (fresh_name + ".log"))
        self.engine = LoggedEngine(self.engine_log, approval=run_approval(
            ACCOUNT, previous_log=RUN + ".log", previous_log_final_hash=final_hash(self.folder.parent.parent / (RUN + ".log")),
            starting_book=starting_book))
        self.fake.server_time = EVENING
        write_stream(self.streams / fresh_name, FRIDAY, session_envelopes([FRIDAY], run=fresh_name))
        fresh = self.loop()
        fresh.start()
        for _ in range(40):
            fresh.step()
        return fresh

    def test_a_fresh_runs_first_batch_is_compared_with_the_previous_runs_last_close(self):
        self.fresh_run()
        self.assertEqual([e["type"] for e in self.engine.inputs()],
                         [ACCOUNT_SNAPSHOT, BROKER_SNAPSHOT_TYPE, RECONCILIATION, BAR, MARK, CLOSED])
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE)[0]["payload"]["as_of"], CLOSE)

    def withheld(self, act, *why):
        """act() run: the reading it delivers is never sent as a book, only its reconciliation, then the day's lines.

        The engine, holding no book, classifies that reconciliation
        unverifiable and halts (ADR 0019); with no account snapshot of the
        reading committed, the halted run's latest snapshot is never IBKR's
        unchecked book. The reason is in the adapter's log.
        """
        with self.assertLogs("ibkr", "INFO") as logs:
            act()
        self.assertEqual([e["type"] for e in self.engine.inputs()], [RECONCILIATION, BAR, MARK, CLOSED])
        text = "\n".join(logs.output)
        self.assertIn("snapshots withheld", text)
        for part in why:
            self.assertIn(part, text)
        return text

    def test_a_change_before_a_fresh_runs_first_batch_is_never_adopted(self):
        # 50 SPY moved in between the runs, with no execution this adapter
        # saw: the fresh run's first reading differs from the earlier run's
        # last close, so only its reconciliation goes, where the engine, with
        # no book, classifies it unverifiable and halts (ADR 0019).
        why = self.withheld(lambda: self.fresh_run(
            lambda: setattr(self.fake, "positions", [(ACCOUNT, contract(), Decimal("197"), 312.5)])),
            "SPY 197", "SPY 147")
        self.assertIn(RUN + ".log", why, "names the earlier run whose close it was compared with")

    def test_a_fresh_run_is_not_given_a_reading_that_misses_the_ended_runs_refused_sale(self):
        # The ended run's engine refused IBKR's fill of a sale of 50 SPY and
        # kept it in its log. IBKR still shows the 147 held before the sale.
        # The fresh run's engine would size a second sale from that, so it
        # must get no broker snapshot: the reading is not the last close less
        # the recorded fill, only its reconciliation goes, and the engine halts.
        fill = {"account_id": ACCOUNT, "client_order_id": "tw-sale", "fill_id": "0001f4e8.refused.01.01", "instrument_id": "SPY",
                "side": "sell", "quantity": 50, "price": 312.5, "commission": 0, "filled_at": "2027-01-14T15:00:00Z"}
        self.withheld(lambda: self.fresh_run(
            lambda: commit(self.engine, "fill:refused", kind=FILL_TYPE, version=FILL_VERSION, payload=fill)),
            "IBKR holds SPY 147", "give SPY 97")

    def test_a_fresh_run_is_not_given_a_reading_that_misses_a_sale_the_stated_book_holds(self):
        # The owner's approval states the book after the sale, 97 SPY, and
        # IBKR still shows 147: no broker snapshot goes, so no sale is sized.
        self.withheld(lambda: self.fresh_run(starting_book=({"SPY": 97}, 115625.0)), "IBKR holds SPY 147", "give SPY 97")

    # -- a book that first states cash (ADR 0019, "Explained means", condition 1) --
    def with_cash(self):
        """From here the adapter writes account.snapshot version 4, with IBKR's settled cash."""
        self.snapshot_version = 4
        self.fake.summary = list(self.fake.summary) + [(ACCOUNT, "SettledCash", "100000.00", "USD")]

    def paired_close(self, ident, version, cash, unreadable, shares=147, at="2027-01-13T21:00:00Z"):
        # Cash listed unreadable carries no currency, as the adapter journals it.
        currency = "" if "total-cash" in unreadable else "USD"
        commit(self.engine, ident + ":" + RECONCILIATION, kind=RECONCILIATION,
               payload={"as_of": at, "total_cash": cash, "currency": currency, "unreadable": unreadable})
        scale = 10000 if version == 5 else 0
        commit(self.engine, ident + ":" + ACCOUNT_SNAPSHOT, kind=ACCOUNT_SNAPSHOT, version=version,
               payload={"as_of": at, "quantity_scale": scale, "positions": [
                   {"instrument_id": "SPY", "quantity": shares * (scale or 1)}]})

    def test_own_listed_zero(self):
        self.paired_close("bad", 3, 0, ["total-cash"])
        with self.assertRaisesRegex(ResolveRefused, "daily book in engine[.]log, input bad:account[.]reconciliation "
                                                    "has no readable total_cash [(]listed unreadable[)]"):
            self.deliver()
        self.assertFalse(self.sent(BAR))

    def test_inherited_unreadable(self):
        with self.assertRaisesRegex(ResolveRefused, "daily book in engine[.]log, input bad:account[.]reconciliation "
                                                    "has no readable total_cash [(]listed unreadable[)]"):
            self.fresh_run(lambda: self.paired_close("bad", 3, 0, ["total-cash"]))
        self.assertEqual(self.engine.inputs(), [])

    def comparison(self, loop, shares, cash):
        reading = SimpleNamespace(as_of=datetime.fromtimestamp(EVENING, timezone.utc), positions={"SPY": shares},
                                  balances={"TotalCashValue": SimpleNamespace(amount=Decimal(cash))})
        reasons = []
        drift, cumulative, unverified = loop._since_previous_close(reading, Decimal(100000), reasons)
        return drift, cumulative, unverified, reasons

    def test_paired_cashless_transition(self):
        for version in (3, 5):
            with self.subTest(version=version):
                self.restart_engine(run_approval(ACCOUNT, starting_book=STARTING_BOOK))
                self.paired_close(str(version), version, 100000, [])
                loop = self.loop(account_snapshot_version=4)
                self.assertEqual(self.comparison(loop, 147, "100000"), (0, 0, False, []))
                drift, cumulative, _, reasons = self.comparison(loop, 147, "100000.01")
                self.assertEqual((drift, cumulative), (Decimal("0.01"), Decimal("0.01")))
                self.assertIn("states no cash", reasons[0])
                loop.close()

    def test_recovery_fill_edges(self):
        self.paired_close("book", 3, 100000, [])
        for n, at in enumerate(("2027-01-13T21:00:00Z", "2027-01-14T15:00:00Z", "2027-01-14T22:05:00Z")):
            fill = {"account_id": ACCOUNT, "client_order_id": "tw-test", "fill_id": str(n), "instrument_id": "SPY",
                    "side": "buy", "quantity": (1, 2, 4)[n], "price": 1, "commission": 0, "filled_at": at}
            commit(self.engine, "fill-" + str(n), kind=FILL_TYPE, version=FILL_VERSION, payload=fill)
        self.assertEqual(self.comparison(self.loop(), 150, "99997"), (0, 0, False, []))

    def test_restart_outbox_fee(self):
        at = "2027-01-14T15:00:00Z"
        fill = {"account_id": ACCOUNT, "client_order_id": "tw-test", "fill_id": "0001f4e8.t.01.01",
                "instrument_id": "SPY", "side": "buy", "quantity": 1, "price": 1, "commission": 1, "filled_at": at}
        self.journal_cost(fill["fill_id"], "commission", -1, at)
        loop = self.loop()
        loop.submit(FILL_TYPE, FILL_VERSION, fill, at, input_id="fill")
        commit(self.engine, "fill", kind=FILL_TYPE, version=FILL_VERSION, payload=fill)
        loop.close()
        restarted = self.loop()
        self.assertEqual(len(restarted.outbox.load()), 1)
        self.assertEqual(self.comparison(restarted, 148, "99998"), (0, 0, False, []))

    def delayed_commission(self, own_daily):
        """The comparison after an ended run's fill whose commission IBKR posts a day late, from a fresh run.

        The ended run journalled the fill on THURSDAY, after its owner's
        starting book, the cumulative cutoff. The daily cutoff is the ended
        run's THURSDAY close, or, with own_daily, the fresh run's own book of
        FRIDAY morning: either way after the fill, so the daily basis's cash
        holds its commission while the cumulative window books it with the
        fill. IBKR posts that commission on FRIDAY under the execution's
        correction, and a commission naming no fill the engine holds, 0.50.
        """
        fill = {"account_id": ACCOUNT, "client_order_id": "tw-test", "fill_id": "0001f4e8.t.01.01",
                "instrument_id": "SPY", "side": "buy", "quantity": 1, "price": 1, "commission": 1,
                "filled_at": "2027-01-13T15:00:00Z"}
        self.journal_cost("0001f4e8.t.01.02", "commission", -1, "2027-01-14T15:00:00Z")
        self.journal_cost("0001f4e8.u.01.01", "commission", -0.5, "2027-01-14T15:00:00Z")
        commit(self.engine, "fill", kind=FILL_TYPE, version=FILL_VERSION, payload=fill)
        if not own_daily:
            self.paired_close("book", 3, 99998, [], shares=148)
        first = self.engine_log
        self.engine_log = str(Path(self.dir.name) / (RUN + "-2.log"))
        self.engine = LoggedEngine(self.engine_log, approval=run_approval(
            ACCOUNT, previous_log=Path(first).name, previous_log_final_hash=final_hash(first)))
        if own_daily:
            self.paired_close("book", 3, 99998, [], shares=148, at="2027-01-14T14:30:00Z")
        return self.comparison(self.loop(), 148, "99997.50")

    def test_a_delayed_commission_for_an_inherited_fill_is_its_own_in_both_windows(self):
        # The fill's own commission is in neither window's costs again; the
        # unknown one is (ADR 0019, amended 2026-12-04, "Commissions", and its
        # note of 2026-12-26).
        self.assertEqual(self.delayed_commission(own_daily=False), (0, 0, False, []))

    def test_a_delayed_commission_for_an_inherited_fill_is_its_own_after_the_runs_own_book(self):
        self.assertEqual(self.delayed_commission(own_daily=True), (0, 0, False, []))

    def test_a_delayed_commission_for_an_inherited_fill_in_the_daily_window_alone_is_its_own(self):
        # The ended run's last close is WEDNESDAY's, its fill THURSDAY's, and
        # a reconciliation at THURSDAY's reconnect, with no snapshot, the last
        # cash the engine explained: the cumulative cutoff is after the fill,
        # the daily one before it, so only the daily window's fills hold it.
        # Its commission, posted on FRIDAY under the execution's own ID, is
        # in the daily window's fills and in the explained cash, and a cost
        # in neither window; the 0.50 naming no fill still counts (ADR 0019,
        # amended 2026-12-04, "Commissions", and its note of 2026-12-26).
        self.paired_close("wednesday", 3, 100000, [], at="2027-01-12T21:00:00Z")
        fill = {"account_id": ACCOUNT, "client_order_id": "tw-test", "fill_id": "0001f4e8.t.01.01",
                "instrument_id": "SPY", "side": "buy", "quantity": 1, "price": 1, "commission": 1,
                "filled_at": "2027-01-13T15:00:00Z"}
        commit(self.engine, "fill", kind=FILL_TYPE, version=FILL_VERSION, payload=fill)
        self.engine.decisions = {"reconnect:" + RECONCILIATION: [{"type": "risk.reconciliation.result", "payload": {
            "classification": "matched", "cash_compared": True}}]}
        commit(self.engine, "reconnect:" + RECONCILIATION, kind=RECONCILIATION, payload={
            "as_of": "2027-01-13T20:00:00Z", "total_cash": 99998, "currency": "USD", "unreadable": []})
        self.journal_cost(fill["fill_id"], "commission", -1, "2027-01-14T15:00:00Z")
        self.journal_cost("0001f4e8.u.01.01", "commission", -0.5, "2027-01-14T15:00:00Z")
        first = self.engine_log
        self.engine_log = str(Path(self.dir.name) / (RUN + "-2.log"))
        self.engine = LoggedEngine(self.engine_log, approval=run_approval(
            ACCOUNT, previous_log=Path(first).name, previous_log_final_hash=final_hash(first)))
        loop = self.loop()
        daily, cumulative, _ = loop._book_bases(read_engine_log(self.engine_log).inputs)
        self.assertEqual(([f["fill_id"] for f in daily.fills], list(cumulative.fills)), ([fill["fill_id"]], []),
                         "setup: the fill is in the daily window's fills alone")
        self.assertEqual(self.comparison(loop, 148, "99997.50"), (0, 0, False, []))

    def test_a_reading_checks_a_queued_fill_as_the_start_does(self):
        # A fill another producer queues after the start, at a version this
        # build does not read or not a fill as the adapter records one, stops
        # the reading by name, as it would the start: it is never counted nor
        # indexed blind (ADR 0015: a version is read only as stated;
        # AGENTS.md: fail closed).
        at = "2027-01-14T15:00:00Z"
        fill = {"account_id": ACCOUNT, "client_order_id": "tw-test", "fill_id": "0001f4e8.t.01.01",
                "instrument_id": "SPY", "side": "buy", "quantity": 1, "price": 1, "commission": 0, "filled_at": at}
        rows = (("an unlisted version", FILL_VERSION + 90, fill, loop_module.ReportRecordInvalid),
                ("no order named", FILL_VERSION, {k: v for k, v in fill.items() if k != "client_order_id"},
                 ResolveRefused))
        for row, version, payload, stop in rows:
            with self.subTest(row):
                self.setUp()
                loop = self.loop()
                loop.submit(FILL_TYPE, version, payload, at, input_id="queued")
                with self.assertRaises(stop) as caught:
                    self.comparison(loop, 148, "99999")
                self.assertIn(loop.outbox.path, str(caught.exception))
                loop.close()

    def test_a_queued_fill_of_another_account_stops_the_reading_and_the_start(self):
        # Another account's buy queued in the outbox never explains this
        # account's extra share and cash debit: it stops the reading, and
        # the start, by name, before any book is compared (ADR 0019;
        # AGENTS.md: fail closed).
        at = "2027-01-14T15:00:00Z"
        fill = {"account_id": OTHER_ACCOUNT, "client_order_id": "tw-test", "fill_id": "0001f4e8.t.01.01",
                "instrument_id": "SPY", "side": "buy", "quantity": 1, "price": 1, "commission": 0, "filled_at": at}
        loop = self.loop()
        loop.submit(FILL_TYPE, FILL_VERSION, fill, at, input_id="queued-other")
        for row, run in (("the reading", lambda: self.comparison(loop, 148, "99999")),
                         ("the start", loop._check_book_basis)):
            with self.subTest(row):
                with self.assertRaises(ResolveRefused) as caught:
                    run()
                message = str(caught.exception)
                self.assertIn(loop.outbox.path, message)
                self.assertIn("queued-other", message)
                self.assertIn("another account", message)
                self.assertNotIn(OTHER_ACCOUNT, message)
        loop.close()

    def test_a_queued_copy_of_another_account_under_a_committed_id_stops_the_reading_and_the_start(self):
        # The outbox's copy of a committed fill is checked before the
        # committed IDs are set aside: a copy naming another account under
        # this account's committed ID stops the reading and the start by name,
        # never left to a later drain to catch (ADR 0019; AGENTS.md: fail closed).
        at = "2027-01-14T15:00:00Z"
        fill = {"account_id": ACCOUNT, "client_order_id": "tw-test", "fill_id": "0001f4e8.t.01.01",
                "instrument_id": "SPY", "side": "buy", "quantity": 1, "price": 1, "commission": 0, "filled_at": at}
        loop = self.loop()
        loop.submit(FILL_TYPE, FILL_VERSION, dict(fill, account_id=OTHER_ACCOUNT), at, input_id="fill-shared")
        commit(self.engine, "fill-shared", kind=FILL_TYPE, version=FILL_VERSION, payload=fill)
        for row, run in (("the reading", lambda: self.comparison(loop, 148, "99999")),
                         ("the start", loop._check_book_basis)):
            with self.subTest(row):
                with self.assertRaises(ResolveRefused) as caught:
                    run()
                message = str(caught.exception)
                self.assertIn(loop.outbox.path, message)
                self.assertIn("fill-shared", message)
                self.assertIn("another account", message)
                self.assertNotIn(OTHER_ACCOUNT, message)
        loop.close()

    def test_a_fill_of_another_account_committed_before_both_bases_stops_the_reading_and_the_start(self):
        # Every fill this run journalled names the fills a commission posting
        # is matched to (_transfers), not only those since a basis: one of
        # another account, committed before both bases the walk stops at,
        # stops the reading and the start by name rather than take a
        # posting of its own (ADR 0019, amended 2026-12-04; AGENTS.md: fail closed).
        at = "2027-01-13T15:00:00Z"
        fill = {"account_id": OTHER_ACCOUNT, "client_order_id": "tw-other", "fill_id": "0001f4e8.t.09.01",
                "instrument_id": "SPY", "side": "buy", "quantity": 1, "price": 1, "commission": 1, "filled_at": at}
        self.engine.decisions = {"book:" + RECONCILIATION: [{"type": "risk.reconciliation.result", "payload": {
            "classification": "matched", "cash_compared": True}}]}
        commit(self.engine, "fill-other", kind=FILL_TYPE, version=FILL_VERSION, payload=fill)
        self.paired_close("book", 3, 100000, [])
        loop = self.loop()
        for row, run in (("the reading", lambda: self.comparison(loop, 147, "100000")),
                         ("the start", loop._check_book_basis)):
            with self.subTest(row):
                with self.assertRaises(ResolveRefused) as caught:
                    run()
                message = str(caught.exception)
                self.assertIn(self.engine_log, message)
                self.assertIn("fill-other", message)
                self.assertIn("another account", message)
                self.assertNotIn(OTHER_ACCOUNT, message)
        loop.close()

    def committed_before_both_bases(self, version, payload, posting=False):
        """A loop whose engine log commits payload at version as fill-early before both bases the walk stops at,
        with a commission posting under its execution ID when posting is set."""
        self.engine.decisions = {"book:" + RECONCILIATION: [{"type": "risk.reconciliation.result", "payload": {
            "classification": "matched", "cash_compared": True}}]}
        if posting:
            self.journal_cost(payload["fill_id"], "commission", -1.0, payload["filled_at"])
        commit(self.engine, "fill-early", kind=FILL_TYPE, version=version, payload=payload)
        self.paired_close("book", 3, 100000, [])
        return self.loop()

    def test_a_committed_fill_with_a_conflicting_case_account_key_stops_the_reading_and_the_start(self):
        # The configured account_id beside a foreign ACCOUNT_ID is ambiguous:
        # the engine's decoder reads the latter, so the fill is checked for its
        # shape, as a queued one is, before its execution ID can take a
        # commission posting (_transfers), and stops the reading and the start
        # by name (ADR 0019, amended 2026-12-04; AGENTS.md: fail closed).
        fill = {"account_id": ACCOUNT, "ACCOUNT_ID": OTHER_ACCOUNT, "client_order_id": "tw-other",
                "fill_id": "0001f4e8.t.09.01", "instrument_id": "SPY", "side": "buy", "quantity": 1, "price": 1,
                "commission": 1, "filled_at": "2027-01-13T15:00:00Z"}
        loop = self.committed_before_both_bases(FILL_VERSION, fill, posting=True)
        for row, run in (("the reading", lambda: self.comparison(loop, 147, "100000")),
                         ("the start", loop._check_book_basis)):
            with self.subTest(row):
                with self.assertRaises(ResolveRefused) as caught:
                    run()
                message = str(caught.exception)
                self.assertIn(self.engine_log, message)
                self.assertIn("fill-early", message)
                self.assertIn("is not a fill as the adapter records one", message)
                self.assertNotIn(OTHER_ACCOUNT, message)
        loop.close()

    def test_a_committed_fill_unread_or_malformed_is_reported_as_such_not_as_another_accounts(self):
        # A committed fill is checked in the queued fills' order: its version
        # first, with its own recovery guidance, then its shape, then its
        # account, so neither fault is reported as another account's fill
        # (docs/manual/order-lifecycle.md, "After a refused report"; ADR 0015).
        fill = {"client_order_id": "tw-early", "fill_id": "0001f4e8.t.09.01", "instrument_id": "SPY",
                "side": "buy", "quantity": 1, "price": 1, "commission": 1, "filled_at": "2027-01-13T15:00:00Z"}
        rows = (("an unlisted version", FILL_VERSION + 90, loop_module.ReportRecordInvalid, "cannot be read"),
                ("no account named", FILL_VERSION, ResolveRefused, "is not a fill as the adapter records one"))
        for row, version, stop, expected in rows:
            with self.subTest(row):
                self.setUp()
                loop = self.committed_before_both_bases(version, fill)
                for run in (lambda: self.comparison(loop, 147, "100000"), loop._check_book_basis):
                    with self.assertRaises(stop) as caught:
                        run()
                    message = str(caught.exception)
                    self.assertIn(self.engine_log, message)
                    self.assertIn(expected, message)
                    self.assertNotIn("another account", message)
                loop.close()

    def test_a_first_cash_book_after_a_book_without_cash_needs_cash_the_chain_verifies(self):
        # The owner's starting cash is 10 less than IBKR's: while the book
        # stated no cash the engine never compared it, so a fresh run's first
        # version 4 snapshot would adopt it. Its reconciliation goes alone.
        self.restart_engine(run_approval(ACCOUNT, starting_book=({"SPY": 147}, 99990.0)))
        self.withheld(lambda: self.fresh_run(self.with_cash), "states no cash", "10.00", "-cash")

    def test_a_cash_book_the_engine_refused_in_the_run_before_verifies_no_cash(self):
        # account_snapshot_version was set to 4 during a version 3 run: the
        # engine refuses the snapshot but its log keeps it, the newest of the
        # run. The next fresh run, with no cash stated, still withholds.
        self.restart_engine(run_approval(ACCOUNT, starting_book=({"SPY": 147}, 99990.0)))

        def refused():
            for kind, version, more in ((RECONCILIATION, 1, {"unreadable": []}), (ACCOUNT_SNAPSHOT, 4, {"settled_cash": 100000.0})):
                commit(self.engine, "refused:" + kind, kind=kind, version=version, payload=dict(
                    more, account_id=ACCOUNT, as_of="2027-01-14T21:30:00Z", total_cash=100000.0, currency="USD",
                    positions=[{"instrument_id": "SPY", "quantity": 147}]))
            self.with_cash()
        self.withheld(lambda: self.fresh_run(refused), "states no cash", "10.00", "-cash")

    def test_a_version_changed_during_a_run_is_told_to_be_put_back(self):
        # The run holds its own version 3 book, so nothing is withheld here;
        # the reason names both remedies, after the check at IBKR.
        self.restart_engine(run_approval(ACCOUNT, starting_book=({"SPY": 147}, 99990.0)))
        envelopes = session_envelopes([THURSDAY, FRIDAY])
        for day, server_time, lines, act in ((THURSDAY, EVENING - 86400, envelopes[:2], lambda: None),
                                             (FRIDAY, EVENING, envelopes[2:], self.with_cash)):
            act()
            self.fake.server_time = server_time
            write_stream(self.folder, day, [dict(e, sequence=n) for n, e in enumerate(lines, 1)])
            loop = self.loop()
            loop.start()
            for _ in range(40):
                loop.step()
            loop.close()
        self.assertEqual([e["schema_version"] for e in self.sent(ACCOUNT_SNAPSHOT)], [3, 4])
        self.assert_stamped_at_read_time("states no cash", "10.00", "Check the cash in IBKR first",
                                         "If account_snapshot_version was changed during this run, put it back",
                                         "approve a fresh run", "-cash")

    def test_a_first_cash_book_is_sent_when_the_chain_verifies_its_cash_to_the_cent(self):
        self.fresh_run(self.with_cash)
        snapshots = self.sent(ACCOUNT_SNAPSHOT)
        self.assertEqual([(e["schema_version"], e["payload"]["total_cash"]) for e in snapshots], [(4, 100000.0)])

    def test_a_first_cash_book_with_no_starting_book_behind_it_is_never_adopted(self):
        # The cash matches the earlier close's reading, but that reading was
        # never verified: no approval states a book and no result explained it.
        daily = Basis({"SPY": Decimal(147)}, Decimal("100000.00"), [], "an earlier close", False, cashless=True,
                      as_of=datetime(2027, 1, 13, 21, tzinfo=timezone.utc))
        with mock.patch("loop.previous_close", return_value=(daily, daily._replace(positions={}))):
            self.with_cash()
            self.withheld(self.deliver, "states no cash", "no starting book or explained reconciliation",
                          "Check the cash in IBKR first", "put it back", "approve a fresh run", "-cash")

    def test_a_first_runs_first_batch_is_compared_with_the_owners_starting_book(self):
        self.restart_engine(run_approval(ACCOUNT, starting_book=({"SPY": 100}, 100000.0)))
        self.withheld(self.deliver, "SPY 147", "SPY 100", "starting book")

    def test_a_first_run_with_no_starting_book_is_never_adopted(self):
        self.restart_engine(None)
        self.withheld(self.deliver, "starting book", "operator approve -first-run")

    def test_a_holding_that_cannot_be_valued_at_the_close_still_has_its_cash_checked(self):
        # IEF has no bar in the batch, so the account cannot be valued at the
        # close; $50,000 no fill explains is bounded by IBKR's own net
        # liquidation at the read instead, and fails (ADR 0019 condition 2).
        self.restart_engine(run_approval(ACCOUNT, starting_book=({"IEF": 10, "SPY": 147}, 100000.0)))
        self.fake.positions.append((ACCOUNT, contract(con_id=8314, symbol="IEF"), Decimal("10"), 95.1))
        self.cash("150000.00")
        self.withheld(self.deliver, "50000", "net liquidation at the read")

    def test_a_holding_with_no_bar_in_the_batch_cannot_be_valued_at_the_close(self):
        # The starting book holds IEF too, and the cash is within the bound
        # of IBKR's own net liquidation at the read: IBKR's own reading.
        self.restart_engine(run_approval(ACCOUNT, starting_book=({"IEF": 10, "SPY": 147}, 100000.0)))
        self.fake.positions.append((ACCOUNT, contract(con_id=8314, symbol="IEF"), Decimal("10"), 95.1))
        self.cash("100012.50")
        self.deliver()
        self.assert_stamped_at_read_time("IEF", "official close")

    def test_a_fill_the_starting_book_already_shows_is_not_counted_again(self):
        # The owner checked IBKR's 147 SPY, then approved (at
        # 2026-10-17T14:00:00Z); IBKR replays the earlier execution of 9 of
        # them, which waits in the outbox when the batch is read: it is in
        # the book, never added to it (ADR 0019: one cutoff).
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        payload = {"account_id": ACCOUNT, "client_order_id": "tw-synthetic", "fill_id": "0001f4e8.t.01.01",
                   "instrument_id": "SPY", "side": "buy", "quantity": 9, "price": 401.25, "commission": 1.0,
                   "filled_at": "2026-10-17T13:00:00Z"}
        loop.submit(FILL_TYPE, FILL_VERSION, payload, payload["filled_at"])
        with mock.patch.object(loop, "_drain"):
            loop.step()
        for _ in range(40):
            loop.step()
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[0]["payload"]
        self.assertEqual((broker["as_of"], broker["cash_drift"]), (CLOSE, 0), broker["not_as_of_close"])

    def test_a_starting_book_in_another_currency_is_never_compared(self):
        approval = run_approval(ACCOUNT, starting_book=({"SPY": 147}, 100000.0))
        approval["starting_book"]["currency"] = "CAD"
        self.restart_engine(approval)
        # The start stops for a person, before any reading or send
        # (docs/manual/ibkr-adapter.md, "The book basis").
        from relay import ResolveRefused
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        with self.assertRaisesRegex(ResolveRefused, "'CAD'.*USD"):
            loop.start()
        loop.close()
        self.assertEqual(self.engine.inputs(), [])

    # -- the start and reconnect reconciliation stops for a person ----------
    def cash_lost_after_the_reconnect(self):
        # The reconnect's own read is complete, so the link is reconciled;
        # every later read leaves IBKR's total cash unread.
        class CashLostAfterTheReconnect(FakeTWS):
            armed = False

            def req_account_updates(self, subscribe, account_id):
                if subscribe and self.armed:
                    self.armed = False
                    super().req_account_updates(subscribe, account_id)
                    self.summary = [row for row in self.summary if row[1] != "TotalCashValue"]
                    return
                super().req_account_updates(subscribe, account_id)
        fake = CashLostAfterTheReconnect()
        fake.summary, fake.positions, fake.marks, fake.server_time = (self.fake.summary, self.fake.positions,
                                                                      self.fake.marks, self.fake.server_time)
        self.fake = fake
        loop = self.deliver()
        self.assertEqual(len(self.sent(RECONCILIATION)), 1, "setup: the engine holds a book")
        fake.armed = True
        fake.drop()
        return loop

    def test_a_reconciliation_whose_cash_is_never_read_waits_when_no_order_is_due(self):
        # ADR 0019 and ADR 0025, amended 2026-12-14: with no order due the
        # reconciliation owed waits and is read again; nothing is sent and
        # the episode record names what is unread, for the reporter's page.
        loop = self.cash_lost_after_the_reconnect()
        for _ in range(40):
            loop.step()
        record = read_episode(self.pending + ".incomplete-read")
        self.assertIn("total-cash", record["reason"])
        self.assertEqual(record["order_due"], "")
        self.assertEqual(len(self.sent(RECONCILIATION)), 1)

    def test_a_reconciliation_whose_cash_is_never_read_with_an_order_due_stops_for_a_person(self):
        # With an order due the 2026-10-18 rule holds: three tries, then a stop.
        loop = self.cash_lost_after_the_reconnect()
        with mock.patch.object(loop, "_order_due", return_value="an input awaits the engine's reply"):
            with self.assertRaises(ReconcileIncomplete) as caught:
                for _ in range(40):
                    loop.step()
        self.assertIn("order is due", str(caught.exception))
        self.assertIn("total-cash", str(caught.exception))
        self.assertEqual(len(self.sent(RECONCILIATION)), 1)

    # -- a reading after the close that IBKR never finishes (docs/manual/ibkr-adapter.md, "What can go wrong") --
    def cut_off_after_the_close(self, loop, knob="end_positions"):
        """IBKR leaves the answer knob names unfinished in every reading after the close, and finishes it in every
        other read, so each reconcile succeeds. Returns the switch: clear() it and IBKR finishes the reading too."""
        cut = threading.Event()
        cut.set()
        read = loop._post_close_reading

        def reading(close, closes):
            setattr(self.fake, knob, not cut.is_set())
            try:
                return read(close, closes)
            finally:
                setattr(self.fake, knob, True)
        loop._post_close_reading = reading
        return cut

    def steps(self, loop, count, minutes=1):
        """count turns of the loop, the server's clock minutes on after each."""
        for _ in range(count):
            loop.step()
            self.wall += timedelta(minutes=minutes)

    def episode(self):
        return read_episode(self.pending + ".incomplete-read")

    def pages_at_60_minutes(self):
        """Whether the reporter pages from the record now (internal/report/incomplete_read.go)."""
        record = self.episode()
        return record is not None and (not record["start_known"] or self.wall - datetime.fromisoformat(
            record["started"]) >= timedelta(minutes=60))

    def started(self, knob="end_positions"):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        cut = self.cut_off_after_the_close(loop, knob)
        loop.start()
        return loop, cut

    def test_a_reading_after_the_close_cut_off_for_ever_pages_though_every_reconcile_succeeds(self):
        # AGENTS.md (fail closed and tell a person): the session is not
        # delivered, the link is made again and reconciled each time, and
        # only the episode record can make the reporter page.
        loop, _ = self.started()
        first = self.wall
        with self.assertLogs("ibkr", "INFO") as logs:
            self.steps(loop, 6, minutes=9)
            self.assertFalse(self.pages_at_60_minutes(), "not before 60 minutes")
            self.steps(loop, 2, minutes=9)
        said = "\n".join(logs.output)
        self.assertGreater(said.count("ibkr reconciled client_id="), 5, "setup: every reconcile succeeds")
        self.assertGreater(said.count("IBKR had not ended its positions"), 5, "setup: every reading is cut off")
        self.assertEqual(self.sent(ACCOUNT_SNAPSHOT), [], "the session is not delivered")
        self.assertTrue(self.pages_at_60_minutes(), "70 minutes of readings cut off and nothing pages")
        record = self.episode()
        self.assertEqual(datetime.fromisoformat(record["started"]), first)
        self.assertIn("after the close", record["reason"])
        self.assertIn("positions", record["reason"])
        self.assertEqual((record["deliveries_waiting"], record["order_due"]), ([], ""), "only the 60-minute page")

    def test_the_record_names_each_answer_ibkr_did_not_finish(self):
        for knob, named in (("end_open_orders", "open-orders"), ("end_summary", "account-values")):
            with self.subTest(knob=knob):
                self.setUp()
                loop, _ = self.started(knob)
                self.steps(loop, 2)
                self.assertIn("IBKR did not finish its " + named, self.episode()["reason"])

    def test_a_last_open_order_list_never_finished_is_recorded_too(self):
        loop, _ = self.started()
        loop._post_close_reading = type(loop)._post_close_reading.__get__(loop)  # the account reads are finished
        with mock.patch.object(loop_module, "collect_broker_orders",
                               side_effect=BrokerOrdersIncomplete(["open-orders"])):
            self.steps(loop, 2)
        self.assertIn("IBKR did not finish its open-orders", self.episode()["reason"])

    def test_a_link_that_goes_during_every_reading_after_the_close_is_recorded_too(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        marks = loop_module.read_marks

        def dropped(conn, con_ids):
            self.fake.drop()
            return marks(conn, con_ids)
        loop.start()
        with mock.patch.object(loop_module, "read_marks", side_effect=dropped):
            self.steps(loop, 4)
        self.assertEqual(self.sent(ACCOUNT_SNAPSHOT), [])
        self.assertIn("after the close", self.episode()["reason"])

    def test_a_finished_reading_after_the_close_ends_the_episode_and_delivers(self):
        loop, cut = self.started()
        self.steps(loop, 3)
        self.assertIsNotNone(self.episode())
        cut.clear()
        self.steps(loop, 3)
        self.assertIsNone(self.episode())
        self.assertEqual(len(self.sent(ACCOUNT_SNAPSHOT)), 1, "the session is delivered")

    def test_a_restart_keeps_the_episodes_start_through_a_good_reconcile(self):
        loop, _ = self.started()
        self.steps(loop, 4, minutes=10)
        before = self.episode()
        loop.close()
        loop = self.loop()
        cut = self.cut_off_after_the_close(loop)
        loop.start()
        self.assertTrue(loop.ready(), "setup: the restart's reconcile succeeds")
        self.assertEqual(self.episode(), before, "a good reconcile neither ends nor restarts the episode")
        self.steps(loop, 3, minutes=10)
        after = self.episode()
        self.assertEqual((after["started"], after["start_known"]), (before["started"], True),
                         "one episode: the reporter's page is keyed by its start, so it pages once")
        self.assertGreater(after["attempts"], before["attempts"])
        self.assertTrue(self.pages_at_60_minutes(), "the 60 minutes ran on through the restart")
        cut.clear()
        self.steps(loop, 3)
        self.assertIsNone(self.episode())

    def test_an_incomplete_reconnect_read_during_the_episode_neither_ends_nor_restarts_it(self):
        loop, cut = self.started()
        self.steps(loop, 5, minutes=1)
        started = self.episode()["started"]
        self.fake.drop()
        self.fake.end_positions = False  # the reconnect's own read now
        for _ in range(3):
            loop.conn.maintain()
            loop.reconcile()
        record = self.episode()
        self.assertEqual(record["started"], started)
        self.assertIn("after the close", record["reason"])
        self.assertIn("at a start or reconnect", record["reason"])
        self.assertLessEqual(loop._incomplete.remaining(), 60, "its back-off starts at 1 minute")
        self.fake.end_positions = True
        self.steps(loop, 75, minutes=0)
        record = self.episode()
        self.assertIsNotNone(record, "the good reconcile after it does not end the episode")
        self.assertEqual(record["started"], started)
        self.assertNotIn("at a start or reconnect", record["reason"], "the latest read is one after the close again")
        cut.clear()
        self.steps(loop, 3)
        self.assertIsNone(self.episode())

    def test_the_reconciliation_owed_after_a_reconnect_does_not_end_the_episode(self):
        # The engine holds a book, so each reconnect owes it a
        # reconciliation, read in full before the stream's reading.
        self.two_closes(between=self.cut_off_after_the_close)
        self.assertEqual(len(self.sent(ACCOUNT_SNAPSHOT)), 1, "setup: only THURSDAY is delivered")
        owed = [e for e in json.loads(Path(self.pending + OUTBOX_SUFFIX).read_text())
                if e["event_type"] == RECONCILIATION]
        self.assertGreater(len(owed), 2, "setup: the reconciliations owed are read in full, again and again")
        self.assertIn(CLOSE, self.episode()["reason"])
        self.assertGreater(self.episode()["attempts"], 2)

    def test_the_next_session_goes_on_with_the_episode_until_a_reading_is_finished(self):
        envelopes = session_envelopes([THURSDAY, FRIDAY])
        write_stream(self.folder, THURSDAY, [dict(e, sequence=n) for n, e in enumerate(envelopes[:2], 1)])
        loop = self.loop()
        cut = self.cut_off_after_the_close(loop)
        loop.start()
        self.steps(loop, 2)
        started = self.episode()["started"]
        self.wall += timedelta(days=1)
        write_stream(self.folder, FRIDAY, [dict(e, sequence=n) for n, e in enumerate(envelopes[2:], 1)])
        self.steps(loop, 2)
        record = self.episode()
        self.assertEqual(record["started"], started, "one incident, so no second page")
        self.assertIn(CLOSE, record["reason"], "the batch now goes through the next session")
        cut.clear()
        self.steps(loop, 3)
        self.assertIsNone(self.episode())
        self.assertEqual(len(self.sent(CLOSED)), 2, "both sessions are delivered")
        loop._incomplete.cut_off("at a later close was cut off")
        self.assertGreater(self.episode()["started"], started, "a new episode, so it pages again")

    def test_a_refused_reading_after_the_close_ends_the_episode_as_every_stop_does(self):
        loop, cut = self.started()
        self.steps(loop, 2)
        self.assertIsNotNone(self.episode())
        cut.clear()
        with mock.patch.object(loop, "_post_close_reading", side_effect=SnapshotRefused("not read in full")):
            with self.assertRaises(SnapshotRefused):
                self.steps(loop, 3)
        self.assertIsNone(self.episode(), "the exit pages; a later start never resumes the episode")

    def test_a_cut_off_that_cannot_be_recorded_stops_the_adapter(self):
        # Nothing is lost, the reading was cut off anyway, and the exit
        # pages where a record that is not there cannot.
        loop, _ = self.started()
        with mock.patch("incomplete_read._write_whole", side_effect=OSError(28, "no space")):
            with self.assertRaises(OSError):
                self.steps(loop, 2)
        self.assertEqual(self.sent(ACCOUNT_SNAPSHOT), [])

    def test_a_later_cut_off_that_cannot_be_recorded_stops_and_ends_the_episode(self):
        # ADR 0025, amended 2026-12-14, clarification 4: a start after a
        # stop never resumes an episode that may have paged already.
        loop, _ = self.started()
        self.steps(loop, 2)
        self.assertIsNotNone(self.episode())
        with mock.patch("incomplete_read._write_whole", side_effect=OSError(28, "no space")):
            with self.assertRaises(OSError):
                self.steps(loop, 2)
        self.assertIsNone(self.episode())

    def test_the_stop_for_an_unrecorded_cut_off_keeps_its_reason_when_the_record_cannot_be_removed(self):
        loop, _ = self.started()
        self.steps(loop, 2)
        with mock.patch("incomplete_read._write_whole", side_effect=OSError(28, "no space")), \
                mock.patch("incomplete_read.os.remove", side_effect=PermissionError(13, "denied")):
            with self.assertLogs("ibkr", "ERROR") as logs, self.assertRaises(OSError) as caught:
                self.steps(loop, 2)
        self.assertEqual(caught.exception.errno, 28)
        self.assertIn("could not be removed", "\n".join(logs.output))

    def test_a_record_that_cannot_be_removed_is_logged_and_never_discards_a_finished_reading(self):
        loop, cut = self.started()
        self.steps(loop, 2)
        cut.clear()
        remove = os.remove

        def stuck(path, *args, **kwargs):
            if str(path).endswith(".incomplete-read"):
                raise PermissionError(13, "denied")
            return remove(path, *args, **kwargs)
        with mock.patch("incomplete_read.os.remove", side_effect=stuck):
            with self.assertLogs("ibkr", "ERROR") as logs:
                self.steps(loop, 3)
        self.assertIn("could not be removed", "\n".join(logs.output))
        self.assertEqual(len(self.sent(ACCOUNT_SNAPSHOT)), 1, "the session is delivered")
        self.assertIsNotNone(self.episode(), "setup: the record stayed")
        self.fake.drop()
        with mock.patch("incomplete_read.os.remove", side_effect=stuck):
            with self.assertLogs("ibkr", "INFO") as logs:
                self.steps(loop, 3)
        said = "\n".join(logs.output)
        self.assertIn("ibkr reconciled client_id=", said, "setup: the reconnect's reconcile is good")
        self.assertIn("could not be removed", said, "tried again, and the adapter goes on")
        self.fake.drop()
        self.steps(loop, 3)
        self.assertIsNone(self.episode(), "the next good reconcile removed it")

    def test_a_record_that_cannot_be_removed_never_replaces_the_refusal(self):
        loop, cut = self.started()
        self.steps(loop, 2)
        with mock.patch.object(loop, "_post_close_reading", side_effect=SnapshotRefused("not read in full")), \
                mock.patch("incomplete_read.os.remove", side_effect=PermissionError(13, "denied")):
            with self.assertLogs("ibkr", "ERROR") as logs, self.assertRaises(SnapshotRefused):
                self.steps(loop, 3)
        self.assertIn("could not be removed", "\n".join(logs.output))

    def test_with_no_streams_folder_a_good_reconcile_clears_every_record(self):
        # No reading after the close is ever taken there, so nothing else could end the episode.
        loop, _ = self.started()
        self.steps(loop, 2)
        left = Path(self.pending + ".incomplete-read").read_text()
        loop.close()
        for text in (left, "{part"):
            with self.subTest(text=text):
                Path(self.pending + ".incomplete-read").write_text(text)
                bare = self.loop(streams_folder=None)
                bare.start()
                self.assertTrue(bare.ready(), "setup: the reconcile succeeds")
                self.assertFalse(Path(self.pending + ".incomplete-read").exists())
                bare.close()

    def changing_holdings(self, each):
        """loop.read_account with the quantity held changing at every read; each(n) runs before the nth."""
        read, count = loop_module.read_account, itertools.count(1)

        def changed(conn, **kwargs):
            n = next(count)
            each(n)
            reading = read(conn, **kwargs)
            return reading if reading.unended else reading._replace(positions={"SPY": n})
        return mock.patch.object(loop_module, "read_account", side_effect=changed)

    def test_a_reading_ibkr_finished_but_the_adapter_holds_ends_the_episode(self):
        for held in ("holdings", "stamp"):
            with self.subTest(held=held):
                self.setUp()
                loop, cut = self.started()
                self.steps(loop, 2)
                self.assertIsNotNone(self.episode())
                loop.conn.maintain()
                loop.reconcile()
                cut.clear()
                hold = (self.changing_holdings(lambda n: None) if held == "holdings"
                        else mock.patch.object(loop, "_not_as_of_close", return_value=None))
                with hold:
                    self.assertIsNone(loop._batch_reading(*self.batch()), "setup: the adapter holds the reading")
                self.assertIsNone(self.episode(), "IBKR answered in full")

    def batch(self):
        return datetime.fromisoformat(CLOSE), {"SPY": Decimal(str(OFFICIAL))}

    def test_a_reading_cut_off_after_a_finished_attempt_keeps_the_episode(self):
        # Every attempt but the last is finished and overtaken: ending the
        # episode at the first would start the 60 minutes again each time.
        loop, cut = self.started()
        self.steps(loop, 2)
        started = self.episode()["started"]
        loop.conn.maintain()
        loop.reconcile()
        cut.clear()

        def each(n):
            self.fake.end_positions = n < 3  # the second attempt's first read is never ended
        with self.changing_holdings(each):
            loop._post_close_reading = type(loop)._post_close_reading.__get__(loop)
            self.assertIsNone(loop._batch_reading(*self.batch()))
        self.assertEqual(self.episode()["started"], started)
        self.assertEqual(self.episode()["attempts"], 3)

    def test_a_wait_with_no_reading_taken_neither_counts_nor_ends_the_episode_and_the_reason_names_it(self):
        # Nothing shows IBKR answers in full: after each reconnect an
        # execution it replays can await its commission for a turn.
        loop, _ = self.started()
        self.steps(loop, 2)
        before = self.episode()
        loop.conn.maintain()
        loop.reconcile()
        loop._held_for = date(2027, 1, 19)
        for wait, named in (
                (mock.patch.object(loop.reports, "awaiting_commission", return_value=True),
                 "an execution awaits its commission"),
                (mock.patch.object(loop, "_held_for_later_close", return_value=True),
                 "the batch is held for session 2027-01-19's closes file"),
                (mock.patch.object(loop, "_awaits_proof", return_value=True),
                 "the batch waits for the Flex reader's executions proof until ")):
            with wait, self.subTest(named=named):
                self.assertIsNone(loop._batch_reading(*self.batch()))
                after = self.episode()
                self.assertTrue(after["reason"].startswith(before["reason"] + "; no reading is taken now: " + named),
                                after["reason"])
                self.assertEqual(dict(after, reason=""), dict(before, reason=""), "no read counted, the start kept")
        loop._batch_reading(*self.batch())
        self.assertEqual(self.episode()["reason"], before["reason"], "a reading is taken again, and cut off")

    def test_a_batch_held_for_the_next_session_after_a_cut_off_pages_once_naming_the_hold(self):
        loop, cut = self.started()
        self.steps(loop, 2)
        started = self.episode()["started"]
        self.wall = datetime(2027, 1, 15, 21, 30, tzinfo=timezone.utc)  # after the next session's close
        self.steps(loop, 5)
        record = self.episode()
        self.assertEqual(record["started"], started)
        self.assertIn("no reading is taken now: the batch is held for session 2027-01-15's closes file",
                      record["reason"])
        self.assertTrue(self.pages_at_60_minutes())
        loop.close()
        again = self.loop()
        self.cut_off_after_the_close(again)
        again.start()
        self.steps(again, 2)
        self.assertEqual(self.episode(), record, "a restart into the same hold changes nothing")

    def test_a_wait_with_no_episode_writes_no_record(self):
        loop, cut = self.started()
        cut.clear()
        with mock.patch.object(loop.reports, "awaiting_commission", return_value=True):
            self.steps(loop, 2)
        self.assertIsNone(self.episode())

    def test_a_wait_that_cannot_be_recorded_is_logged_and_the_adapter_goes_on_with_the_earlier_record(self):
        # The earlier record stays whole, so it still pages at 60 minutes;
        # a stop would remove it.
        loop, cut = self.started()
        self.steps(loop, 2)
        path = Path(self.pending + ".incomplete-read")
        before = path.read_bytes()
        replace = os.replace

        def full(src, dst, *args, **kwargs):
            if str(dst) == str(path):
                raise OSError(28, "no space")
            return replace(src, dst, *args, **kwargs)
        with mock.patch.object(loop.reports, "awaiting_commission", return_value=True):
            with mock.patch("os.replace", side_effect=full), self.assertLogs("ibkr", "ERROR") as logs:
                self.steps(loop, 3)
            self.assertEqual(path.read_bytes(), before)
            self.steps(loop, 1)
            self.assertIn("no reading is taken now: an execution awaits its commission", self.episode()["reason"],
                          "the disk works again, so the same wait is named")
        said = [line for line in logs.output if "incomplete-read record" in line]
        self.assertEqual(len(said), 1, logs.output)
        self.assertIn("an execution awaits its commission", said[0])
        self.assertIn("the adapter goes on", said[0])
        self.assertNotIn("nobody would be told", said[0])
        self.wall += timedelta(minutes=60)
        self.assertTrue(self.pages_at_60_minutes())
        cut.clear()
        self.steps(loop, 3)
        self.assertEqual(len(self.sent(ACCOUNT_SNAPSHOT)), 1, "the session is delivered once a reading is finished")
        self.assertIsNone(self.episode())

    def test_a_cut_off_inside_the_nightly_restart_window_is_not_counted(self):
        loop, _ = self.started()
        with mock.patch.object(loop.conn, "in_nightly_restart", return_value=True):
            loop.step()
        self.assertIsNone(self.episode())

    # -- a reconciliation owed after a reconnect that IBKR never finishes (docs/manual/ibkr-adapter.md, "What can go wrong") --
    def cut_off_when_owed(self, loop, knob="end_positions"):
        """IBKR leaves the answer knob names unfinished in every reading for the reconciliation owed, and finishes it
        in every other read. Returns the switch: clear() it and IBKR finishes that reading too."""
        cut = threading.Event()
        cut.set()
        read = loop._read_reconciliation

        def reading():
            setattr(self.fake, knob, not cut.is_set())
            try:
                return read()
            finally:
                setattr(self.fake, knob, True)
        loop._read_reconciliation = reading
        return cut

    def owed_and_cut_off(self, knob="end_positions"):
        """A run whose engine holds a book, reconnected, with the reconciliation owed cut off from now on."""
        loop = self.deliver()
        self.assertEqual(len(self.sent(RECONCILIATION)), 1, "setup: the engine holds a book")
        self.assertIsNone(self.episode(), "setup: no episode")
        cut = self.cut_off_when_owed(loop, knob)
        self.fake.drop()
        return loop, cut

    def test_a_reconciliation_owed_cut_off_for_ever_pages_though_every_reconnect_succeeds(self):
        # AGENTS.md (fail closed and tell a person): the engine is never
        # given the reconciliation, nothing of a new session goes to it, and
        # the link is made again and matched each time.
        loop, _ = self.owed_and_cut_off()
        with self.assertLogs("ibkr", "INFO") as logs:
            self.steps(loop, 1)
            self.steps(loop, 6, minutes=9)
            early = self.pages_at_60_minutes()
            self.steps(loop, 2, minutes=9)
        said = "\n".join(logs.output)
        self.assertGreater(said.count("ibkr reconciled client_id="), 5, "setup: every reconnect succeeds")
        self.assertGreater(said.count("IBKR had not ended its positions"), 5, "setup: every reading owed is cut off")
        self.assertEqual(len(self.sent(RECONCILIATION)), 1, "the reconciliation owed is never sent")
        self.assertTrue(self.pages_at_60_minutes(), "over 60 minutes of readings cut off, the adapter runs on, and "
                                                    "no record makes the reporter page")
        self.assertFalse(early, "not before 60 minutes")

    def test_the_record_of_a_reconciliation_owed_names_what_was_cut_off_and_the_delivery_behind_it(self):
        # ADR 0025, amended 2026-12-14, clarification 3: an incomplete
        # reconnect read, so a delivery waiting behind it is named, from the
        # second cut-off in a row (clarification of 2026-12-15).
        for knob, named in (("end_positions", "positions"), ("end_open_orders", "open-orders"),
                            ("end_summary", "account-values")):
            with self.subTest(knob=knob):
                self.setUp()
                loop, _ = self.owed_and_cut_off(knob)
                self.steps(loop, 2)
                record = self.episode()
                self.assertEqual(record["reason"], "the reconciliation owed after the start or reconnect was cut off: "
                                                   "IBKR did not finish its " + named)
                self.assertEqual(record["deliveries_waiting"], [])
                # An open-order list not completed counts as an order due (2026-12-14, clarification 1).
                self.assertEqual(record["order_due"], "IBKR's open orders in the account read were not read"
                                 if knob == "end_open_orders" else "")
        with mock.patch.object(loop.delivery, "waiting", return_value=["stream file synthetic"]):
            self.steps(loop, 2)
        self.assertEqual(self.episode()["deliveries_waiting"], ["stream file synthetic"])

    def test_one_cut_off_names_no_delivery_and_the_second_in_a_row_names_it(self):
        # ADR 0025, clarification of 2026-12-15: one brief cut-off
        # that recovers pages nobody at once; the 60-minute page is unchanged.
        loop, cut = self.owed_and_cut_off()

        def until(attempts):
            for _ in range(10):
                if self.episode() is not None and self.episode()["attempts"] >= attempts:
                    break
                self.steps(loop, 1)
            self.assertEqual(self.episode()["attempts"], attempts, "setup")
            return self.episode()
        with mock.patch.object(loop.delivery, "waiting", return_value=["stream file synthetic"]):
            first = until(1)
            self.assertEqual(first["deliveries_waiting"], [])
            second = until(2)
            self.assertEqual(second["deliveries_waiting"], ["stream file synthetic"])
            self.assertEqual(second["started"], first["started"])
            self.assertFalse(self.pages_at_60_minutes())
            self.wall = datetime.fromisoformat(first["started"]) + timedelta(minutes=60)
            self.assertTrue(self.pages_at_60_minutes(), "60 minutes from the first cut-off")
            with mock.patch.object(loop.delivery, "deliver"):
                cut.clear()
                self.steps(loop, 3)
                self.assertIsNone(self.episode(), "setup: the reconciliation is finished")
                cut.set()
                self.fake.drop()
                self.assertEqual(until(1)["deliveries_waiting"], [], "a finished reading starts the count again")

    def test_a_link_that_goes_during_the_reading_owed_is_recorded_too(self):
        loop, cut = self.owed_and_cut_off()
        cut.clear()
        read = loop_module.read_account

        def dropped(conn):
            reading = read(conn)
            if loop._reconciliation_due:
                self.fake.drop()
                conn.pump(0)
            return reading
        with mock.patch.object(loop_module, "read_account", side_effect=dropped):
            self.steps(loop, 4)
        self.assertEqual(len(self.sent(RECONCILIATION)), 1)
        self.assertIn("was cut off: the link to IB Gateway went", self.episode()["reason"])

    def test_a_finished_reconciliation_ends_the_episode_its_cut_offs_began(self):
        loop, cut = self.owed_and_cut_off()
        self.steps(loop, 2, minutes=10)
        first = self.episode()
        self.steps(loop, 3, minutes=10)
        record = self.episode()
        self.assertGreater(record["attempts"], first["attempts"])
        self.assertEqual(record["started"], first["started"], "the start is kept across the cut-offs")
        self.assertGreater(record["last_read"], first["last_read"])
        cut.clear()
        self.steps(loop, 3)
        self.assertIsNone(self.episode())
        self.assertEqual(len(self.sent(RECONCILIATION)), 2, "the reconciliation is sent")

    def test_a_recorded_reconciliation_goes_on_though_its_episodes_record_cannot_be_removed(self):
        # ADR 0025, "How it is built": the failure is logged and stops nothing. The removal is tried again at the
        # next recorded reconciliation, and not at a good reconcile that still owes one.
        loop, cut = self.owed_and_cut_off()
        self.steps(loop, 3, minutes=10)
        old = self.episode()
        cut.clear()
        with mock.patch.object(loop._incomplete, "_clear", wraps=loop._incomplete._clear) as tried:
            remove = os.remove

            def stuck(path, *args, **kwargs):
                if str(path).endswith(".incomplete-read"):
                    raise PermissionError(13, "denied")
                return remove(path, *args, **kwargs)
            with mock.patch("incomplete_read.os.remove", side_effect=stuck), self.assertLogs("ibkr", "ERROR") as logs:
                self.steps(loop, 3)
            self.assertIn("could not be removed", "\n".join(logs.output))
            self.assertEqual(len(self.sent(RECONCILIATION)), 2, "the reconciliation is sent")
            self.assertEqual(self.episode(), old, "setup: the record stayed")
            before = tried.call_count
            cut.set()
            self.fake.drop()
            self.steps(loop, 2, minutes=10)
            self.assertEqual(tried.call_count, before, "a reconcile that still owes the reconciliation ends nothing")
        record = self.episode()
        self.assertGreater(record["started"], old["last_read"], "a new episode, so its own 60 minutes and page")
        cut.clear()
        self.steps(loop, 3)
        self.assertIsNone(self.episode())
        self.assertEqual(len(self.sent(RECONCILIATION)), 3)

    def test_a_restart_keeps_the_start_of_an_episode_of_reconciliations_cut_off(self):
        loop, _ = self.owed_and_cut_off()
        self.steps(loop, 4, minutes=10)
        before = self.episode()
        loop.close()
        loop = self.loop()
        cut = self.cut_off_when_owed(loop)
        loop.start()
        self.assertTrue(loop.ready(), "setup: the restart's reconcile succeeds")
        self.assertEqual(self.episode(), before, "a good reconcile with the reconciliation still owed ends nothing")
        self.steps(loop, 3, minutes=10)
        after = self.episode()
        self.assertEqual((after["started"], after["start_known"]), (before["started"], True))
        self.assertGreater(after["attempts"], before["attempts"])
        self.assertTrue(self.pages_at_60_minutes(), "the 60 minutes ran on through the restart")
        cut.clear()
        self.steps(loop, 3)
        self.assertIsNone(self.episode())

    # -- with an order due, three tries of the reconciliation owed, then a stop (ADR 0025, amended 2026-12-14,
    # clarification 1) --
    DUE = "an input awaits the engine's reply, which may release an order"

    def cut_offs(self, loop, count, limit=20):
        """Turns until the reconciliation owed has been cut off count more times; a stop raises through it."""
        before = (self.episode() or {"attempts": 0})["attempts"]
        for _ in range(limit):
            self.steps(loop, 1)
            if (self.episode() or {"attempts": 0})["attempts"] >= before + count:
                return self.episode()
        self.fail("setup: not cut off {} times in {} turns".format(count, limit))

    def stopped_at_the_third(self, loop):
        """The stop the next cut-off brings: its reason, with nothing sent and the episode ended."""
        with self.assertRaises(ReconcileIncomplete) as caught, self.assertLogs("ibkr", "INFO") as logs:
            self.steps(loop, 8)
        self.assertEqual("\n".join(logs.output).count("attempt 3 of 3"), 1)
        self.assertNotIn("attempt 2 of 3", "\n".join(logs.output), "setup: the first two were before")
        self.assertIsNone(self.episode(), "a stop ends the episode; the exit pages")
        self.assertEqual(len(self.sent(RECONCILIATION)), 1, "the reconciliation owed is never sent")
        self.assertIn("tried 3 times in a row and the adapter stops for a person", str(caught.exception))
        self.assertIn("the reconciliation owed after the start or reconnect was cut off: ", str(caught.exception))
        return str(caught.exception)

    def test_a_reconciliation_owed_cut_off_three_times_with_an_order_due_stops_for_a_person(self):
        # The link is made again and matched in full between the tries: that is not the reading owed, so it does
        # not start the count again.
        loop, _ = self.owed_and_cut_off()
        with mock.patch.object(loop, "_order_due", return_value=self.DUE):
            first = self.cut_offs(loop, 1)
            self.assertEqual((first["attempts"], first["order_due"]), (1, self.DUE))
            self.assertEqual(self.cut_offs(loop, 1)["order_due"], self.DUE)
            said = self.stopped_at_the_third(loop)
        self.assertIn("IBKR did not finish its positions; an order is due ({})".format(self.DUE), said)

    def test_an_open_order_list_cut_off_is_an_order_due_so_the_third_stops(self):
        # Clarification 1: an open-order list not completed counts as an order due, though the list of the
        # reconcile just before it was read in full and shows none.
        loop, _ = self.owed_and_cut_off("end_open_orders")
        self.assertIn("open orders", self.cut_offs(loop, 2)["order_due"])
        self.assertIn("IBKR did not finish its open-orders", self.stopped_at_the_third(loop))

    def test_a_link_that_goes_during_each_reading_owed_leaves_the_open_orders_unread_so_the_third_stops(self):
        loop, cut = self.owed_and_cut_off()
        cut.clear()
        read = loop_module.read_account

        def dropped(conn):
            if loop._reconciliation_due and loop.ready():
                self.fake.drop()
            return read(conn)
        with mock.patch.object(loop_module, "read_account", side_effect=dropped):
            self.assertIn("open orders", self.cut_offs(loop, 2)["order_due"])
            self.stopped_at_the_third(loop)

    def test_with_no_order_due_no_number_of_cut_offs_stops_the_adapter(self):
        loop, _ = self.owed_and_cut_off()
        record = self.cut_offs(loop, 7)
        self.assertEqual(record["order_due"], "")
        self.assertFalse(self.pages_at_60_minutes())
        self.wall = datetime.fromisoformat(record["started"]) + timedelta(minutes=60)
        self.assertTrue(self.pages_at_60_minutes())

    def test_a_finished_reconciliation_between_cut_offs_starts_the_three_tries_again(self):
        loop, cut = self.owed_and_cut_off()
        with mock.patch.object(loop, "_order_due", return_value=self.DUE), \
                mock.patch.object(loop.delivery, "deliver"), mock.patch.object(loop, "_drain"):
            self.cut_offs(loop, 2)
            cut.clear()
            self.steps(loop, 3)
            self.assertFalse(loop._reconciliation_due, "setup: the reconciliation is finished")
            cut.set()
            self.fake.drop()
            self.assertEqual(self.cut_offs(loop, 2)["attempts"], 2, "two more, and the adapter runs on")
            self.stopped_at_the_third(loop)

    def test_an_order_due_is_judged_afresh_at_every_cut_off(self):
        # Clarification 2: judged afresh at every read. A cut-off with none due is not one of three in a row.
        loop, _ = self.owed_and_cut_off()
        with mock.patch.object(loop, "_order_due", return_value=self.DUE) as due:
            self.cut_offs(loop, 2)
            due.return_value = ""
            self.assertEqual(self.cut_offs(loop, 1)["order_due"], "")
            due.return_value = self.DUE
            self.cut_offs(loop, 2)
            self.stopped_at_the_third(loop)

    def test_a_reading_owed_left_unread_and_two_cut_off_are_three_in_a_row(self):
        # One reading, tried three times in a row: how each was left incomplete does not matter.
        loop, cut = self.owed_and_cut_off()
        cut.clear()
        read = loop_module.read_account

        def cash_unread(conn):
            reading = read(conn)
            return reading._replace(unread=reading.unread | {"total-cash"}) if loop._reconciliation_due else reading
        with mock.patch.object(loop, "_order_due", return_value=self.DUE):
            with mock.patch.object(loop_module, "read_account", side_effect=cash_unread):
                for _ in range(8):
                    if loop.ready() and loop._reconciliation_due:
                        loop._send_reconciliation()
                    if self.episode() is not None:
                        break
                    loop.conn.maintain()
                    loop.conn.pump(0)
                    if loop.conn.connected and loop.conn.needs_reconciliation:
                        with mock.patch.object(loop_module, "read_account", side_effect=read):
                            loop.reconcile()
            self.assertIn("could not be read", self.episode()["reason"])
            self.assertEqual(self.episode()["attempts"], 1)
            cut.set()
            self.cut_offs(loop, 1)
            self.stopped_at_the_third(loop)

    def test_the_nightly_restart_window_starts_the_three_tries_again(self):
        # docs/manual/ibkr-adapter.md, "Nightly Gateway restart": the wait resets the read budgets.
        loop, _ = self.owed_and_cut_off()
        with mock.patch.object(loop, "_order_due", return_value=self.DUE):
            self.cut_offs(loop, 2)
            with mock.patch.object(loop.conn, "wait_for_nightly_restart", return_value=True):
                loop._wait_for_nightly_reconcile(ReconcileIncomplete("synthetic"))
            self.cut_offs(loop, 2)
            self.stopped_at_the_third(loop)

    def test_a_restart_starts_the_three_tries_again_and_keeps_the_episode(self):
        loop, _ = self.owed_and_cut_off()
        with mock.patch.object(loop, "_order_due", return_value=self.DUE):
            before = self.cut_offs(loop, 2)
        loop.close()
        loop = self.loop()
        self.cut_off_when_owed(loop)
        with mock.patch.object(loop, "_order_due", return_value=self.DUE):
            loop.start()
            after = self.cut_offs(loop, 2)
            self.assertEqual((after["started"], after["attempts"]), (before["started"], 4))
            self.stopped_at_the_third(loop)

    def test_incomplete_reconciles_before_a_good_one_are_not_counted_with_the_cut_offs_after_it(self):
        loop, _ = self.owed_and_cut_off()
        loop._incomplete_due_reads = 2  # two start-up reads left incomplete with an order due, then a good one
        with mock.patch.object(loop, "_order_due", return_value=self.DUE):
            self.cut_offs(loop, 2)
            self.stopped_at_the_third(loop)

    def test_a_reconciliation_cut_off_during_an_after_close_episode_joins_it_and_its_finish_does_not_end_it(self):
        loop, cut = self.owed_and_cut_off()
        loop._incomplete.cut_off("at C was cut off")
        started = self.episode()["started"]
        self.wall += timedelta(minutes=1)
        self.steps(loop, 2)
        record = self.episode()
        self.assertEqual(record["started"], started)
        self.assertTrue(record["reason"].startswith("the reading after the close at C was cut off; since then, at a "
                                                    "start or reconnect: the reconciliation owed"), record["reason"])
        cut.clear()
        self.steps(loop, 3)
        self.assertEqual(len(self.sent(RECONCILIATION)), 2, "setup: the reconciliation is finished and sent")
        self.assertEqual(self.episode()["started"], started, "only a finished reading after the close ends it")

    def test_a_reconciliation_cut_off_that_cannot_be_recorded_stops_the_adapter(self):
        loop, _ = self.owed_and_cut_off()
        self.steps(loop, 2)
        self.assertIsNotNone(self.episode())
        with mock.patch("incomplete_read._write_whole", side_effect=OSError(28, "no space")):
            with self.assertRaises(OSError):
                self.steps(loop, 2)
        self.assertIsNone(self.episode(), "the exit pages; a later start never resumes the episode")

    def test_a_reconciliation_cut_off_inside_the_nightly_restart_window_is_not_counted(self):
        loop, _ = self.owed_and_cut_off()
        for _ in range(5):
            loop.conn.pump(0)
            loop.conn.maintain()
            if loop.conn.connected and loop.conn.needs_reconciliation:
                loop.reconcile()
            if loop._reconciliation_due:
                break
        self.assertTrue(loop.ready() and loop._reconciliation_due, "setup: matched, the reconciliation owed")
        with mock.patch.object(loop.conn, "in_nightly_restart", return_value=True), \
                self.assertLogs("ibkr", "INFO") as logs:
            self.assertFalse(loop._send_reconciliation())
        self.assertIn("IBKR had not ended its positions", "\n".join(logs.output), "setup: the reading is cut off")

    # -- the wall clock is judged at every step while an episode is open (ADR 0025, amended 2026-12-14,
    # clarification 4: a step back never delays the 60-minute page) --
    def measured_minutes(self, loop, count, back_at=None):
        """count turns of the loop a minute apart on both clocks, the server's stepped back 30 minutes after back_at
        of them. Returns the turn after which the reporter would page, None when none would."""
        for n in range(1, count + 1):
            self.wall += timedelta(minutes=1)
            loop._monotonic.now += 60
            if n == back_at:
                self.wall -= timedelta(minutes=30)
            loop.step()
            if self.pages_at_60_minutes():
                return n
        return None

    def open_episode(self, **settings):
        """A started adapter whose last reading after the close was cut off now, its link then made again and matched.
        No heartbeat is due, so the turns a minute apart never drop the link."""
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop(heartbeat_interval=86400.0, **settings)
        cut = self.cut_off_after_the_close(loop)
        loop.start()
        loop.step()
        self.assertIsNotNone(self.episode(), "setup: an episode is open")
        cut.clear()
        loop.conn.maintain()
        loop.reconcile()
        self.assertTrue(loop.ready(), "setup: the link is made again and matched")
        return loop

    def link_lost(self, loop):
        loop.conn._apply_error(1100)
        self.assertFalse(loop.ready(), "setup: the link is down")

    def test_a_clock_step_back_while_the_link_is_down_never_delays_the_page(self):
        loop = self.open_episode(restore_timeout=86400.0)
        before = self.episode()
        self.link_lost(loop)
        self.assertEqual(self.measured_minutes(loop, 95, back_at=40), 60)
        self.assertFalse(loop.ready(), "setup: the link was down throughout")
        self.assertEqual(self.episode(), dict(before, start_known=False), "only the mark: no read is counted")

    def test_a_clock_step_back_while_a_reconciliation_owed_waits_never_delays_the_page(self):
        loop = self.open_episode()
        before = self.episode()
        loop._reconciliation_due = True
        with mock.patch.object(loop.reports, "awaiting_commission", return_value=True):
            self.assertEqual(self.measured_minutes(loop, 95, back_at=40), 60)
        self.assertTrue(loop.ready() and loop._reconciliation_due, "setup: the reconciliation was owed throughout")
        self.assertEqual(self.episode(), dict(before, start_known=False), "only the mark: no read is counted")

    def owed_after_a_cut_off(self):
        """An adapter whose reading for the reconciliation owed was cut off, its link then made again and matched, with
        IBKR finishing every answer from now on."""
        loop, cut = self.owed_and_cut_off()
        for _ in range(5):
            if self.episode() is not None:
                break
            loop.step()
        self.assertIn("the reconciliation owed", self.episode()["reason"], "setup: an episode is open")
        cut.clear()
        loop.conn.maintain()
        loop.reconcile()
        self.assertTrue(loop.ready() and loop._reconciliation_due, "setup: matched, the reconciliation owed")
        # No heartbeat falls due, so the turns a minute apart never drop the link.
        no_heartbeat = mock.patch.object(loop.conn, "check_heartbeat")
        no_heartbeat.start()
        self.addCleanup(no_heartbeat.stop)
        return loop

    def test_a_clock_step_back_after_an_owed_cut_off_while_a_commission_is_awaited_never_delays_the_page(self):
        loop = self.owed_after_a_cut_off()
        before = self.episode()
        with mock.patch.object(loop.reports, "awaiting_commission", return_value=True):
            self.assertEqual(self.measured_minutes(loop, 95, back_at=40), 60)
        self.assertTrue(loop.ready() and loop._reconciliation_due, "setup: the reconciliation was owed throughout")
        self.assertEqual(self.episode(), dict(before, start_known=False), "only the mark: no read is counted")

    def test_a_clock_step_back_after_an_owed_cut_off_while_the_account_keeps_changing_never_delays_the_page(self):
        loop = self.owed_after_a_cut_off()
        before = self.episode()
        with mock.patch.object(loop, "_activity", side_effect=itertools.count()), \
                self.assertLogs("ibkr", "INFO") as logs:
            self.assertEqual(self.measured_minutes(loop, 95, back_at=40), 60)
        self.assertGreaterEqual("\n".join(logs.output).count("an order report or execution arrived during its read"),
                                59, "setup: every reading was discarded")
        self.assertTrue(loop.ready() and loop._reconciliation_due, "setup: the reconciliation was owed throughout")
        self.assertEqual(self.episode(), dict(before, start_known=False), "only the mark: no read is counted")

    def test_a_clock_step_back_in_one_long_wait_to_connect_never_delays_the_page(self):
        # The nightly restart window is waited out inside one step
        # (Connection.wait_for_nightly_restart).
        self.wall = datetime(2026, 10, 17, 3, 20, tzinfo=timezone.utc)  # 20 minutes before the window, which is 80 long
        loop = self.open_episode()
        paged = []

        def sleep(seconds):
            loop._monotonic.now += seconds
            self.wall += timedelta(seconds=seconds)
            if not paged and self.pages_at_60_minutes():
                paged.append(loop._monotonic.now - began)
        loop.conn._sleep = sleep
        began = loop._monotonic.now
        loop._monotonic.now += 50 * 60
        self.wall += timedelta(minutes=50 - 25)  # stepped back 25 minutes: 03:45, inside the window, after the read
        loop.conn.drop("synthetic")
        self.fake.connect_behaviours = ["refused"]
        loop.step()
        self.assertGreater(loop._monotonic.now - began, 120 * 60, "setup: one step waited the window out")
        self.assertTrue(paged, "nothing paged through the wait")
        self.assertLess(paged[0], 60 * 60 + 5)

    def test_the_clock_judged_at_every_step_writes_and_says_nothing_until_the_mark_is_needed_and_then_once(self):
        loop = self.open_episode(restore_timeout=86400.0)
        self.link_lost(loop)
        with mock.patch("incomplete_read._write_whole", side_effect=AssertionError("written")), \
                self.assertNoLogs("ibkr", "WARNING"):
            self.measured_minutes(loop, 30)
        self.wall -= timedelta(minutes=90)
        with self.assertLogs("ibkr", "WARNING") as logs:
            loop.step()
            self.assertFalse(self.episode()["start_known"], "before the latest read: at once")
            with mock.patch("incomplete_read._write_whole", side_effect=AssertionError("written again")):
                self.measured_minutes(loop, 1)
        self.assertEqual(len(logs.output), 1, logs.output)

    def test_with_no_episode_the_judging_of_the_clock_creates_nothing(self):
        loop = self.loop(heartbeat_interval=86400.0, restore_timeout=86400.0)
        loop.start()
        self.link_lost(loop)
        self.assertIsNone(self.measured_minutes(loop, 70, back_at=10))
        self.assertIsNone(self.episode())

    # -- the final reads (ADR 0019: one cutoff) -------------------------------
    def test_a_conflicting_last_list_withholds_even_a_read_time_snapshot(self):
        sell = order(client_id=12, action="SELL", order_ref="")
        rows = [(7, contract(), sell, SimpleNamespace(status=s)) for s in ("Submitted", "Cancelled")]
        for ended in (False, True):
            with self.subTest(executions_ended=ended):
                self.setUp()
                loop = self.loop()
                loop.start()
                write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
                self.fake.open_order_answers = [[], [], rows]
                self.fake.end_executions = ended
                loop.step()
                self.assertEqual(self.fake.open_order_answers, [])
                self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])
                self.assertEqual(self.sent(ACCOUNT_SNAPSHOT), [])
                self.assertEqual(loop.outbox.load(), [])
                self.assertTrue(loop.ready())
                self.assertIn("order:12:7", self.episode()["reason"])
                self.fake.end_executions = True
                loop.step()
                broker, = self.sent(BROKER_SNAPSHOT_TYPE)
                self.assertTrue(broker["payload"]["as_of_close"])
                self.assertIsNone(self.episode())

    def test_a_last_list_unlike_the_account_reads_withholds_the_snapshot(self):
        # ADR 0019, one cutoff: the snapshot's working orders are the last list's, sells sized on them included.
        def sell(quantity="10", status="Submitted"):
            return (7, contract(), order(client_id=12, action="SELL", order_ref="", total_quantity=quantity),
                    SimpleNamespace(status=status))
        cases = {
            "a sell only in the last list": ([], [], [sell()]),
            "a sell the last list shows finished": ([sell()], [sell()], [sell(status="Cancelled")]),
            "a sell the last list shows larger": ([sell()], [sell()], [sell("20")]),
        }
        for name, answers in cases.items():
            for ended in (True, False):
                with self.subTest(case=name, executions_ended=ended):
                    self.setUp()
                    loop = self.loop()
                    loop.start()
                    write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
                    self.fake.open_order_answers = list(answers)
                    self.fake.end_executions = ended
                    loop.step()
                    self.assertEqual(self.fake.open_order_answers, [])
                    self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])
                    self.assertEqual(loop.outbox.load(), [])
                    self.assertTrue(loop.ready())
                    self.assertIn("order:12:7", self.episode()["reason"])

    def test_lists_ended_early_by_a_stray_end_withhold_the_snapshot(self):
        # ADR 0019 (a list not read in full is unread): an end that is no list's own ends each list before its
        # rows, so the account reads and the last list miss the sell alike and agree; the stray count shows it.
        sell = (7, contract(), order(client_id=12, action="SELL", order_ref=""), SimpleNamespace(status="Submitted"))
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        self.fake.open_orders = [sell]
        ask = self.fake.req_all_open_orders

        def ended_early():
            self.fake.callbacks.open_order_end()
            ask()

        with mock.patch.object(self.fake, "req_all_open_orders", ended_early):
            loop.step()
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])
        self.assertEqual(self.sent(ACCOUNT_SNAPSHOT), [])
        self.assertEqual(loop.outbox.load(), [])
        self.assertTrue(loop.ready())
        self.assertIn("open-order list", self.episode()["reason"])

    def test_lists_shifted_by_an_end_with_the_evidence_after_the_last_list_withhold_the_snapshot(self):
        # ADR 0019 (a list not read in full is unread): one early end shifts every list of the attempt by one end,
        # so each list ends on the one before's end and every list loses the sell; the rows and the last list's own
        # end arrive only after the last list, so the link is pumped quiet before the lists are judged.
        sell = (7, contract(), order(client_id=12, action="SELL", order_ref=""), SimpleNamespace(status="Submitted"))
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        self.fake.open_orders = [sell]
        self.fake.shift_by_one_end = True
        loop.step()
        self.assertFalse(self.fake.shift_by_one_end, "the attempt never read its last list")
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])
        self.assertEqual(self.sent(ACCOUNT_SNAPSHOT), [])
        self.assertEqual(loop.outbox.load(), [])
        self.assertTrue(loop.ready())
        self.assertIn("with no list outstanding", self.episode()["reason"])

    def test_a_link_lost_while_pumped_quiet_after_the_last_list_sends_no_snapshot(self):
        # ADR 0019 (one cutoff): the link going while the last list's late messages are awaited voids the reading.
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        resync, dropped = loop.conn.resync_open_orders, []

        def lost_while_pumped():
            if not dropped:
                dropped.append(True)
                self.fake.drop()
            return resync()

        with mock.patch.object(loop.conn, "resync_open_orders", lost_while_pumped):
            loop.step()
        self.assertEqual(dropped, [True], "the snapshot never pumped the link quiet")
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])
        self.assertEqual(self.sent(ACCOUNT_SNAPSHOT), [])
        self.assertEqual(loop.outbox.load(), [])

    def test_a_link_never_quiet_after_the_last_list_is_dropped_and_sends_no_snapshot(self):
        # ADR 0019 (a list not read in full is unread): the pump is bounded; a link never quiet is dropped.
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))

        def tick():
            loop._monotonic.now += 1.5
        self.fake.never_quiet_after_executions = tick
        loop.step()
        self.assertIsNone(self.fake.never_quiet_after_executions, "the attempt never read its last list")
        self.assertEqual(loop.conn.last_drop_reason, "open-orders-never-quiet")
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])
        self.assertEqual(self.sent(ACCOUNT_SNAPSHOT), [])
        self.assertEqual(loop.outbox.load(), [])

    def test_a_stray_end_during_the_first_read_alone_withholds_the_snapshot(self):
        # ADR 0019 (a list not read in full is unread): the next ask pumps the link quiet, so the later lists are
        # clean and agree; only the stray count since the attempt's first read shows the first read was touched.
        sell = (7, contract(), order(client_id=12, action="SELL", order_ref=""), SimpleNamespace(status="Submitted"))
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        self.fake.open_orders = [sell]
        ask, asked = self.fake.req_all_open_orders, []

        def stray_once():
            ask()
            if not asked:
                asked.append(True)
                self.fake.callbacks.open_order_end()

        with mock.patch.object(self.fake, "req_all_open_orders", stray_once):
            loop.step()
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])
        self.assertEqual(self.sent(ACCOUNT_SNAPSHOT), [])
        self.assertEqual(loop.outbox.load(), [])
        self.assertTrue(loop.ready())
        self.assertIn("with no list outstanding", self.episode()["reason"])

    def test_an_unnamed_working_status_in_every_second_read_refuses_the_snapshot_after_its_attempts(self):
        # ADR 0019 (an unavailable balance is not zero): a second read with its open orders unread is read again
        # within the attempts, never judged against the last list, and refused after the last attempt.
        sell = (7, contract(), order(client_id=12, action="SELL", order_ref=""), SimpleNamespace(status="Submitted"))
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        self.fake.open_orders = [sell]
        ask, marks, armed = self.fake.req_all_open_orders, loop_module.read_marks, []

        def marked(*args):
            armed.append(True)
            return marks(*args)

        def unnamed_status():
            if armed:
                armed.clear()
                self.fake.callbacks.order_status(99, "Submitted", Decimal(0), Decimal(10), 0.0, 9099, 0, 0.0, 12,
                                                 "", 0.0)
            ask()

        with mock.patch.object(self.fake, "req_all_open_orders", unnamed_status), \
                mock.patch.object(loop_module, "read_marks", marked), \
                self.assertRaises(SnapshotRefused) as refused:
            loop.step()
        self.assertIn("open-orders could not be read", str(refused.exception))
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])
        self.assertEqual(loop.outbox.load(), [])

    def test_an_order_status_contradicting_an_account_read_withholds_the_snapshot(self):
        sell = (7, contract(), order(client_id=12, action="SELL", order_ref=""), SimpleNamespace(status="Submitted"))
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        self.fake.order_statuses[7] = (7, "Cancelled", Decimal(0), Decimal(10), 0.0, 9001, 0, 0.0, 12, "", 0.0)
        self.fake.open_orders = [sell]
        with self.assertRaises(SnapshotRefused) as refused:
            loop.step()
        self.assertIn("open-orders could not be read", str(refused.exception))
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])
        self.assertEqual(loop.outbox.load(), [])

    def test_only_executions_unfinished_keeps_the_link_and_stamps_the_read_time(self):
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        row = (7, contract(), order(client_id=12, action="SELL", order_ref=""), SimpleNamespace(status="Submitted"))
        self.fake.open_order_answers = [[row], [row], [row, row]]
        self.fake.end_executions = False
        loop.step()
        self.assert_stamped_at_read_time("executions could not be read in full")
        self.assertTrue(loop.ready())

    def test_an_unfinished_last_open_order_list_drops_the_link_and_holds_the_batch(self):
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        read = loop._broker_lists

        def unfinished(*args):
            with mock.patch.object(self.fake, "end_open_orders", False):
                return read(*args)

        with mock.patch.object(loop, "_broker_lists", unfinished):
            loop.step()
        self.assertEqual(loop.conn.last_drop_reason, "untagged-read-interrupted")
        self.assertFalse(loop.conn.connected)
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])
        self.assertEqual(loop.outbox.load(), [])

    def test_an_upstream_outage_during_the_last_list_still_owes_the_link_a_drop(self):
        # A list cut short by 1100 may end late on the same socket: the link is made again once IBKR is back.
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        read = loop._broker_lists
        ask = self.fake.req_all_open_orders

        def lost():
            ask()
            self.fake.callbacks.error(-1, 1100, "Connectivity between IB and Trader Workstation has been lost.")

        def outage(*args):
            with mock.patch.object(self.fake, "end_open_orders", False), \
                    mock.patch.object(self.fake, "req_all_open_orders", lost):
                return read(*args)

        with mock.patch.object(loop, "_broker_lists", outage):
            loop.step()
        self.assertEqual(loop.conn._drop_when_restored, "untagged-read-interrupted")
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])
        self.assertEqual(loop.outbox.load(), [])

    def test_an_order_in_the_last_open_order_list_stamps_the_read_time(self):
        class OrderAtTheLastRead(FakeTWS):
            lists = 0
            armed = False

            def req_all_open_orders(self):
                if self.armed:
                    self.lists += 1
                    if self.lists == 3:
                        # Placed by another client after both account reads,
                        # shown only by the last list.
                        self.open_orders = [(0, contract(), order(order_ref="", action="BUY",
                                                                   total_quantity=Decimal("3"), perm_id=4343,
                                                                   client_id=0), SimpleNamespace(status="Submitted"))]
                super().req_all_open_orders()
        fake = OrderAtTheLastRead()
        fake.summary, fake.positions, fake.marks, fake.server_time = (self.fake.summary, self.fake.positions,
                                                                      self.fake.marks, self.fake.server_time)
        self.fake = fake
        loop = self.loop()
        loop.start()
        fake.armed = True
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        for _ in range(40):
            loop.step()
        self.assert_stamped_at_read_time("open order", "perm:4343")

    def test_an_execution_arriving_during_the_last_read_makes_the_adapter_read_again(self):
        class ExecutionAtTheLastRead(FakeTWS):
            armed = False
            positions_read = 0

            def req_positions(self):
                self.positions_read += 1
                super().req_positions()

            def req_executions(self, req_id, account_id):
                if self.armed:
                    self.armed = False
                    ex = execution(exec_id="0004.late.01.01", order_id=0, perm_id=5353, order_ref="", client_id=0,
                                   time="20270114 15:54:59 US/Eastern")
                    self.executions.append((contract(), ex))
                super().req_executions(req_id, account_id)
        fake = ExecutionAtTheLastRead()
        fake.summary, fake.positions, fake.marks, fake.server_time = (self.fake.summary, self.fake.positions,
                                                                      self.fake.marks, self.fake.server_time)
        self.fake = fake
        loop = self.loop()
        loop.start()
        fake.armed, fake.positions_read = True, 0
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        for _ in range(40):
            loop.step()
        self.assertEqual(fake.positions_read, 4, "two reads, then two again after the execution arrived")
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE)[0]["payload"]["as_of"], CLOSE,
                         "an execution before the close, replayed on the second attempt, counts once")

    def test_the_mark_is_the_bars_official_close_with_ibkrs_last_price_beside_it(self):
        self.deliver()
        mark = self.sent(MARK)[0]
        self.assertEqual((mark["schema_version"], mark["event_time"], mark["source"]), (2, CLOSE, "ibkr"))
        self.assertEqual(mark["payload"], {"instrument_id": "SPY", "as_of": CLOSE, "price": OFFICIAL,
                                           "source": "marketdata", "broker_last": IBKR_LAST,
                                           "broker_last_set": True})

    def test_no_market_data_permission_at_ibkr_changes_nothing_decided(self):
        self.fake.marks = {}
        self.fake.mark_errors = {SPY_CON_ID: (354, "synthetic: requested market data is not subscribed")}
        self.deliver()
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[0]["payload"]
        self.assertEqual((broker["as_of"], broker["positions"][0]["mark"]), (CLOSE, OFFICIAL))
        mark = self.sent(MARK)[0]["payload"]
        self.assertEqual((mark["price"], mark["broker_last"], mark["broker_last_set"]), (OFFICIAL, 0, False))

    def test_a_catch_up_batch_marks_and_stamps_only_its_last_session(self):
        self.deliver([date(2027, 1, 13), FRIDAY])
        self.assertEqual([e["type"] for e in self.engine.inputs()],
                         [ACCOUNT_SNAPSHOT, BROKER_SNAPSHOT_TYPE, RECONCILIATION, BAR, CLOSED, BAR, MARK, CLOSED])
        self.assertEqual(self.sent(ACCOUNT_SNAPSHOT)[0]["payload"]["as_of"], CLOSE)
        self.assertEqual([e["payload"]["as_of"] for e in self.sent(MARK)], [CLOSE])

    def assert_stamped_at_read_time(self, *why, mark_close=CLOSE):
        account, broker = self.sent(ACCOUNT_SNAPSHOT)[-1], self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        read = broker["read_at"]
        self.assertEqual((account["payload"]["as_of"], broker["as_of"], broker["as_of_close"]), (read, read, False))
        self.assertNotEqual(read, CLOSE)
        for text in why:
            self.assertIn(text, broker["not_as_of_close"])
        # The mark is still the official close, as of the close.
        self.assertEqual(self.sent(MARK)[-1]["payload"]["as_of"], mark_close)
        return broker["not_as_of_close"]

    def test_an_order_working_at_ibkr_after_the_close_stamps_the_read_time(self):
        loop = self.loop()
        # An order placed by hand is no order the engine released, so a start
        # that saw it would stop for a person; this one appears after it.
        loop.start()
        self.fake.open_orders = [(0, contract(), order(order_ref="", action="BUY", total_quantity=Decimal("3"),
                                                        perm_id=4242, client_id=0),
                                  SimpleNamespace(status="Submitted"))]
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        for _ in range(40):
            loop.step()
        self.assert_stamped_at_read_time("open order", "perm:4242")

    def test_a_row_naming_no_account_after_the_close_stops_the_adapter_and_delivers_nothing(self):
        # Nobody can tell whose it is, so no reading can say no order or trade is this account's (ADR 0025 point 5).
        working = (7, contract(), order(account=""), SimpleNamespace(status="Submitted"))
        for kind, row in (("open_orders", working),
                          ("executions", (contract(), execution(exec_id="x.01", account="")))):
            with self.subTest(kind=kind):
                self.setUp()
                loop = self.loop()
                loop.start()
                setattr(self.fake, kind, [row])
                write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
                with self.assertRaises(AccountNotNamed):
                    for _ in range(40):
                        loop.step()
                self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE), [])

    def test_an_execution_since_the_close_stamps_the_read_time(self):
        loop = self.loop()
        loop.start()
        # Another client's trade in the account, after the close.
        ex = execution(exec_id="0002.after.01.01", order_id=0, perm_id=5151, order_ref="", client_id=0,
                       time="20270114 16:30:01 US/Eastern")
        self.fake.executions.append((contract(), ex))
        self.fake.commissions[ex.execId] = SimpleNamespace(execId=ex.execId, commissionAndFees="1.00", currency="USD")
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        for _ in range(40):
            loop.step()
        self.assert_stamped_at_read_time("execution", "0002.after.01.01")

    def test_an_execution_at_the_close_stamps_the_read_time(self):
        # A closing-auction fill stamped at the close's second: the engine
        # applies a fill stamped at or after the book's second, so a
        # snapshot as of the close would count its shares twice
        # (internal/reconcile's Classify).
        loop = self.loop()
        loop.start()
        ex = execution(exec_id="0002.auction.01.01", order_id=0, perm_id=5154, order_ref="", client_id=0,
                       time="20270114 16:00:00 US/Eastern")
        self.fake.executions.append((contract(), ex))
        self.fake.commissions[ex.execId] = SimpleNamespace(execId=ex.execId, commissionAndFees="1.00", currency="USD")
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        for _ in range(40):
            loop.step()
        self.assert_stamped_at_read_time("execution", "0002.auction.01.01")

    def test_an_execution_before_the_close_does_not(self):
        # Before the close, and earlier than the Gateway clock's tolerance before it (loop.GATEWAY_CLOCK_TOLERANCE).
        ex = execution(exec_id="0003.before.01.01", order_id=0, perm_id=5252, order_ref="", client_id=0,
                       time="20270114 15:54:59 US/Eastern")
        loop = self.loop()
        loop.start()
        self.fake.executions.append((contract(), ex))
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        for _ in range(40):
            loop.step()
        self.assertEqual(self.sent(BROKER_SNAPSHOT_TYPE)[0]["payload"]["as_of"], CLOSE)

    def test_a_reading_on_a_later_date_stamps_the_read_time(self):
        # 3 a.m. New York the next day: IBKR's executions reach back only to
        # midnight, so an execution since the close cannot be ruled out.
        self.fake.server_time = int(datetime(2027, 1, 15, 8, 0, tzinfo=timezone.utc).timestamp())
        self.deliver()
        self.assert_stamped_at_read_time("midnight")

    def test_a_reading_before_the_close_stamps_the_read_time(self):
        self.fake.server_time = int(datetime(2027, 1, 14, 20, 0, tzinfo=timezone.utc).timestamp())
        self.deliver()
        self.assert_stamped_at_read_time("not after the close")

    def test_a_later_batch_follows_the_last_stamp_the_engine_holds(self):
        # The first batch, read on a later date, is stamped at its read time,
        # after the next session's close, as an adapter without the hold for
        # a later close (_held_for_later_close) left an engine's log; that
        # session's batch cannot be stamped as of its close, which would not
        # follow.
        sessions = [date(2027, 1, 13), FRIDAY]
        envelopes = session_envelopes(sessions)
        write_stream(self.folder, sessions[0], [dict(e, sequence=n) for n, e in enumerate(envelopes[:2], 1)])
        self.fake.server_time = EVENING + 120
        loop = self.loop()
        loop.start()
        with mock.patch.object(loop, "_held_for_later_close", return_value=False):
            for _ in range(40):
                loop.step()
        self.assert_stamped_at_read_time("midnight", mark_close="2027-01-13T21:00:00Z")
        write_stream(self.folder, FRIDAY, [dict(e, sequence=n) for n, e in enumerate(envelopes[2:], 1)])
        for _ in range(40):
            loop.step()
        why = self.assert_stamped_at_read_time("already holds")
        stamps = [e["payload"]["as_of"] for e in self.sent(ACCOUNT_SNAPSHOT)]
        self.assertLess(stamps[0], stamps[1], why)

    def test_the_first_batch_carries_the_start_of_run_reconciliation(self):
        self.deliver()
        reconciliation = self.sent(RECONCILIATION)
        self.assertEqual(len(reconciliation), 1)
        payload = reconciliation[0]["payload"]
        self.assertEqual((payload["trigger"], payload["positions"], payload["total_cash"], payload["unreadable"]),
                         ("morning", [{"instrument_id": "SPY", "quantity": 147}], 100000.0, []))
        self.assertEqual(payload["as_of"], self.sent(BROKER_SNAPSHOT_TYPE)[0]["payload"]["read_at"], "at the true read time, after the book")

    def test_a_start_and_a_reconnect_reconcile_once_the_engine_holds_a_book(self):
        loop = self.deliver()
        self.assertEqual(len(self.sent(RECONCILIATION)), 1)
        self.fake.drop()
        for _ in range(40):
            loop.step()
        self.assertEqual(len(self.sent(RECONCILIATION)), 2, "the reconnect reconciles")
        loop.close()
        again = self.loop()
        again.start()
        for _ in range(10):
            again.step()
        reconciliations = self.sent(RECONCILIATION)
        self.assertEqual(len(reconciliations), 3, "the restart reconciles")
        self.assertEqual(len(self.sent(ACCOUNT_SNAPSHOT)), 1, "and delivers nothing again")
        self.assertEqual(len({e["payload"]["reconciliation_id"] for e in reconciliations}), 3)

    def test_a_stale_clock_before_the_pending_start_reconciliation_records_it_once(self):
        # ADR 0025 point 5: a fresh handshake must be reconciled before delivery.
        # Like the paper rehearsal, advance the day after start(), before its
        # reconciliation is recorded, then drop the link and restart the adapter.
        released = json.loads((tests_dir / "testdata" / "paper_released.json").read_text())
        self.engine.decisions = {"marketdata:session-closed:{}".format(FRIDAY): [{"type": RELEASED,
                                                                               "payload": released}]}
        self.fake.on_place = self.fake.accept

        def start():
            loop = self.loop()
            loop._now = lambda: datetime.fromtimestamp(self.fake.server_time, timezone.utc)
            loop.start()
            return loop

        self.fake.server_time = EVENING - 86400
        write_stream(self.folder, THURSDAY, session_envelopes([THURSDAY]))
        warm = start()
        for _ in range(40):
            warm.step()
        self.assertEqual(len(self.sent(RECONCILIATION)), 1)
        warm.close()

        loop = start()
        self.assertTrue(loop._reconciliation_due)
        self.fake.server_time = EVENING
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        with self.assertLogs("ibkr", "INFO") as logs:
            for _ in range(40):
                loop.step()
        self.assertEqual(len(self.sent(RECONCILIATION)), 3,
                         "warm-up, the pending start on the same link, and the day's batch")
        observations = [line for line in logs.output if "ibkr gateway clock staleness" in line]
        self.assertGreaterEqual(len(observations), 1, observations)
        self.assertIn("verdict=unchecked", observations[0])
        self.assertEqual(len(self.fake.called("connect")), 2)
        # The evening reading's release reaches the sender after the close:
        # retired as session over, never sent (ADR 0026, amended 2026-12-05).
        self.assertEqual(len(self.fake.placed), 0)
        retired = self.sent("execution.order.retired")
        self.assertEqual([r["payload"]["reason"] for r in retired], ["session over"])

        self.fake.drop()
        for _ in range(40):
            loop.step()
        self.assertEqual(len(self.sent(RECONCILIATION)), 4, "the reconnect reconciles once")
        loop.close()
        again = start()
        for _ in range(40):
            again.step()
        self.assertEqual(len(self.sent(RECONCILIATION)), 5, "the restart reconciles once")
        self.assertEqual(len(self.fake.called("connect")), 4)
        self.assertEqual(len(self.fake.placed), 0, "the retired order is never sent after a reconnect or restart")
        self.assertEqual(len(self.sent("execution.order.retired")), 1, "it is retired once")
        self.assertEqual(len(self.sent(ACCOUNT_SNAPSHOT)), 2, "the streams are never delivered twice")
        ids = [e["id"] for e in self.engine.inputs()]
        self.assertEqual(len(ids), len(set(ids)))

    def test_a_fresh_start_with_no_book_sends_no_reconciliation_until_its_first_batch(self):
        loop = self.loop()
        loop.start()
        for _ in range(10):
            loop.step()
        self.assertEqual(self.engine.inputs(), [])

    def test_queued_fills_preserve_their_times_and_the_next_days_crash_resume(self):
        # The approval already counts the first share. Clock observations
        # must preserve the fill times so only the next eight shares and their
        # commission change the book a crash resume inherits (ADR 0019, ADR 0027).
        approval = run_approval(ACCOUNT, starting_book=STARTING_BOOK)
        approval["approved_at"] = "2027-01-13T22:00:00Z"
        self.restart_engine(approval)
        self.fake.on_place = self.fake.accept

        def start():
            loop = self.loop()
            loop._now = lambda: datetime.fromtimestamp(self.fake.server_time, timezone.utc)
            loop._today = lambda: loop._now().date()
            loop.start()
            return loop

        self.fake.server_time = int(datetime(2027, 1, 13, 14, 45, tzinfo=timezone.utc).timestamp())
        loop = start()
        self.release_in_session(loop, datetime(2027, 1, 13, 14, 45, tzinfo=timezone.utc))  # 9:45 a.m. New York
        self.fake.server_time = EVENING - 86400
        write_stream(self.folder, THURSDAY, session_envelopes([THURSDAY]))
        for _ in range(40):
            loop.step()
        self.assertEqual(len(self.fake.placed), 1)

        original_exec = self.fake.callbacks.exec_details
        self.fake.callbacks.exec_details = lambda _, con, ex: original_exec(123, con, ex)
        self.fake.fill(7, shares="1", price=400, exec_id="0001.resume.00.01", cum_qty="1",
                       commission="0.50", time="20270113 10:00:00 US/Eastern")
        self.fake.callbacks.exec_details = original_exec
        for _ in range(10):
            loop.step()
        self.fake.server_time = EVENING - 3600
        # The session's replay list contains only this day's executions.
        self.fake.executions = []
        self.fake.drop()
        loop.step()
        self.fake.server_time = int(datetime(2027, 1, 14, 21, 30, 1, tzinfo=timezone.utc).timestamp())
        self.fake.fill(7, shares="8", price=400, exec_id="0001.resume.01.01", cum_qty="9",
                       commission="1.00", time="20270114 16:30:01 US/Eastern")
        self.fake.server_time = EVENING
        self.fake.positions = [(ACCOUNT, contract(), Decimal("155"), 312.5)]
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        with self.assertLogs("ibkr", "INFO") as logs:
            for _ in range(40):
                loop.step()
        observations = [line for line in logs.output if "ibkr gateway clock staleness" in line]
        self.assertGreaterEqual(len(observations), 1)
        self.assertIn("verdict=checked", observations[0])
        fills = self.sent(FILL_TYPE)
        late = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertFalse(late["as_of_close"], "the second fill really is after this close")
        loop.close()

        resumed_path = Path(self.dir.name) / (RUN + "-resumed.log")
        resumed_path.write_bytes(Path(self.engine_log).read_bytes())
        self.engine_log = str(resumed_path)
        self.engine = LoggedEngine(self.engine_log)
        next_day = date(2027, 1, 15)
        self.fake.server_time = EVENING + 86400
        self.fake.executions = []  # Gateway only replays executions since this midnight.
        write_stream(self.folder, next_day, session_envelopes([next_day]))
        with self.assertLogs("ibkr", "INFO") as logs:
            resumed = start()
            for _ in range(40):
                resumed.step()
        observations = [line for line in logs.output if "ibkr gateway clock staleness" in line]
        self.assertGreaterEqual(len(observations), 1)
        self.assertIn("verdict=checked", observations[0])
        sent = self.engine.received
        self.assertEqual([e["type"] for e in sent],
                         [RECONCILIATION, RECONCILIATION, ACCOUNT_SNAPSHOT, BROKER_SNAPSHOT_TYPE, BAR, MARK, CLOSED],
                         "one startup reconciliation, then one batch with its own reconciliation")
        self.assertEqual(resumed.delivery.run, RUN)
        self.assertEqual(sorted(p.name for p in self.streams.iterdir()), [RUN])
        broker = sent[3]["payload"]
        self.assertEqual((sent[2]["payload"]["as_of"], broker["as_of"], broker["as_of_close"]),
                         ("2027-01-15T21:00:00Z", "2027-01-15T21:00:00Z", True))
        self.assertGreater(broker["read_at"], broker["as_of"])
        self.assertEqual((broker["cash_drift"], broker["unexplained_cash"]), (0, 3201),
                         "only the eight shares and commission since the approval count as unexplained cash")
        self.assertEqual([f["payload"]["filled_at"] for f in fills],
                         ["2027-01-13T15:00:00Z", "2027-01-14T21:30:01Z"])
        self.assertEqual(len({e["id"] for e in sent}), len(sent))
        self.assertEqual(len(self.fake.placed), 1)

    def test_a_stale_clock_keeps_a_queued_cancellation_that_will_not_be_replayed(self):
        self.fake.on_place = self.fake.accept
        self.fake.server_time = int(datetime(2027, 1, 14, 19, 0, tzinfo=timezone.utc).timestamp())
        loop = self.loop()
        loop._now = lambda: datetime.fromtimestamp(self.fake.server_time, timezone.utc)
        loop.start()
        self.release_in_session(loop, datetime(2027, 1, 14, 19, 0, tzinfo=timezone.utc))  # 2 p.m. New York
        self.fake.server_time = EVENING
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        for _ in range(40):
            loop.step()
        self.assertEqual(len(self.fake.placed), 1)
        self.fake.server_time += 43201
        self.fake.status(7, "Cancelled", filled="0", remaining="9")
        self.fake.open_orders = []
        for _ in range(40):
            loop.step()
        statuses = [e["payload"]["status"] for e in self.sent("execution.order.lifecycle")]
        self.assertEqual(statuses, ["submitted", "canceled"])
        self.assertEqual(len(self.fake.called("connect")), 1)
        self.assertEqual(len(self.fake.placed), 1)

    def test_a_passive_clock_fault_keeps_queued_fills_unchecked(self):
        self.fake.on_place = self.fake.accept
        self.fake.server_time = int(datetime(2027, 1, 14, 19, 0, tzinfo=timezone.utc).timestamp())
        loop = self.loop()
        loop._now = lambda: datetime.fromtimestamp(self.fake.server_time, timezone.utc)
        loop.start()
        self.release_in_session(loop, datetime(2027, 1, 14, 19, 0, tzinfo=timezone.utc))  # 2 p.m. New York
        self.fake.server_time = EVENING
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        for _ in range(40):
            loop.step()
        self.fake.server_time += 3601
        received = loop._now()
        self.fake.fill(7, shares="9", price=400, exec_id="0001.unchecked.01.01", cum_qty="9",
                       time="20270114 15:30:00 US/Eastern")
        self.fake.positions = [(ACCOUNT, contract(), Decimal("156"), 312.5)]
        self.fake.server_time += 60  # Queue consumption is later than callback receipt.
        for _ in range(40):
            loop.step()
        self.assertIsNone(loop.conn.gateway_clock_offset)
        self.assertIn("Gateway's clock cross-check", loop._gateway_problem())
        fills = self.sent(FILL_TYPE)
        self.assertEqual(len(fills), 1)
        self.assertEqual(fills[0]["payload"]["filled_at"], received.strftime("%Y-%m-%dT%H:%M:%SZ"))

    def test_every_later_batch_reconciles_the_reading_before_its_snapshot_replaces_the_book(self):
        # The engine classifies the reading against the book it holds and
        # this run's fills since (ADR 0019): shares no fill explains are
        # unexplained, never adopted by the next account snapshot.
        # The 13th's batch read on its own evening, so it is not held for the 14th's file.
        self.fake.server_time = EVENING - 86400
        self.deliver([date(2027, 1, 13)]).close()
        self.fake.server_time = EVENING
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, [dict(e, sequence=n) for n, e in enumerate(session_envelopes([FRIDAY]), 1)])
        for _ in range(40):
            loop.step()
        types = [e["type"] for e in self.engine.inputs()]
        self.assertEqual(types.count(ACCOUNT_SNAPSHOT), 2)
        self.assertEqual(types[-6:], [RECONCILIATION, ACCOUNT_SNAPSHOT, BROKER_SNAPSHOT_TYPE, BAR, MARK, CLOSED])
        reconciliation = self.sent(RECONCILIATION)[-1]["payload"]
        self.assertEqual(reconciliation["as_of"], self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]["read_at"])

    # -- a reconnect while an execution awaits its commission (ADR 0019) -----
    def test_a_reconnect_reconciles_only_after_every_replayed_fill_is_recorded(self):
        released = json.loads((tests_dir / "testdata" / "paper_released.json").read_text())
        self.engine.decisions = {"marketdata:session-closed:{}".format(FRIDAY): [{"type": RELEASED,
                                                                               "payload": released}]}
        self.fake.on_place = self.fake.accept
        # IBKR's server time on the adapter's clock, so the clock check before the send passes
        # (sender.send_clock_problem).
        self.fake.server_clock = lambda: RECEIVED
        loop = self.deliver()
        self.assertEqual(len(self.fake.placed), 1, "setup: the day's order is placed")
        self.fake.fill(7, shares="9", price=401.25, exec_id="0001f4e8.t.01.01", cum_qty="9", commission=None,
                       time="20270114 15:59:00 US/Eastern")
        self.fake.positions = [(ACCOUNT, contract(), Decimal("156"), 312.5)]
        self.fake.drop()
        for _ in range(40):
            loop.step()
        before = len(self.sent(RECONCILIATION))
        self.assertEqual(before, 1, "no reconciliation while the replayed fill awaits its commission")
        self.fake.callbacks.commission_report(mock.Mock(execId="0001f4e8.t.01.01", commissionAndFees=Decimal("1.00"),
                                                        currency="USD"))
        for _ in range(40):
            loop.step()
        types = [e["type"] for e in self.engine.inputs()]
        self.assertEqual(types.count(RECONCILIATION), 2)
        self.assertLess(types.index(FILL_TYPE), len(types) - 1 - types[::-1].index(RECONCILIATION),
                        "the fill reaches the engine before the reconciliation that shows its shares")


TUESDAY, WEDNESDAY = date(2027, 1, 12), date(2027, 1, 13)
TUESDAY_CLOSE = "2027-01-12T21:00:00Z"
# Half an hour after the 14th's close, before its closes file is written.
AFTER_THE_CLOSE = datetime(2027, 1, 14, 21, 30, tzinfo=timezone.utc)
EVENING_AT = datetime.fromtimestamp(EVENING, timezone.utc)


class HeldBatchTests(PostCloseTests):
    """A start after a later session's close, before that session's closes file (docs/manual/boost.md, step 3).

    A batch whose last session S is read after a later session S' has
    closed can stand for neither close: it is after S' open, so S is
    withheld whatever it holds, and its read-time stamp, later than S'
    close, would make the engine withhold S' too (stale-account-snapshot,
    ADR 0019's snapshot rule: the latest snapshot must be as of the close).
    So the adapter holds that batch, takes no reading for it, and sends it
    with S' closes file as one batch, one reading judged against the newest
    close. A resumed run's start reconciliation still goes at once (ADR 0025
    point 5); a fresh run's first reading is the one that batch takes.
    """

    def at(self, when):
        """Both clocks, the server's and IBKR's, at when."""
        self.wall = when
        self.fake.server_time = int(when.timestamp())

    def parts(self, *groups):
        """Stream files of the 12th, 13th and 14th's sessions, grouped as given: each group one file."""
        sessions = [s for g in groups for s in g]
        envelopes = session_envelopes(sessions)
        files, n = [], 0
        for group in groups:
            lines = envelopes[n:n + 2 * len(group)]
            n += 2 * len(group)
            files.append((group[-1], [dict(e, sequence=i) for i, e in enumerate(lines, 1)]))
        return files

    def run_steps(self, loop, steps=40):
        for _ in range(steps):
            loop.step()

    def held_lines(self, logs, session="2027-01-14", waiting=1):
        """The hold's own lines; the batch's outcome=waiting line, which the same-day probe reads, quotes the hold
        as its reason exactly waiting times (asserted too: none once the hold was said in earlier logs)."""
        named = [line for line in logs.output if "held" in line and "waits for session {}".format(session) in line]
        outcomes = [line for line in named if "outcome=waiting" in line]
        self.assertEqual(len(outcomes), waiting, "the waiting outcome names the hold as its reason, once")
        return [line for line in named if "outcome=" not in line]

    def test_a_restart_after_a_later_close_holds_its_batch_until_that_sessions_file(self):
        (tue, tue_lines), (wed, wed_lines), (thu, thu_lines) = self.parts([TUESDAY], [WEDNESDAY], [FRIDAY])
        self.at(datetime(2027, 1, 12, 22, 5, tzinfo=timezone.utc))
        write_stream(self.folder, tue, tue_lines)
        first = self.loop()
        first.start()
        self.run_steps(first)
        self.assertEqual([e["payload"]["as_of"] for e in self.sent(ACCOUNT_SNAPSHOT)], [TUESDAY_CLOSE], "setup")
        first.close()
        # The adapter was down on the 13th's evening and the 14th; it starts
        # again after the 14th's close, before the 14th's file is written.
        write_stream(self.folder, wed, wed_lines)
        self.at(AFTER_THE_CLOSE)
        reconciled = len(self.sent(RECONCILIATION))
        with self.assertLogs("ibkr", "INFO") as logs:
            loop = self.loop()
            loop.start()
            self.run_steps(loop)
        self.assertEqual(len(self.sent(ACCOUNT_SNAPSHOT)), 1, "the 13th's batch is held, no snapshot stamped")
        self.assertEqual(len(self.sent(BROKER_SNAPSHOT_TYPE)), 1)
        self.assertEqual(len(self.sent(RECONCILIATION)), reconciled + 1, "the start's reconciliation goes at once")
        self.assertEqual(len(self.held_lines(logs)), 1, "said once, naming the session it waits for")
        write_stream(self.folder, thu, thu_lines)
        self.at(EVENING_AT)
        self.run_steps(loop)
        # One batch, the 13th's and the 14th's files, one reading as of the
        # 14th's close: the 14th is not withheld.
        self.assertEqual([e["payload"]["as_of"] for e in self.sent(ACCOUNT_SNAPSHOT)], [TUESDAY_CLOSE, CLOSE])
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["as_of_close"]), (CLOSE, True))
        self.assertEqual([e["type"] for e in self.engine.inputs()][-8:],
                         [RECONCILIATION, ACCOUNT_SNAPSHOT, BROKER_SNAPSHOT_TYPE, BAR, CLOSED, BAR, MARK, CLOSED])

    def fresh_after_the_close(self):
        """A first run started after the 14th's close: its warm-up through the 13th, the 14th's file not yet written."""
        (wed, warm_up), (thu, thu_lines) = self.parts([TUESDAY, WEDNESDAY], [FRIDAY])
        write_stream(self.folder, wed, warm_up)
        self.at(AFTER_THE_CLOSE)
        with self.assertLogs("ibkr", "INFO") as logs:
            loop = self.loop()
            loop.start()
            self.run_steps(loop)
        self.assertEqual(self.engine.inputs(), [], "nothing is read or sent for the held warm-up")
        self.assertEqual(len(self.held_lines(logs)), 1, "said once, naming the session it waits for")
        return loop, thu, thu_lines

    def test_a_fresh_run_after_a_later_close_holds_its_first_batch_until_that_sessions_file(self):
        loop, thu, thu_lines = self.fresh_after_the_close()
        write_stream(self.folder, thu, thu_lines)
        self.at(EVENING_AT)
        self.run_steps(loop)
        self.assertEqual([e["type"] for e in self.engine.inputs()],
                         [ACCOUNT_SNAPSHOT, BROKER_SNAPSHOT_TYPE, RECONCILIATION, BAR, CLOSED, BAR, CLOSED, BAR, MARK,
                          CLOSED])
        self.assertEqual(self.sent(ACCOUNT_SNAPSHOT)[0]["payload"]["as_of"], CLOSE, "the 14th is not withheld")
        self.assertEqual(self.sent(RECONCILIATION)[0]["payload"]["trigger"], "morning",
                         "the start-of-run reconciliation is this batch's reading")

    def test_a_held_fresh_runs_first_reading_that_is_not_the_book_still_halts(self):
        loop, thu, thu_lines = self.fresh_after_the_close()
        self.fake.positions = [(ACCOUNT, contract(), Decimal("197"), 312.5)]
        write_stream(self.folder, thu, thu_lines)
        self.at(EVENING_AT)
        with self.assertLogs("ibkr", "INFO") as logs:
            self.run_steps(loop)
        self.assertEqual([e["type"] for e in self.engine.inputs()],
                         [RECONCILIATION, BAR, CLOSED, BAR, CLOSED, BAR, MARK, CLOSED])
        self.assertIn("snapshots withheld", "\n".join(logs.output))

    def test_a_held_batch_whose_file_never_comes_is_released_at_the_next_open_and_withheld(self):
        # The closes file of the 14th never arrives. Nothing is written to
        # the engine's log while the batch is held, up to the next NYSE open
        # after the 14th's close (9:30 New York on the 15th). At that open the
        # hold is released: the batch is read and stamped at its read time,
        # after the 14th's close, so the engine withholds (stale-account-
        # snapshot, ADR 0019's snapshot rule) and the reporter pages
        # "decision withheld" (docs/manual/ibkr-adapter.md).
        loop, _, _ = self.fresh_after_the_close()
        written = Path(self.engine_log).read_bytes()
        with self.assertLogs("ibkr", "INFO") as logs:
            for when in (datetime(2027, 1, 15, 8, 0, tzinfo=timezone.utc),
                         datetime(2027, 1, 15, 14, 29, 59, tzinfo=timezone.utc)):
                self.at(when)
                self.run_steps(loop)
            logging.getLogger("ibkr").info("the clock moved on")
        self.assertEqual(Path(self.engine_log).read_bytes(), written, "held up to the open: the log is unchanged")
        self.assertEqual(self.held_lines(logs, waiting=0), [], "the hold was said once, at the start, not again")
        self.at(datetime(2027, 1, 15, 14, 30, tzinfo=timezone.utc))
        with self.assertLogs("ibkr", "INFO") as logs:
            self.run_steps(loop)
        released = [line for line in logs.output if "released" in line and "session 2027-01-14" in line]
        self.assertEqual(len(released), 1, "one INFO line naming the session: " + "\n".join(logs.output))
        self.assertTrue(released[0].startswith("INFO:"), released[0])
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"][:16], broker["as_of_close"]), ("2027-01-15T14:30", False),
                         "stamped at its read time (IBKR's), after the 14th's close: the engine withholds")
        self.assertEqual([e["type"] for e in self.engine.inputs()],
                         [ACCOUNT_SNAPSHOT, BROKER_SNAPSHOT_TYPE, RECONCILIATION, BAR, CLOSED, BAR, MARK, CLOSED])
        self.assertEqual(self.held_lines(logs, waiting=0), [], "not held again")

    def test_a_batch_this_process_never_held_logs_no_release_line(self):
        # A fresh run started after the next open, the 14th's file never
        # written: the batch is read at once and stamped at its read time,
        # so the engine withholds; it was never held, so no release line is
        # logged (docs/manual/ibkr-adapter.md, "A batch held for a later
        # session's file": only when this process held it).
        (wed, warm_up), _ = self.parts([TUESDAY, WEDNESDAY], [FRIDAY])
        write_stream(self.folder, wed, warm_up)
        self.at(datetime(2027, 1, 15, 15, 0, tzinfo=timezone.utc))
        with self.assertLogs("ibkr", "INFO") as logs:
            loop = self.loop()
            loop.start()
            self.run_steps(loop)
        self.assertEqual([line for line in logs.output if "released from its hold" in line], [],
                         "never held, so no release line")
        self.assertEqual(self.held_lines(logs, waiting=0), [], "not held")
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"][:16], broker["as_of_close"]), ("2027-01-15T15:00", False),
                         "stamped at its read time: the engine withholds")

    def test_a_release_at_the_open_is_not_undone_by_an_ibkr_stamp_before_it(self):
        # The release is judged on the adapter's clock (docs/manual/
        # ibkr-adapter.md, "A batch held for a later session's file"): at
        # the open by that clock, IBKR's (within the Gateway clock
        # tolerance) twenty seconds before it, the released batch is read and
        # stamped at IBKR's read time, not held again on that stamp.
        loop, _, _ = self.fresh_after_the_close()
        self.wall = datetime(2027, 1, 15, 14, 30, tzinfo=timezone.utc)
        self.fake.server_time = int(datetime(2027, 1, 15, 14, 29, 40, tzinfo=timezone.utc).timestamp())
        with self.assertLogs("ibkr", "INFO") as logs:
            self.run_steps(loop)
        released = [line for line in logs.output if "released from its hold" in line]
        self.assertEqual(len(released), 1, "said once: " + "\n".join(logs.output))
        self.assertEqual(self.held_lines(logs, waiting=0), [], "not held again")
        broker = self.sent(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((broker["as_of"][:16], broker["as_of_close"]), ("2027-01-15T14:29", False),
                         "read at the release and stamped at IBKR's read time: the engine withholds")
        self.assertEqual([e["type"] for e in self.engine.inputs()],
                         [ACCOUNT_SNAPSHOT, BROKER_SNAPSHOT_TYPE, RECONCILIATION, BAR, CLOSED, BAR, MARK, CLOSED])

    def test_a_start_after_the_closes_file_arrived_delivers_at_once(self):
        (wed, warm_up), (thu, thu_lines) = self.parts([TUESDAY, WEDNESDAY], [FRIDAY])
        write_stream(self.folder, wed, warm_up)
        write_stream(self.folder, thu, thu_lines)
        self.at(EVENING_AT)
        with self.assertLogs("ibkr", "INFO") as logs:
            loop = self.loop()
            loop.start()
            self.run_steps(loop)
        self.assertEqual(self.sent(ACCOUNT_SNAPSHOT)[0]["payload"]["as_of"], CLOSE)
        self.assertEqual(self.held_lines(logs, waiting=0), [])

    def test_a_read_begun_before_a_later_close_and_stamped_by_ibkr_after_it_is_held(self):
        # The server's clock is a minute before the 14th's close, IBKR's
        # (within the Gateway clock tolerance) twenty seconds after it: the
        # hold is judged on the reading's own stamp too, so the 13th's batch
        # is not stamped after the 14th's close and the 14th is not withheld.
        (tue, tue_lines), (wed, wed_lines), (thu, thu_lines) = self.parts([TUESDAY], [WEDNESDAY], [FRIDAY])
        self.at(datetime(2027, 1, 12, 22, 5, tzinfo=timezone.utc))
        write_stream(self.folder, tue, tue_lines)
        first = self.loop()
        first.start()
        self.run_steps(first)
        first.close()
        write_stream(self.folder, wed, wed_lines)
        self.wall = datetime(2027, 1, 14, 20, 59, tzinfo=timezone.utc)
        self.fake.server_time = int(datetime(2027, 1, 14, 21, 0, 20, tzinfo=timezone.utc).timestamp())
        with self.assertLogs("ibkr", "INFO") as logs:
            loop = self.loop()
            loop.start()
            self.run_steps(loop)
        self.assertEqual(len(self.sent(ACCOUNT_SNAPSHOT)), 1, "the 13th's batch is held, no snapshot stamped")
        self.assertEqual(len(self.sent(BROKER_SNAPSHOT_TYPE)), 1)
        self.assertEqual(len(self.held_lines(logs)), 1, "said once, naming the session it waits for")
        write_stream(self.folder, thu, thu_lines)
        self.at(EVENING_AT)
        self.run_steps(loop)
        self.assertEqual([e["payload"]["as_of"] for e in self.sent(ACCOUNT_SNAPSHOT)], [TUESDAY_CLOSE, CLOSE])

    def test_a_batch_held_on_ibkrs_stamp_stays_held_without_reading_the_account_again(self):
        # Held on IBKR's stamp while the adapter's clock is still before the
        # 14th's close: the hold is remembered, so later steps neither read
        # the account again nor resolve contracts, and the batch's waiting
        # reason, which the same-day probe reads, keeps naming the hold.
        (tue, tue_lines), (wed, wed_lines), _ = self.parts([TUESDAY], [WEDNESDAY], [FRIDAY])
        self.at(datetime(2027, 1, 12, 22, 5, tzinfo=timezone.utc))
        write_stream(self.folder, tue, tue_lines)
        first = self.loop()
        first.start()
        self.run_steps(first)
        first.close()
        write_stream(self.folder, wed, wed_lines)
        self.wall = datetime(2027, 1, 14, 20, 59, tzinfo=timezone.utc)
        self.fake.server_time = int(datetime(2027, 1, 14, 21, 0, 20, tzinfo=timezone.utc).timestamp())
        loop = self.loop(resolve_contracts=True)
        with self.assertLogs("ibkr", "INFO") as logs:
            loop.start()
            self.run_steps(loop)
        self.assertEqual(len(self.held_lines(logs)), 1, "said once, naming the session it waits for")
        snapshots = len(self.sent(ACCOUNT_SNAPSHOT))
        with mock.patch.object(loop_module, "read_account", wraps=loop_module.read_account) as reads, \
                self.assertLogs("ibkr", "INFO") as logs:
            for second in (10, 30, 50):
                self.wall = datetime(2027, 1, 14, 20, 59, second, tzinfo=timezone.utc)
                self.run_steps(loop)
            logging.getLogger("ibkr").info("the clock moved on")
        self.assertEqual(reads.call_count, 0, "no account read during the hold")
        self.assertEqual([line for line in logs.output if "contracts resolved" in line], [])
        self.assertEqual([line for line in logs.output if "outcome=waiting" in line and "held" not in line], [],
                         "the waiting reason keeps naming the hold")
        self.assertIn("waits for session 2027-01-14", loop._last_wait)
        self.assertEqual(len(self.sent(ACCOUNT_SNAPSHOT)), snapshots, "nothing more is stamped during the hold")

    def held_at(self, close, when):
        """Whether a batch whose last session closes at close (New York date) is held at when (UTC)."""
        self.wall = when
        loop = self.loop()
        return loop._held_for_later_close(nyse_calendar.session_close(close))

    def test_the_hold_follows_the_nyse_calendar_at_its_edges(self):
        utc = timezone.utc
        cases = [
            # Friday's file read on Saturday: Monday, the next session, has not closed.
            (date(2027, 1, 15), datetime(2027, 1, 16, 15, 0, tzinfo=utc), False),
            # Thursday's file read on Saturday: Friday has closed.
            (date(2027, 1, 14), datetime(2027, 1, 16, 15, 0, tzinfo=utc), True),
            # The instant of Friday's close holds; one second before does not.
            (date(2027, 1, 14), datetime(2027, 1, 15, 21, 0, tzinfo=utc), True),
            (date(2027, 1, 14), datetime(2027, 1, 15, 20, 59, 59, tzinfo=utc), False),
            # Wednesday before Thanksgiving: the next session, Friday, closes early at 13:00 New York.
            (date(2027, 11, 24), datetime(2027, 11, 26, 18, 0, tzinfo=utc), True),
            (date(2027, 11, 24), datetime(2027, 11, 26, 17, 59, 59, tzinfo=utc), False),
            # A close the calendar cannot place a next session after is not held.
            (date(2030, 12, 31), datetime(2031, 1, 3, 22, 0, tzinfo=utc), False),
            # Held up to the next NYSE open after the waited-for close, then
            # released. Thursday's batch waits for Friday; Monday (2027-01-18)
            # is a holiday, so the release is Tuesday's open, 9:30 New York.
            (date(2027, 1, 14), datetime(2027, 1, 18, 15, 0, tzinfo=utc), True),
            (date(2027, 1, 14), datetime(2027, 1, 19, 14, 29, 59, tzinfo=utc), True),
            (date(2027, 1, 14), datetime(2027, 1, 19, 14, 30, tzinfo=utc), False),
            # Wednesday's batch waits for Thursday; released at Friday's open.
            (date(2027, 1, 13), datetime(2027, 1, 15, 14, 29, 59, tzinfo=utc), True),
            (date(2027, 1, 13), datetime(2027, 1, 15, 14, 30, tzinfo=utc), False),
            # A waited-for session the calendar cannot place a next open after
            # is not held (released, the reading's own checks then decide).
            (date(2030, 12, 30), datetime(2030, 12, 31, 22, 0, tzinfo=utc), False),
        ]
        for close, when, held in cases:
            with self.subTest(close=close, when=when):
                with self.assertLogs("ibkr", "INFO"):
                    logging.getLogger("ibkr").info("probe")
                    self.assertEqual(self.held_at(close, when), held)

    def test_a_fill_since_the_close_on_an_evening_clock_still_stamps_the_read_time(self):
        self.wall = EVENING_AT
        self.test_an_execution_since_the_close_stamps_the_read_time()

    def test_an_open_order_on_an_evening_clock_still_stamps_the_read_time(self):
        self.wall = EVENING_AT
        self.test_an_order_working_at_ibkr_after_the_close_stamps_the_read_time()


def load_tests(loader, tests, pattern):
    """Each test once: HeldBatchTests uses PostCloseTests' setup and cases, and runs only its own."""
    suite = unittest.TestSuite()
    for test in tests:
        for case in (test if isinstance(test, unittest.TestSuite) else [test]):
            if type(case) is HeldBatchTests and case._testMethodName not in vars(HeldBatchTests):
                continue
            suite.addTest(case)
    return suite


if __name__ == "__main__":
    unittest.main()
