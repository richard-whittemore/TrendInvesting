"""The margin account's intraday reading of Excess Liquidity, account.margin.reading version 1.

ADR 0026, point 6, note of 2026-12-15, and plan.md section 5: while the NYSE
is open the adapter reads IBKR's Excess Liquidity and net liquidation every
five minutes and sends them to the engine, whose margin-cushion alarm alone
reads them. The record carries no holding, order or price, so nothing is
sized or valued from it.

When: at each tick, 9:30 New York and every READING_EVERY after it, up to
and not including that day's close (an early close included). A tick is
judged once, at the loop's first turn after it and within TICK_GRACE. One
that cannot be used, for any reason, is missed and never made up. Whether a
tick was already read is judged from the run's engine log, never from
memory alone: a tick with a committed reading whose time falls in its own
five minutes is never read again, a restart inside the grace minute
included. A restart there may try again an attempt that left no trace in
the log (a failed read, a reading dropped unsent). The guarantee is per
engine run: a fresh run holds only its own log, and reads nothing until its
first full snapshot. Two upgrade limits stand (docs/manual/ibkr-adapter.md,
"The margin reading during the day"): a reading an adapter older than this
rule left awaiting its reply is asked for again as any input is, and a
reading such an adapter stamped before its tick is not counted as that
tick's.

A tick is used only when nothing waits: the link up and reconciled, no
reconciliation owed, no delivery part sent, the outbox empty and no input
awaiting its reply. So no full broker snapshot read before a reading is ever
sent after it.

Who and from when, judged from the run's own log (_held_by_log):

- the engine reads the type: its strategy version names Boost's rules at
  FIRST_RULES or later. An older engine would refuse the input, and a
  refusal stops the adapter (engine_client.EngineRejected), so it gets none;
- the run's configuration sets the Excess Liquidity thresholds, for this
  account: the joint margin account. An IRA has none;
- the run holds a full broker snapshot, and an urgent alarm's sale would not
  be withheld from the latest one as unreadable, which would spend the
  alarm's one attempt (ADR 0019, amendment of 2026-10-17, reading 1,
  "Unreadable"). That rule is the engine's and stands; the adapter only
  gives it nothing to judge. It is judged twice, on the adapter's clock
  before the read and at the reading's own time after it, since the engine
  ages the snapshot to that time; either one holds the reading back.

A reading is sent only with both values read as US dollars from one ended
download, stamped with IBKR's server time after it, inside the session, not
ahead of the adapter's clock, inside the tick's own five minutes
[tick, tick + READING_EVERY), and later than every reading the log holds (the
engine refuses one that is not, and whole seconds are compared, so two never
share one, a restart between them included). Otherwise there is no record:
an unavailable balance is not zero (ADR 0019). A failed reading raises
nothing, asks for no reconciliation and is no incomplete account read
(incomplete_read).

A download IBKR never ends stops the readings until the link is made again,
which the next full account read does (Connection.settle_account_values).
Its rows and end carry no request ID, so a reading asked for behind it could
take its late figures, and its end, as its own and stamp them as new, and
then leave its own end to complete the next full read (ADR 0025 point 5: a
late answer must not complete a later read). However old it is, nothing
tells them apart on that link, and a margin reading never drops the link.

A reading is sent in the turn that takes it. A later turn or start drops
an unsent reading after the saved-input checks. A late reading would page
on an old figure, and a later run may hold no full snapshot.
"""
import functools
import logging
from datetime import datetime, timedelta, timezone

from account import (EXCESS_LIQUIDITY, NET_LIQUIDATION, SnapshotIncomplete, _server_time, ask_account_values,
                     end_account_values)
from connection import NotConnected
from delivery import QUEUING, SESSION_OPEN, _remaining, market_open, nyse_calendar
from relay import _shown_id, _strict_loads, read_engine_log
from snapshot import BROKER_SNAPSHOT_TYPE, NET, OPEN_ORDERS, POSITIONS, margin_balance_problems
from values import is_unset_figure
from wire import kinds

log = logging.getLogger("ibkr")

