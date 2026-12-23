"""One engine's connection to IB Gateway: connect, reconnect with backoff, and notice a lost link.

ADR 0025: each engine connects with its own client ID, and on every start and
reconnect the account's open orders, executions, positions and cash are read
and matched before any order is accepted. ADR 0019 (amended 2026-09-24): a
heartbeat watched from outside the system catches a wedged adapter; the
ConnectionStatus records reported here are what that heartbeat is built from.
"""
import logging
import time
from collections import deque, namedtuple
from datetime import datetime, timedelta, timezone

from tws import Inbox
from maintenance import MaintenanceSchedule

log = logging.getLogger("ibkr")

# IBKR TWS API message codes this module acts on ("Message Codes" in IBKR's
# TWS API documentation).
CODE_CLIENT_ID_IN_USE = 326
CODE_CONNECT_FAIL = 502
CODE_NOT_CONNECTED = 504
CODE_SOCKET_PORT_RESET = 1300
CODE_CONNECTIVITY_LOST = 1100
CODE_RESTORED_DATA_LOST = 1101
CODE_RESTORED_DATA_MAINTAINED = 1102
CODE_SERVER_LINK_BROKEN = 2110
# 2100 and above are warnings and notices (market-data farm status and the
# like); none of them ends a connection attempt.
FIRST_NOTICE_CODE = 2100
# The adapter's note, queued in the Inbox, that it has just asked for every
# open order (see Connection.ask_all_open_orders).
OPEN_ORDERS_ASKED = "open_orders_asked"
# The adapter's note, queued in the Inbox just before it subscribes to the
# account's values, carrying that download's ticket (see
# Connection.ask_account_values).
ACCOUNT_VALUES_ASKED = "account_values_asked"
NOTES = (OPEN_ORDERS_ASKED, ACCOUNT_VALUES_ASKED)
# The callbacks of an account-values subscription (reqAccountUpdates), and
# IBKR's 2100, "API client has been unsubscribed from account data", which
# may answer the adapter's own unsubscription: none carries a request ID.
ACCOUNT_VALUE_MESSAGES = ("account_value", "account_download_end")
CODE_ACCOUNT_UNSUBSCRIBED = 2100
# After an unsubscription, how long the link must bring no account-values
# callback before the next subscription (see Connection.settle_account_values).
ACCOUNT_VALUES_QUIET = 2.0
# Where one open-order list stands (Connection.open_order_list): callbacks
# still older than the request, the list being answered, or its end taken.
LIST_BEFORE = "before"
LIST_READING = "reading"
LIST_ENDED = "ended"
# As a session starts, Gateway sends this client's open orders and an end of
# list that nothing asked for. connect takes them before it returns, so that
# end can never land inside the first list asked for: it waits for that end,
# but no longer than VOLUNTEER_QUIET seconds with no volunteered row (or
# request_timeout, if shorter) and VOLUNTEER_MAX seconds in all.
VOLUNTEER_QUIET = 2.0
VOLUNTEER_MAX = 10.0
# The callbacks of an open-order list: the Inbox is quiet for the list once
# none of them has arrived for VOLUNTEER_QUIET seconds (see
# Connection.resync_open_orders).
LIST_MESSAGES = ("open_order", "open_order_end")

# The first request ID: IBKR answers a request's error under its request ID
# and an order's rejection under its order ID, with message codes shared by
# both, so request IDs start far above any order ID an account reaches
# (IBKR's are 32-bit) and an error on a request never names an order.
REQUEST_ID_BASE = 1 << 30
# The adapter's bulk requests (contract lookups, market-data snapshots and
# their cancels; snapshot.py) share one pacer: at most PACE_LIMIT of them in
# any PACE_WINDOW seconds. IBKR accepts at most 50 API messages a second from
# a client and warns, then disconnects, past it (TWS API documentation,
# request limitations); the margin leaves room for the few other requests a
# reading makes beside them.
PACE_LIMIT = 40
PACE_WINDOW = 1.0
# ibapi 10.51.01's MIN_SERVER_VER_PROTOBUF_CONTRACT_DATA: from this server
# version on, a contract's details arrive as protobuf messages.
PROTOBUF_CONTRACT_DATA = 205
# How long one sleep of Connection.pause lasts at most, so the callbacks
# that arrive meanwhile are applied (and fanned out) at least this often;
# a link change ends the wait early (ADR 0025 point 5).
PAUSE_SLICE = 1.0
# The longest slice of a wait that while_waiting asks to be cut (Connection._wait).
WAIT_SLICE = 1.0

ConnectionStatus = namedtuple(
    "ConnectionStatus", "state reason client_id at attempt ibkr_code data_lost")
"""One change in the link's state, for the heartbeat and alerts.

state is one of: connected, disconnected, connectivity-lost (Gateway is up
but has lost IBKR's servers), refused, reconnecting, gave-up. at is the
adapter's own UTC wall-clock time; data_lost is set only on a restoration.
"""


class ConnectFailed(Exception):
    """IB Gateway could not be reached or did not complete the handshake."""


class ClientIdInUse(ConnectFailed):
    """Another connection holds this engine's client ID (IBKR code 326).

    Retried only for 30 seconds after our own session close; never worked
    around with another ID: the ID is this engine's identity (ADR 0025 point 3), and a second holder means either a
    second copy of the engine or a misconfiguration, both a person's call.
    """


class StopRequested(BaseException):
    """Unwind on SIGTERM without a fault (docs/manual/ibkr-adapter.md, stopping during a wait)."""


class MaintenanceExpired(Exception):
    """Stop for a Gateway restart (docs/manual/ibkr-adapter.md, scheduled interruption bound)."""


class AccountNotManaged(Exception):
    """The configured account is not among the accounts this session's IBKR login manages (managedAccounts)."""


class NotConnected(Exception):
    """A request was attempted while the link is down."""


def _account_list(text):
    """IBKR's managedAccounts list ("DU1,DU2,") as a set of account IDs."""
    return frozenset(a.strip() for a in str(text).split(",") if a.strip())


def _utc_now():
    return datetime.now(timezone.utc)


