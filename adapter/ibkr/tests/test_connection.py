"""Connecting to IB Gateway, reconnecting with backoff, and detecting a lost link."""
import logging
import threading
from datetime import datetime, timedelta, timezone
import sys
import unittest
from types import SimpleNamespace
from pathlib import Path

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

from fake_tws import FakeTWS, ACCOUNT, contract, order
from config import AdapterConfig
from quantities import quantity_scale
from tws import Event
from connection import AccountNotManaged, Connection, ClientIdInUse, ConnectFailed, NotConnected, StopRequested


def config(**overrides):
    values = dict(host="127.0.0.1", port=4002, client_id=11, account_id=ACCOUNT, mode="dry-run",
                  connect_timeout=0.05, request_timeout=0.05, heartbeat_interval=30.0,
                  heartbeat_timeout=10.0, restore_timeout=60.0, backoff_initial=1.0,
                  backoff_max=8.0, max_connect_attempts=5, commission_wait=30.0,
                  con_ids={"SPY": 756733}, mark_timeout=0.05)
    values.update(overrides)
    return AdapterConfig.from_mapping(values)


class Clock:
    def __init__(self):
        self.now = 1000.0

    def __call__(self):
        return self.now


class Harness:
    def __init__(self, **overrides):
        self.fake = FakeTWS()
        self.statuses = []
        self.sleeps = []
        self.clock = Clock()

        def sleep(seconds):
            self.sleeps.append(seconds)
            self.clock.now += seconds

        self.conn = Connection(self.fake, config(**overrides), status_sink=self.statuses.append,
                               sleep=sleep, monotonic=self.clock,
                               wall_clock=lambda: datetime(2026, 10, 17, 13, 30, tzinfo=timezone.utc))
        self.fake.quantity_scale = quantity_scale(self.conn.config)

    def states(self):
        return [s.state for s in self.statuses]


class NightlyRestartTests(unittest.TestCase):
    def harness(self, at, **overrides):
        h = Harness(max_connect_attempts=2, **overrides)
        start = h.clock.now
        h.conn._wall_clock = lambda: at + timedelta(seconds=h.clock.now - start)
        return h

    def test_failure_in_window_waits_without_connecting_and_recovers_with_fresh_budget(self):
        h = self.harness(datetime(2026, 11, 18, 4, 55, tzinfo=timezone.utc))
        h.fake.connect_behaviours = ["refused", "refused", "ok"]
        original = h.fake.connect
        attempts = []

        def connect(*args):
            attempts.append(h.conn.now_utc())
            return original(*args)
        h.fake.connect = connect
        h.conn.connect_with_backoff()
        self.assertEqual(len(attempts), 3)
        self.assertEqual(attempts[1], datetime(2026, 11, 18, 6, 0, tzinfo=timezone.utc))
        self.assertEqual(h.sleeps, [3900.0, 1.0])
        self.assertNotIn("gave-up", h.states())
        self.assertTrue(h.conn.needs_reconciliation)

    def test_outside_window_keeps_normal_budget(self):
        h = self.harness(datetime(2026, 11, 18, 6, 0, tzinfo=timezone.utc))
        h.fake.connect_behaviours = ["refused"] * 3
        with self.assertRaises(ConnectFailed):
            h.conn.connect_with_backoff()
        self.assertEqual(len(h.fake.called("connect")), 2)
        self.assertEqual(h.sleeps, [1.0])
        self.assertEqual(h.states()[-1], "gave-up")

    def test_window_ending_mid_backoff_restarts_budget_at_end(self):
        h = self.harness(datetime(2026, 11, 18, 5, 59, 59, tzinfo=timezone.utc),
                         backoff_initial=8.0)
        h.fake.connect_behaviours = ["refused", "refused", "ok"]
        h.conn.connect_with_backoff()
        self.assertEqual(h.sleeps, [1.0, 8.0])
        self.assertEqual(len(h.fake.called("connect")), 3)

    def test_stop_interrupts_nightly_wait(self):
        h = self.harness(datetime(2026, 11, 18, 4, 55, tzinfo=timezone.utc))
        h.fake.connect_behaviours = ["refused", "ok"]
        event = threading.Event()
        h.conn.stop_event = event

        def wait(seconds):
            self.assertEqual(seconds, 3900.0)
            event.set()
            return True
        event.wait = wait
        with self.assertRaises(StopRequested):
            h.conn.connect_with_backoff()
        self.assertEqual(len(h.fake.called("connect")), 1)

    def test_configured_window_uses_new_york_time_and_bounds(self):
        h = self.harness(datetime(2026, 11, 19, 4, 0, tzinfo=timezone.utc),
                         nightly_restart_start="22:00", nightly_restart_end="23:01",
                         nightly_restart_zone="America/New_York")
        h.fake.connect_behaviours = ["refused", "ok"]
        h.conn.connect_with_backoff()
        self.assertEqual(h.sleeps, [60.0])


