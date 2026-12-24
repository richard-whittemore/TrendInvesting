"""Assembling one account snapshot from IBKR's separate position and summary callbacks."""
import sys
import unittest
from decimal import Decimal
from pathlib import Path

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

from fake_tws import ACCOUNT, OTHER_ACCOUNT, SERVER_TIME, contract
from test_connection import Harness
from account import read_snapshot, Money, SnapshotIncomplete, SnapshotInvalid
from connection import NotConnected, PAUSE_SLICE, VOLUNTEER_MAX


def full_summary(account=ACCOUNT):
    return [
        (account, "NetLiquidation", "25012.34", "USD"),
        (account, "TotalCashValue", "512.30", "USD"),
        (account, "ExcessLiquidity", "15800.00", "USD"),
    ]


def connected(**overrides):
    h = Harness(**overrides)
    h.conn.connect()
    return h


class SnapshotTests(unittest.TestCase):
    def test_assembles_positions_and_balances_for_the_configured_account_only(self):
        h = connected()
        h.fake.positions = [
            (ACCOUNT, contract(), Decimal("120"), 312.5),
            (OTHER_ACCOUNT, contract(), Decimal("999"), 300.0),
            (ACCOUNT, contract(con_id=8314, symbol="IEF"), Decimal("0"), 95.1),
        ]
        h.fake.summary = full_summary() + full_summary(OTHER_ACCOUNT)
        snap = read_snapshot(h.conn)
        self.assertEqual(snap.account_id, ACCOUNT)
        self.assertEqual([(p.con_id, p.symbol, p.quantity) for p in snap.positions],
                         [(8314, "IEF", Decimal("0")), (756733, "SPY", Decimal("120"))])
        self.assertEqual(snap.positions[1].avg_cost, Decimal("312.5"))
        self.assertEqual(snap.net_liquidation, Money(Decimal("25012.34"), "USD"))
        self.assertEqual(snap.total_cash, Money(Decimal("512.30"), "USD"))
        self.assertEqual(snap.excess_liquidity, Money(Decimal("15800.00"), "USD"))
        self.assertEqual(snap.server_time_requested, SERVER_TIME)
        self.assertEqual(snap.server_time_completed, SERVER_TIME + 1)
        self.assertIsNotNone(snap.received_at.tzinfo)
        self.assertIn(("cancel_positions",), h.fake.calls)
        self.assertEqual(h.fake.called("req_account_updates"),
                         [("req_account_updates", True, ACCOUNT), ("req_account_updates", False, ACCOUNT)])

    def test_the_balances_are_the_configured_accounts_values_never_an_account_summary(self):
        h = connected()
        h.fake.summary = full_summary()
        for _ in range(4):
            read_snapshot(h.conn)
        self.assertEqual(h.fake.called("req_account_summary"), [])
        self.assertEqual({c[2] for c in h.fake.called("req_account_updates")}, {ACCOUNT})

    def test_a_missing_balance_is_not_zero(self):
        h = connected()
        h.fake.summary = full_summary()[:2]
        with self.assertRaises(SnapshotIncomplete) as caught:
            read_snapshot(h.conn)
        self.assertIn("ExcessLiquidity", caught.exception.missing)

    def test_no_end_marker_within_the_deadline_is_incomplete(self):
        h = connected()
        h.fake.summary = full_summary()
        h.fake.end_positions = False
        with self.assertRaises(SnapshotIncomplete) as caught:
            read_snapshot(h.conn)
        self.assertIn("positions", caught.exception.missing)

    def test_a_drop_mid_collection_is_incomplete(self):
        h = connected()
        h.fake.summary = full_summary()
        h.fake.drop_during_summary = True
        with self.assertRaises(SnapshotIncomplete):
            read_snapshot(h.conn)
        self.assertFalse(h.conn.connected)

    def test_an_error_on_the_summary_request_is_incomplete(self):
        h = connected()
        h.fake.summary_error = 321
        with self.assertRaises(SnapshotIncomplete):
            read_snapshot(h.conn)

    def test_no_server_time_is_incomplete(self):
        h = connected()
        h.fake.summary = full_summary()
        h.fake.answer_current_time = False
        with self.assertRaises(SnapshotIncomplete) as caught:
            read_snapshot(h.conn)
        self.assertIn("server-time", caught.exception.missing)

    def test_a_time_answer_lost_in_an_outage_does_not_block_reads_after_restoration(self):
        # IBKR answers reqCurrentTime in order; an answer lost while Gateway
        # had no link to IBKR's servers must not leave every later ticket
        # waiting for one answer too many.
        h = connected(request_timeout=0.05)
        h.fake.summary = full_summary()
        h.fake.answer_current_time = False
        h.conn.request_server_time()  # its answer is lost in the outage
        h.fake.callbacks.error(-1, 1100, "lost")
        h.fake.callbacks.error(-1, 1102, "Connectivity restored - data maintained.")
        h.conn.pump(0.001)
        h.conn.pump(0.001)
        h.fake.answer_current_time = True
        # Until request_timeout has passed since the restoration, an answer
        # may still be the lost one arriving late, so a read fails closed.
        with self.assertRaises(SnapshotIncomplete) as caught:
            read_snapshot(h.conn)
        self.assertIn("server-time", caught.exception.missing)
        h.clock.now += 1.0  # well past request_timeout
        # The answers can no longer be matched to their requests, so the
        # adapter's loop drops the link and reconnects, and reads resume.
        h.conn.maintain()
        self.assertEqual(len(h.fake.called("connect")), 2)
        snap = read_snapshot(h.conn)
        self.assertEqual(snap.server_time_completed, snap.server_time_requested + 1)

    def test_a_late_answer_from_before_the_outage_is_not_read_as_fresh(self):
        h = connected()
        h.fake.summary = full_summary()
        h.fake.answer_current_time = False
        h.conn.request_server_time()
        h.fake.callbacks.error(-1, 1100, "lost")
        h.fake.callbacks.error(-1, 1102, "Connectivity restored - data maintained.")
        h.conn.pump(0.001)
        h.conn.pump(0.001)
        h.fake.callbacks.current_time(SERVER_TIME - 100)  # the old request's answer, late
        h.fake.answer_current_time = True
        snap = read_snapshot(h.conn)
        self.assertEqual(snap.server_time_requested, SERVER_TIME)
        self.assertEqual(snap.server_time_completed, SERVER_TIME + 1)

    def test_an_old_answer_arriving_after_the_restore_deadline_is_not_read_as_fresh(self):
        # Past request_timeout an unanswered request's real answer can still
        # arrive, and IBKR's answers carry no request ID, so the adapter can
        # no longer tell which answer belongs to which request: it drops the
        # link, and the reconnected session starts its count afresh.
        h = connected(request_timeout=0.05)
        h.fake.summary = full_summary()
        h.fake.answer_current_time = False
        h.conn.request_server_time()
        h.fake.callbacks.error(-1, 1100, "lost")
        h.fake.callbacks.error(-1, 1102, "Connectivity restored - data maintained.")
        h.conn.pump(0.001)
        h.conn.pump(0.001)
        h.clock.now += 1.0  # well past request_timeout
        h.fake.callbacks.current_time(SERVER_TIME - 100)  # the old request's answer, very late
        h.fake.answer_current_time = True
        with self.assertRaises(SnapshotIncomplete) as caught:
            read_snapshot(h.conn)
        self.assertIn("connection", caught.exception.missing)
        self.assertIn("time-answers-unmatched", [s.reason for s in h.statuses])
        h.conn.maintain()
        snap = read_snapshot(h.conn)
        self.assertEqual(snap.server_time_requested, SERVER_TIME)
        self.assertEqual(snap.server_time_completed, SERVER_TIME + 1)

    def test_conflicting_duplicate_balance_is_invalid(self):
        h = connected()
        h.fake.summary = full_summary() + [(ACCOUNT, "NetLiquidation", "1.00", "USD")]
        with self.assertRaises(SnapshotInvalid):
            read_snapshot(h.conn)

    def test_unparseable_balance_is_invalid(self):
        h = connected()
        h.fake.summary = [(ACCOUNT, "NetLiquidation", "n/a", "USD")] + full_summary()[1:]
        with self.assertRaises(SnapshotInvalid):
            read_snapshot(h.conn)

    def test_an_unset_balance_invalidates_the_snapshot(self):
        for value in (sys.float_info.max, -sys.float_info.max, "1e1000000"):
            with self.subTest(value=value):
                h = connected()
                h.fake.summary = full_summary()[:2] + [(ACCOUNT, "ExcessLiquidity", str(value), "USD")]
                with self.assertRaisesRegex(SnapshotInvalid, "ExcessLiquidity"):
                    read_snapshot(h.conn)

    def test_duplicate_position_row_is_invalid(self):
        for symbol, quantity in [("AAA", "1"), ("BBB", "1"), ("AAA", "0")]:
            with self.subTest(symbol=symbol, quantity=quantity):
                h = connected()
                h.fake.summary = full_summary()
                h.fake.positions = [(ACCOUNT, contract(con_id=7, symbol="AAA"), Decimal("1"), 1.0),
                                    (ACCOUNT, contract(con_id=7, symbol=symbol), Decimal(quantity), 1.0)]
                with self.assertRaisesRegex(SnapshotInvalid, "two position rows for contract 7"):
                    read_snapshot(h.conn)

    def test_a_position_row_naming_no_account_is_invalid_whatever_its_numbers(self):
        # ADR 0019: nobody can tell whose the holding is, so the positions are never taken as read in full.
        for account in ("", None, " ", 7):
            for quantity in (Decimal("9"), Decimal("0"), None):
                with self.subTest(account=account, quantity=quantity):
                    h = connected()
                    h.fake.summary = full_summary()
                    h.fake.positions = [(account, contract(), quantity, 1.0)]
                    with self.assertRaises(SnapshotInvalid) as caught:
                        read_snapshot(h.conn)
                    self.assertIn("names no account", str(caught.exception))
                    self.assertIn("SPY", str(caught.exception))

    def test_a_position_row_of_another_account_is_skipped_bad_numbers_included(self):
        h = connected()
        h.fake.summary = full_summary()
        h.fake.positions = [(OTHER_ACCOUNT, contract(), None, None)]
        self.assertEqual(read_snapshot(h.conn).positions, ())

    def test_a_read_that_gives_up_unsubscribes_and_the_next_waits_for_the_late_end_first(self):
        # Rule: ADR 0025 point 5 (a late answer must not complete a later
        # read) and ADR 0019 (one cutoff): the late end of a download the
        # last read gave up on is taken before the next one is asked for.
        h = connected()
        h.conn._sleep = lambda seconds: (setattr(h.clock, "now", h.clock.now + seconds), h.fake.waited())
        h.fake.summary = full_summary()
        h.fake.end_summary = False
        with self.assertRaises(SnapshotIncomplete):
            read_snapshot(h.conn)
        self.assertEqual(h.fake.called("req_account_updates")[-1], ("req_account_updates", False, ACCOUNT))
        h.fake.end_summary = True
        h.fake.in_flight.append(lambda: h.fake.callbacks.account_download_end(ACCOUNT))
        snap = read_snapshot(h.conn)
        self.assertEqual(snap.total_cash, Money(Decimal("512.30"), "USD"))

    def test_a_read_after_one_whose_download_never_ended_drops_the_link_instead(self):
        h = connected()
        h.conn._sleep = lambda seconds: setattr(h.clock, "now", h.clock.now + seconds)
        h.fake.summary = full_summary()
        h.fake.end_summary = False
        with self.assertRaises(SnapshotIncomplete):
            read_snapshot(h.conn)
        h.fake.end_summary = True
        with self.assertRaises(SnapshotIncomplete) as caught:
            read_snapshot(h.conn)
        self.assertIn("connection", caught.exception.missing)
        self.assertFalse(h.conn.connected)
        self.assertEqual(len(h.fake.called("req_account_updates")), 2, "never subscribed again on that link")

    def test_an_account_value_that_lands_during_the_last_quiet_sleep_keeps_the_link_unsettled(self):
        # Rule: ADR 0019 (one coherent cutoff): the link is quiet only once
        # a drain after the last wait finds no account-values callback.
        h = connected()
        h.fake.summary = full_summary()
        read_snapshot(h.conn)
        quiet_from = h.clock.now
        landed = []

        def sleep(seconds):
            h.clock.now += seconds
            if not landed and h.clock.now >= quiet_from + 2.0:
                landed.append(h.clock.now)
                h.fake.callbacks.account_value("TotalCashValue", "9.99", "USD", ACCOUNT)

        h.conn._sleep = sleep
        h.conn.settle_account_values()
        self.assertTrue(landed, "a row landed during the last sleep")
        self.assertIsNone(h.conn.pump(0), "the row was taken by the settle, not left for the next read")
        self.assertGreaterEqual(h.clock.now, landed[0] + 2.0, "quiet is counted again from that row")

    def test_a_flood_during_the_final_drain_is_bounded_by_volunteer_max_and_drops_the_link(self):
        # Rule: ADR 0019 (bounded waits): the drain taken before the link is
        # called quiet is held to the settle's own VOLUNTEER_MAX bound, so a
        # stream that never lets up drops the link instead of pumping forever.
        h = connected()
        h.fake.summary = full_summary()
        read_snapshot(h.conn)
        start = h.clock.now
        h.conn._sleep = lambda seconds: setattr(h.clock, "now", h.clock.now + seconds)
        pump = h.conn.pump
        calls = []

        def flooding_pump(timeout):
            calls.append(timeout)
            if len(calls) > 100000:
                raise AssertionError("the final drain never stopped")
            if h.clock.now >= start + 2.0:
                h.clock.now += 0.01
                h.fake.callbacks.account_value("TotalCashValue", "9.99", "USD", ACCOUNT)
            return pump(timeout)

        h.conn.pump = flooding_pump
        with self.assertRaises(NotConnected):
            h.conn.settle_account_values()
        self.assertFalse(h.conn.connected, "the link is dropped, as when the quiet wait runs out")
        self.assertLessEqual(h.clock.now, start + VOLUNTEER_MAX + PAUSE_SLICE + 0.01)

    def test_an_end_for_another_account_does_not_end_the_unfinished_download(self):
        # Rule: ADR 0025 point 5: only the configured account's own end
        # settles the download the last read gave up on.
        h = connected()
        h.conn._sleep = lambda seconds: (setattr(h.clock, "now", h.clock.now + seconds), h.fake.waited())
        h.fake.summary = full_summary()
        h.fake.end_summary = False
        with self.assertRaises(SnapshotIncomplete):
            read_snapshot(h.conn)
        h.fake.end_summary = True
        h.fake.in_flight.append(lambda: h.fake.callbacks.account_download_end(OTHER_ACCOUNT))
        with self.assertRaises(SnapshotIncomplete) as caught:
            read_snapshot(h.conn)
        self.assertIn("connection", caught.exception.missing)
        self.assertFalse(h.conn.connected)
        self.assertEqual(len(h.fake.called("req_account_updates")), 2, "never subscribed again on that link")

    def test_a_read_that_raises_midway_still_unsubscribes(self):
        h = connected()
        h.fake.summary = full_summary()
        h.fake.positions = [(ACCOUNT, contract(), Decimal("1"), 1.0)] * 2
        with self.assertRaises(SnapshotInvalid):
            read_snapshot(h.conn)
        self.assertEqual(h.fake.called("req_account_updates")[-1], ("req_account_updates", False, ACCOUNT))

    def test_disconnected_refuses_to_read(self):
        h = Harness()
        with self.assertRaises(SnapshotIncomplete):
            read_snapshot(h.conn)


if __name__ == "__main__":
    unittest.main()