class LinkChanged(NotConnected):
    """The link changed state during a read (Connection.link_changes), even if Gateway restored it: the read stands for nothing.

    Rule: ADR 0019 (one cutoff: positions, cash and orders must describe one
    coherent cutoff) and ADR 0025 point 5 (a restored link is reconciled again
    from fresh reads). Callers must treat it as a cut-off: reconcile from fresh
    reads, and never combine a read taken before the change with one taken after.
    """


class Connection:
    """The adapter's single link to IB Gateway, consumed on one thread.

    pump() takes the next callback from the Inbox, applies its effect on the
    link's state, then hands it to every subscriber, so an order report that
    arrives during an account read is never lost.

    Invariant: needs_reconciliation is set on every connect and every
    restoration, and only a caller that has matched IBKR's orders, executions
    and balances to the journal may clear it (ADR 0025 point 5).

    The adapter's loop calls maintain() regularly; it is the one place a lost
    link is brought back.
    """

    def __init__(self, api, config, status_sink, sleep=time.sleep, monotonic=time.monotonic,
                 wall_clock=_utc_now, maintenance=None, stop_event=None, while_waiting=None):
        self.api = api
        self.maintenance = maintenance or MaintenanceSchedule()
        self._nightly_restart = config.nightly_restart_schedule()
        self.stop_event = stop_event
        self.api.stop_event = stop_event
        self._maintenance_end = None
        self._maintenance_zone = None
        self._maintenance_deadline = None
        self._maintenance_expires_at = None
        self._maintenance_notice = None
        self._owns_session = False
        self._client_release_until = None
        self.config = config
        self._status_sink = status_sink
        self._sleep = sleep
        # Called before each slice of a wait longer than WAIT_SLICE (_wait): false leaves the rest whole. None: never cut.
        self._while_waiting = while_waiting
        # The times of the paced messages sent in the last PACE_WINDOW (paced).
        self._paced = deque()
        self._monotonic = monotonic
        self._wall_clock = wall_clock
        self._subscribers = []
        self._pending = deque()
        self.inbox = Inbox(self.now_utc, self._monotonic)
        self.connected = False
        self.needs_reconciliation = True
        # The adapter's own wall-clock time when the current link's handshake
        # completed (IBKR's first valid order ID), None before one does: IB
        # Gateway's connection time is checked against it, not against a
        # later reconcile's clock, since a link Gateway restores (1101/1102)
        # keeps its handshake (loop.gateway_clock_problem; ADR 0019, amended
        # 2026-10-28).
        self.connected_at = None
        self._connected_monotonic = None
        # New York's UTC offset when the current link connected, set by its
        # clock check once IB Gateway's clock is shown to be New York's,
        # None until then (orders.gateway_clock_trusted; ADR 0019, amended
        # 2026-10-28).
        self.gateway_clock_offset = None
        # The reason the link was last reported down (disconnected, or
        # Gateway losing IBKR's servers), for a stop that names why the
        # link kept going; None again once a connect succeeds.
        self.last_drop_reason = None
        # How many times the link's state has changed (each state reported:
        # connected, restored, lost, dropped). A read that sees it change
        # spans an outage, even one Gateway restored on the same socket, and
        # nothing it read before the change is combined with anything after
        # (ADR 0019: one cutoff; ADR 0025 point 5). A caller that compares it
        # before and after a read treats any change as a cut-off and reconciles
        # from fresh reads.
        self.link_changes = 0
        self.next_order_id = None
        # The lowest order ID the sender may place under, whatever IBKR's
        # nextValidId says: above every order ID of this client journalled
        # in a lifecycle report in the runs read at start, held, reported by
        # IBKR since, or sent, and above the mark saved on disk
        # (order_id_mark.py).
        # IBKR's API order IDs restart low and have come back on later days,
        # so a connect never lowers it (docs/manual/paper-trading.md, "What
        # can go wrong").
        self.order_id_floor = 0
        self.managed_accounts = frozenset()
        self.last_server_time = None
        # The latest IBKR server time answered on this link, as (IBKR's
        # epoch seconds, the adapter's wall clock and monotonic time at its
        # receipt), None until one is: the sender's clock check before each
        # send (sender.send_clock_problem; ADR 0026, amended 2026-12-11).
        self.server_clock_reading = None
        self._probe_sent_at = None
        self._last_probe_at = None
        # Monotonic time Gateway reported losing IBKR's servers (1100/2110);
        # None while it has not, or once it is restored or the link is dropped.
        self._lost_at = None
        # The reason for a drop asked for during such an outage, made once
        # Gateway restores the link (see drop).
        self._drop_when_restored = None
        self._next_req_id = REQUEST_ID_BASE
        self.time_requests = 0
        self.time_answers = 0
        # Monotonic time of a restoration that found server-time requests
        # unanswered; see _settle_time_answers.
        self._time_restored_at = None
        # Open-order lists asked for on this link, their notes taken from
        # the Inbox, and the end markers counted as their answers; see
        # ask_all_open_orders.
        self._lists_requested = 0
        self._lists_noted = 0
        self._list_ends = 0
        # Order IDs placed on this session, whose openOrder echo is expected
        # traffic, not a stray (see placing).
        self._placed = set()
        self._reset_list_alignment()
        self._reset_account_values()

    def _check_stop(self):
        if self.stop_event is not None and self.stop_event.is_set():
            raise StopRequested()

    def _wait(self, seconds):
        """Wait seconds, ending at once on a stop. A long one, as for the nightly restart window, is cut into slices
        while while_waiting, called before each, says so, since no step of the loop runs meanwhile."""
        while self._while_waiting is not None and seconds > WAIT_SLICE and self._while_waiting():
            self._wait_slice(WAIT_SLICE)
            seconds -= WAIT_SLICE
        self._wait_slice(seconds)

    def _wait_slice(self, seconds):
        self._check_stop()
        if self.stop_event is None:
            self._sleep(seconds)
        elif self.stop_event.wait(seconds):
            raise StopRequested()
        self._check_stop()

    def _get(self, timeout):
        # Queue waits use short slices because Python's Queue cannot select
        # on the stop Event (docs/manual/ibkr-adapter.md, stopping during a wait).
        self._check_stop()
        if self.stop_event is None or timeout <= 0:
            return self.inbox.get(timeout)
        deadline = time.monotonic() + timeout
        while True:
            event = self.inbox.get(min(0.1, max(0, deadline - time.monotonic())))
            self._check_stop()
            if event is not None or time.monotonic() >= deadline:
                return event

    def _reset_account_values(self):
        # Account-values downloads asked for on this link (their tickets);
        # the account whose download was unsubscribed before IBKR ended it
        # (None when none was); and
        # the monotonic time until which the link must stay quiet of
        # account-values callbacks before the next subscription (None once
        # it has). See settle_account_values.
        self._values_asked = 0
        self._values_unended = None  # the account whose download the last read gave up on
        self._values_quiet_until = None

    def _reset_list_alignment(self):
        # The volunteered rows and end connect kept for pump(), which are
        # Gateway's own list, not strays; the count of strays (an end with
        # no list outstanding, a row with none outstanding); and whether the
        # link must be pumped quiet before the next list is asked.
        self._volunteered = 0
        self.open_order_strays = 0
        self._resync_due = False

    # -- state reporting -------------------------------------------------
    def _report(self, state, reason="", attempt=None, ibkr_code=None, data_lost=None):
        status = ConnectionStatus(state, reason, self.config.client_id, self._wall_clock(),
                                  attempt, ibkr_code, data_lost)
        self.link_changes += 1
        if state in ("disconnected", "connectivity-lost"):
            self.last_drop_reason = reason
        log.info("ibkr link state=%s reason=%s client_id=%d attempt=%s code=%s", state, reason,
                 self.config.client_id, attempt, ibkr_code)
        self._status_sink(status)

    def subscribe(self, handler):
        """Register handler(event) to receive every callback pump() takes."""
        self._subscribers.append(handler)

    def require_connected(self):
        if not self.connected:
            raise NotConnected("IB Gateway link is down")

    def mark_reconciled(self):
        """Record that IBKR's orders, executions and balances were matched; refused for an unmanaged account.

        Matching the journal against a login that does not trade the
        configured account proves nothing about that account, so the link
        stays unreconciled (fail closed).
        """
        if self.config.account_id not in self.managed_accounts:
            raise AccountNotManaged("account {!r} is not among the accounts this IBKR login manages ({}); the "
                                    "link is not reconciled".format(self.config.account_id,
                                                                    ", ".join(sorted(self.managed_accounts)) or
                                                                    "none reported"))
        self.needs_reconciliation = False

    def require_reconciliation(self):
        """Mark the link as needing a reconcile before anything is sent on it again (ADR 0025 point 5).

        For a read of IBKR's orders that did not end on a link that stays
        up: nothing read on it since the last reconcile is taken as whole.
        """
        self.needs_reconciliation = True

    def now_utc(self):
        """The adapter's own wall-clock time; never IBKR's.

        It stamps receipts, and it is the one clock the sender reads for the
        pre-close cut-off and the session date: the clock the clock check
        validates against IBKR's (ADR 0026, amended 2026-12-11).
        """
        return self._wall_clock()

    def gateway_clock_fresh(self):
        """Whether this handshake is within the configured clock-check interval (ADR 0019).

        Reading ibapi's cached connection time again never renews it. Use
        elapsed monotonic time too, so a wall-clock rollback cannot prolong
        trust; a wall clock earlier than the handshake is unchecked.
        """
        if not self.connected or self.connected_at is None or self._connected_monotonic is None:
            return False
        interval = self.config.gateway_clock_check_interval
        return (0 <= (self.now_utc() - self.connected_at).total_seconds() <= interval
                and 0 <= self._monotonic() - self._connected_monotonic <= interval)

    def server_clock_age(self):
        """Seconds of monotonic time since the latest server-time answer on this link, None with none.

        Monotonic, so a wall clock set back or forward cannot make an old
        check look recent (ADR 0026, amended 2026-12-11).
        """
        if self.server_clock_reading is None:
            return None
        return self._monotonic() - self.server_clock_reading[2]

    def request_server_time(self):
        """Ask IBKR for its server time; return the ticket its answer will carry.

        IBKR answers reqCurrentTime in request order, so the answer to ticket n
        is the n-th current_time callback since connect: once time_answers
        reaches n, that callback is this request's answer, not an earlier one.
        Raises NotConnected if the link had to be dropped because that count
        could no longer be trusted (see _settle_time_answers).
        """
        if not self._settle_time_answers():
            raise NotConnected("server-time answers could not be matched to requests")
        self.time_requests += 1
        self.api.req_current_time()
        return self.time_requests

    def _settle_time_answers(self):
        """Drop the link once an outage leaves server-time answers unmatchable; False if dropped.

        An outage (1100/2110) can swallow a reqCurrentTime answer, or only
        delay it, and IBKR's answers carry no request ID. Within
        request_timeout of the restoration an old answer may still arrive
        and the count stays exact, so a read fails closed rather than taking
        an old answer as fresh. Once that deadline has passed with any
        request still unanswered, a lost answer and a late one can no longer
        be told apart (a fresh answer fills the lost one's place in the
        count), so the link is dropped: the reconnected session has a new
        Inbox, which no old answer can reach, and counts from zero.
        """
        if self._time_restored_at is None:
            return True
        if self._monotonic() - self._time_restored_at < self.config.request_timeout:
            return True
        self._time_restored_at = None
        if self.time_answers >= self.time_requests:
            return True
        self._abandon()
        self._report("disconnected", "time-answers-unmatched")
        return False

    def ask_all_open_orders(self):
        """Ask IBKR for every open order (reqAllOpenOrders); return the ticket open_order_list reads it by.

        IBKR's open orders and the end of their list carry no request ID,
        so at most one list is outstanding on the link at a time: while an
        earlier list has not ended, this waits for its end (taking its late
        rows as that list's, never this one's) up to request_timeout, and
        if it does not come drops the link and raises NotConnected, since no
        later list on the link could be told from it (ADR 0019: a list not
        read in full is unread). Gateway's volunteered list was taken by
        connect. After a row or end with no list outstanding, or a connect
        that saw no volunteered end, the link is pumped quiet first
        (resync_open_orders), so a link one list behind is brought level
        before it is read again; a list that merely ended with no row of
        its own (as every list does with no open order at IBKR) costs the
        next read no wait. The request is noted in the Inbox just before it is sent:
        every callback queued ahead of the note arrived before the request
        left and is no part of its answer, and an end taken with no list
        outstanding ends nothing. NotConnected while the link is down.
        """
        self.require_connected()
        if self._list_ends < self._lists_requested:
            self._await_list_end()
        if self._resync_due:
            self.resync_open_orders()
        self._lists_requested += 1
        self.inbox.note(OPEN_ORDERS_ASKED)
        self.api.req_all_open_orders()
        return self._lists_requested

    def settle_account_values(self):
        """Bring the link level with IBKR's account values before a read subscribes to them; NotConnected if it cannot.

        IBKR's account values (updateAccountValue, accountDownloadEnd, and
        the 2100 that may answer an unsubscription) carry no request ID, so
        nothing in a callback tells one subscription's from the next. After
        the last read's unsubscription, IBKR may still have rows on the way
        that it sent before the unsubscription took effect, and the 2100
        answering it. So: a download the last read gave up on before IBKR
        ended it is waited out (its late end, naming that download's
        account, taken; an end naming another account is no end of it) up
        to request_timeout, and the link is dropped if the end does not
        come (a late end would end the next download early); then the link
        is pumped until no account-values callback has arrived for
        ACCOUNT_VALUES_QUIET seconds since the unsubscription, judged only
        after a drain that takes every callback already queued, and
        dropped if they keep coming for
        VOLUNTEER_MAX seconds, that drain included. What is pumped here is taken as nobody's:
        no read is subscribed. The read must call this before it asks for
        anything else, since every callback pumped here is consumed.

        Rule: ADR 0019 (one coherent cutoff; an unavailable balance is not
        zero) and ADR 0025 point 5 (a late answer must not complete a later
        read).
        """
        self.require_connected()
        deadline = self._monotonic() + self.config.request_timeout
        while self._values_unended:
            self._settle_step(deadline, "account-values-unended")
        hard = self._monotonic() + VOLUNTEER_MAX
        while self._values_quiet_until is not None:
            if self._monotonic() >= self._values_quiet_until:
                # A callback queued during the last wait is taken before the
                # link is called quiet; one found counts quiet again from it
                # (ADR 0019: one coherent cutoff). The drain is held to the
                # same hard bound as every other settle step (ADR 0019:
                # bounded waits), one slice past it as _settle_step allows.
                while self.connected and self.pump(0) is not None:
                    if self._monotonic() >= hard + PAUSE_SLICE:
                        self._drop_unlevel("account-values-unquiet")
                if not self.connected:
                    raise NotConnected("IB Gateway link is down")
                if self._monotonic() >= self._values_quiet_until:
                    self._values_quiet_until = None
                    break
                continue
            self._settle_step(min(self._values_quiet_until, hard), "account-values-unquiet", hard)

    def account_values_unended(self):
        """Whether a given-up account-values download's end is still to come (settle_account_values)."""
        return self._values_unended is not None

    def account_values_level(self):
        """Whether the link is level with IBKR's account values now, so a read may subscribe without settling it first.

        For a read that may be given up (margin_reading): settle_account_values
        waits, and drops a link it cannot bring level, which makes the adapter
        reconcile again; this does neither. It takes the callbacks already
        here, at most PAUSE_SLICE seconds of them, and judges as that does: no
        download unended, and no account-values callback for
        ACCOUNT_VALUES_QUIET seconds since the last unsubscription (ADR 0019:
        one coherent cutoff; ADR 0025 point 5: a late answer must not complete
        a later read). A caller told False must not subscribe.
        """
        deadline = self._monotonic() + PAUSE_SLICE
        while self.connected and self.pump(0) is not None:
            if self._monotonic() >= deadline:
                return False
        if not self.connected or self._values_unended:
            return False
        if self._values_quiet_until is not None:
            if self._monotonic() < self._values_quiet_until:
                return False
            self._values_quiet_until = None
        return True

    def _settle_step(self, until, reason, hard=None):
        """One step of settle_account_values: take a callback or wait; drop the link and raise once past the bound."""
        if not self.connected:
            raise NotConnected("IB Gateway link is down")
        bound = until if hard is None else hard
        taken = self.pump(0) is not None
        now = self._monotonic()
        # A callback already here is taken before the bound is checked; a
        # stream that never lets up is still bounded, one slice past it.
        if (now >= bound + PAUSE_SLICE) if taken else (now >= bound):
            self._drop_unlevel(reason)
        if not taken:
            self._wait(max(0.0, min(PAUSE_SLICE, until - now)))

    def _drop_unlevel(self, reason):
        """Drop a link not level with IBKR's account values and raise NotConnected."""
        log.info("ibkr account values: the link is not level with IBKR's account values (%s), so it is "
                 "made again", reason)
        self.drop(reason)
        raise NotConnected("IB Gateway link dropped: {}".format(reason))

    def ask_account_values(self, account):
        """Subscribe to account's values (reqAccountUpdates); return the download's ticket.

        The request is noted in the Inbox, with the ticket, just before it is
        sent: every account-values callback queued ahead of the note arrived
        before the subscription and is no part of its download
        (account.AccountValues). Call settle_account_values first.
        """
        self.require_connected()
        self._values_asked += 1
        self.inbox.note(ACCOUNT_VALUES_ASKED, self._values_asked)
        self.api.req_account_updates(True, account)
        return self._values_asked

    def end_account_values(self, account, ended):
        """Unsubscribe from account's values if the link is up; ended says whether IBKR ended the download.

        The next read settles the link first (settle_account_values): a
        dead socket ends every subscription itself, and a new link starts
        level.
        """
        if not self.connected:
            return
        self.api.req_account_updates(False, account)
        self._values_unended = self._values_unended or (None if ended else account)
        self._values_quiet_until = self._monotonic() + ACCOUNT_VALUES_QUIET

    def _await_list_end(self):
        """Take callbacks until the outstanding open-order list ends; drop the link if it does not in request_timeout."""
        for _ in self.events(self.config.request_timeout):
            if not self.connected or self._list_ends >= self._lists_requested:
                break
        if not self.connected:
            raise NotConnected("IB Gateway link is down")
        if self._list_ends < self._lists_requested:
            self.drop("open-order-list-unended")
            raise NotConnected("an earlier open-order list never ended, so no later one on this link can be read")

    def resync_open_orders(self):
        """Take callbacks until no open-order row or end has arrived for VOLUNTEER_QUIET seconds (or request_timeout).

        Waits first for any list still outstanding to end (as
        ask_all_open_orders does). An end not a list's own that landed
        inside a list leaves the link one list behind, each list ending on
        the one before's end; once the Inbox is quiet, every late row and
        end has been taken with no list outstanding, counted as strays
        (open_order_strays), and the next list is answered by its own end
        (ADR 0025 point 5: matched in full before anything is sent). A link
        never quiet within VOLUNTEER_MAX seconds is dropped (ADR 0019: a
        list not read in full is unread), even when the cap cuts the last
        quiet window short. NotConnected while the link is down or once
        dropped.
        """
        self.require_connected()
        if self._list_ends < self._lists_requested:
            self._await_list_end()
        quiet = min(VOLUNTEER_QUIET, self.config.request_timeout)
        now = self._monotonic()
        until, quiet_until = now + VOLUNTEER_MAX, now + quiet
        while True:
            now = self._monotonic()
            if now >= quiet_until:
                break
            # A wait the VOLUNTEER_MAX cap cuts short is no quiet: a link
            # silent for less than the quiet window at the cap is dropped.
            capped = until < quiet_until
            if now >= until:
                capped = True
                event = None
            else:
                event = self.pump(min(until, quiet_until) - now)
            if not self.connected:
                raise NotConnected("IB Gateway link is down")
            if event is None:
                if capped:
                    self.drop("open-orders-never-quiet")
                    raise NotConnected("IBKR's open orders never stopped arriving, so no list on this link can be "
                                       "read")
                break
            if event.name in LIST_MESSAGES:
                quiet_until = self._monotonic() + quiet
        self._resync_due = False

    def open_order_list(self, ticket):
        """Where the list ask_all_open_orders gave ticket for stands: LIST_BEFORE, LIST_READING or LIST_ENDED.

        Read after each callback pump() takes: an open order taken while
        the list is LIST_READING is part of its answer.
        """
        if self._lists_noted < ticket:
            return LIST_BEFORE
        if self._list_ends >= ticket:
            return LIST_ENDED
        return LIST_READING

    def placing(self, order_id):
        """Note that the adapter is placing order_id on this session, just before placeOrder is sent.

        IBKR echoes every order placed with an openOrder outside any list:
        that row is matched to the placement by its order ID and is no
        stray, so the next read is not pumped quiet for it. A row of any
        other order with no list outstanding, or a later row for this one,
        is still a stray (ADR 0019: a list not read in full is unread).
        """
        self._placed.add(order_id)

    def pause(self, seconds):
        """Wait seconds (the injected sleep), applying every callback as it arrives; ends early if the link changes.

        The deadline is checked after every callback, so callbacks that keep
        arriving cannot hold the wait past it (fail closed, AGENTS.md: a
        wait is bounded). It ends early once the link goes or changes state
        at all (link_changes), even if Gateway restored it meanwhile, so
        the caller sees the outage.

        Rule: ADR 0025 point 5 and ADR 0019 (one cutoff). A caller must compare
        link_changes after the return and, on any change, treat its read as a
        cut-off.
        """
        deadline = self._monotonic() + seconds
        changes = self.link_changes
        while True:
            drained = False
            while True:
                if self.pump(0) is None:
                    drained = True
                    break
                if self._monotonic() >= deadline or self.link_changes != changes:
                    break
            remaining = deadline - self._monotonic()
            if remaining <= 0 or not self.connected or self.link_changes != changes:
                return
            if drained:
                self._wait(min(remaining, PAUSE_SLICE))

    def _log_server_version(self):
        """Log the server version this session negotiated, and so which of ibapi's two decoders reads IBKR's answers.

        ibapi 10.51.01 decodes a contract's details from IBKR's protobuf
        messages from server version PROTOBUF_CONTRACT_DATA on, and from the
        older text messages below it; the adapter's doubles are captured from
        both (tests/testdata/ibapi_shapes.json). The same-day probe reports
        this line, so the path the live Gateway uses is on record (docs/live-
        trading/lessons-2026-10.md L5).
        """
        version = self.api.server_version()
        path = ("unknown" if not isinstance(version, int) else
                "protobuf" if version >= PROTOBUF_CONTRACT_DATA else "text")
        log.info("ibkr gateway server_version=%s contract_data=%s", version, path)

    def paced(self, send, *args):
        """send(*args), once fewer than PACE_LIMIT paced messages went in the last PACE_WINDOW seconds.

        The wait is the injected sleep alone, never a pump: the answers to
        requests already sent stay queued in the Inbox for the read that
        asked them (snapshot.read_marks, resolve_contracts), so pacing can
        neither drop nor reorder one. Rule: IBKR's 50-messages-a-second limit
        (PACE_LIMIT); a burst past it would cost the link, not just the
        request.
        """
        while True:
            now = self._monotonic()
            while self._paced and now - self._paced[0] >= PACE_WINDOW:
                self._paced.popleft()
            if len(self._paced) < PACE_LIMIT:
                break
            self._wait(max(0.0, self._paced[0] + PACE_WINDOW - now))
        self._paced.append(self._monotonic())
        return send(*args)

    def new_req_id(self):
        req_id = self._next_req_id
        self._next_req_id += 1
        return req_id

    # -- connecting ------------------------------------------------------
    def connect(self):
        """Open the link and wait for IBKR's first valid order ID, which marks it ready."""
        self._check_stop()
        cfg = self.config
        log.info("ibkr connecting host=%s port=%d client_id=%d", cfg.host, cfg.port, cfg.client_id)
        # A fresh Inbox per attempt: a callback from an abandoned session can
        # never be read as part of this one.
        self.inbox = Inbox(self.now_utc, self._monotonic)
        self._pending.clear()
        self.connected_at = None
        self._connected_monotonic = None
        self.gateway_clock_offset = None
        self.managed_accounts = frozenset()
        self._probe_sent_at = None
        self._last_probe_at = None
        self._lost_at = None
        # A drop deferred on the old link belongs to it: the new link starts
        # with none, whichever path led here.
        self._drop_when_restored = None
        self.time_requests = 0
        self.time_answers = 0
        # A new link has no clock check of its own until IBKR answers on it.
        self.server_clock_reading = None
        self._time_restored_at = None
        self._lists_requested = 0
        self._lists_noted = 0
        self._list_ends = 0
        self._placed = set()
        self._reset_list_alignment()
        self._reset_account_values()
        # One deadline covers the socket connect, IBKR's handshake and the
        # wait for nextValidId: EClient.connect is synchronous, so a deadline
        # started after it returns would not bound a stalled socket.
        timeout = cfg.connect_timeout
        if self._client_release_until is not None and self._client_release_until > self._monotonic():
            timeout = min(timeout, self._client_release_until - self._monotonic())
        deadline = self._monotonic() + timeout
        try:
            self.api.connect(cfg.host, cfg.port, cfg.client_id, self.inbox, timeout)
        except (ConnectFailed, OSError) as err:
            self._abandon()
            raise ConnectFailed("socket connect failed: {}".format(err)) from None
        while True:
            remaining = deadline - self._monotonic()
            event = self._get(remaining) if remaining > 0 else None
            if event is None:
                self._abandon()
                raise ConnectFailed("no handshake within connect_timeout")
            if event.name == "next_valid_id":
                self.connected_at = self._wall_clock()
                self._connected_monotonic = self._monotonic()
                self.next_order_id = event.args[0]
                # ADR 0025: nextValidId accepts this session's fixed client ID.
                # Our close during the volunteered read therefore needs release grace.
                self._owns_session = True
                self._client_release_until = None
                self._take_volunteered_list()
                self.connected = True
                self.needs_reconciliation = True
                self.last_drop_reason = None
                self._report("connected")
                self._log_server_version()
                return
            if event.name == "managed_accounts":
                # The session's own state, read here: nothing else needs it.
                self._apply(event)
                continue
            self._fail_handshake(event)
            # Anything else (notices, the open orders Gateway volunteers on
            # connect) is kept for pump() rather than dropped.
            self._keep(event)

    def _fail_handshake(self, event):
        """Abandon the attempt (ConnectFailed, or ClientIdInUse) on a close or a code that ends a connect."""
        if event.name == "connection_closed":
            self._abandon()
            raise ConnectFailed("Gateway closed the connection during the handshake")
        if event.name == "error":
            req_id, code = event.args[0], event.args[1]
            if code == CODE_CLIENT_ID_IN_USE:
                self._abandon()
                if self._client_release_until is None or self._monotonic() >= self._client_release_until:
                    self._report("refused", "client-id-in-use", ibkr_code=code)
                raise ClientIdInUse("client_id {} is already connected".format(self.config.client_id))
            # Only a code under no order (IBKR's -1) ends a connect: IBKR
            # answers an order's message under its order ID, 0 for an order
            # placed by hand, and that is kept for pump().
            if code < FIRST_NOTICE_CODE and (req_id is None or req_id < 0):
                self._abandon()
                raise ConnectFailed("IBKR code {} during the handshake".format(code))

    def _keep(self, event):
        """Keep a callback connect took for pump(); a row or end of Gateway's volunteered list is no stray."""
        if event.name in LIST_MESSAGES:
            self._volunteered += 1
        self._pending.append(event)

    def _take_volunteered_list(self):
        """Keep for pump() the open orders and end Gateway volunteers as the session starts (see VOLUNTEER_QUIET).

        Taken before the first list is asked for, they stand ahead of its
        note in the queue, so the volunteered end ends nothing. When no end
        comes in time the session goes on without it; a start's or
        reconnect's read of the open orders stands only once two reads in a
        row agree (orders.collect_settled_broker_orders), and the first list
        asked is pumped quiet first (resync_open_orders). A close or a code
        that ends a connect, taken here, fails the attempt as it does
        during the handshake, so connect_with_backoff retries it: a link
        already lost is never reported connected.
        """
        quiet = min(VOLUNTEER_QUIET, self.config.request_timeout)
        now = self._monotonic()
        until, quiet_until = now + VOLUNTEER_MAX, now + quiet
        while True:
            wait = min(until, quiet_until) - self._monotonic()
            event = self._get(wait) if wait > 0 else None
            if event is None:
                self._resync_due = True
                return
            self._fail_handshake(event)
            self._keep(event)
            if event.name == "open_order_end":
                return
            if event.name in ("open_order", "order_status"):
                quiet_until = self._monotonic() + quiet

    def in_nightly_restart(self):
        """Whether now is inside the nightly Gateway restart window (docs/manual/ibkr-adapter.md, nightly Gateway restart)."""
        return self._nightly_restart.window_end(self.now_utc()) is not None

    def wait_for_nightly_restart(self):
        """On a failure inside the nightly window, close and wait; otherwise return False.

        Rule: docs/manual/ibkr-adapter.md, nightly Gateway restart. A failed
        reading is discarded, never replaced by zero (ADR 0019). Reuse the
        stop-aware wait and pin elapsed time so a clock rollback cannot
        prolong this wait (ADR 0025, scheduled interruptions).
        """
        now = self.now_utc()
        end = self._nightly_restart.window_end(now)
        if end is None:
            return False
        deadline = self._monotonic() + (end - now).total_seconds()
        self.needs_reconciliation = True
        self._abandon()
        log.info("ibkr link: nightly Gateway restart; waiting quietly until %s before connecting again", end.isoformat())
        self._report("reconnecting", "nightly-restart")
        while True:
            remaining = min((end - self.now_utc()).total_seconds(), deadline - self._monotonic())
            if remaining <= 0:
                return True
            self._wait(remaining)

    def connect_with_backoff(self):
        """Retry connection failures; an own-close 326 gets a fixed release grace.

        ADR 0025 point 3 keeps the ID fixed. The own-close grace is separate
        from failed-connect attempts and never renewed by a refused socket
        (docs/manual/ibkr-adapter.md, scheduled interruptions).
        """
        cfg = self.config
        delay = cfg.backoff_initial
        attempt = 1
        while True:
            self._check_stop()
            try:
                self.connect()
                return
            except ClientIdInUse:
                remaining = (self._client_release_until - self._monotonic()
                             if self._client_release_until is not None else 0)
                if remaining <= 0:
                    raise
                wait = min(delay, remaining)
                log.info("ibkr link: client id %d still held after our own close; waiting %gs "
                         "for Gateway to remove it (%gs remain)", cfg.client_id, wait, remaining)
                self._wait(wait)
                delay = min(delay * 2, cfg.backoff_max)
            except ConnectFailed as err:
                log.info("ibkr connect attempt=%d failed: %s", attempt, err)
                if self.wait_for_nightly_restart():
                    attempt = 1
                    delay = cfg.backoff_initial
                    continue
                if attempt >= cfg.max_connect_attempts:
                    self._report("gave-up", str(err), attempt=attempt)
                    raise ConnectFailed("gave up after {} attempts: {}".format(attempt, err)) from None
                attempt += 1
                self._report("reconnecting", "retry", attempt=attempt)
                self._wait(delay)
                delay = min(delay * 2, cfg.backoff_max)

    def reconnect(self):
        """Drop whatever is left of the old link and connect again with the same client ID."""
        self._abandon()
        self.connect_with_backoff()

    @property
    def upstream_lost(self):
        """Whether Gateway has lost IBKR's servers (1100/2110) and not yet had them restored."""
        return self._lost_at is not None

    def drop(self, reason):
        """Drop the link on purpose; maintain() then connects again, and the new link needs reconciling.

        For a link on which answers that carry no request ID can no longer
        be matched to their requests: the reconnected session has a new
        Inbox, which no answer of the old one can reach. While Gateway has
        lost IBKR's servers (1100/2110) the drop waits for the restoration
        (1101/1102) or the bound maintain() enforces: the later of the
        scheduled window end and restore_timeout after loss (ADR 0025),
        otherwise restore_timeout. An outage restored in time does not
        use up the connect attempts; the
        restored socket is then dropped, never read on.
        """
        if self._lost_at is not None:
            self._drop_when_restored = reason
            return
        self._abandon()
        self._report("disconnected", reason)

    def maintain(self):
        """Keep the link up: probe its heartbeat, and reconnect it once it is lost.

        While Gateway reports it has lost IBKR's servers (1100/2110), Gateway
        reconnects to them itself, so the adapter waits for its restoration
        (1101/1102) until the later of the scheduled window end and
        restore_timeout after loss, or outside a window up to restore_timeout. Scheduled expiry stops for a Gateway restart;
        outside expiry drops the link and reconnects (docs/manual/ibkr-adapter.md).
        Any other lost link is reconnected at once, with
        backoff. ClientIdInUse and a give-up propagate: both are a person's
        call (ADR 0025 point 3).
        """
        self._check_stop()
        # ADR 0025: drain only what is queued at entry before checking expiry,
        # so incoming traffic cannot postpone the bound or outside reconnect.
        # Restoration is judged at receipt; a closed socket must reconnect.
        for _ in range(len(self._pending) + self.inbox.queued_count()):
            if self._lost_at is None or self.pump(0) is None:
                break
        if self.connected:
            self.check_heartbeat()
        if self._lost_at is not None:
            if self._maintenance_end is not None:
                self._check_maintenance_end()
                if self._monotonic() >= self._maintenance_notice:
                    self._log_maintenance_wait()
                self.pump(min(.1, self._maintenance_deadline - self._monotonic()))
                return
            if self._monotonic() - self._lost_at < self.config.restore_timeout:
                self.pump(min(.1, self._lost_at + self.config.restore_timeout - self._monotonic()))
                return
            self._report("disconnected", "connectivity-not-restored")
            self.reconnect()
            return
        if not self.connected:
            self.reconnect()

    def _abandon(self):
        if self._owns_session and self.api.is_connected():
            self._client_release_until = self._monotonic() + 30.0
        self._owns_session = False
        self.connected = False
        self.gateway_clock_offset = None
        self._lost_at = None
        self._drop_when_restored = None
        try:
            self.api.disconnect()
        except Exception as err:  # the link is being discarded either way
            log.info("ibkr disconnect during cleanup failed: %s", type(err).__name__)
        self._check_stop()

    # -- consuming callbacks ---------------------------------------------
    def pump(self, timeout):
        """Take one callback (waiting up to timeout seconds), apply it, and fan it out; None if none.

        The adapter's own notes (OPEN_ORDERS_ASKED) are applied and returned
        but never fanned out: they are no callback of IBKR's.
        """
        self._check_stop()
        event = self._pending.popleft() if self._pending else self._get(timeout)
        if event is None:
            return None
        self._apply(event)
        if event.name in NOTES:
            return event  # the adapter's own note, not IBKR's callback
        for handler in self._subscribers:
            handler(event)
        return event

    def pump_queued(self, seconds):
        """Apply the callbacks queued at entry, beginning none after seconds have passed; True if every one was taken.

        A drain capped at the count queued at entry cannot be extended by
        incoming traffic (as maintain's, ADR 0025); the time bound is checked
        before each callback, so one begun in time is finished. False means
        the bound stopped it with callbacks queued at entry still unapplied:
        no cut-off at entry is established. A stop is honoured at entry even
        when nothing is queued (StopRequested).

        Rule: ADR 0019 (one coherent cutoff; bounded waits).
        """
        self._check_stop()
        deadline = self._monotonic() + seconds
        for _ in range(len(self._pending) + self.inbox.queued_count()):
            if self._monotonic() >= deadline:
                return False
            if self.pump(0) is None:
                break
        return True

    def events(self, timeout):
        """Yield callbacks until timeout seconds have passed with the stream not yet finished."""
        deadline = self._monotonic() + timeout
        while True:
            remaining = deadline - self._monotonic()
            if remaining <= 0:
                return
            event = self.pump(remaining)
            if event is None:
                return
            yield event

    def _apply(self, event):
        if event.name == "managed_accounts":
            self.managed_accounts = _account_list(event.args[0])
        elif event.name == "connection_closed":
            if self.connected or self._lost_at is not None:
                self.connected = False
                self._lost_at = None
                self._report("disconnected", "connection-closed")
        elif event.name == OPEN_ORDERS_ASKED:
            self._lists_noted += 1
        elif event.name in ACCOUNT_VALUE_MESSAGES or (
                event.name == "error" and len(event.args) >= 2 and event.args[1] == CODE_ACCOUNT_UNSUBSCRIBED):
            self._account_values_seen(event)
        elif event.name in LIST_MESSAGES and self._list_ends >= self._lists_noted and self._volunteered:
            self._volunteered -= 1  # Gateway's volunteered list, which connect took
        elif event.name == "open_order":
            if self._list_ends >= self._lists_noted and not self._is_echo(event):
                # A row with no list outstanding, other than IBKR's echo of
                # an order placed on this session (see placing), is a stray
                # as an end is: the next list is asked only once the link is
                # pumped quiet (ADR 0019: a list not read in full is unread).
                self.open_order_strays += 1
                self._resync_due = True
        elif event.name == "open_order_end":
            if self._list_ends < self._lists_noted:
                # A list that ends before any row of its own is no signal on
                # its own: with no open order at IBKR every list has that
                # shape. An end not its own that ended it leaves its own end
                # to arrive later as a stray, which brings the link level.
                self._list_ends += 1
            else:
                self.open_order_strays += 1
                self._resync_due = True
                log.info("ibkr open-order list end with no list outstanding ignored")
        elif event.name == "current_time":
            self.time_answers += 1
            self.last_server_time = event.args[0]
            received_at = event.received_at or self.now_utc()
            received = event.received_monotonic if event.received_monotonic is not None else self._monotonic()
            self.server_clock_reading = (event.args[0], received_at, received)
            self._probe_sent_at = None
        elif event.name == "error":
            self._apply_error(event.args[1], event.received_at, event.received_monotonic)

    def _account_values_seen(self, event):
        """Note an account-values callback for settle_account_values; an error is still applied as any other."""
        # Only the unfinished download's own account ends it: an end naming
        # another account under the login is no end of it (ADR 0025 point 5).
        if event.name == "account_download_end" and event.args and event.args[0] == self._values_unended:
            self._values_unended = None
        if self._values_quiet_until is not None:
            self._values_quiet_until = max(self._values_quiet_until, self._monotonic() + ACCOUNT_VALUES_QUIET)
        if event.name == "error":
            self._apply_error(event.args[1], event.received_at, event.received_monotonic)

    def _is_echo(self, event):
        """Whether an openOrder row is IBKR's echo of an order this client placed on this session (see placing)."""
        order_id, order = event.args[0], event.args[2]
        if order_id in self._placed and getattr(order, "clientId", None) == self.config.client_id:
            self._placed.discard(order_id)  # taken once: a later row for the ID is a stray
            return True
        return False

    def _check_maintenance_end(self, received_at=None, received_monotonic=None):
        if self._lost_at is None or self._maintenance_end is None:
            return
        # ADR 0025, scheduled interruptions: a queued restoration is judged
        # against both receipt clocks; without one, use its current time.
        wall = received_at if received_at is not None else self.now_utc()
        monotonic = received_monotonic if received_monotonic is not None else self._monotonic()
        expired = wall >= self._maintenance_expires_at or monotonic >= self._maintenance_deadline
        if expired:
            self._abandon()
            raise MaintenanceExpired("IBKR connectivity did not return by the end of its scheduled "
                                     "window; a Gateway restart is the remedy")

    def _log_maintenance_wait(self):
        # The end is rendered in the zone its window is configured in, not a fixed one.
        local_end = self._maintenance_end.astimezone(self._maintenance_zone)
        ending = local_end.strftime("%H:%M %Z") + (", the later one" if local_end.fold else "")
        log.info("ibkr link: IBKR servers lost inside the scheduled window ending %s; waiting until %s",
                 ending, self._maintenance_expires_at.isoformat())
        self._maintenance_notice = self._monotonic() + 3600

    def _apply_error(self, code, received_at=None, received_monotonic=None):
        if code in (CODE_CONNECTIVITY_LOST, CODE_SERVER_LINK_BROKEN):
            self.connected = False
            if self._lost_at is None:
                self._lost_at = self._monotonic()
                now = self.now_utc()
                self._maintenance_end, self._maintenance_zone = self.maintenance.window_end_and_zone(now)
                if self._maintenance_end is not None:
                    self._maintenance_expires_at = max(
                        self._maintenance_end, now + timedelta(seconds=self.config.restore_timeout))
                    self._maintenance_deadline = self._lost_at + (self._maintenance_expires_at - now).total_seconds()
                    self._log_maintenance_wait()
                self._report("connectivity-lost", "gateway-lost-ibkr", ibkr_code=code)
        elif code in (CODE_RESTORED_DATA_LOST, CODE_RESTORED_DATA_MAINTAINED):
            self._check_maintenance_end(received_at, received_monotonic)
            if self._drop_when_restored is not None:
                reason = self._drop_when_restored
                self._abandon()
                self._report("disconnected", reason)
                return
            self.connected = True
            self.needs_reconciliation = True
            self._lost_at = None
            # A probe sent before the outage has a deadline that ran out
            # during it; the restored link gets a fresh probe instead.
            self._probe_sent_at = None
            self._last_probe_at = None
            if self.time_answers < self.time_requests:
                self._time_restored_at = self._monotonic()
            self._report("connected", "restored", ibkr_code=code,
                         data_lost=code == CODE_RESTORED_DATA_LOST)
        elif code in (CODE_NOT_CONNECTED, CODE_SOCKET_PORT_RESET):
            if self.connected or self._lost_at is not None:
                self.connected = False
                self._lost_at = None
                self._report("disconnected", "not-connected", ibkr_code=code)

    # -- heartbeat -------------------------------------------------------
    def check_heartbeat(self):
        """Probe IBKR's server time on its interval; an unanswered probe past its deadline is a disconnect.

        Call it regularly from the adapter's loop. The answer is applied by
        pump(), which records last_server_time.
        """
        if not self.connected or not self._settle_time_answers():
            return
        cfg = self.config
        now = self._monotonic()
        if self._probe_sent_at is not None:
            if now - self._probe_sent_at >= cfg.heartbeat_timeout:
                self._abandon()
                self._report("disconnected", "heartbeat-timeout")
            return
        if self._last_probe_at is None or now - self._last_probe_at >= cfg.heartbeat_interval:
            self._probe_sent_at = now
            self._last_probe_at = now
            self.request_server_time()