class ConnectTests(unittest.TestCase):
    def test_order_callbacks_outside_the_list_count_even_during_resync(self):
        h = Harness()
        h.conn.connect()
        row = (7, contract(), order(), SimpleNamespace(status="Submitted"))
        h.fake.open_orders = [row]
        h.fake.status(7, "Submitted", "0", "10")  # queued before the request note
        h.conn.ask_all_open_orders()
        h.conn.placing(7)
        h.fake.callbacks.open_order(*row)  # placement echo after the end
        h.fake.status(7, "Submitted", "0", "10")
        h.conn.resync_open_orders()
        self.assertEqual(h.conn.outside_list_order_callbacks, 3)
        self.assertEqual(h.conn.open_order_strays, 0)

    def test_connects_with_the_configured_host_port_and_client_id(self):
        h = Harness()
        h.conn.connect()
        self.assertEqual(h.fake.called("connect"), [("connect", "127.0.0.1", 4002, 11)])
        self.assertTrue(h.conn.connected)
        self.assertEqual(h.conn.next_order_id, 7)
        self.assertEqual(h.states(), ["connected"])
        self.assertEqual(h.statuses[0].client_id, 11)

    def test_every_connect_requires_reconciliation_before_orders(self):
        h = Harness()
        h.conn.connect()
        self.assertTrue(h.conn.needs_reconciliation)
        h.conn.mark_reconciled()
        self.assertFalse(h.conn.needs_reconciliation)

    def test_each_session_records_the_accounts_its_login_manages(self):
        h = Harness()
        h.fake.managed_accounts = (ACCOUNT, "DU0000002")
        h.conn.connect()
        self.assertEqual(h.conn.managed_accounts, frozenset({ACCOUNT, "DU0000002"}))
        # IBKR may restate the list later in the session; the latest stands.
        h.fake.callbacks.managed_accounts(" DU0000003 ,{},".format(ACCOUNT))
        h.conn.pump(0)
        self.assertEqual(h.conn.managed_accounts, frozenset({ACCOUNT, "DU0000003"}))
        # A new session starts from its own list, never the last one's.
        h.fake.managed_accounts = ("DU0000002",)
        h.conn.reconnect()
        self.assertEqual(h.conn.managed_accounts, frozenset({"DU0000002"}))

    def test_reconciliation_is_refused_for_an_account_the_login_does_not_manage(self):
        h = Harness()
        h.fake.managed_accounts = ("DU0000002",)
        h.conn.connect()
        with self.assertRaises(AccountNotManaged):
            h.conn.mark_reconciled()
        self.assertTrue(h.conn.needs_reconciliation)

    def test_client_id_conflict_fails_closed_without_retry_or_another_id(self):
        h = Harness()
        h.fake.connect_behaviours = ["client-id-in-use", "ok"]
        with self.assertRaises(ClientIdInUse):
            h.conn.connect_with_backoff()
        self.assertEqual(len(h.fake.called("connect")), 1)
        self.assertEqual(h.sleeps, [])
        self.assertFalse(h.conn.connected)
        self.assertEqual(h.statuses[-1].state, "refused")
        self.assertEqual(h.statuses[-1].ibkr_code, 326)

    def test_silent_gateway_times_out(self):
        h = Harness()
        h.fake.connect_behaviours = ["silent"]
        with self.assertRaises(ConnectFailed):
            h.conn.connect()
        self.assertFalse(h.conn.connected)
        self.assertEqual(len(h.fake.called("disconnect")), 1)

    def test_refused_connection_fails(self):
        h = Harness()
        h.fake.connect_behaviours = ["refused"]
        with self.assertRaises(ConnectFailed):
            h.conn.connect()

    def test_connect_timeout_bounds_the_socket_work_as_well_as_the_handshake(self):
        h = Harness()

        def slow_socket():
            h.clock.now += 1.0  # longer than connect_timeout (0.05)
        h.fake.connect_hook = slow_socket
        with self.assertRaises(ConnectFailed):
            h.conn.connect()
        self.assertEqual(h.fake.connect_timeouts, [0.05])
        self.assertFalse(h.conn.connected)
        self.assertEqual(len(h.fake.called("disconnect")), 1)

    def test_a_socket_connect_that_overruns_is_abandoned_and_retried(self):
        h = Harness()
        h.fake.connect_behaviours = ["hang", "ok"]
        h.conn.connect_with_backoff()
        self.assertTrue(h.conn.connected)
        self.assertEqual(len(h.fake.called("connect")), 2)
        self.assertEqual(len(h.fake.called("disconnect")), 1)

    def volunteering_then(self, h, interrupt):
        """Gateway volunteers this client's orders as the session starts, and interrupt() happens once as they arrive."""
        h.fake.open_orders = [(7, SimpleNamespace(), SimpleNamespace(clientId=11), SimpleNamespace(status="Submitted"))]
        h.fake.volunteer_open_orders = True
        fired = []

        def once():
            if not fired:
                fired.append(True)
                interrupt()
        h.fake.later_hook = once

    def test_a_close_while_connect_takes_the_volunteered_list_fails_the_connect(self):
        h = Harness()
        self.volunteering_then(h, h.fake.drop)
        with self.assertRaises(ConnectFailed):
            h.conn.connect()
        self.assertFalse(h.conn.connected)
        self.assertNotIn("connected", h.states())

    def test_a_fatal_error_while_connect_takes_the_volunteered_list_fails_the_connect(self):
        h = Harness()
        self.volunteering_then(h, lambda: h.fake.callbacks.error(-1, 1100, "Connectivity lost."))
        with self.assertRaises(ConnectFailed):
            h.conn.connect()
        self.assertFalse(h.conn.connected)
        self.assertNotIn("connected", h.states())

    def test_an_order_level_code_while_connect_takes_the_volunteered_list_is_kept_and_the_connect_stands(self):
        # IBKR answers an order's message under its order ID (0 for an order
        # placed by hand); only a code under no order (-1) ends a connect.
        h = Harness()
        seen = []
        h.conn.subscribe(lambda event: seen.append(event))
        self.volunteering_then(h, lambda: h.fake.callbacks.error(0, 202, "Order Canceled - reason:"))
        h.conn.connect()
        self.assertTrue(h.conn.connected)
        self.assertEqual(h.states(), ["connected"])
        while h.conn.pump(0) is not None:
            pass
        self.assertIn(("error", 202), [(e.name, e.args[1]) for e in seen if e.name == "error"])

    def test_a_close_while_connect_takes_the_volunteered_list_is_retried_with_backoff(self):
        h = Harness()
        self.volunteering_then(h, h.fake.drop)
        h.conn.connect_with_backoff()
        self.assertTrue(h.conn.connected)
        self.assertEqual(len(h.fake.called("connect")), 2)
        self.assertEqual(h.states(), ["reconnecting", "connected"])

    def test_a_socket_error_is_a_failed_connect(self):
        h = Harness()
        h.fake.connect_behaviours = ["socket-error"]
        with self.assertRaises(ConnectFailed):
            h.conn.connect()
        self.assertFalse(h.conn.connected)