MARGIN_READING_TYPE, MARGIN_READING_VERSION = kinds.MARGIN_READING
# internal/event MarginReadingCurrency.
CURRENCY = "USD"
# The strategy whose engine reads the type, and the first rules version that
# does (internal/targetweight BoostRulesVersion).
STRATEGY = "boost"
FIRST_RULES = (1, 36, 0)
READING_EVERY = timedelta(minutes=5)
TICK_GRACE = timedelta(minutes=1)
CONFIGURATION_TYPE = "strategy.target-weight.configuration"
THRESHOLDS = ("excess_liquidity_warning", "excess_liquidity_urgent", "excess_liquidity_stale_minutes")
# The components without which the engine withholds a sale as unreadable (internal/orderplan PlanSale).
SALE_COMPONENTS = frozenset({NET, OPEN_ORDERS, POSITIONS})


def tick_at(at):
    """The reading tick at, an aware datetime, falls on: the latest one, if at is within TICK_GRACE of it, else None."""
    try:
        if not market_open(at):
            return None
    except nyse_calendar.OutOfRange:
        return None
    local = at.astimezone(nyse_calendar.NEW_YORK)
    opens = datetime.combine(local.date(), SESSION_OPEN, nyse_calendar.NEW_YORK)
    late = (local - opens) % READING_EVERY
    return at - late if late < TICK_GRACE else None


def reads_margin(strategy_version):
    """Whether the engine stamping strategy_version ("<strategy>/<rules>+<build>", ADR 0016) reads margin readings."""
    strategy, _, rest = str(strategy_version).partition("/")
    rules, built, _ = rest.partition("+")
    parts = rules.split(".")
    if strategy != STRATEGY or not built or len(parts) != 3 or not all(p.isascii() and p.isdigit() for p in parts):
        return False
    return tuple(int(p) for p in parts) >= FIRST_RULES


def delivery_part_sent(delivery):
    """Whether delivery's latest batch (delivery.Deliverer) is recorded and not yet wholly in the outbox."""
    batches = delivery.record.load()
    return bool(batches) and (batches[-1]["state"] == QUEUING or _remaining(batches[-1]) > 0)


def _header_version(path):
    """The strategy version the engine log's first line states, without reading the rest of it."""
    with open(path, encoding="utf-8") as f:
        return _strict_loads(f.readline())["strategy_version"]


def _time(text):
    return datetime.fromisoformat(text.replace("Z", "+00:00"))


def _read_at(entry):
    """When the Excess Liquidity reading in a committed input was read, as the engine judges it; None for no reading."""
    if entry.event_type == MARGIN_READING_TYPE:
        return _time(entry.payload["as_of"])
    if entry.event_type == BROKER_SNAPSHOT_TYPE:
        return _time(entry.payload.get("read_at") or entry.payload["as_of"])
    return None


def _spends_the_sale(snapshot, max_age_minutes, at):
    """Why an urgent alarm's sale would be withheld from snapshot as unreadable, its attempt spent; "" if it would not.

    at is when the alarm is judged: the reading's own time, or the adapter's
    clock before there is one. As internal/orderplan PlanSale judges: a
    component unread first, then staleness, which spends nothing, and only
    then a holding with no mark. A maximum age not stated counts the
    snapshot as fresh, and so does one taken after at, which the engine calls
    stale: that holds back a reading and never spends the attempt. Every
    position is read whatever the age, so a snapshot that cannot be judged
    fails at the first call, inside _held_by_log.
    """
    unread = sorted(SALE_COMPONENTS & set(snapshot["unreadable"]))
    if unread:
        return "the latest full snapshot could not read {}; no reading until a full snapshot that can be read".format(
            ", ".join(unread))
    unmarked = any(not p["mark_set"] for p in snapshot["positions"])
    stale = max_age_minutes is not None and at - _time(snapshot["as_of"]) > timedelta(minutes=max_age_minutes)
    if not stale and unmarked:
        return ("the latest full snapshot has a holding with no mark; no reading until that snapshot is stale or a "
                "later one has the mark")
    return ""