class ReconnectTests(unittest.TestCase):
    def test_backs_off_exponentially_up_to_the_cap(self):
        h = Harness()
        h.fake.connect_behaviours = ["refused", "silent", "refused", "refused", "ok"]
        h.conn.connect_with_backoff()
        self.assertTrue(h.conn.connected)
        self.assertEqual(h.sleeps, [1.0, 2.0, 4.0, 8.0])
        attempts = [s.attempt for s in h.statuses if s.state == "reconnecting"]
        self.assertEqual(attempts, [2, 3, 4, 5])

    def test_gives_up_after_the_configured_attempts(self):
        h = Harness(max_connect_attempts=3)
        h.fake.connect_behaviours = ["refused"] * 3
        with self.assertRaises(ConnectFailed):
            h.conn.connect_with_backoff()
        self.assertEqual(len(h.fake.called("connect")), 3)
        self.assertEqual(h.statuses[-1].state, "gave-up")

    def test_reconnect_after_a_drop_uses_the_same_client_id(self):
        h = Harness()
        h.conn.connect()
        h.conn.mark_reconciled()
        h.fake.drop()
        h.conn.pump(0.01)
        self.assertFalse(h.conn.connected)
        h.conn.reconnect()
        self.assertTrue(h.conn.connected)
        self.assertEqual([c[3] for c in h.fake.called("connect")], [11, 11])
        self.assertTrue(h.conn.needs_reconciliation)


    def test_the_handshake_time_is_the_adapters_clock_when_a_link_connects(self):
        # IB Gateway's connection time is held against it (loop.gateway_clock_problem; ADR 0019, amended 2026-10-28).
        from datetime import datetime, timedelta, timezone
        h = Harness()
        at = {"now": datetime(2026, 10, 28, 13, 49, 22, tzinfo=timezone.utc)}
        h.conn._wall_clock = lambda: at["now"]
        self.assertIsNone(h.conn.connected_at, "no link yet")
        h.fake.connect_behaviours = ["silent"]
        with self.assertRaises(ConnectFailed):
            h.conn.connect()
        self.assertIsNone(h.conn.connected_at, "a failed connect records no handshake")
        h.conn.connect()
        self.assertEqual(h.conn.connected_at, at["now"])
        h.conn.gateway_clock_offset = timedelta(hours=-4)
        h.conn.mark_reconciled()
        h.fake.drop()
        h.conn.pump(0.01)
        at["now"] = datetime(2026, 10, 28, 15, 0, tzinfo=timezone.utc)
        h.fake.connect_behaviours = ["silent"]
        with self.assertRaises(ConnectFailed):
            h.conn.connect()
        self.assertIsNone(h.conn.connected_at, "the dropped link's handshake is not the new one's")
        self.assertIsNone(h.conn.gateway_clock_offset, "nor is its clock check")
        h.conn.reconnect()
        self.assertEqual(h.conn.connected_at, at["now"])
        self.assertIsNone(h.conn.gateway_clock_offset, "a new link's clock is checked afresh at its reconcile")


class DisconnectDetectionTests(unittest.TestCase):
    def test_socket_close_is_reported(self):
        h = Harness()
        h.conn.connect()
        h.fake.drop()
        h.conn.pump(0.01)
        self.assertEqual(h.statuses[-1].state, "disconnected")
        self.assertEqual(h.statuses[-1].reason, "connection-closed")

    def test_gateway_losing_ibkr_is_reported_and_restoration_with_data_loss_needs_reconciliation(self):
        h = Harness()
        h.conn.connect()
        h.conn.mark_reconciled()
        h.fake.callbacks.error(-1, 1100, "Connectivity between IB and Trader Workstation has been lost.")
        h.conn.pump(0.01)
        self.assertEqual(h.statuses[-1].state, "connectivity-lost")
        self.assertFalse(h.conn.connected)
        h.fake.callbacks.error(-1, 1101, "Connectivity restored - data lost.")
        h.conn.pump(0.01)
        self.assertEqual(h.statuses[-1].state, "connected")
        self.assertTrue(h.statuses[-1].data_lost)
        self.assertTrue(h.conn.needs_reconciliation)

    def test_gateway_losing_ibkr_is_the_last_drop_reason_a_stop_names(self):
        h = Harness()
        h.conn.connect()
        h.fake.drop()
        h.conn.pump(0.01)
        self.assertEqual(h.conn.last_drop_reason, "connection-closed")
        h.conn.connect()
        h.fake.callbacks.error(-1, 2110, "Connectivity between TWS and server is broken.")
        h.conn.pump(0.01)
        self.assertEqual(h.conn.last_drop_reason, "gateway-lost-ibkr")

    def test_a_successful_connect_clears_the_last_drop_reason(self):
        h = Harness()
        h.conn.connect()
        h.fake.drop()
        h.conn.pump(0.01)
        self.assertEqual(h.conn.last_drop_reason, "connection-closed")
        h.conn.connect()
        self.assertIsNone(h.conn.last_drop_reason, "a reason from an earlier link outlived the connect")

    def test_restoration_with_data_maintained_still_requires_reconciliation(self):
        h = Harness()
        h.conn.connect()
        h.conn.mark_reconciled()
        h.fake.callbacks.error(-1, 1100, "lost")
        h.fake.callbacks.error(-1, 1102, "Connectivity restored - data maintained.")
        h.conn.pump(0.01)
        h.conn.pump(0.01)
        self.assertEqual(h.statuses[-1].data_lost, False)
        self.assertTrue(h.conn.needs_reconciliation)

    def test_informational_farm_notices_change_nothing(self):
        h = Harness()
        h.conn.connect()
        h.fake.callbacks.error(-1, 2104, "Market data farm connection is OK:usfarm")
        h.conn.pump(0.01)
        self.assertEqual(h.states(), ["connected"])

    def test_heartbeat_probes_on_its_interval(self):
        h = Harness()
        h.conn.connect()
        h.conn.check_heartbeat()
        self.assertEqual(len(h.fake.called("req_current_time")), 1)
        h.conn.pump(0.01)
        h.conn.check_heartbeat()
        self.assertEqual(len(h.fake.called("req_current_time")), 1)
        h.clock.now += 30.0
        h.conn.check_heartbeat()
        self.assertEqual(len(h.fake.called("req_current_time")), 2)
        self.assertEqual(h.conn.last_server_time, 1_800_000_000)

    def test_unanswered_heartbeat_is_a_disconnect(self):
        h = Harness()
        h.conn.connect()
        h.fake.answer_current_time = False
        h.conn.check_heartbeat()
        h.clock.now += 10.0
        h.conn.check_heartbeat()
        self.assertFalse(h.conn.connected)
        self.assertEqual(h.statuses[-1].reason, "heartbeat-timeout")

    def test_restoration_clears_a_probe_left_over_from_before_the_outage(self):
        h = Harness()
        h.conn.connect()
        h.fake.answer_current_time = False
        h.conn.check_heartbeat()
        h.fake.callbacks.error(-1, 1100, "lost")
        h.conn.pump(0.01)
        h.clock.now += 100.0  # the outage outlasts heartbeat_timeout
        h.fake.callbacks.error(-1, 1102, "Connectivity restored - data maintained.")
        h.conn.pump(0.01)
        h.conn.check_heartbeat()
        self.assertTrue(h.conn.connected)
        self.assertNotIn("heartbeat-timeout", [s.reason for s in h.statuses])
        # A fresh probe goes out at once, with its own deadline.
        self.assertEqual(len(h.fake.called("req_current_time")), 2)

    def test_requests_refuse_when_disconnected(self):
        h = Harness()
        with self.assertRaises(NotConnected):
            h.conn.require_connected()