class MarginReadings:
    """Takes and records the intraday margin readings of one adapter run (see the module).

    submit records an input in the outbox (loop.AdapterLoop.submit); now is
    the adapter's wall clock. Only the loop's own thread calls it.
    """

    def __init__(self, engine_log_path, outbox, pending, now, submit):
        self._engine_log_path = engine_log_path
        self._outbox = outbox
        self._pending = pending
        self._now = now
        self._submit = submit
        self._tick = None  # the latest tick judged
        self._said_none = False  # whether the log says why this run reads none

    def drop_unsent(self):
        """At start, strike the leftover readings before the first read."""
        left = [e["id"] for e in self.unsent(self._outbox.load())]
        if left:
            self._outbox.strike_all(left)
            self.dropped(left)

    def unsent(self, entries):
        """Every leftover reading but the one awaiting the engine's reply.

        That one was sent, so it is asked for again byte for byte as any
        input is (ADR 0027 section 4).
        """
        left = [e for e in entries if e["event_type"] == MARGIN_READING_TYPE]
        if not left:
            return []
        waiting = self._pending.load()
        return [e for e in left if waiting is None or waiting.get("id") != e["id"]]

    @staticmethod
    def dropped(ids, committed=()):
        repeats = [_shown_id(i) for i in ids if i in committed]
        unsent = [_shown_id(i) for i in ids if i not in committed]
        if repeats:
            log.info("ibkr margin reading dropped copies already committed: %s", ", ".join(repeats))
        if unsent:
            log.info("ibkr margin reading dropped unsent: %s was not sent when it was read", ", ".join(unsent))

    def step(self, conn, held):
        """Take and record the reading of a tick not yet judged; True once one is in the outbox, for the caller to send.

        held() says why nothing may be read now, "" when it may; it is asked
        again after the read, since the read applies IBKR's callbacks. The
        run's log is judged first, once a tick, so a run that reads no
        margin says so once and never that a reading was missed.
        """
        now = self._now()
        tick = tick_at(now)
        if tick is None or tick == self._tick:
            return False
        self._tick = tick
        last, reading, spends, unfit = self._held_by_log(conn.config.account_id, now)
        if unfit is None:
            if not self._said_none:
                self._said_none = True
                log.info("ibkr margin readings are not sent in this run: its engine or its configuration reads "
                         "none (Boost from rules %s, with the Excess Liquidity thresholds set)",
                         ".".join(map(str, FIRST_RULES)))
            return False
        # Judged before anything else holds the tick, so an input still
        # awaiting its reply never makes a read tick look missed.
        if reading is not None and reading >= tick + READING_EVERY:
            log.warning("ibkr margin reading of %s not read: the engine's log holds a reading at %s, later than this "
                        "tick (a clock or ordering discrepancy)", tick.strftime("%H:%M UTC"),
                        reading.strftime("%H:%M:%S UTC"))
            return False
        if reading is not None and reading >= tick:
            log.info("ibkr margin reading of %s is already in the engine's log; not read again",
                     tick.strftime("%H:%M UTC"))
            return False
        why = held() or self.held_by_queue() or unfit
        if not why:
            payload, why = self._payload(conn, tick, last, spends)
            why = why or held() or self.held_by_queue()
        if not why:
            try:
                self._submit(MARGIN_READING_TYPE, MARGIN_READING_VERSION, payload, payload["as_of"])
                return True
            except OSError as err:
                why = "it could not be recorded ({})".format(type(err).__name__)
        # A reason that outlasts a tick says itself what ends it ("; no reading until ...").
        log.warning("ibkr margin reading of %s missed: %s%s", tick.strftime("%H:%M UTC"), why,
                    "" if "; no reading " in why else "; the next tick tries again")
        return False

    def held_by_queue(self):
        """Why an input goes first, "" when none does: one awaiting the engine's reply, or one in the outbox."""
        if self._pending.load() is not None:
            return "an input awaits the engine's reply"
        return "an input waits to be sent" if self._outbox.load() else ""

    def _held_by_log(self, account, now):
        """(the latest reading's time, the latest margin reading's, spends, why none may be sent now) from the run's log.

        The first is the latest of every full snapshot's and margin reading's
        time, which a new reading must be later than; the second is the
        latest account.margin.reading's as_of alone, None for none, which
        says whether a tick was already read. spends(at) is _spends_the_sale
        of the latest full snapshot at that time. All four are None when the
        run reads no margin. The log is read with its record hash chain
        checked, so a record changed in place is a reason like any other.

        An unreadable log costs this tick. The loop's own checks before
        cleanup and sending stop the adapter (docs/manual/ibkr-adapter.md,
        "The margin reading during the day").
        """
        try:
            if not reads_margin(_header_version(self._engine_log_path)):
                return None, None, None, None
            inputs = read_engine_log(self._engine_log_path, verify_chain=True).inputs
            settings = next((i.payload for i in inputs if i.event_type == CONFIGURATION_TYPE), {})
            limits = settings.get("limits") or {}
            if not all(limits.get(t) for t in THRESHOLDS):
                return None, None, None, None
            if settings.get("account_id") != account:
                return None, None, None, "the engine's configuration is for another account; no reading in this run"
            snapshot = next((i.payload for i in reversed(inputs) if i.event_type == BROKER_SNAPSHOT_TYPE), None)
            if snapshot is None:
                return (None, None, None,
                        "no full account snapshot yet; no reading until the run's first full account snapshot")
            max_age = (settings.get("execution") or {}).get("max_snapshot_age_minutes")
            spends = functools.partial(_spends_the_sale, snapshot, max_age)
            reading = max((_read_at(i) for i in inputs if i.event_type == MARGIN_READING_TYPE), default=None)
            return max(at for at in map(_read_at, inputs) if at is not None), reading, spends, spends(now)
        except Exception as err:  # noqa: BLE001 - reads files only; a reading is absent, never a stop (ADR 0026)
            return None, None, None, "the engine's log could not be judged ({})".format(type(err).__name__)

    def _payload(self, conn, tick, last, spends):
        """(the record's payload, why there is none), one of them empty, from one read of IBKR for tick.

        last and spends are _held_by_log's. IBKR's time must fall in the
        tick's own five minutes, so no reading of one tick is stamped in
        another's and the log alone says which ticks were read.
        """
        read, why = self._read(conn)
        if why:
            return None, why
        net, excess, as_of = read
        if as_of > self._now():
            return None, "IBKR's time {} is ahead of this server's".format(as_of.strftime("%H:%M:%S"))
        # First, so a time in no year the calendar knows is a miss, never a
        # stop (nyse_calendar.OutOfRange), and one just before the opening
        # tick names the tick, not the session.
        if not tick <= as_of < tick + READING_EVERY:
            return None, "IBKR's time {} is outside the tick it was read for".format(as_of.strftime("%H:%M:%S"))
        if not market_open(as_of):
            return None, "it was read outside the session"
        if as_of <= last:
            return None, "it is not later than the last reading"
        why = spends(as_of)
        if why:
            return None, why
        return {"account_id": conn.config.account_id, "as_of": as_of.strftime("%Y-%m-%dT%H:%M:%SZ"),
                "currency": CURRENCY, "net_liquidation": net, "excess_liquidity": excess}, ""

    def _read(self, conn):
        """((net liquidation, Excess Liquidity, IBKR's time after the download), ""), or (None, why) when any was not read.

        A figure values.is_unset_figure refuses, by that function's full rule,
        is unavailable evidence (ADR 0019).

        The account values alone: no positions and no open orders are asked
        for, and the link is neither waited level nor dropped
        (Connection.account_values_level). Every wait is bounded by
        request_timeout, with IBKR's callbacks applied meanwhile. What those
        callbacks' own handlers raise is theirs and is not caught.
        """
        if not conn.account_values_level():
            if conn.account_values_unended():
                return None, ("an earlier account-values download never ended; no reading until the connection is made "
                              "again, as the next full account read does")
            return None, "the link was down or still bringing an earlier account read's values"
        failed = None, "IBKR did not give both values in full, in US dollars"
        account, changes, values = conn.config.account_id, conn.link_changes, None
        try:
            values = ask_account_values(conn, account)
            for event in conn.events(conn.config.request_timeout):
                if not conn.connected:
                    break
                values.take(event)
                if values.answered:
                    break
        except NotConnected:
            return failed
        finally:
            end_account_values(conn, account, values)
        if not values.ended or values.error is not None:
            return failed
        balances = values.balances()[0]
        problems = margin_balance_problems(balances)
        if problems:
            return None, "a margin balance cannot be used: " + ", ".join(
                "{} {}".format(tag, why or "is not finite") for tag, why in sorted(problems.items()))
        amounts = [balances.get(tag) for tag in (NET_LIQUIDATION, EXCESS_LIQUIDITY)]
        if any(a is None or a.currency != CURRENCY or is_unset_figure(a.amount) for a in amounts):
            return failed
        try:
            at = _server_time(conn, conn.config.request_timeout)
        except SnapshotIncomplete:
            return None, "IBKR did not answer with its time"
        if conn.link_changes != changes:
            return None, "the link changed during the read"
        return (float(amounts[0].amount), float(amounts[1].amount), datetime.fromtimestamp(at, timezone.utc)), ""