class MaintainTests(unittest.TestCase):
    """maintain() is what brings a lost link back; nothing else reconnects."""

    def test_a_socket_close_is_reconnected(self):
        h = Harness()
        h.conn.connect()
        h.conn.mark_reconciled()
        h.fake.drop()
        h.conn.pump(0.01)
        h.conn.maintain()
        self.assertTrue(h.conn.connected)
        self.assertEqual([c[3] for c in h.fake.called("connect")], [11, 11])
        self.assertTrue(h.conn.needs_reconciliation)

    def test_an_unanswered_heartbeat_is_reconnected(self):
        h = Harness()
        h.conn.connect()
        h.fake.answer_current_time = False
        h.conn.maintain()
        h.clock.now += 10.0
        h.conn.maintain()
        self.assertTrue(h.conn.connected)
        self.assertEqual(len(h.fake.called("connect")), 2)
        self.assertEqual(h.states()[-2:], ["disconnected", "connected"])

    def test_lost_ibkr_connectivity_waits_for_gateway_to_restore_it(self):
        h = Harness()
        h.conn.connect()
        h.fake.callbacks.error(-1, 2110, "Connectivity between TWS and server is broken.")
        h.conn.pump(0.01)
        h.clock.now += 59.0
        h.conn.maintain()
        self.assertFalse(h.conn.connected)
        self.assertEqual(len(h.fake.called("connect")), 1)
        h.fake.callbacks.error(-1, 1101, "Connectivity restored - data lost.")
        h.conn.pump(0.01)
        h.clock.now += 120.0
        h.conn.maintain()
        self.assertTrue(h.conn.connected)
        self.assertEqual(len(h.fake.called("connect")), 1)

    def test_connectivity_not_restored_in_time_drops_the_link_and_reconnects(self):
        h = Harness()
        h.conn.connect()
        h.conn.mark_reconciled()
        h.fake.callbacks.error(-1, 1100, "lost")
        h.conn.pump(0.01)
        h.clock.now += 60.0
        h.conn.maintain()
        self.assertTrue(h.conn.connected)
        self.assertEqual(len(h.fake.called("connect")), 2)
        self.assertEqual(len(h.fake.called("disconnect")), 1)
        self.assertIn("connectivity-not-restored", [s.reason for s in h.statuses])
        self.assertTrue(h.conn.needs_reconciliation)

    def test_a_drop_asked_for_while_gateway_has_lost_ibkr_waits_for_the_restoration(self):
        # An upstream outage Gateway restores within restore_timeout must not
        # use up connect attempts: the drop waits for 1101/1102, then happens.
        h = Harness(max_connect_attempts=1)
        h.conn.connect()
        h.conn.mark_reconciled()
        h.fake.callbacks.error(-1, 1100, "lost")
        h.conn.pump(0.01)
        h.conn.drop("untagged-read-interrupted")
        h.clock.now += 30.0
        h.conn.maintain()
        self.assertEqual(len(h.fake.called("disconnect")), 0, "the restore wait is still honoured")
        self.assertEqual(len(h.fake.called("connect")), 1)
        h.fake.callbacks.error(-1, 1102, "restored")
        h.conn.pump(0.01)
        self.assertFalse(h.conn.connected, "the restored socket is not taken back")
        self.assertEqual(len(h.fake.called("disconnect")), 1)
        self.assertIn("untagged-read-interrupted", [s.reason for s in h.statuses])
        h.conn.maintain()
        self.assertTrue(h.conn.connected)
        self.assertEqual(len(h.fake.called("connect")), 2)

    def test_a_drop_asked_for_during_an_outage_never_restored_reconnects_at_restore_timeout(self):
        h = Harness()
        h.conn.connect()
        h.conn.mark_reconciled()
        h.fake.callbacks.error(-1, 1100, "lost")
        h.conn.pump(0.01)
        h.conn.drop("untagged-read-interrupted")
        h.clock.now += 60.0
        h.conn.maintain()
        self.assertTrue(h.conn.connected)
        self.assertEqual(len(h.fake.called("connect")), 2)
        h.fake.callbacks.error(-1, 1102, "restored")
        h.conn.pump(0.01)
        self.assertTrue(h.conn.connected, "a stale drop does not cut the new link")

    def test_a_deferred_drop_does_not_outlive_a_socket_that_closes_during_the_outage(self):
        # Whichever way the socket closes while the drop waits, the next link
        # starts with no deferred drop, and nothing is read on the old socket.
        closes = (("connection-closed", lambda h: h.fake.drop()),
                  ("504", lambda h: h.fake.callbacks.error(-1, 504, "Not connected")),
                  ("1300", lambda h: h.fake.callbacks.error(-1, 1300, "Socket port reset")))
        for name, close in closes:
            with self.subTest(close=name):
                h = Harness()
                h.conn.connect()
                h.conn.mark_reconciled()
                h.fake.callbacks.error(-1, 1100, "lost")
                h.conn.pump(0.01)
                h.conn.drop("untagged-read-interrupted")
                close(h)
                h.conn.pump(0.01)
                self.assertFalse(h.conn.connected)
                old_inbox = h.conn.inbox
                h.conn.connect()
                self.assertIsNot(h.conn.inbox, old_inbox, "the new link reads its own inbox")
                h.fake.callbacks.error(-1, 1102, "restored")
                h.conn.pump(0.01)
                self.assertTrue(h.conn.connected, "no stale drop cuts the new link")
                self.assertEqual(len(h.fake.called("disconnect")), 0)

    def test_connectivity_lost_then_a_socket_close_is_reported_and_reconnected_within_restore_timeout(self):
        # Gateway lost IBKR's servers (1100), then the socket closed: the
        # close is reported at once, and the link is made again without
        # waiting out restore_timeout, the most the adapter ever waits.
        h = Harness(restore_timeout=60.0)
        h.conn.connect()
        h.conn.mark_reconciled()
        h.fake.callbacks.error(-1, 1100, "Connectivity between IB and Trader Workstation has been lost.")
        h.conn.pump(0.01)
        self.assertEqual(h.states()[-1], "connectivity-lost")
        lost_at = h.clock.now
        h.fake.drop()
        h.conn.pump(0.01)
        self.assertEqual((h.statuses[-1].state, h.statuses[-1].reason), ("disconnected", "connection-closed"))
        h.conn.maintain()
        self.assertLess(h.clock.now - lost_at, h.conn.config.restore_timeout)
        self.assertTrue(h.conn.connected)
        self.assertEqual(len(h.fake.called("connect")), 2)
        self.assertTrue(h.conn.needs_reconciliation, "the new link is matched again before anything is sent")

    def test_connectivity_lost_then_a_socket_close_and_no_gateway_gives_up_in_bounded_attempts(self):
        h = Harness(restore_timeout=60.0, max_connect_attempts=3)
        h.conn.connect()
        h.fake.callbacks.error(-1, 1100, "lost")
        h.conn.pump(0.01)
        h.fake.drop()
        h.conn.pump(0.01)
        h.fake.connect_behaviours = ["refused"] * 3
        with self.assertRaises(ConnectFailed):
            h.conn.maintain()
        self.assertEqual(h.states()[-1], "gave-up")
        self.assertEqual(h.sleeps, [1.0, 2.0], "the backoff is the only wait")

    def test_connectivity_lost_then_restored_on_the_same_socket_still_recovers(self):
        h = Harness(restore_timeout=60.0)
        h.conn.connect()
        h.conn.mark_reconciled()
        h.fake.callbacks.error(-1, 1100, "lost")
        h.conn.pump(0.01)
        h.clock.now += 30.0
        h.conn.maintain()
        self.assertFalse(h.conn.connected, "Gateway is given restore_timeout to restore IBKR")
        h.fake.callbacks.error(-1, 1101, "Connectivity restored - data lost.")
        h.conn.pump(0.01)
        h.conn.maintain()
        self.assertTrue(h.conn.connected)
        self.assertEqual(len(h.fake.called("connect")), 1)
        self.assertTrue(h.conn.needs_reconciliation)

    def test_a_healthy_link_is_left_alone(self):
        h = Harness()
        h.conn.connect()
        h.conn.maintain()
        h.conn.pump(0.01)
        h.conn.maintain()
        self.assertEqual(len(h.fake.called("connect")), 1)

    def test_a_client_id_conflict_on_reconnect_still_fails_closed(self):
        h = Harness()
        h.conn.connect()
        h.fake.drop()
        h.conn.pump(0.01)
        h.fake.connect_behaviours = ["client-id-in-use"]
        with self.assertRaises(ClientIdInUse):
            h.conn.maintain()
        self.assertEqual(len(h.fake.called("connect")), 2)


class PauseTests(unittest.TestCase):
    """Connection.pause applies callbacks while it waits, and returns by its deadline whatever arrives."""

    def test_a_flood_of_callbacks_cannot_hold_a_pause_past_its_deadline(self):
        h = Harness()
        h.conn.connect()
        tick = 0.01  # the time each callback takes its subscribers

        class Flood:
            """A queue that is never empty: a callback is always waiting (capped, so a failing pause still ends)."""
            taken = 0

            def get(self, timeout):
                if Flood.taken >= 200_000:
                    return None
                Flood.taken += 1
                return Event("tick_price", (1, 4, 1.0, None))
        h.conn.inbox = Flood()

        def slow(event):
            h.clock.now += tick
        h.conn.subscribe(slow)
        start = h.clock.now
        h.conn.pause(3.0)
        self.assertLessEqual(h.clock.now - start, 3.0 + tick, "pause returned by its deadline")
        self.assertLess(Flood.taken, 200_000)

    def test_a_link_lost_and_restored_during_a_pause_ends_it(self):
        # Gateway loses IBKR's servers and restores the same socket while
        # the pause waits: the wait ends so its caller sees the link changed
        # (ADR 0025 point 5), even though the link is up again.
        h = Harness()
        h.conn.connect()
        h.conn.mark_reconciled()
        changes = h.conn.link_changes
        sleeps = []

        def sleep(seconds):
            sleeps.append(seconds)
            h.clock.now += seconds
            if len(sleeps) == 1:
                h.fake.callbacks.error(-1, 1100, "Connectivity between IB and Trader Workstation has been lost.")
                h.fake.callbacks.error(-1, 1101, "Connectivity between IB and Trader Workstation has been "
                                                 "restored - data lost.")
        h.conn._sleep = sleep
        h.conn.pause(10.0)
        self.assertGreater(h.conn.link_changes, changes)
        self.assertLess(sum(sleeps), 10.0, "the pause ended once the link changed")
        while h.conn.pump(0) is not None:
            pass
        self.assertTrue(h.conn.connected, "restored on the same socket")
        self.assertTrue(h.conn.needs_reconciliation)


class LoggingTests(unittest.TestCase):
    def test_connection_logs_name_no_credential(self):
        with self.assertLogs("ibkr", level=logging.INFO) as logs:
            h = Harness()
            h.fake.connect_behaviours = ["refused", "ok"]
            h.conn.connect_with_backoff()
        text = "\n".join(logs.output).lower()
        self.assertIn("client_id=11", text)
        for word in ("password", "passwd", "secret", "token"):
            self.assertNotIn(word, text)


if __name__ == "__main__":
    unittest.main()
