"""The IBKR adapter's main loop: one engine's link to IB Gateway, kept up, reconciled, and drained into the engine.

ADR 0025 points 2 and 5, ADR 0027 section 4. At start the loop connects
with the engine's own client ID and, before any order can be sent, reads
IBKR's open orders and the session's executions
(orders.collect_settled_broker_orders: read again until two reads in a row
show the same open orders) and then the account (snapshot.read_account:
positions, balances and open orders, which must show the same working
orders, else both are read again), refusing to go on if any of it could
not be read (ReconcileIncomplete; an unavailable balance is not zero, ADR
0019). A link lost during those reads is connected again and reconciled,
never a stop.
It then matches IBKR's open orders and executions against the orders the
engine's durable log released to be sent, and the logs of the earlier runs
its Run approvals chain back to (relay.run_logs), since IBKR's day lists
still show an earlier run's orders after a fresh run starts
(orders.match_on_reconnect, by client order ID under this engine's client
ID): an open order or execution in the account that none of them explains
(an order placed by hand or by another client, or one no run of this
engine released) stops the adapter for a person
(ReconcileMismatch) before anything is sent. A released order IBKR no
longer shows is not a refusal here: a DAY order ended or filled on an
earlier day leaves nothing in today's lists, and the relay checks IBKR for
the one order it is about to send. Positions and balances are read in full
but not matched here: that is the engine's reconciliation (ADR 0019).
Only then is the link marked reconciled (Connection.mark_reconciled, which
refuses an account the login does not manage). It does the same after
every reconnect or restoration. It then settles the input left awaiting
its reply by a stop, if any, before anything new: only an input of the
run now running is asked for again, and one an earlier run left stops the
adapter for a person (relay.EarlierRunInput) before anything is sent.
An interrupted settlement of an earlier run's report stops startup
before the book check, delivery, report journal or IBKR connection
(docs/manual/redelivery.md, "An interrupted report settlement").

Each step keeps the link up (Connection.maintain), takes one callback from
IB Gateway (Connection.pump), checks for executions whose commission report
is overdue (OrderReportJournal.check_overdue: the invariant reports.py
states, that the check runs after each pump, so a missing commission stops
the adapter on time and not only when IBKR next writes), and, while the
link is up and reconciled, sends the engine every input recorded since,
oldest first, through the relay, which hands each released order marked
send to the sender once (relay.Relay). While the engine decides, the
exchange runs on a thread of its own and this thread keeps reading IB
Gateway's callbacks and checking for overdue commissions, so a slow reply
neither leaves the heartbeat's answer unread (which would drop a healthy
link) nor lets an arrived commission count as missing.

Inputs are recorded in the outbox (OUTBOX_SUFFIX beside the pending file)
before they are sent, written durably, so a report IBKR will not repeat (a
cancellation of an order no longer open) survives a stop. An outbox entry
carries its input ID from the moment it is recorded; its sequence and the
run's identity are taken from the engine's durable log when it is sent
(relay.read_engine_log). An entry is struck off once its reply has been
acted on and before the input awaiting its reply is cleared (Relay's
settled), so a stop between the two leaves that input awaiting its reply,
which only its own run is asked for again: no entry an earlier run
answered is ever left for a fresh run to take. A stop before the strike
sends nothing twice: an entry the log already holds as a committed input,
with the same type, schema version and payload, is struck off unsent, and
one whose ID the log holds with any other content stops the adapter
(OutboxInvalid). The records already committed, in the outbox, or awaiting
their reply seed the report journal in the order they were made (each
run of the chain oldest first with the settlements of the runs it ended,
then the input awaiting its reply, then the outbox), never by their
times, so IBKR's replay after a restart records nothing twice and each
order keeps its latest status; a report whose event time cannot be read
stops the start (ReportRecordInvalid).

With a streams folder (delivery.py), each step while the link is up and
reconciled also delivers the run's market-data stream: the files of
<streams>/<run> it has not delivered, oldest session first, behind one
account reading (_post_close_reading), all recorded in the outbox in one
write, so the account snapshot is journalled before the bars, the mark
before the close and each session's bars before its close (ADR 0019's
snapshot rule; ADR 0021). The owner's decision of 2026-10-18 (ADR 0019,
ADR 0025 point 5, ADR 0026 point 1, amended): the reading is the account
as of the batch's last close when it is taken after that close on its own
New York date, or (the owner's decision of 2026-10-27, ADR 0019 amended
that day) on a later date before the next open with the Flex reader's
executions proof covering the close to the midnight IBKR's own list starts
at and no fill journalled since the close (_morning_proof; until
PROOF_WAIT_UNTIL the batch waits for that proof, _awaits_proof), with no open order for the account at IBKR (in either
account read or the last open-order list), no execution in it at or since
the close, every holding valued at an official close of the batch, IBKR's
own net liquidation positive, and its holdings and cash those of the
previous close adjusted by the fills since, the cash within
CASH_DRIFT_BOUND (_not_as_of_close). The previous close is the latest
account snapshot of this run or of the runs its Run approvals chain back to,
or the latest starting book an approval states, an account's first run's
included (book_basis): a fresh run's first batch is never adopted
unchecked. Both snapshots are then stamped as of the close and valued at it
(cash plus each holding times its official close), IBKR's own net
liquidation, the cash drift and the unexplained cash (that drift added up
since the last cash explained) recorded beside it. Otherwise both are
stamped at the read time, with the reason, and are IBKR's own reading, so
the engine withholds the session; when the engine holds no book and the
reading differs from the earlier run's close or the starting book, or has
neither to compare with, its reconciliation goes alone, its snapshots
withheld, so the engine, with no book, classifies it unverifiable and halts
(ADR 0019). A batch read once the next NYSE session has closed too, by the
adapter's clock or by the reading's own stamp, takes no reading and waits
for that session's closes file, both then going as one batch; a batch held
on the stamp stays held without reading the account again. The hold ends
at the next NYSE open after the session waited for: the batch is then read
as any other, a reading stamped at its read time being withheld by the
engine (_held_for_later_close; docs/manual/boost.md, step 3).
A stream entry is sent as the data job
wrote it, with the engine's next sequence (the file's own is a file-local
ordinal) and its send time as its recorded time, as every input the
adapter sends. A settled stream input in this run's batch requires
exactly one matching commit. An earlier batch or one with mixed run
tags holding a settled stream input stops the adapter before delivery
or drain changes it. Otherwise a fresh run marks an earlier run's batch
dropped and strikes its remaining entries off unsent in one outbox write
(ADR 0027, the restart model; docs/manual/market-data.md, "When a warm-up
repeats a settled input").

Once the engine holds an account snapshot (its book), every reconcile
(each start and reconnect) is followed by an account.reconciliation of
IBKR's positions and cash, for the engine to classify against that book
(ADR 0025 point 5, ADR 0019), read once every execution IBKR replayed has
its commission and its fill is recorded, and sent before any stream entry
(_send_reconciliation), read again at most SNAPSHOT_ATTEMPTS times in a row
while an order is due and its positions or cash cannot be read or it is cut
off, then stopping the adapter for a person (ReconcileIncomplete); every
batch carries one too, from its own reading, ahead of its snapshots once the
engine holds a book (delivery.py);
before it, a run's first batch carries one behind them, or alone when the
reading is unverified (above).

The account reading is one consistent reading (ADR 0019: its components
share one cutoff): every callback already received is applied first, so a
report IBKR sent before the read is recorded ahead of it; it is not taken
while an execution awaits its commission (its fill is not yet recorded);
the account is read, then IBKR's last prices (beside each mark, the price band's comparison),
then the account again, then IBKR's open orders and executions, and the
snapshots are the second read. It is read again, up to
BROKER_SNAPSHOT_ATTEMPTS times (after a reading with a component unread,
only once SNAPSHOT_RETRY_WAITS has passed), if an order report is recorded or an execution arrives (of any
client's order in the account, not only this adapter's, each counted once
by its execution ID) between the start of the first read and the end of
the last list, if the two reads' holdings,
open orders or cash differ (a trade IBKR reports to another client only,
such as one placed in its own app), or if any component could not be read.
A reading still incomplete then stops the adapter for a person
(delivery.SnapshotRefused); one still overtaken waits for the next step.
IBKR's positions and open orders carry no request ID, so a read cut off
before either ended (it timed out, or Gateway lost IBKR's servers, which it
restores on the same socket) is never followed by another on that link,
where the late end of the abandoned list would complete the new one: the
link is dropped (Connection.drop; after Gateway's restoration or
restore_timeout if it had lost IBKR's servers), and the snapshot waits
until it is back and reconciled. The order due is held the same way when
the link went part-way through the relay's open-order read. A relay read
that does not end within request_timeout with the link up is a cut-off too
(_order_due_cut_off): the order due is held, the link is reconciled again
(made again first if the open-order list was the one not ended) and the
input is asked for again, so the order is sent only after a complete read;
such cut-offs share the RECONCILE_CUTOFFS budget of ADR 0025 point 5. The
start's ask for an input a stop left awaiting its reply is held the same
way (_hold).
Each snapshot's cutoff is logged: the last report recorded before it.

The outbox goes oldest first, but a broker report recorded behind a stream
entry (a fill or a cancellation IBKR reported while the engine decided a
bar) is sent before that stream entry, so no decision runs on a state
behind a report already received. While an execution awaits its
commission, no stream entry is sent at all: its fill is not recorded yet,
and goes ahead of the stream once its commission arrives; one that never
arrives stops the adapter for a person after commission_wait
(OrderReportJournal.check_overdue).

One full broker snapshot is taken outside the delivery: when the engine
withholds an urgent margin-alarm sale as stale, one is read at once, during
the session, once an alarm (urgent_snapshot; ADR 0019, amended 2026-12-15).

The engine must be running, with its durable log begun, before the adapter
starts: the log is the run's identity. The loop connects to the engine's
socket before it reads that log or IBKR (EngineUnavailable otherwise): the
engine opens its socket only after it has recorded its start, a fresh run's
Run approval included, so the chain of runs is never read without it. The
chain stops at the first earlier run whose inputs all predate yesterday's
session and whose released orders have all ended, at IBKR or in the
adapter's own records (relay.run_logs, PendingInput.settled_orders), so an
older run's log is never needed. Nothing here sends when the
configuration is not paper (sender.make_sender), and the real client sends
only with paper_sending_enabled on (real_client.IbapiClient.can_place_orders).
"""
import hashlib
import json
import logging
import os
import threading
import time
import uuid
from datetime import datetime, time as clock_time, timedelta, timezone
from decimal import Decimal

from connection import PAUSE_SLICE, Connection, LinkChanged, MaintenanceExpired, NotConnected, StopRequested
from delivery import (DELIVERED_SUFFIX, SESSION_OPEN, Deliverer, DeliveryRecord, PostCloseReading,
                      SnapshotRefused, _pending_text, check_saved_keys, market_open, nyse_calendar,
                      refuse_interrupted_drop, run_name)
from orders import (EASTERN_LABELS, NEW_YORK, NEW_YORK_ZONES, OPEN_ORDER_DISAGREEMENTS, BrokerOrdersIncomplete,
                    OpenOrdersUnsettled, OrderTracker, agrees_with_account, collect_broker_orders,
                    collect_settled_broker_orders, gateway_clock_trusted, match_on_reconnect, new_york_instants,
                    order_key, order_label, snapshot_agrees, unverified_receipt, _fill_price)
from incomplete_read import EPISODE_SUFFIX, OWED_CUT_OFF, WAIT_SLICE, IncompleteReadWait
from margin_reading import MARGIN_READING_TYPE, MarginReadings, delivery_part_sent
from masking import mask_accounts
from order_id_mark import MARK_SUFFIX, OrderIDMark
from outbox_guard import (_CHECK_PENDING, WhileRunningRefused, _do_not_edit, _pending_there, check_at_start,
                          check_while_running, judge_moving_part)
from urgent_snapshot import CLAIM_SUFFIX, UrgentSnapshots, shown_kind
from relay import (AT_BROKER, ENVELOPE_VERSION, HANDING_OVER, RESEND, RETIRED_ID, RETIRED_TYPE, SENT, SOURCE, LOG_INPUT,
                   OUTBOX_FIELDS, OUTBOX_SUFFIX, UNCHECKED, EarlierRun, EarlierRunInput, EngineUnavailable, HandoverRecordInvalid,
                   Outbox, OutboxInvalid, OutboxLockError, PendingInput,
                   FollowedEngineLog, Relay, ReleasedContracts, ReleasedSessions, ResolveRefused, earlier_run, is_fill, read_engine_log, released_client_order_ids, run_chain, run_identity,
                   _classify_run, _engine_safe_id, _is_text, _matches_stream_copy, _queued_payload_hash_matches,
                   _same_json, _same_market_data_kind, _shown_id, _shown_name, _StatedTwice,
                   _stated_float, _stated_once, _stated_twice, released_orders, released_quantity, run_logs)
from reports import FILL_TYPE, LIFECYCLE_TYPE, TERMINAL, OrderReportJournal, RefusedRecord, UnreportableOrder, _exec_base
from quantities import quantity_scale, shares
from wire import kinds, marketdata_module
import report_versions
from sender import NotReconciled, make_sender, release_to_request
from engine_config import load_limits
from limits import LimitCheck
from account import NET_LIQUIDATION, SETTLED_CASH, TOTAL_CASH
from book_basis import cash_change, execution_base, fills_since, holdings_after, previous_close
from book_basis import cents as _cents
import flex
from snapshot import (ACCOUNT_SNAPSHOT_TYPE, ACCOUNT_SNAPSHOT_VERSION, BROKER_SNAPSHOT_TYPE, CASH, NET, OPEN_ORDERS,
                      POSITIONS, RECONCILIATION_TYPE, Record,
                      account_snapshot_record, broker_snapshot_record, close_valuation, mark_record,
                      mark_unavailable_record, read_account, read_marks, reconciliation_record, resolve_contracts)

log = logging.getLogger("ibkr")
engine_log = marketdata_module("engine_log")

# The adapter's files beside its pending file (relay.PendingInput's own
# suffixes are .handover, .refused, .not-handed-over, .run, .run-ended,
# .corrections, .late-fills and .lock, and relay.OUTBOX_SUFFIX the outbox's).
HELD_SUFFIX = ".held"
# The bases the runs before the one now running give its readings, kept once
# per run (book_basis).
BASIS_SUFFIX = ".basis"
# The stop's reason when an outbox ID or an ID in .run-ended is one the
# engine would read changed, in the drain and in outbox cleanup alike
# (docs/manual/redelivery.md, "What can go wrong").
_UNSAFE_SETTLED_ID = "outbox ID or an ID in .run-ended is not valid UTF-8 text, kept unsent"
# The input types whose event time is in their payload.
EVENT_TIME_FIELD = {LIFECYCLE_TYPE: "occurred_at", FILL_TYPE: "filled_at"}
# How long, in seconds, the loop waits on the engine's thread between reads
# of IB Gateway's callbacks while the engine decides.
ENGINE_WAIT_POLL = 0.05
# How many reads in a row of the reconciliation owed after a start or
# reconnect may leave its positions or cash unread before the adapter stops.
# Rule: ADR 0019 (an unavailable balance is not zero): a read left unread is
# never sent as zero; the adapter stops for a person instead.
SNAPSHOT_ATTEMPTS = 3
# The seconds one delivery waits before reading the account again for a
# broker snapshot after a reading left a component unread: a Gateway briefly
# without IBKR's servers, or an account-values download IBKR did not finish,
# passes in seconds, and three reads back to back stopped the adapter for
# good on 2026-10-25. So a broker snapshot is read at most
# BROKER_SNAPSHOT_ATTEMPTS times, waiting 50 s in all between them. Each
# attempt's reads come on top: up to two account reads (the second only
# after a complete first), each up to its request_timeout, and the marks up
# to mark_timeout, so no total is promised. The stop (SnapshotRefused)
# states the time the attempts actually took. Rule: ADR 0019 (an
# unavailable balance is not zero): a wait only postpones a read; a snapshot
# still incomplete after the last attempt is refused, never completed with zeros.
SNAPSHOT_RETRY_WAITS = (5.0, 15.0, 30.0)
BROKER_SNAPSHOT_ATTEMPTS = len(SNAPSHOT_RETRY_WAITS) + 1
# How many reconciles in a row may be cut off (the link dropped during them:
# the open orders never quiet, a close; or IBKR's open orders or executions
# not ended within request_timeout on a link that stays up, in a reconcile
# or in the relay's read for an order due) before the adapter stops for a
# person: a Gateway that keeps the socket up while its
# stream never pauses, or never ends a list, would otherwise drop, reconnect
# or read again without end, sending nothing and telling no one (fail closed
# and tell a person, AGENTS.md; ADR 0025 point 5).
RECONCILE_CUTOFFS = 3
# The source a mark names: the data job, whose delivered bar's official close
# it is (adapter/marketdata/kinds.py SOURCE).
MARK_SOURCE = kinds.SOURCE
# The cash drift since the previous close a reading may show and still stand
# for this close, as a share of its net liquidation at the close: room for
# the postings IBKR makes with no order or execution (interest, a fee, a
# dividend: SPY's largest quarterly dividend on a holding at 147% of net
# liquidation exceeds 0.5%), recorded as the broker snapshot's cash_drift;
# beyond it the reading is stamped at its read time (ADR 0019, amended
# 2026-10-18; the engine checks the same bound, event.CashDriftBound).
CASH_DRIFT_BOUND = Decimal("0.01")
# Until this New York time on a later date than a batch's close, a batch whose
# executions proof is not yet written or does not yet cover waits for the Flex
# reader's next firing (05:30, 06:30 and 07:30; ti-flex@.timer) rather than
# have its session withheld; at or after it, it is withheld. Before the 09:30
# open, so a session decided is decided before the next one starts (ADR 0019,
# amended 2026-10-27).
PROOF_WAIT_UNTIL = clock_time(9, 0)
# IBKR's executions reach back only to midnight in IB Gateway's own zone (ADR 0025 point 5);
# ti-gateway.service sets TZ=America/New_York, and a connection or execution time in any zone but New York's
# (orders.NEW_YORK_ZONES, orders.EASTERN_LABELS) shows the list's midnight is not New York's, so a morning reading is
# withheld (ADR 0019, amended 2026-10-27). IBKR's Eastern label does not follow daylight saving time, so it says
# nothing of the season: the Gateway's clock is shown to be New York's by its connection time, read on New York's
# clock, falling within GATEWAY_CLOCK_TOLERANCE of the adapter's own clock (NTP-synced) when the link connected (ADR
# 0019, amended 2026-10-28). A Gateway on fixed EST in summer is an hour off; another zone labelled EST is hours off.
GATEWAY_CLOCK_TOLERANCE = timedelta(minutes=5)
_SET_NEW_YORK = ("set IB Gateway to New York time (ti-gateway.service, TZ=America/New_York, and its login's time "
                 "zone)")


def _new_york_readings(text, what):
    """(problem, readings): why text, a time IB Gateway gave as "YYYYMMDD HH:MM:SS Zone", is not a New York reading
    ("" when it is), and when it is, the instants (UTC) it can stand for on New York's clock: two in the hour repeated
    when daylight saving time ends, one otherwise. what names the text in the reason, which quotes it as given.

    IBKR documents the call, not the format, so it is read defensively (ADR 0019, amended 2026-10-27; AGENTS.md: fail
    closed): the zone, everything after the date and time, must be a New York zone name or an Eastern label, the label
    taken on New York's clock whatever its season (ADR 0019, amended 2026-10-28); a local time New York skipped when
    daylight saving time began, any other zone, or a text not of that shape, is a problem.
    """
    parts = text.split(None, 2) if isinstance(text, str) else []
    if len(parts) != 3:
        return ("{} {!r} is not 'YYYYMMDD HH:MM:SS Zone', so the zone its list of executions starts its midnight "
                "in is not known".format(what, text)), ()
    try:
        local = datetime.strptime(parts[0] + " " + parts[1], "%Y%m%d %H:%M:%S")
    except ValueError:
        return ("{} {!r} does not state a date and time that can be read, so the zone it is in is not "
                "trusted".format(what, text)), ()
    zone = parts[2].strip()
    if zone not in NEW_YORK_ZONES and zone not in EASTERN_LABELS:
        return ("{} {!r} is in the zone {!r}, not New York's: IBKR's executions reach back only to midnight in the "
                "Gateway's own zone, so the midnight its list starts at is not New York's; {}".format(
                    what, text, zone, _SET_NEW_YORK)), ()
    try:
        # A wall-clock time New York skipped (the hour the clocks go forward) is no New York reading at all; the
        # repeated autumn hour is, at either reading (orders.new_york_instants).
        return "", new_york_instants(local)
    except ValueError:
        return ("{} {!r} is a time that did not happen in New York (the clocks went forward over it), so it "
                "is not a New York reading".format(what, text)), ()
    except (OverflowError, OSError) as err:
        # Fail closed (AGENTS.md): a time the calendar cannot place is no New York reading.
        return ("{} {!r} cannot be placed in New York's calendar ({}), so it is not a New York "
                "reading".format(what, text, type(err).__name__)), ()


def gateway_zone_problem(text, what="IBKR's execution time"):
    """Why text, a time IB Gateway gave as "YYYYMMDD HH:MM:SS Zone", is not a New York reading; "" when it is.

    The zone check alone (_new_york_readings), for each execution's time (ADR 0019). The handshake establishes
    clock trust; _cross_check_gateway_clock compares only first live executions for orders sent in this run
    against callback receipt. Requested executions are never compared.
    """
    return _new_york_readings(text, what)[0]


def _span(delta):
    seconds = int(abs(delta).total_seconds())
    minutes, seconds = divmod(seconds, 60)
    return "{} minutes".format(minutes) + (" {} seconds".format(seconds) if seconds else "")


def _utc_offset(at):
    offset = at.astimezone(NEW_YORK).utcoffset()
    sign, offset = ("-", -offset) if offset < timedelta(0) else ("+", offset)
    hours, rest = divmod(int(offset.total_seconds()), 3600)
    return "UTC{}{:02d}:{:02d}".format(sign, hours, rest // 60)


def clock_change_problem(connected_at, now):
    """Why IB Gateway's clock, checked when the link connected at connected_at, is not known to be New York's at
    now: New York's clocks changed between them ("" when they did not). A Gateway on fixed EST matches New York's
    clock until the clocks go forward, so a link kept (or restored by Gateway, 1101/1102) with no new handshake across
    the change is trusted again only once it connects again (ADR 0019, amended 2026-10-28)."""
    if connected_at is None or now is None:
        return ""
    before, after = connected_at.astimezone(NEW_YORK).utcoffset(), now.astimezone(NEW_YORK).utcoffset()
    if before == after:
        return ""
    return ("New York's clocks changed ({} to {}) since IB Gateway's clock was checked when the link connected ({}), "
            "so it is not known to be on New York time until the link connects again".format(
                _utc_offset(connected_at), _utc_offset(now),
                connected_at.astimezone(NEW_YORK).strftime("%Y-%m-%d %H:%M:%S %Z")))


def gateway_clock_problem(text, connected_at, now=None, what="IB Gateway's connection time"):
    """Why text, the session's connection time IB Gateway gave at the handshake (TWS API EClient.twsConnectionTime,
    "YYYYMMDD HH:MM:SS Zone" in the Gateway's own zone), does not show its clock on New York time; "" when it does.

    It must be a New York reading (_new_york_readings), and one of the instants it can stand for must be within
    GATEWAY_CLOCK_TOLERANCE of connected_at, the adapter's own clock when the link connected (Connection.connected_at;
    ADR 0019, amended 2026-10-28): that one is taken, so the clock settles the hour repeated when daylight saving
    time ends, and with none so near, or no connected_at, it is a problem quoting the text as given. With now, the
    check holds only while New York is at the UTC offset it was at connected_at (clock_change_problem).
    """
    problem, readings = _new_york_readings(text, what)
    if problem:
        return problem
    if connected_at is None:
        return ("{} {!r} cannot be compared with the adapter's clock at the handshake (none was recorded), so the "
                "Gateway's clock is not known to be on New York time".format(what, text))
    off = min((at - connected_at for at in readings), key=abs)
    if abs(off) <= GATEWAY_CLOCK_TOLERANCE:
        return clock_change_problem(connected_at, now)
    return ("{} {!r}, read on New York's clock, is {} {} the adapter's clock when it connected ({}), more than the "
            "{} allowed: the Gateway is not on New York time; {}".format(
                what, text, _span(off), "ahead of" if off > timedelta(0) else "behind",
                connected_at.astimezone(NEW_YORK).strftime("%Y-%m-%d %H:%M:%S %Z"),
                _span(GATEWAY_CLOCK_TOLERANCE), _SET_NEW_YORK))


class ReconcileIncomplete(Exception):
    """IBKR's account could not be read in full, so the link is not reconciled and nothing is sent."""


class AccountReadIncomplete(ReconcileIncomplete):
    """A reconcile's account read left positions or cash unread: reading is the read, broker the open orders before it."""

    def __init__(self, message, reading, broker):
        super().__init__(message)
        self.reading = reading
        self.broker = broker


class ReconcileMismatch(Exception):
    """IBKR shows an open order or execution the journal does not explain; the link is not reconciled."""


class ReportRecordInvalid(ValueError):
    """A report the adapter keeps (in an engine's log, the outbox, a settlement or awaiting its reply) is not as it writes one."""


def _utc_now():
    return datetime.now(timezone.utc)


def _batch_run(entry):
    """The run a stream batch's outbox entry was recorded for (its envelope's, or its snapshot's), or None for any other."""
    if "envelope" in entry:
        return entry["envelope"].get("correlation_id")
    return entry.get("run")


def _unfinished(components):
    """How a reading after the close was cut off, naming the answers IBKR did not finish (AccountReading.unended)."""
    return "IBKR did not finish its " + ", ".join(sorted(components))


def _holdings(reading):
    """What a trade or an order changes in an account read: its positions, open orders, total cash and, for an IRA's
    reading (account.account_tags), its settled cash, which a settlement moves too (ADR 0019: one cutoff). A Boost
    reading holds no settled cash, so its comparison is unchanged."""
    return reading.positions, reading.open_orders, reading.balances.get(TOTAL_CASH), reading.balances.get(SETTLED_CASH)


def _content_conflict(ident):
    return OutboxInvalid(
        "the outbox entry {} carries other content than the input the engine committed under "
        "that ID; it is neither sent nor struck off: a person decides which is right "
        "(docs/manual/paper-trading.md)".format(_shown_id(ident)))


def _matches_commit(kind, version, payload, committed):
    return _same_json([committed.event_type, committed.schema_version, committed.payload], [kind, version, payload])


def _check_committed_content(entry, committed):
    """A queued copy must agree type for type, even for numbers (docs/manual/paper-trading.md)."""
    if not _matches_commit(entry["event_type"], entry["schema_version"], entry["payload"], committed):
        raise _content_conflict(entry["id"])


def _next_entry(entries):
    """The outbox entry to send next: the oldest, except that a broker report behind a stream entry goes before it."""
    if "envelope" in entries[0]:
        for entry in entries[1:]:
            if _batch_run(entry) is None:
                return entry
    return entries[0]


def _order_name(record):
    """An open order's name in a broker snapshot (snapshot._take_order's broker_order_id)."""
    key = order_key(record.client_id, record.broker_order_id, record.perm_id)
    return "perm:{}".format(key[2]) if key[0] == "perm" else "order:{}:{}".format(key[1], key[2])


def _holding_text(positions, symbols):
    return ", ".join("{} {}".format(s, positions.get(s, 0)) for s in symbols)


def _at_zero_instant(text):
    """Whether a fill's RFC 3339 time (relay.is_fill) is at or before Go's zero time, 0001-01-01T00:00:00Z.

    The engine refuses a fill at Go's zero time (internal/event), so a saved
    fill at or before it stops the start before resume
    (docs/manual/ibkr-adapter.md, "A fill awaiting a reply").
    """
    try:
        at = datetime.fromisoformat(text.replace("Z", "+00:00"))
        return at <= datetime(1, 1, 1, tzinfo=timezone.utc)
    except (OverflowError, ValueError):
        # Fail closed (AGENTS.md): a time Python cannot place is never sent.
        return True


def _shown_pending_field(field, value):
    """Bound every value in a pending or queued fill's version refusal, including both mentions of the version (ADR 0028)."""
    if field != "schema_version":
        return _shown_id(value)
    if type(value) is not int:
        return _shown_name(json.dumps(value))
    decimal = str(value)
    return decimal if len(decimal) <= 64 else decimal[:63] + "…"


def _saved_price_unset(value):
    """Whether a saved fill's price is ibapi's unset marker as Go reads it, a JSON integer as float64.

    An integer past float's range is refused too (AGENTS.md: fail closed;
    docs/manual/ibkr-adapter.md, "A fill awaiting a reply").
    """
    if type(value) is int:
        try:
            value = float(value)
        except OverflowError:
            return True
    return _fill_price(value, "price") is None


def _event_time_readable(payload, field):
    """Whether payload holds field as a time with its zone, as the adapter stamps every report it records."""
    text = payload.get(field) if isinstance(payload, dict) else None
    try:
        at = datetime.fromisoformat(text.replace("Z", "+00:00"))
    except (AttributeError, ValueError):
        return False
    return at.tzinfo is not None


def close_window(close):
    """The earliest instant a Gateway's stamp counts as at the close: GATEWAY_CLOCK_TOLERANCE before it, since a
    Gateway up to that slow passes its clock check and may stamp a 16:02 execution 15:58 (ADR 0019, amended
    2026-10-28). Every at-or-after-close check on the Gateway's stamps or the journal uses it."""
    return close - GATEWAY_CLOCK_TOLERANCE


def _book_stated_by(approval, close):
    """Whether a run's approval states a starting book the owner approved no later than close (_journal_fills stops
    behind it)."""
    if not isinstance(approval, dict) or not isinstance(approval.get("starting_book"), dict):
        return False
    try:
        at = datetime.fromisoformat(str(approval["approved_at"]).replace("Z", "+00:00"))
    except (KeyError, TypeError, ValueError):
        return False
    return at.tzinfo is not None and at <= close


def _stood_for_a_close(envelope, close, checked):
    """Whether a logged input is a broker snapshot the engine committed stamped as of a close no later than close,
    one of checked, the snapshots whose readings ran the journal check of the close window (its reading stood for that
    close under that check; _journal_fills stops behind it)."""
    if envelope.get("type") != BROKER_SNAPSHOT_TYPE or envelope.get("id") not in checked:
        return False
    payload = envelope.get("payload")
    if not isinstance(payload, dict) or payload.get("as_of_close") is not True:
        return False
    try:
        as_of = datetime.fromisoformat(str(payload["as_of"]).replace("Z", "+00:00"))
    except (KeyError, TypeError, ValueError):
        return False
    return as_of.tzinfo is not None and as_of <= close


def _side_of_close(at, close):
    """Which side of close a stamp from close_window(close) on is, for a reason to name."""
    return "at or after the close" if at >= close else "within {} before the close".format(
        _span(GATEWAY_CLOCK_TOLERANCE))


def _stamp(at):
    return at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _new_id(event_type):
    return "{}:{}:{}".format(SOURCE, event_type, uuid.uuid4().hex)


class CallbacksUnsettled(EngineUnavailable):
    """The callbacks queued when the engine's reply came could not all be applied in time, so the reply is not acted on.

    The relay asks the engine again on a fresh connection, as for any
    EngineUnavailable; the input stays awaiting its reply (ADR 0019: one
    coherent cutoff; ADR 0027 section 4).
    """


class _AskedOnItsOwnThread:
    """An engine client whose decide runs on a thread of its own while await_engine(worker) keeps this one busy."""

    def __init__(self, engine, await_engine):
        self._engine = engine
        self._await = await_engine

    def close(self):
        """Close the engine connection, if it can be closed (engine_client.EngineClient can)."""
        if hasattr(self._engine, "close"):
            self._engine.close()

    def decide(self, envelope):
        outcome = {}

        def ask():
            try:
                outcome["reply"] = self._engine.decide(envelope)
            except BaseException as err:  # handed back to the caller below
                outcome["error"] = err
        worker = threading.Thread(target=ask, name="engine-exchange", daemon=True)
        worker.start()
        try:
            self._await(worker)
        except StopRequested:
            # A stop may race the reply's arrival. Give that exchange one
            # bounded poll to finish, and let the relay settle an answered
            # input only when it releases nothing to send. Otherwise keep
            # it pending for replay or the owner's settlement (ADR 0027
            # section 4; docs/manual/redelivery.md). No new broker work is
            # done at shutdown, nor is an unanswered input discarded.
            worker.join(ENGINE_WAIT_POLL)
            if worker.is_alive() or "reply" not in outcome or _keeps_pending(outcome["reply"]):
                raise
        except CallbacksUnsettled:
            # The worker's own error is never masked: the engine's refusals
            # stay terminal (engine_client.EngineRejected and the others).
            # Only a reply is withheld, and its connection is closed first,
            # since the relay drops it unclosed on EngineUnavailable and the
            # engine takes one connection at a time (cmd/engine).
            if "error" in outcome:
                raise outcome["error"] from None
            self.close()
            raise
        if "error" in outcome:
            raise outcome["error"]
        return outcome["reply"]


def _keeps_pending(reply):
    """Whether a reply that came in at a stop keeps its input pending: it releases an order to send, or a release
    in it cannot be read (relay.released_orders), which the next start refuses instead of settling (fail closed,
    AGENTS.md)."""
    try:
        return bool(released_orders(reply))
    except EngineUnavailable:
        return True


# Why the send loop read the engine's log whole again (engine_log.Appended's restarted).
_WHY_WHOLE = {"unread": "the read before it was refused, so nothing of it is kept",
              "file": "it is another file than the one read before",
              "shorter": "it is shorter than the part read before",
              "bytes": "its earlier bytes are not the ones read before"}


class _StatCachedLog:
    """read_engine_log of one path, read again only when the file's stat changes, as ReleasedSessions caches.

    The limit check reads the log once for each order; this keeps a decision
    of many orders from parsing the whole log for each of them on the
    exchange thread. The log is only ever appended, so an unchanged stat is
    an unchanged log.
    """

    def __init__(self, path):
        self._path = path
        self._cached = None  # (stat stamp, EngineLog)

    def __call__(self):
        try:
            stat = os.stat(self._path)
        except OSError:
            return read_engine_log(self._path)  # which says why the log cannot be read (ResolveRefused)
        stamp = (stat.st_dev, stat.st_ino, stat.st_size, stat.st_mtime_ns, stat.st_ctime_ns)
        if self._cached is None or self._cached[0] != stamp:
            self._cached = (stamp, read_engine_log(self._path))
        return self._cached[1]


class AdapterLoop:
    """One engine's adapter: config's account on IB Gateway through api, and the engine through engine_connect.

    api is a tws.TWSApi (real_client.IbapiClient on the server, the fake in
    tests). engine_connect is the relay's connect (engine_client.connector).
    pending_path is the relay's pending-input file; every other file of the
    adapter's sits beside it. engine_log_path is the engine's durable log
    (its -log file). now returns the adapter's receipt time with its zone;
    today the session's New York date (by default, now's); new_id an input ID for an event type;
    poll how long one step waits for a callback (seconds). streams, when
    given, is the folder holding each run's stream folder (delivery.py);
    without it no stream is delivered. cash_ledger, when given, is the
    instance's Flex ledger (flex.py), whose journalled deposits and
    withdrawals, and the costs in the costs ledger beside it, the post-close
    reading's cash check subtracts before its bound is applied (_transfers);
    without it none is. engine_config, required, is the engine's
    configuration file the limit check reads (ADR 0026 point 3), None to
    refuse every order, or relay.UNCHECKED, by name, for no check at all;
    no default sends unchecked.
    """

    def __init__(self, config, api, engine_connect, pending_path, engine_log_path, now=_utc_now, today=None,
                 sleep=time.sleep, monotonic=time.monotonic, poll=1.0, new_id=_new_id, streams=None, cash_ledger=None,
                 maintenance=None, stop_event=None, *, engine_config):
        self.config = config
        # The wait behind an incomplete read and its episode record, which the
        # reporter pages from (incomplete_read; ADR 0019, "Alerting").
        self._incomplete = IncompleteReadWait(pending_path + EPISODE_SUFFIX, now, monotonic,
                                              reads_after_close=streams is not None)
        # Incomplete account reads in a row while an order is due (ADR 0025, amended 2026-10-18 and 2026-12-14).
        self._incomplete_due_reads = 0
        # Of those, the readings for the reconciliation owed after a start or reconnect, left unread or cut off: a
        # good reconcile between two of them does not start their count again, since the reading owed is still
        # unfinished (reconcile).
        self._owed_due_reads = 0
        # IBKR's open orders from the last reconcile completed on any link, None before one (_order_due).
        self._last_broker = None
        self._engine_config = engine_config
        self._maintenance = maintenance
        self._stop_event = stop_event
        self._cash_ledger = cash_ledger
        self._api = api
        self._engine_connect = engine_connect
        self._pending_path = pending_path
        self._engine_log_path = engine_log_path
        # The send loop's reading of the engine's log, parsing only what was
        # appended since its last input (relay.FollowedEngineLog).
        self._followed_log = FollowedEngineLog(engine_log_path)
        self._followed_once = False
        # True from an exchange until a bounded batch of the callbacks queued
        # since completes; while True no input is sent (_settle_callbacks).
        self._callbacks_unsettled = False
        self._now = now
        # One clock drives the session's date too: from now at each use, so a run crossing New York's midnight
        # dates its next order by the new day.
        self._today = today or (lambda: self._now().astimezone(NEW_YORK).date())
        self._sleep = sleep
        self._monotonic = monotonic
        self._poll = poll
        self._new_id = new_id
        self.conn = None
        self.relay = None
        self.reports = None
        self.tracker = None
        self.outbox = Outbox(pending_path + OUTBOX_SUFFIX)
        self.pending = PendingInput(pending_path)
        # The order reports recorded by this adapter: how many, and the last
        # one's input ID (a broker snapshot's cutoff).
        self._reports_recorded = 0
        self._last_report = None
        # Every execution IBKR reports in the account, whichever client or
        # app placed its order, by its execution ID, so a replay of the
        # day's list counts nothing new (a broker snapshot's cutoff
        # watermark too).
        self._account_executions = set()
        # Only orders actually sent by this process supply live clock
        # evidence; reconciliation never seeds this set (ADR 0019).
        self._sent_orders = set()
        # Set when a reconcile finds the engine holding a book: the
        # reconciliation it is owed, sent once no execution awaits its
        # commission (_send_reconciliation).
        self._reconciliation_due = False
        # How many reads in a row of that reconciliation left positions or
        # cash unread (_send_reconciliation).
        self._reconciliation_unread = 0
        # How many reconciles (or relay reads for an order due) in a row were
        # cut off, since the last complete one (reconcile, RECONCILE_CUTOFFS).
        self._reconcile_cutoffs = 0
        # How many relay reads for an order due in a row were cut off since
        # the last complete one: a reconcile completed between them does not
        # end the run of cut-offs, since the order due is still unread
        # (_order_due_cut_off).
        self._order_due_cutoffs = 0
        # The close whose batch last logged that it waits for the executions proof (_awaits_proof).
        self._proof_waited = None
        # The session whose closes file a held batch last logged that it waits for (_held_for_later_close).
        self._held_for = None
        # The session whose hold was last released at the next open, its closes file not having come
        # (_held_for_later_close).
        self._released_for = None
        # (close, stamp) of the batch last held on the reading's own stamp, IBKR's time: until that hold is
        # released its later steps are judged on that stamp too, so they hold without reading the account
        # again. In memory only: a restart decides afresh (_held_for_later_close).
        self._held_on_stamp = None
        # Set by _morning_proof when the proof failed in a way a later firing of the Flex reader can clear,
        # before PROOF_WAIT_UNTIL: the batch then waits rather than withhold (_post_close_reading).
        self._proof_retryable = False
        # Every execution time IBKR reported in the account on this connection, as it gave it
        # (_count_execution), and why IB Gateway's own zone, read at this connection's reconcile, is not New
        # York's ("" when it is): execution zones are read afresh at every reconcile;
        # clock evidence belongs to the handshake (gateway_zone_problem, gateway_clock_problem).
        self._execution_zones = set()
        self._gateway_zone = "IB Gateway's connection time has not been read yet (no reconcile has run)"
        self._clock_fault = ""
        self._clock_checked_inbox = None
        self._last_clock_staleness = None
        self._last_wait = ""
        # How the reading after the close now being taken was cut off, "" while it was not (_batch_reading).
        self._cut_off = ""
        self._retry_same_link = False
        # The wait for which that reading was not taken, "" when it was (_batch_reading).
        self._no_reading = ""
        # Whether IBKR finished its positions, open orders and account values in an attempt of that reading.
        self._answered = False
        # Require the running check before moving a staged part, since the drain
        # can send the part this turn (fail closed, AGENTS.md;
        # docs/manual/ibkr-adapter.md, "The margin ratio").
        self.delivery = None if streams is None else Deliverer(
            streams, pending_path + DELIVERED_SUFFIX, self.outbox, engine_log_path, self._batch_reading, new_id,
            wait_reason=lambda: self._last_wait, pending=self.pending,
            judge_moving=lambda part, offset: judge_moving_part(part, offset, self.pending, self.outbox, self.delivery))
        # The margin account's intraday Excess Liquidity readings (margin_reading; ADR 0026, note of 2026-12-15).
        self.margin = MarginReadings(engine_log_path, self.outbox, self.pending, now, self.submit)
        # The extra full snapshot for an urgent sale withheld as stale (urgent_snapshot; ADR 0019, amended 2026-12-15).
        self.urgent = UrgentSnapshots(engine_log_path, pending_path + CLAIM_SUFFIX, self.outbox, self.pending, now,
                                      new_id)

    def _limit_check(self):
        """The relay's check of each order against the engine configuration's hard limits (ADR 0026 point 3).

        The file is checked against the engine log header's hash at start,
        after the engine listens, so the hash compared is the running run's,
        and again whenever the header names another. With no engine
        configuration (None) every order is refused; only UNCHECKED, which
        the command line never passes, leaves the check out.
        """
        if self._engine_config is UNCHECKED:
            return UNCHECKED
        path = self._engine_config
        load = None if path is None else (lambda journal_hash: load_limits(path, journal_hash))
        return LimitCheck(load, _StatCachedLog(self._engine_log_path))

    def start(self):
        """Take the pending file's lock, connect, reconcile, and settle any input left awaiting its reply."""
        cfg = self.config
        self.conn = Connection(self._api, cfg, self._status, sleep=self._sleep, monotonic=self._monotonic,
                               wall_clock=self._now, maintenance=self._maintenance, stop_event=self._stop_event,
                               while_waiting=self._incomplete.judge_clock)
        mark = OrderIDMark(self._pending_path + MARK_SUFFIX, cfg.client_id,
                           lambda: self.relay is not None and self.relay.holds())
        sender = make_sender(cfg, self._sent, conn=self.conn, today=self._today, reserve=mark.reserve)
        # The relay takes the adapter's exclusive lock first; the report
        # journal reads its held file only while that lock is held.
        recorded_contracts = ReleasedContracts(self._engine_log_path)
        # An order report's releases are dated by the order it ends, from
        # this run's log (relay._order_session; ADR 0026, amended 2026-12-05).
        released_sessions = ReleasedSessions(self._engine_log_path)
        limit_check = self._limit_check()
        self.relay = Relay(lambda: _AskedOnItsOwnThread(self._engine_connect(), self._await_engine), sender,
                           self.pending, self._order_due_read,
                           lambda order, session: release_to_request(order, cfg.mode, cfg.con_ids, session,
                                                                     recorded_contracts=recorded_contracts),
                           today=self._today, settled=lambda envelope: self.outbox.strike(envelope["id"]),
                           now=self._now, released_session=released_sessions, limit_check=limit_check)
        # Read under the lock the relay just took, and first: a mark that
        # cannot be read stops the start before the engine or IBKR is
        # contacted (order_id_mark.py).
        self._raise_order_id_floor(mark.load() + 1)
        # The engine opens its socket only once its start is recorded, a
        # fresh run's Run approval included (cmd/engine), so nothing of the
        # log is read, and nothing of IBKR's journalled, before it listens:
        # a log read earlier could lack the approval naming the run before.
        # So the run's stream folder, found by the run's identity from the
        # log (delivery.stream_run), is looked up only now: a resume's copy
        # of the crashed run's records is whole once the engine listens.
        self.relay.connect_engine()
        # The engine's configuration is checked now, against the run's
        # journalled hash, so a missing, unreadable or different file stops
        # the start, not the first order hours later (ADR 0026, note of
        # 2026-12-12, items 2 and 5: fail closed).
        if limit_check is not UNCHECKED:
            limit_check.validate()
        if self.delivery is not None:
            self.delivery.check()
        # Judge every saved margin pair before resume can strike a moved
        # entry, cleanup can drop it or the relay can retry it (ADR 0019,
        # ADR 0027, docs/manual/ibkr-adapter.md, "The margin ratio").
        check_at_start(self.pending, self.outbox, self.delivery, self._engine_log_path)
        # A saved data-job input is held to its stream line's field-name rule,
        # and a saved session close to its close rule (ADR 0021), before
        # anything is resumed or sent (docs/manual/market-data.md, "What
        # happens to the file"; ADR 0015, fail closed).
        check_saved_keys(self.pending, self.outbox, self.delivery)
        # An interrupted drop stops the start before reconcile can queue a
        # reconciliation or a waiting input is asked for again
        # (docs/manual/market-data.md, "What happens to the file").
        waiting = self.pending.load()
        self._check_saved_batch(waiting)
        # Preserve the evidence for reconciliation before the book check
        # can create or replace .basis (docs/manual/redelivery.md,
        # "An interrupted report settlement"). Judge the same pending copy
        # against the settlement and the running log. An earlier log's
        # reports must never replace this stop with other recovery advice.
        settlement = self.pending.report_settlement(waiting)
        if settlement is not None:
            earlier, _ = _classify_run(self.pending, self._engine_log_path, waiting)
            if earlier:
                # No earlier log is read here, so whether that run committed
                # the input, and what it left unsent, stays unknown (None).
                ended = EarlierRun(waiting["id"], None, None, None, None)
                raise EarlierRunInput(ended, self._pending_path, self._engine_log_path, settlement=settlement)
        # Every book basis, or its absence, is established from the logs'
        # committed evidence before resume replays or settles anything: a
        # required log, mark, cash or fill that fails stops for a person,
        # and so does a committed snapshot whose reconciliation is still
        # queued (ADR 0019, ADR 0027; docs/manual/ibkr-adapter.md, "The book
        # basis"; docs/manual/restart.md).
        self._check_book_basis()
        self._check_pending_fill()
        if self.delivery is not None:
            # A batch a stop left queued is taken up before its input
            # awaiting a reply is asked for again (_settle_waiting below), so
            # that answer counts toward it (delivery.Deliverer.resume).
            self.delivery.resume()
        # Before the report journal can release a held report into the
        # outbox, so cleanup judges the entries the start check judged
        # (ADR 0019; docs/manual/ibkr-adapter.md, "Never late").
        self._drop_unsent(at_start=True)
        # The earlier runs' reports too: IBKR replays the day's executions
        # and the session's orders after a fresh run starts, and a report an
        # earlier run's engine recorded is never recorded again.
        logs = run_logs(self._engine_log_path, self._session(), settled=self.pending.settled_orders())
        chain = [(run_identity(path), read_engine_log(path)) for path in logs]
        self.reports = OrderReportJournal(
            cfg.account_id, cfg.client_id, self._record, now=self._now, commission_wait=cfg.commission_wait,
            held_path=self._pending_path + HELD_SUFFIX, owns_lock=self.relay.holds, ready=self.ready,
            journalled=self._journalled(chain), acknowledged=self.pending.acknowledged_corrections(),
            late_fills=self.pending.acknowledged_late_fills(), quantity_scale=quantity_scale(cfg),
            raise_floor=self._raise_order_id_floor)
        # An ID journalled before any mark was kept is saved now, so a later
        # run that no longer reads that journal still sends above it.
        mark.raise_to(self.reports.highest_order_id())
        self.tracker = OrderTracker(cfg.account_id, cfg.client_id, self.reports.on_record,
                                    unverified_receipt=lambda: unverified_receipt(self.conn))
        self.conn.subscribe(self._cross_check_gateway_clock)
        self.conn.subscribe(self.tracker.on_event)
        self.conn.subscribe(self._count_execution)
        self.conn.connect_with_backoff()
        self.reconcile()
        # A link that went during that reconcile is made again and
        # reconciled, as step() does, before any input is settled
        # (Connection.drop; ADR 0025 point 5).
        while not self.ready():
            if self._incomplete.waiting():
                # No order is due: the wait goes on in step, the link kept and nothing sent (ADR 0025,
                # amended 2026-12-14).
                break
            self._incomplete.judge_clock()
            self.conn.maintain()
            if self.conn.connected and self.conn.needs_reconciliation:
                self.reconcile()
            else:
                self.conn.pump(self._poll)
        # The input a stop left awaiting its reply is held as a step holds
        # one (_hold): a read for its order cut off leaves the link to be
        # reconciled by the first step, never the adapter stopped.
        try:
            self._settle_waiting()
        except (NotReconciled, NotConnected, BrokerOrdersIncomplete) as err:
            self._hold(err)

    def _gateway_problem(self):
        """Why IB Gateway's clock is not known to be New York's now ("" when it is): its latest check
        (gateway_clock_problem), an expired interval, or New York's clocks having changed since (clock_change_problem)."""
        if self._clock_fault:
            return self._clock_fault
        if self._gateway_zone or gateway_clock_trusted(self.conn):
            return self._gateway_zone
        changed = clock_change_problem(self.conn.connected_at, self._now())
        if changed:
            return changed
        renewal = "; only a new handshake (the Gateway's nightly restart or a reconnect) renews it"
        if self._clock_checked_inbox is self.conn.inbox and self.conn.connected_at is not None:
            return ("IB Gateway's clock check passed at {} but is older than the interval ({:g} hours)".format(
                _stamp(self.conn.connected_at), self.config.gateway_clock_check_interval / 3600) + renewal)
        return "IB Gateway's clock check has not passed on this link" + renewal

    def _check_gateway_clock(self):
        """Observe handshake validity and staleness without touching the link (ADR 0019).

        Only a natural handshake refreshes evidence: ibapi caches its
        connection time, and reqCurrentTime measures IBKR's server instead
        of Gateway's local clock. Faults remain latched for this Inbox.
        Changes in verdict, reason or handshake time journal an observation,
        never an engine input; repeated checks still clear an invalid offset.
        """
        if self._clock_checked_inbox is not self.conn.inbox:
            self._observe_gateway_clock()
        problem = self._gateway_problem()
        if problem:
            self.conn.gateway_clock_offset = None
        verdict, reason = ("unchecked", problem) if problem else ("checked", "within interval")
        observation = (verdict, reason, self.conn.connected_at)
        if observation == self._last_clock_staleness:
            return
        log.info("ibkr gateway clock staleness at=%s checked_at=%s interval_seconds=%s verdict=%s reason=%s",
                 _stamp(self._now()), _stamp(self.conn.connected_at) if self.conn.connected_at else "unknown",
                 self.config.gateway_clock_check_interval, verdict, reason, extra={"clock_observation": True})
        self._last_clock_staleness = observation

    def _cross_check_gateway_clock(self, event):
        """Invalidate a checked link before stamping a report whose time is implausible (ADR 0019).

        Only a first live execution for an order sent in this run supplies
        evidence. Requested executions and unsolicited redeliveries belong
        to reconciliation, never to this check. Compare to callback arrival,
        never later queue consumption. IBKR's orderStatus has no Gateway
        timestamp. A fault lasts until a natural new handshake.
        """
        if event.name != "exec_details" or not gateway_clock_trusted(self.conn):
            return
        req_id, _, execution = event.args
        identity = (execution.acctNumber, execution.clientId, execution.orderId, execution.orderRef)
        if (req_id != -1 or identity not in self._sent_orders
                or execution.execId in self._account_executions):
            return
        received = event.received_at or self._now()
        problem, readings = _new_york_readings(execution.time, "IB Gateway's execution time")
        at = min(readings, key=lambda at: abs(at - received)) if readings else None
        if not problem and abs(at - received) <= GATEWAY_CLOCK_TOLERANCE:
            verdict, reason = "checked", "within tolerance"
        else:
            self.conn.gateway_clock_offset = None
            self._clock_fault = "IB Gateway's clock cross-check failed: " + (problem or
                "execution time {} is outside the tolerance at receipt {}".format(
                    _stamp(at), _stamp(received)))
            verdict, reason = "unchecked", self._clock_fault
        log.info("ibkr gateway clock cross-check gateway_at=%s received_at=%s verdict=%s reason=%s",
                 _stamp(at) if at else "unreadable", _stamp(received), verdict, reason,
                 extra={"clock_observation": True})

    def _observe_gateway_clock(self):
        """Check the current natural handshake once; never reconnect for clock evidence (ADR 0019)."""
        self.conn.gateway_clock_offset = None
        offset = "unknown"
        self._clock_fault = ""
        try:
            text = self._api.connection_time()
            self._gateway_zone = gateway_clock_problem(text, self.conn.connected_at, self._now())
            _, readings = _new_york_readings(text, "IB Gateway's connection time")
            if readings and self.conn.connected_at is not None:
                offset = min((at - self.conn.connected_at for at in readings), key=abs).total_seconds()
            if not self._gateway_zone and not self.conn.gateway_clock_fresh():
                self._gateway_zone = "IB Gateway's clock check is stale beyond the configured interval"
            if not self._gateway_zone:
                self.conn.gateway_clock_offset = self.conn.connected_at.astimezone(NEW_YORK).utcoffset()
        except Exception as err:  # an unreadable clock is unchecked (ADR 0019: fail closed)
            self._gateway_zone = "IB Gateway's connection time could not be read ({})".format(type(err).__name__)
        self._clock_checked_inbox = self.conn.inbox
        log.info("ibkr gateway clock recheck at=%s checked_at=%s offset_seconds=%s verdict=%s reason=%s",
                 _stamp(self._now()), _stamp(self.conn.connected_at) if self.conn.connected_at else "unknown",
                 offset,
                 "unchecked" if self._gateway_zone else "checked", self._gateway_zone or "within tolerance",
                 extra={"clock_observation": True})
        if self._gateway_zone:
            log.warning("ibkr %s; a morning reading on this connection is withheld", self._gateway_zone,
                        extra={"clock_observation": True})

    def _session(self):
        """Today's session date (New York): the loop's today, else the date of its clock."""
        return self._today()

    def ready(self):
        """Whether the link is up and reconciled since it last connected or was restored."""
        return self.conn is not None and self.conn.connected and not self.conn.needs_reconciliation

    def _wait_for_nightly_reconcile(self, err):
        """Defer incomplete reads during the nightly restart (manual, nightly Gateway restart; ADR 0019).

        Inside the window, an incomplete read leaves the adapter running.
        It discards the read, closes the link, sends nothing and resets the
        read budgets, then re-reads after the window ends (ADR 0019).
        """
        if not self.conn.wait_for_nightly_restart():
            raise err
        log.info("ibkr reconcile deferred through nightly restart: %s", err)
        self._reconcile_cutoffs = 0
        self._order_due_cutoffs = 0
        self._reconciliation_unread = 0
        self._owed_due_reads = 0

    def reconcile(self):
        """Reconcile the link, deferring incomplete reads through the nightly restart window.

        An account read missing positions or cash outside that window is
        judged by _account_read_incomplete; while its back-off runs, nothing
        is read: IBKR's callbacks are taken and the loop sleeps at most
        WAIT_SLICE (ADR 0025, amended 2026-12-14).
        """
        if self._wait_behind_incomplete_read():
            return
        try:
            try:
                self._reconcile_link()
            except AccountReadIncomplete as err:
                if self.conn.in_nightly_restart():
                    self._wait_for_nightly_reconcile(err)
                    return
                self._account_read_incomplete(str(err), err.reading, err.broker)
                return
            except (ReconcileIncomplete, BrokerOrdersIncomplete) as err:
                self._wait_for_nightly_reconcile(err)
                return
        except (ReconcileIncomplete, ReconcileMismatch, BrokerOrdersIncomplete):
            # Every stop for a person ends the episode, so a later start never
            # resumes one that has paged (ADR 0025, amended 2026-12-14,
            # clarification 4).
            self._incomplete.stopped()
            raise
        if self.ready():
            # The readings of a reconciliation still owed stay counted: every cut-off of one is followed by a good
            # reconcile, so three tries would otherwise never be reached (ADR 0025, amended 2026-12-14,
            # clarification 1).
            self._incomplete_due_reads = self._owed_due_reads
            if not self._reconciliation_due:
                self._incomplete.reconciled()

    def _wait_behind_incomplete_read(self):
        """While an incomplete read's back-off runs: take IBKR's callbacks, sleep a slice, and say so (True)."""
        if not self._incomplete.waiting():
            return False
        self._pump_all()
        self._incomplete.tick(self._waiting_deliveries())
        self._sleep(min(WAIT_SLICE, self._incomplete.remaining()) or WAIT_SLICE)
        return True

    def _order_due(self, reading, broker):
        """Why an order is due now ("" when none is), judged afresh at every read (ADR 0019 and ADR 0025,
        amended 2026-12-14, clarification 1).

        An order is due when an input awaits the engine's reply (its reply
        may release an order), an order is being handed over or allowed to be
        sent again, IBKR shows a working or pending order in the account
        read or the last open-order list, or an order the adapter sent is not
        known to have ended (_sent_unaccounted). Anything that cannot be read counts
        as an order due. Positions or cash missing do not by themselves make
        an order due.

        Invariant: the running check's refusal (WhileRunningRefused) raised
        inside any of these reads is never counted as an order due or as
        none, nor named as a delivery waiting by _waiting_deliveries, which
        keeps the same rule. It propagates out of _order_due, and its callers add no
        handler, so it stops the adapter for a person with no try counted
        and every file kept as it was, except that run() ends the open
        incomplete-read episode record, as at every stop for a person. A
        loader's own error, relay.OutboxInvalid included, still counts as
        due (docs/manual/ibkr-adapter.md, "What can go wrong").
        """
        try:
            if self.pending.load() is not None:
                return "an input awaits the engine's reply, which may release an order"
        except WhileRunningRefused:  # a stop for a person, never an order due
            raise
        except Exception as err:  # unreadable counts as due (fail closed)
            return "the input awaiting its reply could not be read ({})".format(type(err).__name__)
        try:
            marks = self.pending.handovers()
        except WhileRunningRefused:  # a stop for a person, never an order due
            raise
        except Exception as err:  # unreadable counts as due (fail closed)
            return "the hand-over record could not be read ({})".format(type(err).__name__)
        for cid, mark in sorted(marks.items()):
            if mark == HANDING_OVER:
                return "order {} is being handed over and not yet acknowledged".format(cid)
            if mark.startswith(RESEND):
                return "order {} is allowed to be sent again".format(cid)
        if reading is None or OPEN_ORDERS in reading.unread:
            return "IBKR's open orders in the account read were not read"
        if reading.open_orders:
            return "IBKR shows {} working or pending order(s) in the account read".format(len(reading.open_orders))
        if broker is None:
            return "no open-order list of IBKR's has been completed"
        if broker.open_orders:
            return "IBKR's last open-order list shows {} working or pending order(s)".format(len(broker.open_orders))
        try:
            unaccounted = self._sent_unaccounted(marks, broker)
        except WhileRunningRefused:  # a stop for a person, never an order due
            raise
        except Exception as err:  # unreadable counts as due (fail closed)
            return "the adapter's sent orders and their reports could not be read ({})".format(type(err).__name__)
        if unaccounted:
            return "order(s) {} were sent and no terminal report of theirs is recorded nor does IBKR show them ended".format(
                ", ".join(unaccounted))
        return ""

    def _sent_unaccounted(self, marks, broker):
        """The orders the adapter sent whose end it cannot tell, sorted (ADR 0025 and ADR 0019, amended 2026-12-14,
        clarification 1: an order sent "that is not yet acknowledged or terminal" is due, and anything the adapter
        cannot tell counts as due).

        Sent: each order the run chain's durable logs released to be sent
        (relay.run_logs; the hand-over record is cleared with its input, so
        the logs are the lasting record), and each the hand-over record
        marks SENT or AT_BROKER, less those the adapter's own records settle
        as never sent or ended (PendingInput.settled_orders: an order a
        person settled with relay.py resolve or retire among them).
        Accounted for only when it is known to have ended: a terminal
        lifecycle report (reports.TERMINAL) or fills of its whole quantity
        recorded where the report journal is seeded from (_journalled: the
        chain's logs, the run-ended settlements, the input awaiting its
        reply and the outbox), or an execution under this client in IBKR's
        settled lists whose cumulative quantity is the order's whole
        quantity. An acknowledgement alone does not account for an order:
        acknowledged and no longer shown by IBKR, its end cannot be told.
        The order's whole quantity is the one its committed releases in the
        chain's logs name, each read by relay.released_quantity (the reading
        relay._open_orders also uses). Two releases of one order that name
        different quantities leave it unknown, so the order is never taken as
        filled and stays due (fail closed: anything the adapter cannot tell
        counts as due, ADR 0025 clarification 1; docs/manual/ibkr-adapter.md,
        "What can go wrong"); relay._open_orders judges each release alone
        and has no such rule. With no release there, or one whose quantity
        cannot be read, fills cannot show it ended. A terminal report
        the journal holds for its executions' commissions is not yet a
        record, so it does not count. Reads raise; the caller counts that
        as an order due (fail closed).
        """
        settled = self.pending.settled_orders()
        logs = run_logs(self._engine_log_path, self._session(), settled=settled)
        sent = {cid for cid, mark in marks.items() if mark in (SENT, AT_BROKER)}
        for path in logs:
            sent |= released_client_order_ids(path)
        sent -= settled.ended
        chain = [(run_identity(path), read_engine_log(path)) for path in logs]
        quantity = {}
        for _, log in chain:
            for release in log.released:
                payload = release.payload
                if isinstance(payload, dict) and payload.get("send") is True:
                    cid = payload.get("client_order_id")
                    whole = released_quantity(payload)
                    # Two releases of one order that disagree: never filled (fail closed).
                    quantity[cid] = whole if quantity.get(cid, whole) == whole else None
        ended, fills = set(), {}
        for record in self._journalled(chain):
            payload = record.payload
            cid = payload.get("client_order_id")
            if record.event_type == LIFECYCLE_TYPE:
                if payload.get("status") in TERMINAL:
                    ended.add(cid)
            elif record.event_type == FILL_TYPE:
                fills[payload.get("fill_id")] = (cid, shares(payload.get("quantity"), payload.get("quantity_scale", 0)))
        filled = {}
        for cid, amount in fills.values():
            filled[cid] = filled.get(cid, 0) + amount
        ended |= {cid for cid, amount in filled.items() if quantity.get(cid) is not None and amount >= quantity[cid]}
        ended |= {r.client_order_id for r in broker.executions
                  if r.client_id == self.config.client_id and quantity.get(r.client_order_id) is not None
                  and r.cum_qty >= quantity[r.client_order_id]}
        return sorted(sent - ended)

    def _waiting_deliveries(self):
        """The deliveries waiting behind the read (a waiting delivery; not an order due; ADR 0025, amended
        2026-12-14, clarifications 2 and 3), read only: nothing is queued or read from IBKR.

        The stream's batches and files are named by the Deliverer. An
        adapter input in the outbox is named by its ID only while it is held:
        with the link ready (a reconciliation owed), it is sent at once.
        Anything unreadable is named as waiting (fail toward a page).

        Invariant: the running check's refusal (WhileRunningRefused) raised
        inside either read is never named as a delivery waiting, the same
        rule as _order_due's. It propagates out of _waiting_deliveries, and
        no caller catches it (_owed_cut_off's handler takes OSError only),
        so it stops the adapter for a person with
        no try counted and nothing written from the refusal on, except that
        run() ends the open incomplete-read episode record, as at every stop
        for a person. A loader's own error, relay.OutboxInvalid included, is
        still named as waiting (docs/manual/ibkr-adapter.md, "What can go
        wrong").
        """
        names = []
        if self.delivery is not None:
            try:
                names += self.delivery.waiting()
            except WhileRunningRefused:  # a stop for a person, never a delivery waiting
                raise
            except Exception as err:  # unreadable: page (fail toward a page)
                names.append("the stream delivery (unreadable: {})".format(type(err).__name__))
        try:
            entries = self.outbox.load()
        except WhileRunningRefused:  # a stop for a person, never a delivery waiting
            raise
        except Exception:  # an unreadable outbox is a delivery waiting: page (fail toward a page)
            return names + ["the outbox (unreadable)"]
        held = not self.ready()
        names += [e["id"] for e in entries if (held and "envelope" not in e) or (self.delivery is None and "envelope" in e)]
        return names

    def _account_read_incomplete(self, reason, reading, broker, owed=False):
        """After a start-up or reconnect read left positions or cash unread: wait, or three tries and stop.

        Either way the episode record is written for the reporter. With an
        order due the 2026-10-18 rule applies: SNAPSHOT_ATTEMPTS reads in a
        row, then ReconcileIncomplete for a person, the record cleared (the
        exit pages). With none, the link is kept, nothing is sent, and the
        read waits its back-off (incomplete_read; ADR 0019 and ADR 0025,
        amended 2026-12-14). owed says the read is for the reconciliation
        owed (_count_due_read).
        """
        due = self._order_due(reading, broker)
        if due:
            self._incomplete.record(reason, self._waiting_deliveries(), due)
        else:
            self._incomplete.incomplete(reason, self._waiting_deliveries())
        self._count_due_read(reason, due, owed)

    def _count_due_read(self, reason, due, owed):
        """Count a start-up or reconnect read left incomplete, for reason, its record written, and stop at the third
        in a row with an order due (due says why, "" when none is).

        Rule: ADR 0025, amended 2026-12-14, clarifications 1 and 2: with an
        order due, judged afresh at every read, at most SNAPSHOT_ATTEMPTS
        reads in a row, then ReconcileIncomplete for a person, the record
        cleared. One with none due starts the count again. owed says the read
        is for the reconciliation owed after a start or reconnect, whose
        count a good reconcile keeps (_owed_due_reads).
        """
        if not due:
            self._incomplete_due_reads = self._owed_due_reads = 0
            return
        self._incomplete_due_reads += 1
        if owed:
            self._owed_due_reads += 1
        log.info("ibkr incomplete read with an order due (attempt %d of %d): %s; %s",
                 self._incomplete_due_reads, SNAPSHOT_ATTEMPTS, due, reason)
        if self._incomplete_due_reads >= SNAPSHOT_ATTEMPTS:
            self._incomplete.stopped()
            raise ReconcileIncomplete(
                "{}; an order is due ({}), so the read was tried {} times in a row and the adapter stops for a "
                "person (ADR 0025, amended 2026-10-18 and 2026-12-14). Check IB Gateway's link and the "
                "account, then start the adapter again (docs/manual/ibkr-adapter.md)".format(
                    reason, due, SNAPSHOT_ATTEMPTS)) from None

    def _reconcile_link(self):
        """Read IBKR's account in full, match its open orders and executions to the journal, then mark the link reconciled.

        A link lost or dropped during the reads (the open orders never
        quiet, a socket close, Gateway losing IBKR's servers even if it
        restores them before the reads end: LinkChanged) leaves the link not reconciled and the
        adapter running: maintain() connects again and the new link is
        reconciled (Connection.drop), so nothing is sent meanwhile (ADR
        0025 point 5). A read of IBKR's open orders or executions that does
        not end within request_timeout on a link that stays up
        (BrokerOrdersIncomplete; IB Gateway just after its nightly reset
        can be that slow) is a cut-off too, outside the nightly restart
        window (_read_again_unended): the reconcile is read again from
        fresh reads, with nothing sent meanwhile (ADR 0025 point 5: matched
        in full before anything is sent). RECONCILE_CUTOFFS such cut-offs
        in a row, with no reconcile completed between them, stop the
        adapter for a person outside the nightly restart window
        (ReconcileIncomplete, naming the last cut-off's reason): a link that
        drops, or a list that never ends, in every reconcile would otherwise
        cycle with nothing sent and no one told (fail closed and tell a
        person, AGENTS.md). Inside the window an incomplete read waits
        through it at once (reconcile, _wait_for_nightly_reconcile).

        Each reconcile reads the execution zones afresh and observes the
        handshake verdict and staleness (_check_gateway_clock). A Gateway
        set right and reconnected is trusted again without a restart
        (ADR 0019, amended 2026-10-27 and 2026-10-28).
        """
        self._execution_zones = set()
        self._check_gateway_clock()
        try:
            self._reconcile()
        except (NotConnected, BrokerOrdersIncomplete, ReconcileIncomplete) as err:
            unended = (isinstance(err, BrokerOrdersIncomplete) and "connection" not in err.missing
                       and self.conn.connected and not self.conn.in_nightly_restart())
            if self.conn.connected and not isinstance(err, LinkChanged) and not unended:
                raise
            self._reconcile_cutoffs += 1
            if unended:
                self._read_again_unended(err)
                return
            reason = self.conn.last_drop_reason or "link lost, no drop reported"
            if self._reconcile_cutoffs >= RECONCILE_CUTOFFS:
                raise ReconcileIncomplete(
                    "the link to IB Gateway was dropped during {} reconciles in a row (last: {}), so it is not "
                    "reconciled and nothing is sent (ADR 0025 point 5: matched in full before anything is sent). "
                    "Check IB Gateway and whether another client or IBKR's own app is working the account's "
                    "orders, then start the adapter again (docs/manual/ibkr-adapter.md)".format(
                        self._reconcile_cutoffs, reason)) from None
            log.info("ibkr reconcile cut off (%d of %d): the link went during its reads (%s, %s); it is connected "
                     "again and reconciled before anything is sent", self._reconcile_cutoffs, RECONCILE_CUTOFFS,
                     type(err).__name__, reason)

    def _read_again_unended(self, err):
        """After a reconcile cut off because IBKR's open orders or executions did not end (err): read again, or stop.

        The cut-off is already counted. An unended open-order list carries no
        request ID, so the link is dropped and the next reconcile reads on a
        new one (see the module; ADR 0025 point 5: a late end must not
        complete a later read). Executions alone are read again on this
        link: they are asked under their own request ID, so the abandoned
        request's late rows and end are never taken as the next read's.
        RECONCILE_CUTOFFS in a row stop the adapter (ReconcileIncomplete).
        """
        what = ", ".join(err.missing)
        if "open-orders" in err.missing:
            self.conn.drop("untagged-read-interrupted")
        if self._reconcile_cutoffs >= RECONCILE_CUTOFFS:
            raise ReconcileIncomplete(
                "IBKR's open orders and executions could not be read in full in {} reconciles in a row (last: "
                "missing {}, not ended within {}s), so the link is not reconciled and nothing is sent (ADR 0025 "
                "point 5: matched in full before anything is sent; ADR 0019: a list not read in full is unread). "
                "Check IB Gateway is logged in and has IBKR's servers, then start the adapter again "
                "(docs/manual/ibkr-adapter.md)".format(self._reconcile_cutoffs, what,
                                                        self.config.request_timeout)) from None
        log.info("ibkr reconcile read again (%d of %d): IBKR's %s did not end within %ss; nothing is sent until a "
                 "read is complete", self._reconcile_cutoffs, RECONCILE_CUTOFFS, what, self.config.request_timeout)

    def _reconcile(self):
        """reconcile's reads and match, on a link that stays up.

        The open orders matched are two clean reads that agree
        (collect_settled_broker_orders), and the account read is taken after
        them and must agree with them (orders.agrees_with_account). An
        account read that differs, or during or after which a row or end of
        an open-order list arrived with no list outstanding (it is pumped
        quiet, Connection.resync_open_orders), or during or after which IBKR
        reported an execution in the account that the settled pair's
        executions do not hold (an order placed by hand that filled at
        once shows in no open-order list), is a fresh read of a book that
        changed: the orders are settled and the account read again, up
        to OPEN_ORDER_DISAGREEMENTS + 1 account reads, and only then
        ReconcileIncomplete (ADR 0025 point 5: matched in full before
        anything is sent; ADR 0019: a list not read in full is unread).
        """
        for _ in range(OPEN_ORDER_DISAGREEMENTS + 1):
            seen = set(self._account_executions)
            changes = self.conn.link_changes
            try:
                broker = collect_settled_broker_orders(self.conn)
            except OpenOrdersUnsettled as err:
                raise ReconcileIncomplete("{}; the link is not reconciled and nothing is sent (ADR 0019: a list not "
                                          "read in full is unread)".format(err)) from None
            strays = self.conn.open_order_strays
            reading = read_account(self.conn)
            if self.conn.link_changes != changes:
                # A read the outage cut off before IBKR ended its positions
                # or open orders leaves their late ends on this socket, where
                # one would complete the next read's: the link is dropped,
                # never read on again (see the module; ADR 0025 point 5: a late end
                # must not complete a later read).
                self._unended(reading)
            self._link_unchanged(changes)
            if reading.unread & {POSITIONS, CASH}:
                raise AccountReadIncomplete("IBKR's account could not be read in full ({} unread; the account values "
                                            "{}); nothing is sent until a read is complete (ADR 0019: an unavailable "
                                            "balance is not zero)".format(", ".join(sorted(reading.unread)),
                                                                          reading.summary), reading, broker)
            if reading.unread:
                raise ReconcileIncomplete("IBKR's account could not be read in full ({} unread; the account values "
                                          "{}); nothing is sent until a read is complete (ADR 0019: an unavailable "
                                          "balance is not zero)".format(", ".join(sorted(reading.unread)),
                                                                        reading.summary))
            self.conn.resync_open_orders()
            self._link_unchanged(changes)
            new_executions = self._account_executions - seen - {r.exec_id for r in broker.executions}
            if (self.conn.open_order_strays == strays and not new_executions
                    and agrees_with_account(broker, reading.open_orders)):
                break
            log.info("ibkr reconcile reads IBKR's open orders again: the account read differed from them, or a stray "
                     "order message or a new execution arrived during or after it")
        else:
            raise ReconcileIncomplete("IBKR's open orders and the account read did not agree in {} account reads; the "
                                      "link is not reconciled and nothing is sent (ADR 0019: a list not read in full "
                                      "is unread)".format(OPEN_ORDER_DISAGREEMENTS + 1))
        # An order an earlier run of this engine released (the runs its Run
        # approvals chain back to) is this engine's too: IBKR's day lists
        # still show it after a fresh run starts.
        expected = set(self.pending.handovers())
        for path in run_logs(self._engine_log_path, self._session(), settled=self.pending.settled_orders()):
            expected |= released_client_order_ids(path)
        match = match_on_reconnect(expected, broker, self.config.client_id)
        if match.unknown_at_broker or match.unknown_executions:
            unexplained = ["open order orderRef={} client_id={} order_id={} perm_id={}".format(
                r.client_order_id or "-", r.client_id, r.broker_order_id, r.perm_id) for r in match.unknown_at_broker]
            unexplained += ["execution {} orderRef={} client_id={} order_id={}".format(
                r.exec_id, r.client_order_id or "-", r.client_id, r.broker_order_id) for r in match.unknown_executions]
            raise ReconcileMismatch(
                "IBKR shows {} unexplained open order(s) or execution(s) in the account, which no order the engine "
                "released explains: {}. Nothing is sent: check them in IBKR (an order placed by hand or by another "
                "client, or one no run of this engine released) and reconcile the account before starting again "
                "(docs/manual/paper-trading.md)".format(len(unexplained), "; ".join(unexplained)))
        self.conn.mark_reconciled()
        self._last_broker = broker
        # The relay's reads for an order due still cut off stay counted: the
        # order due is unread until one of them completes (_order_due_read).
        self._reconcile_cutoffs = self._order_due_cutoffs
        log.info("ibkr reconciled client_id=%d positions=%d open_orders=%d executions=%d", self.config.client_id,
                 len(reading.positions), len(broker.open_orders), len(broker.executions))
        # The start-of-run and reconnect reconciliation (ADR 0025 point 5,
        # ADR 0019): IBKR's positions and cash, for the engine to classify
        # against its book, which exists once it has committed an account
        # snapshot. Before that a run's first stream batch carries it, behind
        # its account snapshot (delivery.py). It is read and recorded only
        # once every execution IBKR replayed has its commission and its fill
        # is recorded (_send_reconciliation), so no fill reaches the engine
        # after a reconciliation that already shows its shares.
        if any(i.event_type == ACCOUNT_SNAPSHOT_TYPE for i in read_engine_log(self._engine_log_path).inputs):
            self._reconciliation_due = True

    def _link_unchanged(self, changes):
        """Raise LinkChanged if the link changed state since link_changes was changes: the reconcile is cut off.

        Its orders and executions, read before an outage, are never matched
        with an account read after it, even on a socket Gateway restored
        (ADR 0025 point 5; ADR 0019: one cutoff): the restored link is
        reconciled again from fresh reads.

        Callers must treat it as a cut-off: call this after each read of the
        reconcile, and never use a read taken before it.
        """
        if self.conn.link_changes != changes:
            raise LinkChanged("the link to IB Gateway was lost or dropped during the reconcile's reads")

    def _send_reconciliation(self):
        """Record an owed reconciliation, deferring incomplete reads through the nightly restart window."""
        if self._wait_behind_incomplete_read():
            return False
        try:
            try:
                return self._read_reconciliation()
            except ReconcileIncomplete as err:
                self._wait_for_nightly_reconcile(err)
                return False
        except ReconcileIncomplete:
            self._incomplete.stopped()  # a stop for a person ends the episode (clarification 4)
            raise

    def _read_reconciliation(self):
        """Record the reconciliation a reconcile owes the engine, from a fresh read with nothing awaiting its commission.

        The read holds one cutoff, as the broker snapshot's does (ADR 0019):
        every callback already received is applied first; while an execution
        awaits its commission, or an order report or execution arrives during
        the read, or positions or cash could not be read, nothing is recorded
        and the next step tries again. Positions or cash unread in
        SNAPSHOT_ATTEMPTS reads in a row stop the adapter for a person
        outside the nightly restart window
        (ReconcileIncomplete), as the broker snapshot's reading does. A
        reading cut off, before IBKR finished its answers or by the link
        going, is put in the episode record and, with an order due, counted
        toward the same three tries (_owed_cut_off). True once the
        reconciliation is recorded.
        """
        self._pump_all()
        if not self.ready():
            return False
        self._check_gateway_clock()
        if self.reports.awaiting_commission():
            log.info("ibkr reconciliation waits: an execution awaits its commission, so its fill is not recorded yet")
            return False
        before = self._activity()
        reading = read_account(self.conn)
        if self._unended(reading):
            self._owed_cut_off(_unfinished(reading.unended), reading)
            return False
        if not self.ready():
            self._owed_cut_off("the link to IB Gateway went", reading)
            return False
        unread = sorted(reading.unread & {POSITIONS, CASH})
        if self._activity() != before:
            log.info("ibkr reconciliation read again next step: an order report or execution arrived during its "
                     "read")
            return False
        if unread and not self.conn.in_nightly_restart():
            # Judged as the reconcile's read is: wait with no order due, else
            # three tries and stop (ADR 0019 and ADR 0025, amended 2026-12-14).
            self._account_read_incomplete(
                "the reconciliation owed after the start or reconnect could not be read ({} could not be read; the "
                "account values {})".format(", ".join(unread), reading.summary), reading, self._last_broker, owed=True)
            return False
        if unread:
            # Read again at most SNAPSHOT_ATTEMPTS times in a row
            # (snapshot.read_account): a component IBKR never gives
            # would otherwise hold the day's stream behind the reconciliation
            # in silence (fail closed and tell a person, AGENTS.md). An unread
            # component is never sent as zero (ADR 0019: an unavailable balance
            # is not zero).
            self._reconciliation_unread += 1
            log.info("ibkr reconciliation read again next step (attempt %d of %d): %s could not be read; the "
                     "account values %s", self._reconciliation_unread, SNAPSHOT_ATTEMPTS, ",".join(unread),
                     reading.summary)
            if self._reconciliation_unread >= SNAPSHOT_ATTEMPTS:
                raise ReconcileIncomplete(
                    "the reconciliation owed after the start or reconnect could not be read in {} attempts ({} "
                    "could not be read; the last account values {}), so no stream input is sent: a reconciliation with values IBKR did not "
                    "give would compare nothing (ADR 0019: an unavailable balance is not zero). Check IB "
                    "Gateway's link and the account's currency and positions, then start the adapter again "
                    "(docs/manual/market-data.md, \"What happens to the file\")".format(
                        SNAPSHOT_ATTEMPTS, ", ".join(unread), reading.summary))
            return False
        self._reconciliation_unread = 0
        input_id = self._new_id(RECONCILIATION_TYPE)
        record = reconciliation_record(reading, input_id)
        self.submit(record.event_type, record.schema_version, record.payload, record.payload["as_of"],
                    input_id=input_id)
        self._reconciliation_due = False
        self._incomplete_due_reads = self._owed_due_reads = 0
        self._incomplete.reconciled()
        log.info("ibkr reconciliation recorded for the engine id=%s as_of=%s", input_id, record.payload["as_of"])
        return True

    def _owed_cut_off(self, how, reading):
        """Put a reading for the reconciliation owed that was cut off, how, in the episode record for the reporter,
        and stop at the third in a row with an order due.

        The link is made again and reconciled after each. With no order due
        there is no limit, so nothing but the record would tell a person
        (fail closed, AGENTS.md; ADR 0025, amended 2026-12-14, clarification
        3). With one due, the three tries of clarification 1 apply
        (_count_due_read): judged from reading, what IBKR did give before the
        cut-off, so an open-order list it did not complete, or a link that
        went during it, counts as an order due. Inside the nightly restart
        window none is counted (docs/manual/ibkr-adapter.md, "Nightly Gateway
        restart"). One that cannot be recorded stops the adapter, whose exit
        pages, and ends the episode as every stop does (clarification 4).
        A delivery waiting is named from the second cut-off in a row
        (IncompleteReadWait.owed_cut_off).
        """
        if self.conn.in_nightly_restart():
            return
        due = self._order_due(reading, self._last_broker)
        try:
            self._incomplete.owed_cut_off(how, self._waiting_deliveries(), due)
        except OSError:
            log.error("ibkr the incomplete-read record could not be written, so the adapter stops: without it nobody "
                      "would be told that the reconciliation owed is not finished")
            self._incomplete.stopped()
            raise
        self._count_due_read(OWED_CUT_OFF + how, due, owed=True)

    def submit(self, event_type, schema_version, payload, event_time, input_id=None):
        """Record an input for the engine in the outbox; it is sent, in order, while the link is ready."""
        self.outbox.append({"id": input_id or self._new_id(event_type), "event_type": event_type,
                            "schema_version": schema_version, "event_time": event_time, "payload": payload})

    def step(self):
        """One turn of the loop: keep the link up, reconcile it if needed, take one callback, check, and drain."""
        # Before any cleanup: judge the pending input and every outbox entry
        # saved before this turn by the start scan's per-entry margin checks,
        # except the zero rule (the start scan's own pending-file checks run
        # only at startup), and stop for a person on a refusal with the pending input,
        # outbox and the other saved evidence untouched; run() then ends an
        # open incomplete-read episode, as at every stop for a person
        # (docs/manual/ibkr-adapter.md, "The margin ratio"). Delivery checks
        # each part read from staging separately, just before its write.
        check_while_running(self.pending, self.outbox, self.delivery)
        # Before this turn writes a reconciliation, delivers or drains
        # (docs/manual/market-data.md, "What happens to the file").
        self._check_saved_batch(self.pending.load())
        self._drop_unsent()
        # An open episode's page never waits for a link or a reading
        # (ADR 0025, amended 2026-12-14, clarification 4).
        self._incomplete.judge_clock()
        self.conn.maintain()
        if self.conn.connected and self.conn.needs_reconciliation:
            self.reconcile()
        self.conn.pump(self._poll)
        self.reports.check_overdue()
        if self.ready():
            if not self._reconciliation_due or self._send_reconciliation():
                if self.delivery is not None:
                    self.delivery.deliver()
            if self.ready():
                self._drain()
        # Last, so every full snapshot and report waiting has gone first;
        # what it records is sent at once, or dropped by the next turn.
        if self.margin.step(self.conn, self._margin_held):
            self._drain()
        # Behind it, so the read begins only once the alarm's record is
        # committed (urgent_snapshot).
        if self.urgent.step(self._urgent_held, self._session_reading):
            self._drain()

    def _drop_unsent(self, *, at_start=False):
        """Check leftover readings and extra snapshot inputs together at start and each turn.

        A later match cannot clear an earlier disagreement. Only replay
        settles the pending ID (ADR 0027 section 4, docs/manual/redelivery.md,
        "What it does" and docs/manual/ibkr-adapter.md, "Never late").
        """
        saved = self.outbox.load_texts()
        readings = []
        for entry, _ in saved:
            if entry["event_type"] != MARGIN_READING_TYPE:
                continue
            ident = entry["id"]
            # A retirement needs the relay's own check (ADR 0026, note of
            # 2026-12-26). Only ordinary readings can be dropped outside
            # delivery accounting (docs/manual/ibkr-adapter.md, "Never late").
            if ident.startswith(RETIRED_ID):
                raise self._cleanup_stop("the outbox margin reading {} uses a reserved retirement ID, "
                                         "kept unsent".format(_shown_id(ident)))
            if tuple(sorted(entry)) != OUTBOX_FIELDS:
                extra = "a stream envelope" if "envelope" in entry else "a run tag"
                raise self._cleanup_stop("the outbox margin reading {} carries {}, a shape the adapter "
                                         "never saves, kept unsent".format(_shown_id(ident), extra))
            readings.append(ident)
        try:
            snapshots = self.urgent.queued_ids(e for e, _ in saved)
        except OutboxInvalid as err:
            raise self._cleanup_stop(str(err)) from None
        ids = set(readings + snapshots)
        if not ids:
            return
        # Even an unreadable or null file can represent an unfinished
        # exchange (docs/manual/redelivery.md, "What it does").
        if at_start and _pending_there(self.pending):
            raise self._cleanup_stop("a pending input file may be present alongside queued margin readings "
                                     "or extra snapshot inputs at startup", pending_seen=True)
        waiting = None if at_start else self.pending.load()
        if waiting is not None and not (isinstance(waiting, dict) and _is_text(waiting.get("id"))):
            raise self._cleanup_stop("the pending input cannot be judged: it has no usable ID, so no reading or "
                                     "extra full snapshot is struck")
        pending_id = waiting["id"] if waiting else None
        ids.discard(pending_id)
        if not ids:
            return
        if not all(_engine_safe_id(i) for i in ids) or (waiting and not _engine_safe_id(pending_id)):
            raise self._cleanup_stop("an outbox ID or the pending input ID is not valid UTF-8 text, kept unsent")

        candidates = {e["id"]: text for e, text in saved if e["id"] in ids}
        # Every candidate .run-ended names must match it before the log is
        # read or anything is struck; a match only passes the candidate on
        # to the commit check below (docs/manual/redelivery.md, "What can go
        # wrong"; docs/manual/ibkr-adapter.md, "Never late").
        # A .run-ended damaged or unreadable while the adapter runs is read
        # here first, so its stop keeps the cleanup stop's last line and the
        # check-IBKR warning (docs/manual/ibkr-adapter.md, "Never late").
        try:
            settled = self.pending.run_ended()
        except HandoverRecordInvalid as err:
            raise HandoverRecordInvalid("{}\n{}".format(err, self._cleanup_line())) from None
        except OSError as err:
            raise self._cleanup_stop("{} could not be read: {}".format(self.pending.run_ended_path, err)) from err
        self._check_settled_ids(settled, self._cleanup_stop)
        for entry, _ in saved:
            if entry["id"] in ids:
                self._check_settled_copy(entry, settled, self._cleanup_stop)

        matched = set()
        try:
            committed_inputs = read_engine_log(self._engine_log_path, verify_chain=True).inputs
        except ResolveRefused as err:
            # Kept a ResolveRefused, with the cleanup stop's last line so the
            # page keeps the check-IBKR warning (docs/manual/ibkr-adapter.md, "Never late").
            raise ResolveRefused("{}\n{}".format(err, self._cleanup_line())) from None
        for committed in committed_inputs:
            if committed.id in candidates:
                # Rounding can hide a cash difference (ADR 0019).
                try:
                    entry = engine_log.exact_loads(candidates[committed.id])
                except engine_log.Inexact:
                    entry = None
                if entry is None or not _matches_commit(entry["event_type"], entry["schema_version"],
                                                        entry["payload"], committed):
                    raise self._cleanup_stop(str(_content_conflict(committed.id)))
                matched.add(committed.id)
        try:
            self.outbox.strike_all(list(candidates))
        except OutboxLockError as err:
            err.progress = f"The cleanup strike did not run.\n{self._cleanup_line()}"
            raise
        except OSError as err:
            # A failure after the file is replaced leaves the strike made, and
            # no later turn sees the entries to warn of them, so the stop names
            # each (docs/manual/ibkr-adapter.md, "The extra full snapshot for an urgent sale").
            shown = {i: "margin reading " + _shown_id(i) for i in readings}
            shown.update((i, shown_kind(i)) for i in snapshots)
            said = [", ".join(shown[i] for i in candidates if (i in matched) is done) or "none" for done in (True, False)]
            raise self._cleanup_stop("outbox cleanup failed: {}; it may have dropped those committed: {}; "
                                     "unsent: {}".format(err, *said)) from err
        self.margin.dropped([i for i in readings if i in ids], matched)
        self.urgent.dropped([i for i in snapshots if i in ids], matched)

    def _cleanup_stop(self, reason, *, pending_seen=False):
        """The cleanup stop: its reason, then a last line opening with a fixed summary and the check-IBKR line.

        A private failed-unit page keeps at most 300 characters of the last
        journal line (internal/report.UnitFailedReason), so a long reason
        cannot push the warning off it, as for the running guard's stop
        (docs/manual/ibkr-adapter.md, "The margin ratio").
        """
        return OutboxInvalid("{}\n{}".format(reason, self._cleanup_line(pending_seen=pending_seen)))

    def _cleanup_line(self, *, pending_seen=False):
        """The cleanup stop's last line: a fixed summary, the check-IBKR line when a pending file is there, the do-not-edit list."""
        check = _CHECK_PENDING + " " if pending_seen or _pending_there(self.pending) else ""
        return "Outbox cleanup stopped: {}{}".format(check, _do_not_edit(self.pending, self.outbox, self.delivery))

    def _margin_held(self):
        """Why no margin reading may be taken or recorded now, "" when one may (margin_reading.MarginReadings.step)."""
        if not self.ready():
            return "the link is not up and reconciled"
        if self._reconciliation_due:
            return "a reconciliation is still to be sent"
        if self.delivery is not None and delivery_part_sent(self.delivery):
            return "a delivery is part sent"
        return ""

    def _urgent_held(self):
        """Why no extra full snapshot may be read now, "" when one may (urgent_snapshot.UrgentSnapshots.step)."""
        return (self._margin_held() or self.margin.held_by_queue()
                or ("an execution awaits its commission" if self.reports.awaiting_commission() else ""))

    def _session_reading(self, instrument):
        """((reading, IBKR's last prices), "") for a full broker snapshot during the session, or (None, why).

        One consistent reading, by the rules of the reading after the close
        (_post_close_reading; ADR 0019: one cutoff, and an unavailable
        balance is not zero): two account reads that agree around the marks,
        then IBKR's open orders and executions, with no report or execution
        arriving meanwhile, in at most BROKER_SNAPSHOT_ATTEMPTS attempts with
        its waits. instrument, when held, needs its mark, IBKR's LAST price
        (read_marks): the engine sizes and prices its sale from it. A read cut off before answers that carry
        no request ID ended drops the link, as there, and ends this one.

        Unlike there, giving up raises nothing and touches no episode record
        (ADR 0025's are judged by their own reads); what the callbacks'
        handlers and check_overdue raise still stops the adapter.
        """
        why = ""
        for wait in (0.0,) + SNAPSHOT_RETRY_WAITS:
            if why:
                log.info("ibkr extra full snapshot read again in %.0fs: %s", wait, why)
                self.conn.pause(wait)
            # A wait applies IBKR's callbacks and nothing else of a step, so
            # an open episode's clock is judged here (ADR 0025, amended
            # 2026-12-14, clarification 4) and overdue commissions below.
            self._incomplete.judge_clock()
            self._pump_all()
            if not self.ready():
                return None, "the link to IB Gateway went"
            if not market_open(self._now()):
                return None, "the session closed before it could be read"
            if self.reports.awaiting_commission():
                why = "an execution awaits its commission"
                continue
            before, strays = self._activity(), self.conn.open_order_strays
            reading = read_account(self.conn, for_snapshot=True)
            if self._unended(reading):
                return None, _unfinished(reading.unended)
            prices = read_marks(self.conn, {s: self.config.con_ids[s] for s in reading.positions
                                            if s in self.config.con_ids})
            confirm = read_account(self.conn, for_snapshot=True) if not reading.unread else reading
            if self._unended(confirm):
                return None, _unfinished(confirm.unended)
            broker = self._broker_lists(confirm, strays) if not confirm.unread else "unread"
            if broker is None and self._retry_same_link:
                why = self._cut_off
                continue
            if broker is None:
                return None, self._cut_off
            if not self.ready():
                return None, "the link to IB Gateway went"
            unread = sorted(reading.unread | confirm.unread)
            if unread or broker == "unread":
                why = "{} could not be read".format(", ".join(unread) or "IBKR's executions")
            elif instrument in confirm.positions and instrument not in prices:
                why = "IBKR gave no last price for {}".format(instrument)
            elif self._activity() != before or _holdings(reading) != _holdings(confirm):
                why = "an order report, execution or account change came between its reads"
            else:
                return (confirm, prices), ""
        return None, why

    def run(self, should_stop):
        """start, then step until should_stop() is true; the adapter's files are released however it ends.

        A stop for a person ends an open incomplete-read episode; a requested stop and MaintenanceExpired keep it.
        A record that cannot be removed is logged and never replaces the stop's own error (IncompleteReadWait.stopped).
        Nor does a close that fails, which is always logged, with one exception: after MaintenanceExpired it is
        raised, so that stop is never the one the Gateway healer starts again (_close_at_stop).
        """
        stopped = None
        try:
            self.start()
            while not should_stop():
                self.step()
        except StopRequested:
            pass
        except MaintenanceExpired as err:
            stopped = type(err)
            # The one stop the Gateway healer starts again (exit 3): the
            # restarted adapter resumes the episode, so an outage that goes on
            # keeps its 60 minutes (ADR 0025, amended 2026-12-14, clarification 5).
            raise
        except Exception as err:
            stopped = type(err)
            # Any other stop leaves the unit failed until a person starts it,
            # so it ends the episode (the same amendment, clarification 4).
            # Ended here because a stop can come from any callback taken, the
            # back-off's included; one that ended it where it was raised is not
            # ended twice. Only under the adapter's lock: a start refused it
            # must not end the running adapter's episode.
            if self.relay is not None and self.relay.holds():
                self._incomplete.stopped()
            raise
        finally:
            self._close_at_stop(stopped)

    def _close_at_stop(self, stopped):
        """close, for a stop raising an error of type stopped (None: a requested one), which outlives a close that fails.

        A close fails when a step is still in flight (relay.RelayCloseTimeout),
        perhaps an order's hand-over. Nothing restarts a requested stop or a
        stop for a person, and the next start stops at an order left marked
        about to be sent that IBKR does not show (docs/manual/redelivery.md),
        so those keep their exit status. MaintenanceExpired alone is started
        again with no person looking (ADR 0025, amended 2026-11-01), so there
        the failed close is raised and the adapter waits for one.
        """
        try:
            self.close()
        except Exception as err:
            log.error("ibkr relay did not close at the stop (%s): %s: %s",
                      "requested" if stopped is None else stopped.__name__, type(err).__name__,
                      mask_accounts(str(err), self.config.account_id))
            if stopped is not None and issubclass(stopped, MaintenanceExpired):
                raise

    def close(self):
        if self.relay is not None and self.relay.holds():
            self.relay.close()
        if self.conn is not None:
            try:
                if self._stop_event is not None and self._stop_event.is_set():
                    self._api.disconnect(wait=0)
                else:
                    self._api.disconnect()
            except Exception as err:  # the adapter is stopping either way
                log.info("ibkr disconnect at stop failed: %s", type(err).__name__)

    # -- the engine side ---------------------------------------------------
    def _journalled(self, chain):
        """The report records this run's or an earlier run's engine holds, the outbox holds, or that await a reply: never recorded again.

        chain is each run's (identity, EngineLog), newest first
        (relay.run_logs, relay.run_identity). The journal keeps the last
        status seeded for each order, so the records are seeded in the
        order they were made, never by their times: a lifecycle report's
        time is the adapter's clock at receipt (IBKR's orderStatus carries
        none), whole seconds only, and a clock set back would reorder them.
        That order is total: each run of the chain oldest first, its
        committed inputs in log order, then the run-ended settlements of
        that run in the order they were recorded (each input, then the
        outbox entries struck off with it, which the outbox held behind the
        run's committed inputs); then the input awaiting its reply, which is
        the outbox's head while it is exchanged; then the outbox's entries
        in order. A settlement whose run is no run of the chain was made
        before every run it reaches; one with no recorded run (its .run
        record was missing or named another input) has no place that can
        be known, so run_ended refuses it and the start stops for a person.
        The outbox's own copy of a
        record placed earlier is not seeded again. A record whose event
        time cannot be read stops the start (ReportRecordInvalid; fail
        closed, AGENTS.md), as every other record the adapter keeps is read
        strictly.

        A report the log of the run that read it marks as refused is given as
        a RefusedRecord, and so is a copy of it in that run's settlements or
        awaiting the running run's reply, which carry no mark of their own.
        One a log holds both marked and not was counted. A damaged mark stops
        the start (ReportRecordInvalid).
        """
        oldest = list(reversed(chain))
        position = {run: n for n, (run, _) in enumerate(oldest)}
        settled = self.pending.run_ended()
        placed = [None] * len(settled)
        bound = len(oldest) - 2
        for k in reversed(range(len(settled))):
            placed[k] = bound = min(position.get(settled[k]["run"], -1), bound)
        refused = {}
        for run, log_ in oldest:
            damaged = next((i.damaged for i in log_.inputs if i.damaged is not None), None)
            if damaged is not None:
                raise ReportRecordInvalid("whether the engine of run {} counted a report is not known: {}".format(
                    run, damaged))
            refused[run] = ({i.id for i in log_.inputs if i.refused is not None}
                            - {i.id for i in log_.inputs if i.refused is None})
        none = frozenset()
        sources = []

        def add_settled(at):
            for k, entry in enumerate(settled):
                if placed[k] != at:
                    continue
                marked = refused.get(entry["run"], none)
                sources.append((self.pending.run_ended_path, entry["input"].get("id"), entry["input"].get("type"),
                                entry["input"].get("schema_version"), entry["input"].get("payload") or {},
                                entry["input"].get("id") in marked))
                sources.extend((self.pending.run_ended_path, o["id"], o["event_type"], o["schema_version"],
                                o["payload"], o["id"] in marked) for o in entry["outbox"])
        add_settled(-1)
        for n, (run, log_) in enumerate(oldest):
            sources.extend(("the durable log of run {}".format(run), i.id, i.event_type, i.schema_version, i.payload,
                            i.id in refused[run]) for i in log_.inputs)
            add_settled(n)
        # The outbox's copies of what is placed earlier (the input awaiting
        # its reply, an entry a settlement names, an input this run
        # committed before its strike) are never sent, so never seeded again.
        placed_ids = {i.id for i in oldest[-1][1].inputs} if oldest else set()
        placed_ids |= {e["input"].get("id") for e in settled} | {o["id"] for e in settled for o in e["outbox"]}
        waiting = self.pending.load()
        if waiting is not None:
            sources.append((self.pending.path, waiting.get("id"), waiting.get("type"), waiting.get("schema_version"),
                            waiting.get("payload") or {},
                            bool(oldest) and waiting.get("id") in refused[oldest[-1][0]]))
            placed_ids.add(waiting.get("id"))
        sources.extend((self.outbox.path, e["id"], e["event_type"], e["schema_version"], e["payload"], False)
                       for e in self.outbox.load() if e["id"] not in placed_ids)
        records = []
        for where, input_id, event_type, schema_version, payload, marked in sources:
            if event_type not in EVENT_TIME_FIELD:
                continue
            unlisted = report_versions.unlisted(input_id, event_type, schema_version, payload)
            if unlisted:
                raise ReportRecordInvalid("{} cannot be read: {}".format(where, unlisted))
            field = EVENT_TIME_FIELD[event_type]
            if not _event_time_readable(payload, field):
                raise ReportRecordInvalid(
                    "the report {} in {} has no {} that can be read (a time with its zone): it is not as the "
                    "adapter records one, so it is never seeded as an order's status; check it against IBKR "
                    "before starting (docs/manual/redelivery.md)".format(input_id, where, field))
            records.append((RefusedRecord if marked else Record)(event_type, schema_version, payload))
        return records

    def _record(self, record):
        """The report journal's sink: record IBKR's report as the engine's next input."""
        input_id = self._new_id(record.event_type)
        self.submit(record.event_type, record.schema_version, record.payload,
                    record.payload[EVENT_TIME_FIELD[record.event_type]], input_id=input_id)
        self._reports_recorded += 1
        self._last_report = input_id

    def _raise_order_id_floor(self, floor):
        """Keep the sender's floor above every order ID saved as used or known to the report journal for this client.

        IBKR's API order IDs restart low, so an order ID an earlier run
        journalled in a lifecycle report, a held report names, or IBKR's
        replay after a connect reports is never sent again; the floor is
        never lowered
        (docs/manual/paper-trading.md, "What can go wrong").
        """
        self.conn.order_id_floor = max(self.conn.order_id_floor, floor)

    def _sent(self, record):
        log.info("ibkr sent client_order_id=%s client_id=%d order_id=%d", record.request.client_order_id,
                 record.client_id, record.broker_order_id)
        self._sent_orders.add((record.request.account_id, record.client_id, record.broker_order_id,
                               record.request.client_order_id))
        self.reports.sent(record)
        self.tracker.placed(record.broker_order_id)

    def _await_engine(self, worker):
        """While worker asks the engine, read IB Gateway's callbacks in bounded batches, checking for overdue
        commissions after each; CallbacksUnsettled if the reply's cut-off cannot be reached in time.

        Each batch takes at most the callbacks queued at its start, for at
        most PAUSE_SLICE seconds (Connection.pump_queued), so traffic that
        never lets up cannot hold the wait. The batch after the worker is
        seen finished is the reply's cut-off: whatever arrived during the
        exchange is applied before anything else. One the bound cuts short
        fails closed: the reply is not acted on, and the journal says why
        (ADR 0019: one coherent cutoff, bounded waits; docs/manual/ibkr-adapter.md).
        """
        while True:
            alive = worker.is_alive()
            taken = self.conn.pump_queued(PAUSE_SLICE)
            self.reports.check_overdue()
            if not alive:
                if not taken:
                    reason = ("the callbacks IB Gateway had queued when the engine's reply came could not all be "
                              "applied within {}s".format(PAUSE_SLICE))
                    log.warning("ibkr engine reply not acted on: %s; the engine is asked again", reason)
                    raise CallbacksUnsettled(reason)
                return
            worker.join(ENGINE_WAIT_POLL)

    def _pump_all(self):
        """Apply every callback IB Gateway has already sent, then check for overdue commissions."""
        while self.conn.pump(0) is not None:
            pass
        self.reports.check_overdue()

    def _count_execution(self, event):
        """Count an execution IBKR reports in the account, of any client's order or none (see _activity)."""
        if event.name == "exec_details" and len(event.args) == 3:
            if getattr(event.args[2], "acctNumber", None) == self.config.account_id:
                self._account_executions.add(getattr(event.args[2], "execId", None))
                self._execution_zones.add(getattr(event.args[2], "time", None))

    def _activity(self):
        """A broker snapshot's cutoff watermark: the order reports recorded, and the executions seen.

        The executions are this adapter's (IBKR's replays not counted again)
        and every one IBKR reports in the account from any client: an order
        placed in IBKR's own app or by another client changes the holdings
        and cash as much as this adapter's do.
        """
        return self._reports_recorded, self.reports.executions_seen(), len(self._account_executions)

    def _batch_reading(self, close, closes):
        """_post_close_reading, keeping the last line it logged when it gives no reading: the reason the batch's
        outcome line states (delivery.Deliverer, outcome=waiting).

        A reading cut off is put in the episode record, so the reporter
        pages once it has stayed so for 60 minutes. There is no limit on
        fresh reads. A contradictory final list keeps the link (ADR 0019,
        one cutoff). A lost link or unended untagged list needs a new link
        and reconciliation first (AGENTS.md, incomplete_read). Inside the
        nightly restart window none is counted, as a reconnect's is not
        (docs/manual/ibkr-adapter.md, "Nightly Gateway restart").
        SnapshotRefused ends the episode, as every stop for a person does,
        and so does a coherent reading IBKR finished, whether delivered or the
        adapter holds it. That is judged once the reading is over: one cut
        off after an attempt IBKR finished is still cut off. A wait in which
        no reading is taken neither counts nor ends it; its reason names the
        wait. A cut-off that cannot be recorded stops the adapter, whose
        exit pages (OSError): no finished reading is lost by it. A wait that
        cannot be recorded does not (no_reading).
        """
        said = []
        self._cut_off, self._no_reading, self._answered = "", "", False

        class Last(logging.Handler):
            def emit(self, record):
                # ADR 0019: a clock observation must not replace the reading's waiting reason.
                if getattr(record, "clock_observation", False):
                    return
                # Observation only: a log call that cannot be formatted is
                # reported as logging's own handlers report it, never raised
                # into the reading (handleError prints and goes on).
                try:
                    said.append(record.getMessage())
                except Exception:  # noqa: BLE001 - logging's own contract for emit
                    self.handleError(record)
        handler = Last(logging.INFO)
        log.addHandler(handler)
        try:
            reading = self._post_close_reading(close, closes)
        except SnapshotRefused:
            self._incomplete.stopped()
            raise
        finally:
            log.removeHandler(handler)
        try:
            if self._cut_off:
                if not self.conn.in_nightly_restart():
                    self._incomplete.cut_off("at {} was cut off: {}".format(_stamp(close), self._cut_off))
            elif self._answered:
                self._incomplete.finished()
            elif self._no_reading:
                self._incomplete.no_reading(self._no_reading)
        except OSError:
            # A stop ends the episode, so a later start never resumes one that
            # has paged (ADR 0025, amended 2026-12-14, clarification 4).
            log.error("ibkr the incomplete-read record could not be written, so the adapter stops: without it nobody "
                      "would be told that the reading after the close is not finished")
            self._incomplete.stopped()
            raise
        # A reading that waits again without a new word (the proof wait is
        # said once per close) keeps the last reason it gave, so the batch's
        # waiting line names it, never a generic one.
        self._last_wait = "" if reading is not None else (said[-1] if said else self._last_wait)
        return reading

    def _held_for_later_close(self, close, at=None):
        """Whether the batch whose last session closes at close is held, unread, for the next session's file.

        at is the time judged: the adapter's clock (None) before the read,
        and the reading's own stamp, IBKR's time, before a read-time stamp is
        used, so a read begun before the next close and stamped after it is
        held too rather than stamped after that close.

        Once the next NYSE session after it has closed too, no reading can
        stand for close (it is after the next open), and one stamped at its
        read time, later than that next close, would leave the engine no
        snapshot as of that close either, so it would withhold both sessions
        (stale-account-snapshot; ADR 0019's snapshot rule, as of the close,
        and the ordering of snapshots; docs/manual/boost.md, step 3). Such a
        batch takes no reading and sends nothing: it waits for that session's
        closes file, and the next step delivers both files as one batch, one
        reading judged against the newest close, as the morning delivery
        does. A resumed run's start or reconnect reconciliation is not this
        reading and still goes at once (ADR 0025 point 5); a fresh run's
        first reading is the held batch's, so no order can be accepted
        before it. Said once per session waited for. A batch held on the
        stamp is remembered, in memory only, so its later steps are judged on
        that stamp too and hold without reading the account again (a restart
        decides afresh). A close the calendar
        cannot place a next session after is not held (the reading's own
        checks then decide, as before).

        The hold is bounded: at the next NYSE open after the waited-for
        session has closed (SESSION_OPEN, 9:30 New York, on the next NYSE day
        from the calendar, so after a weekend or holiday, judged on the
        adapter's clock, so a reading stamped by IBKR just before that open
        is not held again), that session's file was due by the morning
        delivery, so the batch is no longer held.
        It is read as any other: a reading stamped at its read time is
        withheld by the engine (stale-account-snapshot) and the reporter
        pages urgently, "decision withheld" (docs/manual/ibkr-adapter.md, "A
        batch held for a later session's file"). Fail closed, and a person is
        told. The release is said once, at INFO, naming the session, and only
        for a batch this process held. A waited-for session the calendar
        cannot place a next open after is not held either.
        """
        day = close.astimezone(nyse_calendar.NEW_YORK).date()
        try:
            later = nyse_calendar.sessions_after(day, 1)[0]
        except nyse_calendar.OutOfRange:
            return False
        judged = self._now() if at is None else at
        if at is None and self._held_on_stamp is not None and self._held_on_stamp[0] == close:
            judged = max(judged, self._held_on_stamp[1])
        if judged < nyse_calendar.session_close(later):
            return False
        try:
            opens = datetime.combine(nyse_calendar.sessions_after(later, 1)[0], SESSION_OPEN, nyse_calendar.NEW_YORK)
        except nyse_calendar.OutOfRange:
            return False
        # The release is judged on the adapter's clock too: once it is at the
        # open, a stamp of IBKR's before it does not hold the batch again.
        if judged >= opens or self._now() >= opens:
            if self._held_for == later and self._released_for != later:
                self._released_for = later
                log.info("ibkr stream batch through session %s released from its hold: session %s closes file had "
                         "not come by the next open (%s), so the batch is read now; a reading stamped at its read "
                         "time leaves the engine to withhold it (docs/manual/ibkr-adapter.md, \"A batch held for a "
                         "later session's file\")", day.isoformat(), later.isoformat(), _stamp(opens))
            return False
        if at is not None:
            self._held_on_stamp = (close, at)
        if self._held_for != later:
            self._held_for = later
            log.info("ibkr stream batch through session %s held: read after session %s closed, it could stand for "
                     "neither close, so it waits for session %s closes file and goes with it as one batch",
                     day.isoformat(), later.isoformat(), later.isoformat())
        return True

    def _post_close_reading(self, close, closes):
        """The batch's account read (delivery.PostCloseReading) for the session closing at close (see the module).

        closes maps each instrument the batch's last session delivers a bar
        for to that bar's official close: the market.mark.recorded of each,
        with IBKR's last price beside it, the price band's comparison (read_marks; a missing
        market-data permission leaves it unset). The reading is stamped as
        of close when it can stand for it (_not_as_of_close), and is then
        valued at the close: each holding marked at its official close and
        the net liquidation its cash plus those holdings (snapshot
        close_valuation), IBKR's own beside it; else it is stamped at its
        read time with why not, IBKR's own reading, each holding marked at
        IBKR's last price (ADR 0019, amended 2026-10-18: one price basis per
        rule).

        None when it cannot be taken now (the batch is held for the next
        session's closes file, by the adapter's clock before the read or by
        the reading's own stamp after it (_held_for_later_close), the batch
        waits for the executions proof (_awaits_proof), the link went, an
        execution awaits its commission, a read was cut off before answers
        that carry no request ID ended, the last open-order list contradicted
        itself, the account changed on every attempt,
        or the read time does not follow the last snapshot the engine holds);
        SnapshotRefused when the account could not be read in full within
        BROKER_SNAPSHOT_ATTEMPTS, each read after one that left a component
        unread waiting its SNAPSHOT_RETRY_WAITS first. market_open is the
        NYSE session's state at the stamp.

        Rule: ADR 0019 (an unavailable balance is not zero; one cutoff): a
        snapshot is taken only from one complete reading whose holdings agree.
        Callers must not deliver anything when it raises SnapshotRefused.
        """
        if self._held_for_later_close(close):
            self._no_reading = "the batch is held for session {}'s closes file".format(self._held_for.isoformat())
            return None
        self._check_gateway_clock()
        if self._awaits_proof(close):
            self._no_reading = "the batch waits for the Flex reader's executions proof until {} New York".format(
                PROOF_WAIT_UNTIL.strftime("%H:%M"))
            return None
        unread = None
        summary = ""
        started = self._monotonic()
        contracts = None
        refused = {}
        for attempt in range(1, BROKER_SNAPSHOT_ATTEMPTS + 1):
            if unread is not None:
                wait = SNAPSHOT_RETRY_WAITS[attempt - 2]
                log.info("ibkr broker snapshot waits %.0fs before attempt %d of %d", wait, attempt,
                         BROKER_SNAPSHOT_ATTEMPTS)
                self.conn.pause(wait)
            self._pump_all()
            if not self.ready():
                self._cut_off = "the link to IB Gateway went"
                log.info("ibkr link went during the broker snapshot; the stream waits until it is reconciled")
                return None
            if self.reports.awaiting_commission():
                self._no_reading = "an execution awaits its commission, so its fill is not recorded yet"
                log.info("ibkr broker snapshot waits: an execution awaits its commission, so its fill is not "
                         "recorded yet")
                return None
            if self.config.resolve_contracts:
                # ADR 0026, amendment of 2026-10-29: each later reading
                # re-asks unresolved names; a resolved contract remains
                # cached only within this reading's unchanged connection.
                pending = closes if contracts is None else {s: closes[s] for s in refused}
                if pending:
                    resolved = self._contracts(pending)
                    if resolved is None:
                        self._cut_off = "the link to IB Gateway went while contracts were resolved"
                        return None
                    found, refused = resolved
                    contracts = {**(contracts or {}), **found}
            before, strays = self._activity(), self.conn.open_order_strays
            reading = read_account(self.conn, for_snapshot=True)
            if self._unended(reading):
                self._cut_off = _unfinished(reading.unended)
                return None
            symbols = set(closes) | set(reading.positions)
            con_ids = {s: self.config.con_ids[s] for s in symbols if s in self.config.con_ids}
            if contracts is not None:
                con_ids.update({s: contracts[s].con_id for s in symbols if s in contracts})
            last_prices = read_marks(self.conn, con_ids)
            # Read again after the marks: a trade IBKR reports to another
            # client only (an order placed in its own app) still changes
            # the holdings, open orders and cash, and only a second read
            # shows it.
            confirm = read_account(self.conn, for_snapshot=True) if not reading.unread else None
            if confirm is not None and self._unended(confirm):
                self._cut_off = _unfinished(confirm.unended)
                return None
            # IBKR's open orders and executions, read last and inside the
            # same cutoff: the open-order list checked is the last one IBKR
            # returned, and an execution arriving during it reads again.
            broker = self._broker_lists(confirm, strays) if confirm is not None and not confirm.unread else "unread"
            if broker is None:
                # _broker_lists says how it was cut off. A list withheld on a
                # link still up is not read again here: the file waits for a
                # fresh reading on the next turn (docs/manual/ibkr-adapter.md,
                # "How the balances are read"), and only the urgent snapshot,
                # which has no next turn, reads again after its waits.
                return None
            if not self.ready():
                self._cut_off = "the link to IB Gateway went"
                log.info("ibkr link went during the broker snapshot; the stream waits until it is reconciled")
                return None
            if confirm is not None and not reading.unread and not confirm.unread:
                self._answered = True
            if self._activity() != before:
                log.info("ibkr broker snapshot read again (attempt %d of %d): an order report or execution "
                         "arrived between its reads", attempt, BROKER_SNAPSHOT_ATTEMPTS)
                unread = None
                continue
            incomplete = reading.unread | (confirm.unread if confirm is not None else frozenset())
            if incomplete:
                unread = sorted(incomplete)
                summary = (confirm if confirm is not None and confirm.unread else reading).summary
                log.info("ibkr broker snapshot read again (attempt %d of %d): %s could not be read; the account "
                         "values %s", attempt, BROKER_SNAPSHOT_ATTEMPTS, ",".join(unread), summary)
                continue
            if _holdings(reading) != _holdings(confirm):
                log.info("ibkr broker snapshot read again (attempt %d of %d): the account's holdings, open orders "
                         "or cash changed between its reads", attempt, BROKER_SNAPSHOT_ATTEMPTS)
                unread = None
                continue
            judged = self._not_as_of_close(confirm, close, closes, broker)
            if judged is None:
                return None
            if self._proof_retryable:
                log.info("ibkr broker snapshot waits: the Flex reader's executions proof changed during the read "
                         "and does not hold now; it is read again until %s New York", PROOF_WAIT_UNTIL.strftime("%H:%M"))
                return None
            why, valuation, drift, unexplained, unverified = judged
            stamp = None if why else close
            if stamp is None and self._held_for_later_close(close, confirm.as_of):
                return None
            log.info("ibkr broker snapshot read_at=%s as_of=%s cutoff: no order report, execution or account change "
                     "between its reads; the last report recorded before it %s%s", _stamp(confirm.as_of),
                     _stamp(stamp or confirm.as_of), self._last_report or "none",
                     "; cash drift {}, unexplained cash {}".format(drift, unexplained) if stamp
                     else "; not as of the close: " + why)
            # The second read's as_of is IBKR's time after every component
            # and the marks were read.
            if stamp:
                marks = {s: closes[s] for s in confirm.positions}
                account = account_snapshot_record(confirm, stamp, net_liquidation=valuation,
                                                  version=self.config.account_snapshot_version)
                snapshot = broker_snapshot_record(confirm, market_open(stamp), marks, close=stamp,
                                                  net_liquidation=valuation, cash_drift=drift,
                                                  unexplained_cash=unexplained)
            else:
                marks = {s: last_prices[s] for s in confirm.positions if s in last_prices}
                account = account_snapshot_record(confirm, confirm.as_of, version=self.config.account_snapshot_version)
                snapshot = broker_snapshot_record(confirm, market_open(confirm.as_of), marks, why=why)
            if unverified:
                log.warning("ibkr broker snapshot read_at=%s: the engine holds no book and the reading is not the "
                            "book it was compared with, so only its reconciliation is sent, its snapshots withheld: "
                            "the engine halts on it (docs/manual/reconciliation.md)", _stamp(confirm.as_of))
            return PostCloseReading(
                account=account, broker=snapshot,
                marks=[mark_record(s, close, closes[s], MARK_SOURCE, last_prices.get(s),
                                   contract=None if contracts is None else contracts[s])
                       for s in sorted(closes) if contracts is None or s in contracts]
                      + [mark_unavailable_record(s, close, refused[s]) for s in sorted(refused)],
                reading=confirm, unverified=unverified)
        if unread is not None:
            raise SnapshotRefused(
                "the account could not be read in full for the broker snapshot in {} attempts over {:.0f} seconds "
                "({} could not be read; the last account values {}), so the day's stream is not delivered: a "
                "snapshot with values IBKR did not give would withhold the sale back to 98% for nothing. Check IB "
                "Gateway's link and the account's currency and positions, then start the adapter again "
                "(docs/manual/ibkr-adapter.md, \"What can go wrong\")".format(
                    BROKER_SNAPSHOT_ATTEMPTS, self._monotonic() - started, ", ".join(unread), summary))
        return None

    def _contracts(self, closes):
        """(contracts, refused) for instruments in closes, or None if the link went (snapshot.resolve_contracts).

        ADR 0026 point 3: the engine values every order it plans against a
        mark as of the close, and a mark states the contract it is for. A
        name IBKR does not resolve to exactly one US-dollar stock on SMART is
        left out of the marks, each named in a warning with why, so the
        engine refuses any order for it (missing-mark), never sizes it on a
        guessed contract (docs/manual/ibkr-adapter.md, "Contracts and marks
        for an IRA").
        """
        resolved = resolve_contracts(self.conn, sorted(closes), self.config.con_ids)
        if resolved is None:
            log.info("ibkr link went while contracts were resolved; the stream waits until it is reconciled")
            return None
        contracts, refused = resolved
        log.info("ibkr contracts resolved=%d of %d", len(contracts), len(closes))
        for symbol in sorted(refused):
            log.warning("ibkr contract for %s not resolved, so it has no mark and the engine refuses any order for "
                        "it (missing-mark): %s", symbol, refused[symbol])
        return contracts, refused

    def _broker_lists(self, confirm, strays):
        """IBKR's open orders and executions for a broker snapshot: orders.BrokerOrders, "unread", or None to wait.

        None, to wait, in each of these cases:

        - the link went before or during the read, or while it was pumped
          quiet after the final list (Connection.resync_open_orders raised
          NotConnected; a link never quiet within VOLUNTEER_MAX is dropped
          there, ADR 0019: a list not read in full is unread);
        - the open-order list never ended (no request ID, so the link is
          dropped first, during an upstream outage too: Connection.drop
          waits for the restoration);
        - the open-order list contradicted itself;
        - an open-order row or end came with no list outstanding since the
          attempt's first account read, the quiet pump after the final list
          included (Connection.open_order_strays changed from strays, or a
          resync is due): an end not a list's own may have ended each list
          of the attempt before its rows, so the lists agree on the same
          omission (ADR 0019: a list not read in full is unread);
        - the final list's working orders are not confirm's (the account
          read the snapshot is built from: side, instrument and quantity
          included).

        Rule: ADR 0019 (one cutoff). _retry_same_link is true only for the
        contradiction, the stray or the disagreement on a link still up: a
        read a few seconds later may agree. "unread" when only the
        executions were incomplete and the list agreed.
        """
        self._cut_off = "the link to IB Gateway went"
        self._retry_same_link = False
        if not self.ready():
            return None
        try:
            broker = collect_broker_orders(self.conn, for_snapshot=True)
            listed = broker.open_orders
        except NotConnected:
            return None
        except OpenOrdersUnsettled as err:
            return self._withheld(str(err))
        except BrokerOrdersIncomplete as err:
            if "open-orders" in err.missing and ("connection" not in err.missing or self.conn.upstream_lost):
                self._cut_off = _unfinished({OPEN_ORDERS})
                self.conn.drop("untagged-read-interrupted")
            if "connection" in err.missing or "open-orders" in err.missing:
                return None
            broker, listed = "unread", err.open_orders
        # An early end may shift every list of the attempt by one end, its
        # evidence (the rows and the last list's own end) arriving only after
        # the last list: the link is pumped quiet before the lists are judged,
        # as reconciliation does (Connection.resync_open_orders, bounded by
        # VOLUNTEER_MAX; a link never quiet is dropped, ADR 0019).
        try:
            self.conn.resync_open_orders()
        except NotConnected:
            return None
        if self.conn.open_order_strays != strays or self.conn._resync_due:
            return self._withheld("an open-order list end or row came with no list outstanding during the read, so "
                                  "an open-order list may have ended before its rows")
        if not snapshot_agrees(listed, confirm.open_orders, confirm.quantity_scale):
            return self._withheld("IBKR's last open-order list does not show the account read's working orders "
                                  "({})".format(", ".join(sorted(
                                      {order_label(order_key(r.client_id, r.broker_order_id, r.perm_id))
                                       for r in listed} | {row["broker_order_id"] for row in confirm.open_orders}))
                                      or "none"))
        self._cut_off = ""
        return broker

    def _withheld(self, why):
        """_broker_lists' None for a list that is no reading of the account on a link still up (ADR 0019)."""
        self._cut_off = why
        self._retry_same_link = self.ready()
        log.warning("ibkr broker snapshot withheld: %s", why)
        return None

    def _not_as_of_close(self, reading, close, closes, broker):
        """Whether reading stands for the account as of close: (why, valuation, drift, unexplained, unverified), or None.

        None when it cannot be stamped now. why is "" when it stands for the
        close, and then valuation is its net liquidation at the close
        (snapshot.close_valuation), drift the cash drift accepted and
        unexplained that drift added up (_since_previous_close); otherwise
        why names every condition that failed. unverified is
        _since_previous_close's.

        The owner's decision of 2026-10-18 (ADR 0019, ADR 0025 point 5, ADR
        0026 point 1, amended): after the close and before the next open,
        with no order working or pending at IBKR for the account and no
        execution since the close, the account does not change, so the
        reading is the account as of the close. Each condition, checked
        against IBKR's own lists, as the start's reconciliation reads them:

        - read after the close, on the session's own New York date: IBKR's
          executions reach back only to midnight (ADR 0025 point 5), so only
          then does its list cover every execution since the close (and the
          next open is on a later date); or on a later date with the morning
          proof (_morning_proof; the owner's decision of 2026-10-27, ADR
          0019 amended that day): before the next open, the Flex reader's
          executions proof covering the close to the reading's midnight with
          nothing in it at or after the close, and no fill journalled from
          close_window(close) on (within 5 minutes before the close or after);
        - no open order for the account, of any client (working, pending or
          cancel-pending, snapshot.OPEN_STATUS), in the account read and in
          the last open-order list IBKR returned (broker);
        - no execution in the account stamped from close_window(close) on
          (within 5 minutes before the close, a Gateway clock's tolerance,
          or after it) in IBKR's list (orders.collect_broker_orders), which
          shows other clients' executions only when this client ID is
          Gateway's Master API client ID; one stamped at the close's own
          second counts, since the engine applies a fill stamped in a book's
          second to that book; on the session's own date, no fill journalled
          from close_window(close) on either (_journal_reason);
        - every holding has an official close in the batch, so the account
          can be valued at the close, and IBKR's own net liquidation at the
          read is positive (the margin alarm's basis beside the valuation);
        - a check that needs no client ID: the holdings are the previous
          close's adjusted by the fills since, and the total cash is the
          previous close's adjusted by those fills, within CASH_DRIFT_BOUND
          of the net liquidation at the close, or IBKR's own at the read
          when the account cannot be valued at the close (a posting such as
          interest or a dividend),
          the difference recorded as the cash drift; a corporate action, a
          transfer or a trade this client cannot see fails it. The previous
          close is found back through the chain of runs, or is the owner's
          starting book (_since_previous_close, book_basis), so a fresh
          run's first batch is compared too. Its residual: a round trip
          another client makes after the close, out of this client's view,
          leaves the holdings unchanged and shows only as cash drift; the
          executions are asked for every client and Gateway's Master API
          client ID is set to the adapter's (a runbook precondition), so
          IBKR's list shows it;
        - the close after every account or broker snapshot the engine has
          committed: each is stamped later than the one before it.

        A stamp at the read time must itself follow the last the engine
        holds; when it does not (a clock behind), None: the batch waits.
        """
        reasons = []
        self._proof_retryable = False
        read_ny, close_ny = reading.as_of.astimezone(nyse_calendar.NEW_YORK), close.astimezone(nyse_calendar.NEW_YORK)
        if not reading.as_of > close:
            reasons.append("it was read at {}, not after the close at {}".format(_stamp(reading.as_of), _stamp(close)))
        elif read_ny.date() != close_ny.date():
            reasons.extend(self._morning_proof(reading, close))
        gateway = self._gateway_problem() if read_ny.date() == close_ny.date() else ""
        if gateway and (self._clock_fault or not self.conn.gateway_clock_fresh()):
            # Staleness and passive faults withhold the next reading even
            # without an execution in this account (docs/manual/reconciliation.md).
            reasons.append(gateway)
        if reading.open_orders:
            reasons.append("IBKR shows {} open order(s) for the account (working, pending or cancel-pending): "
                           "{}".format(len(reading.open_orders),
                                       ", ".join(o["broker_order_id"] for o in reading.open_orders)))
        if broker == "unread":
            reasons.append("IBKR's executions could not be read in full")
        else:
            if broker.open_orders:
                reasons.append("IBKR's last open-order list shows {} open order(s) for the account: {}".format(
                    len(broker.open_orders), ", ".join(_order_name(o) for o in broker.open_orders)))
            # At or after the close's second: the engine applies a fill
            # stamped in the book's second to that book (internal/reconcile
            # Classify), so a closing-auction fill stamped at the close is
            # one the close's snapshot must not already show.
            # An execution stamped within the clock tolerance before the close is taken as at it (close_window).
            since = [e for e in broker.executions if e.occurred_at >= close_window(close)]
            if since:
                if gateway:
                    if gateway in reasons:
                        reasons.remove(gateway)
                    # The cause first: on a link whose clock is not believed, each execution is stamped no earlier
                    # than the adapter received it (orders.execution_report), so all of the day's are after the close.
                    reasons.insert(0, "{}; so IBKR's execution times on this link are not believed, and each is "
                                      "taken at the time the adapter received it if that is later".format(gateway))
                reasons.append("IBKR reports {} execution(s) in the account since the close, or within {} before "
                               "it (a Gateway clock up to that slow passes its check): {}".format(
                                   len(since), _span(GATEWAY_CLOCK_TOLERANCE),
                                   ", ".join("{} ({})".format(e.exec_id, _side_of_close(e.occurred_at, close))
                                             for e in since)))
        if read_ny.date() == close_ny.date() and reading.as_of > close:
            # The journal's stamps are the ones the engine applies on top of the close's book: one journalled after
            # the close on an earlier link (a fast Gateway's, before its check) withholds a same-date reading too,
            # though IBKR's own list now shows the execution before the close.
            journal = self._journal_reason(close)
            if journal:
                reasons.append(journal)
        valuation = None
        try:
            valuation = close_valuation(reading, closes)
        except ValueError as err:
            reasons.append(str(err))
        if NET not in reading.unread and not reading.balances[NET_LIQUIDATION].amount > 0:
            # The margin alarm's basis at the read: a snapshot as of the
            # close states IBKR's own beside its valuation, positive (ADR
            # 0019: an unavailable balance is not zero); one that is not is
            # IBKR's own reading, at the read time, for the alarm to read.
            reasons.append("IBKR's own net liquidation at the read is {}, not positive".format(
                reading.balances[NET_LIQUIDATION].amount))
        drift, unexplained, unverified = self._since_previous_close(reading, valuation, reasons)
        last = self._last_stamp(read_engine_log(self._engine_log_path))
        if last is not None and not close > last:
            reasons.append("the engine already holds an account or broker snapshot as of {}, not before this "
                           "close".format(_stamp(last)))
        if reasons and last is not None and not reading.as_of > last:
            log.info("ibkr broker snapshot waits: its read time %s does not follow the last snapshot the engine "
                     "holds, as of %s", _stamp(reading.as_of), _stamp(last))
            return None
        return "; ".join(reasons), valuation, drift, unexplained, unverified

    def _morning_proof(self, reading, close):
        """Why a reading on a later New York date than close cannot stand for it: [] when every proof holds.

        The owner's decision of 2026-10-27 (ADR 0019, amended 2026-10-27):
        IBKR's executions reach back only to midnight (ADR 0025 point 5), so
        a reading the next morning sees in IBKR's own list only those since
        the midnight its New York day starts at. The span from the close to
        that midnight is proven by the Flex reader's executions proof
        (_flex_proof), and the rest by the journal and the reading itself:

        - the reading is before the next session's open (by the NYSE
          calendar), so the account has not traded since;
        - the executions proof lists every execution from the session's day
          up to that midnight, and none at or after the close;
        - IBKR's own list shows none from close_window(close) on (checked
          with the other conditions, _not_as_of_close);
        - the journal (the engine's durable log and the outbox) holds no fill
          stamped from close_window(close) on: within 5 minutes before the
          close or after it.
        """
        reasons = []
        read_ny = reading.as_of.astimezone(nyse_calendar.NEW_YORK)
        day = close.astimezone(nyse_calendar.NEW_YORK).date()
        later = ("it was read at {}, on a later New York date than the close at {}: IBKR's executions reach back only "
                 "to midnight, so those between the close and midnight are proven only by the Flex reader's "
                 "executions proof, and ".format(_stamp(reading.as_of), _stamp(close)))
        try:
            opens = datetime.combine(nyse_calendar.sessions_after(day, 1)[0], SESSION_OPEN, nyse_calendar.NEW_YORK)
        except nyse_calendar.OutOfRange:
            opens = None
        if opens is None or not reading.as_of < opens:
            reasons.append("it was read at {}, not before the next session's open{}: the account may have traded "
                           "since the close".format(_stamp(reading.as_of),
                                                    " at " + _stamp(opens) if opens is not None else ""))
        midnight = datetime.combine(read_ny.date(), clock_time(0), nyse_calendar.NEW_YORK)
        proof, decisive = self._flex_proof(close, midnight)
        reasons.extend(later + why for why in proof)
        # A proof a later firing of the Flex reader can clear is waited for until PROOF_WAIT_UNTIL, as before the
        # read (_awaits_proof): one replaced while the account was read is read again, not withheld on.
        now = self._now().astimezone(nyse_calendar.NEW_YORK)
        self._proof_retryable = (bool(proof) and not decisive and self._cash_ledger is not None and now > close
                                 and now.date() != day and now.time() < PROOF_WAIT_UNTIL)
        gateway = self._gateway_problem()
        if gateway:
            reasons.append(gateway)
        # Each execution time is checked as the connection time is, quoted as IBKR gave it.
        for text in sorted(self._execution_zones, key=repr):
            problem = gateway_zone_problem(text, "IBKR's execution time")
            if problem:
                reasons.append(problem)
        journal = self._journal_reason(close)
        if journal:
            reasons.append(journal)
        return reasons

    def _journal_reason(self, close):
        """Why the journal shows the account may have traded at the close or after it ("" when it does not): the
        fills _journal_fills finds, each saying which side of the close it is, and why the chain of runs' logs cannot
        be read, each when there is one."""
        fills, refused = self._journal_fills(close)
        reasons = [refused] if refused else []
        if fills:
            reasons.append("the journal records {} fill(s) after the close, within {} before it (a Gateway clock up to "
                           "that slow passes its check), or with a time that cannot be compared with it: {}; the "
                           "journal keeps them, so this session's reading stays withheld".format(
                               len(fills), _span(GATEWAY_CLOCK_TOLERANCE), ", ".join(fills)))
        return "; ".join(reasons)

    def _flex_proof(self, close, midnight):
        """(reasons, decisive): why the Flex reader's executions proof does not show that nothing executed in the
        account from close up to midnight ([] when it does), and whether it lists such an execution (a reason no later
        reading of the proof can clear). See flex.py, step 5."""
        day = close.astimezone(nyse_calendar.NEW_YORK).date()
        if self._cash_ledger is None:
            return ["no Flex ledger is configured (--cash-ledger), so no executions proof is read"], False
        path = flex.executions_path(self._cash_ledger)
        try:
            proof = flex.read_executions(path, self.config.account_id)
        except flex.StatementRefused as refused:
            return [str(refused)], False
        if proof is None:
            return ["no executions proof is written ({}): the Flex reader (ti-flex@<instance>) has not read a "
                    "statement with the account's executions (docs/manual/reconciliation.md, \"The executions "
                    "proof\")".format(path)], False
        if proof.state != flex.PROOF_READ:
            return ["the executions proof is {}: {}".format(proof.state, proof.reason)], False
        after = [i for i, at in proof.executions if at >= close]
        if after:
            return ["IBKR's Flex statement lists {} execution(s) in the account at or after the close: {}".format(
                len(after), ", ".join(after))], True
        reasons = []
        if proof.from_day > day:
            reasons.append("the executions proof starts on {}, after the session's day {}".format(
                proof.from_day.isoformat(), day.isoformat()))
        if proof.covered_until < midnight:
            reasons.append("the executions proof lists every execution only up to {}, not up to {}, the midnight "
                           "IBKR's own list starts at (a statement lists them up to the start of its last day, "
                           "{})".format(_stamp(proof.covered_until), _stamp(midnight), proof.to_day.isoformat()))
        return reasons, False

    def _journal_fills(self, close):
        """(fills, refused): the fills journalled stamped from close_window(close) on (at or after the close, or
        within GATEWAY_CLOCK_TOLERANCE before it), each named with its stamp and which of the two it is, in the
        outbox, this run's durable log, and the log of every earlier run its Run approvals chain back to
        (relay.run_chain), so a fresh run hides no fill of a run before it; and why the chain cannot be read ("" when
        it can; fail closed, AGENTS.md).

        When a run's business was recorded proves nothing of the stamps of the runs behind it: a fill read on a link
        whose Gateway clock was not believed is stamped with the later of the Gateway's reading and its receipt
        (orders.execution_report), and a fast Gateway's reading can be hours after the fill was recorded. The walk
        stops instead after the first run, newest first, that either
        - holds a broker snapshot the engine committed stamped as of a close, whose reading this adapter recorded
          under this same check (Deliverer.journal_checked_snapshots): it stood only because the check, reading every
          run behind it, found no fill stamped from that close's window on, so every fill behind it is stamped before
          that earlier close's window and so before this one's; a snapshot an earlier adapter recorded bounds
          nothing; or
        - was approved, no later than close, with a starting book the owner stated (ADR 0027): the account at the
          approval, which every fill of the runs behind it is in, each made before it and so before the close. A
          fresh run so approved is the way past a log that cannot be restored.
        (ADR 0019, amended 2026-10-28.) A chain that cannot be read up to that run is a reason, given with the fills
        found before it (fail closed, AGENTS.md).
        """
        payloads = [e["payload"] for e in self.outbox.load() if e["event_type"] == FILL_TYPE]
        checked = self.delivery.journal_checked_snapshots() if self.delivery is not None else frozenset()
        refused = ""
        try:
            for _, groups, approval in run_chain(self._engine_log_path):
                inputs = [envelope for group in groups for _, kind, envelope in group if kind == LOG_INPUT]
                payloads += [e["payload"] for e in inputs if e["type"] == FILL_TYPE]
                if any(_stood_for_a_close(e, close, checked) for e in inputs) or _book_stated_by(approval, close):
                    break
        except ResolveRefused as err:
            refused = "the chain of runs' logs cannot be read, so their fills cannot be checked ({})".format(err)
        found, seen = [], set()
        for payload in payloads:
            ident = str(payload.get("fill_id", "a fill with no ID")) if isinstance(payload, dict) else "a fill"
            try:
                at = datetime.fromisoformat(payload["filled_at"].replace("Z", "+00:00"))
            except (KeyError, AttributeError, TypeError, ValueError):
                found.append("{} (its time cannot be read)".format(ident))
                continue
            if at.tzinfo is None:
                # Fail closed (AGENTS.md): a time with no zone cannot be placed against the close.
                found.append("{} (its time has no zone)".format(ident))
            elif at >= close_window(close) and ident not in seen:
                seen.add(ident)
                found.append("{} (stamped {}, {})".format(ident, _stamp(at), _side_of_close(at, close)))
        return found, refused

    def _awaits_proof(self, close):
        """Whether a batch for the session closing at close waits, unread, for the Flex reader's executions proof.

        The owner's decision of 2026-10-27 (ADR 0019, amended 2026-10-27):
        the reader runs each weekday morning before the data job, and again
        an hour later; until PROOF_WAIT_UNTIL New York on a later date than
        the close, a proof not yet written, set aside or not yet covering up
        to that day's midnight is waited for rather than the session
        withheld. One that lists an execution after the close, or none with
        no Flex ledger configured, is decided at once.
        """
        if self._cash_ledger is None:
            return False
        now = self._now().astimezone(nyse_calendar.NEW_YORK)
        if not now > close or now.date() == close.astimezone(nyse_calendar.NEW_YORK).date():
            return False
        if now.time() >= PROOF_WAIT_UNTIL:
            return False
        reasons, decisive = self._flex_proof(close, datetime.combine(now.date(), clock_time(0),
                                                                     nyse_calendar.NEW_YORK))
        if not reasons or decisive:
            return False
        if self._proof_waited != close:
            self._proof_waited = close
            log.info("ibkr broker snapshot waits for the Flex reader's executions proof until %s New York: %s",
                     PROOF_WAIT_UNTIL.strftime("%H:%M"), "; ".join(reasons))
        return True

    def _check_pending_fill(self):
        """Check the pending copy after the outbox, before resume or journal seeding, even without streams.

        A queued copy cannot vouch for the one the relay will replay
        (docs/manual/ibkr-adapter.md, "The book basis").
        """
        waiting = self.pending.load()
        if not isinstance(waiting, dict) or waiting.get("type") != FILL_TYPE or not _is_text(waiting.get("id")):
            return
        # Only a fill gets the outbox's strict read. The ordinary load loses
        # repeated fields that replay would erase from the pending file
        # (docs/manual/ibkr-adapter.md, "A fill awaiting a reply").
        with open(self.pending.path, encoding="utf-8") as f:
            text = f.read()
        try:
            json.loads(text, object_pairs_hook=_stated_once, parse_float=_stated_float)
        except _StatedTwice as err:
            raise OutboxInvalid("{} (input {}); check it against IBKR before starting (docs/manual/redelivery.md)".format(
                _stated_twice(self.pending.path, err), _shown_id(waiting["id"]))) from None
        self._check_saved_fill(self.pending.path, waiting["id"], waiting.get("schema_version"),
                               waiting.get("payload"), shown=_shown_pending_field)

    def _check_saved_fill(self, path, input_id, version, payload, *, shown=None):
        """Check a queued or pending fill's version, then its shape, then its account, then its execution base.

        The version is read first (ADR 0015). Its shape is refused when it is
        not a fill as relay.is_fill reads one, when its time is at or before
        Go's zero time, or when its price is IBKR's unset marker (ADR 0019;
        docs/manual/ibkr-adapter.md, "A fill awaiting a reply"). Then another
        account's fill is refused, then one whose execution ID has no base or
        final segment. Every refusal, the queued path's as well as the
        pending one's, shows the input ID, the order and the version masked
        and bounded (_shown_pending_field, ADR 0028).
        """
        unread = report_versions.problem(input_id, FILL_TYPE, version, payload, shown=shown)
        if unread:
            raise ReportRecordInvalid("{} cannot be read: {}".format(path, unread))
        ident = _shown_id(input_id) if shown is None else shown("id", input_id)
        # The engine refuses Go's zero time (internal/event), so it is refused
        # here before resume; so is ibapi's unset price, read by the rule the
        # adapter reads a reported fill price by (orders._fill_price), an
        # integer one as Go reads it (_saved_price_unset).
        if (not is_fill(payload) or _at_zero_instant(payload["filled_at"])
                or _saved_price_unset(payload["price"])):
            raise ResolveRefused(
                "the fill {} in {} is not a fill as the adapter records one, so its shares and cash are never "
                "counted towards a book; check it against IBKR before starting (docs/manual/redelivery.md)"
                .format(ident, path))
        # Another account's fill never explains this account's holdings and
        # cash. Neither account is named: the message reaches logs and pages.
        if payload["account_id"] != self.config.account_id:
            raise ResolveRefused(
                "the fill {} in {} names another account than the one this adapter is configured for, so its "
                "shares and cash are never counted towards this account's book; check it against IBKR before "
                "starting (docs/manual/redelivery.md)".format(ident, path))
        # The journal needs the execution base to recognise corrections.
        # Its exception quotes the raw execution ID, which must not reach a page (ADR 0028).
        try:
            _exec_base(payload["fill_id"])
        except UnreportableOrder:
            raise ResolveRefused(
                "the fill {} in {} has an execution ID without a base or final segment, so a correction cannot "
                "be identified; check it against IBKR before starting (docs/manual/redelivery.md)"
                .format(ident, path)) from None

    def _book_bases(self, inputs=None):
        """(daily, cumulative, pending): previous_close's bases walked afresh, and the outbox's uncommitted fills.

        pending leaves out a queued fill whose execution a basis's booked list
        holds: the book basis lets it pass only as the very input a log of the
        chain commits under its ID, so it is counted once, as that logged copy
        (book_basis._refuse_duplicates).

        inputs, the engine log's committed inputs, are read here when not
        given. Each fill in the outbox is checked before any is used, a copy
        of a committed input as well, so the start and every reading take
        the outbox's fills by this one path; and each fill the inputs commit,
        every one a commission posting may be matched to (_transfers), is
        checked the same way, in the same order, before any is used: a
        commission posting is matched against every journalled fill (ADR
        0019, amendment of 2026-12-04, "Commissions"), and a fill counts
        towards this account's book only when it names this account
        (docs/manual/ibkr-adapter.md, "The book basis"). A committed or queued
        fill naming the execution of another committed or queued fill under a
        different input ID stops them too (ResolveRefused): it would be
        counted twice.
        """
        if inputs is None:
            inputs = read_engine_log(self._engine_log_path).inputs
        for item in inputs:
            if item.event_type != FILL_TYPE:
                continue
            # The version first, with its own guidance, then the fill itself,
            # then its account, as a queued fill is checked below (ADR 0015;
            # AGENTS.md: fail closed).
            unread = report_versions.problem(item.id, FILL_TYPE, item.schema_version, item.payload)
            if unread:
                raise ReportRecordInvalid("{} cannot be read: {}".format(self._engine_log_path, unread))
            if not is_fill(item.payload):
                raise ResolveRefused(
                    "the fill {} in {} is not a fill as the adapter records one, so its shares, cash and commission "
                    "are never counted towards a book; check it against IBKR before starting "
                    "(docs/manual/redelivery.md)".format(item.id, self._engine_log_path))
            # Another account's fill never explains this account's holdings,
            # cash or commission postings, wherever the walk stops
            # (book_basis._fill_of). The account is not named: the message
            # reaches logs and pages.
            if item.payload["account_id"] != self.config.account_id:
                raise ResolveRefused(
                    "the fill {} in {} names another account than the one this adapter is configured for, so its "
                    "shares, cash and commission are never counted towards this account's book; check it against "
                    "IBKR before starting (docs/manual/redelivery.md)".format(item.id, self._engine_log_path))
        committed = {i.id: i for i in inputs}
        fills = [e for e in self.outbox.load() if e["event_type"] == FILL_TYPE]
        # Every queued fill is checked before the committed IDs are set
        # aside: a copy under a committed ID is never left unchecked
        # (ADR 0015; AGENTS.md: fail closed).
        for entry in fills:
            self._check_saved_fill(self.outbox.path, entry["id"], entry["schema_version"], entry["payload"],
                                  shown=_shown_pending_field)
            # A queued copy is set aside below only as the very input the
            # engine committed under its ID, as the drain strikes one off
            # (AGENTS.md: fail closed).
            held = committed.get(entry["id"])
            if held is not None and (held.event_type, held.schema_version, held.payload) != (
                    entry["event_type"], entry["schema_version"], entry["payload"]):
                raise ResolveRefused(
                    "the fill {} in {} carries other content than the input {} commits under that ID, so which "
                    "of them counts towards this account's book is unknown; check it against IBKR before starting "
                    "(docs/manual/paper-trading.md)".format(
                        _shown_name(entry["id"]), self.outbox.path, self._engine_log_path))
        pending = [e["payload"] for e in fills if e["id"] not in committed]
        # A queued copy under a committed input ID is set aside above; one
        # execution (its fill_id, IBKR's execution ID) under two different
        # input IDs, both committed in this run's log, one committed and one
        # queued, or both queued, would have its shares, cash and commission
        # counted twice, and so would a correction of it, which keeps its
        # base (reports._exec_base) and is never another fill, so the
        # reading and the start stop for a person
        # rather than guess which copy is the engine's
        # (docs/manual/ibkr-adapter.md, "The book basis"; AGENTS.md: fail
        # closed). IDs are shown by relay's display form, masked and bounded:
        # the message reaches logs and pages.
        copies = [(i.id, i.payload["fill_id"], self._engine_log_path) for i in inputs if i.event_type == FILL_TYPE]
        copies += [(e["id"], e["payload"]["fill_id"], self.outbox.path) for e in fills if e["id"] not in committed]
        holders = {}
        for ident, execution, where in copies:
            # An execution with no base, which the reporter never records
            # (reports._exec_base), is compared whole.
            base = execution_base(execution)
            held = holders.setdefault(base, (ident, where, execution))
            if held[0] != ident:
                raise ResolveRefused(
                    "the fill {} in {} and the fill {} in {} name the same execution {}, so its shares, cash and "
                    "commission would be counted twice towards this account's book; check it against IBKR before "
                    "starting (docs/manual/ibkr-adapter.md, \"The book basis\")".format(
                        _shown_name(held[0]), held[1], _shown_name(ident), where, _shown_name(held[2])))
        # The kept file is only refreshed, never evidence: every required log
        # is read again each time (book_basis.previous_close, fresh).
        daily, cumulative = previous_close(self._engine_log_path, self._pending_path + BASIS_SUFFIX,
                                           {fill["client_order_id"] for fill in pending}, fresh=True,
                                           account_id=self.config.account_id,
                                           pending=[e for e in fills if e["id"] not in committed])
        # A queued fill whose execution the booked list holds passed the
        # book basis's check only as the very input a log commits, so it is
        # counted once, as that logged copy (book_basis._refuse_duplicates).
        booked = {execution_base(fill["fill_id"]) for basis in (daily, cumulative) if basis is not None
                  for fill in basis.booked}
        pending = [fill for fill in pending if execution_base(fill["fill_id"]) not in booked]
        return daily, cumulative, pending

    def _check_book_basis(self):
        """Stop the start (ResolveRefused) when a selected basis cannot be compared with (Basis.refused)."""
        for basis in self._book_bases()[:2]:
            if basis is not None and basis.refused:
                raise ResolveRefused(basis.refused)

    def _since_previous_close(self, reading, valuation, reasons):
        """(drift, unexplained, unverified) of reading against the previous close, adding to reasons what fails.

        The previous close is book_basis.previous_close's daily basis: the
        latest account snapshot in this run or the runs its Run approvals
        chain back to, its total cash the reconciliation read with it, or
        the latest starting book an approval states (ADR 0019 and ADR 0027,
        amended 2026-10-18), with every fill committed since and those still
        in the outbox, stamped at or after its as-of time and before the
        read (book_basis.fills_since). The holdings must be its own adjusted by those fills,
        share for share, and the total cash its own adjusted by them within
        CASH_DRIFT_BOUND of the net liquidation at the close (IBKR's own at
        the read when valuation is None); drift is the
        cash difference, and unexplained the cash IBKR shows beyond the
        unexplained-cash basis and every fill since it, the drift added up.
        unverified is set when the engine holds no book (the basis is not
        this run's own account snapshot) and the reading failed the
        comparison or had nothing to be compared with: its reconciliation
        then goes alone, its snapshots withheld (delivery._entries), never
        adopted. A cash check that cannot be bounded fails the comparison,
        and so does a basis that cannot be compared with (Basis.refused).
        A fill committed in this run's log or queued in the outbox at a
        version this build does not read, not a fill as the adapter records
        one, or one of another account than the one configured, or a fill
        naming another input's execution, stops the reading as it stops
        the start (_book_bases: ReportRecordInvalid, ResolveRefused); so does
        a queued fill at or before Go's zero time, at IBKR's unset price, or
        whose execution ID has no base or final segment (_check_saved_fill).

        A run whose snapshots state cash, when none has been verified since a
        snapshot that stated none (Basis.cashless), would make IBKR's cash the engine's anchor
        with nothing having verified it, so here the bound does not serve:
        the reading fails unless the unexplained cash, counted from the
        latest starting book or explained reconciliation of the chain, is
        zero to the cent, and fails when the chain holds neither (ADR 0019,
        "Explained means", condition 1: the anchor is a verified
        reconciliation or an approved opening baseline).
        """
        inputs = read_engine_log(self._engine_log_path).inputs
        # This run's committed fills and the outbox's are checked as the
        # start checks them (_book_bases; ADR 0015; AGENTS.md: fail closed). Each order's
        # commission is rounded once, on its fills' exact sum, so the fills
        # are booked on their orders' fills before them, the journal's then
        # the outbox's (ADR 0019, amended 2026-12-02; book_basis.cash_change).
        daily, cumulative, pending = self._book_bases(inputs)
        # A commission posting is a fill's own when it names any fill the
        # engine holds: every fill this run has journalled, and those still in
        # the outbox, which reach it first; not only those since a basis
        # (_transfers; the engine's reconcile.fillCommissions). A queued fill
        # left out of pending as an earlier run's logged copy, stamped before
        # both bases, names none here: its commission is counted as a cost, a
        # false difference in the drift and the unexplained cash, as for a
        # fill that was never queued. So does one this run's log committed
        # after its inputs were read and that no basis counts among its fills,
        # until the next reading reads it from that log (ADR 0019, amendment of 2026-12-04,
        # "Commissions"; AGENTS.md: fail closed).
        executions = [i.payload for i in inputs if i.event_type == FILL_TYPE] + pending
        if daily is None:
            reasons.append("no account snapshot of a previous close is committed in this run or the runs its Run "
                           "approvals chain back to, and no approval states the starting book, so the reading has "
                           "nothing to be compared with and is never adopted as the book: approve the account's "
                           "first run with the holdings and cash checked in IBKR (operator approve -first-run; "
                           "docs/runbooks/first-paper-order.md)")
            return Decimal(0), Decimal(0), True
        if daily.refused:
            reasons.append(daily.refused)
            return Decimal(0), Decimal(0), not daily.own
        # Only the fills stamped at or after the basis's as-of time and before
        # the read move it (book_basis.fills_since, internal/reconcile's
        # window): one already in the book is never counted again.
        fills = fills_since(daily.fills + pending, daily.as_of, reading.as_of)
        failed = False
        expected = holdings_after(daily.positions, fills)
        if expected != reading.positions:
            differ = sorted(set(expected) | set(reading.positions))
            reasons.append("IBKR holds {}, but {} and the {} fill(s) committed since give {}: a change no execution "
                           "this adapter saw explains (another client's trade, a transfer or a corporate "
                           "action)".format(_holding_text(reading.positions, differ), daily.source, len(fills),
                                            _holding_text(expected, differ)))
            failed = True
        cash = reading.balances[TOTAL_CASH].amount
        # A deposit or withdrawal, or a cost, the Flex reader journalled is
        # subtracted before the bound is applied, the bound itself unchanged
        # (ADR 0019, amended 2026-10-21 and 2026-12-04); a ledger that cannot
        # be read fails the check.
        # Both windows' fills too, an earlier run's of the restart chain among
        # them, in one set for both comparisons: a fill between the two
        # cutoffs has its commission in one basis's cash and in the other
        # window's fills, so IBKR's later posting of it is a cost in neither
        # (ADR 0019, amended 2026-12-04, "Commissions", and its note of
        # 2026-12-26; docs/manual/reconciliation.md). Each window's fills
        # alone move its own cash (cash_change). An earlier run's fill dated
        # before both cutoffs is in neither window's fills and not matched
        # here, so a late posting of its commission still counts as a cost,
        # a false difference (fail closed; the same note). After a fresh run
        # the engine matches only its own run's fills, so for an earlier
        # run's fill its figures can differ from these by that commission
        # (the same note).
        executions += list(daily.fills) + list(cumulative.fills)
        transfers, refused = self._transfers(daily.as_of, reading.as_of, executions)
        if refused:
            reasons.append(refused)
            failed = True
        drift = _cents(cash - (daily.cash + cash_change(fills, list(daily.booked) + pending) + transfers))
        # The cash bound is part of the comparison (ADR 0019 condition 2): an
        # account that cannot be valued at the close is bounded by IBKR's
        # own net liquidation at the read, and with neither the check fails
        # rather than pass unchecked (AGENTS.md: fail closed).
        bound, basis = valuation, "net liquidation"
        if bound is None and NET not in reading.unread and reading.balances[NET_LIQUIDATION].amount > 0:
            bound, basis = reading.balances[NET_LIQUIDATION].amount, "IBKR's own net liquidation at the read"
        if bound is None:
            reasons.append("the account has no net liquidation the cash since {} can be bounded by, so the cash "
                           "cannot be checked".format(daily.source))
            failed = True
        elif abs(drift) > CASH_DRIFT_BOUND * abs(bound):
            reasons.append("IBKR's total cash differs from that of {} and the {} fill(s) committed since by {}, "
                           "beyond the {}% of {} ({}) allowed for postings such as interest or a "
                           "dividend".format(daily.source, len(fills), drift, (CASH_DRIFT_BOUND * 100).normalize(),
                                             basis, _cents(CASH_DRIFT_BOUND * abs(bound))))
            failed = True
        if cumulative.refused:
            reasons.append(cumulative.refused)
            return drift, Decimal(0), not daily.own
        since = fills_since(cumulative.fills + pending, cumulative.as_of, reading.as_of)
        # The ledgers are read again for this window, and a refusal here fails
        # the check as one on the daily read does (docs/manual/reconciliation.md;
        # AGENTS.md: fail closed); the same refusal is stated once.
        transferred, refused = self._transfers(cumulative.as_of, reading.as_of, executions)
        if refused:
            if refused not in reasons:
                reasons.append(refused)
            failed = True
        booked = list(cumulative.booked) + pending
        unexplained = _cents(cash - (cumulative.cash + cash_change(since, booked) + transferred))
        if (self.config.account_snapshot_version != ACCOUNT_SNAPSHOT_VERSION and daily.cashless
                and (unexplained != 0 or cumulative.cashless)):
            reasons.append("an account snapshot newer than the last cash verified states no cash, so the engine never "
                           "compared the cash of {}, and IBKR's total cash {}: it is never "
                           "adopted as the first cash of the book. Check the cash in IBKR first. If "
                           "account_snapshot_version was changed during this run, put it back; otherwise approve a "
                           "fresh run with the holdings and cash checked (operator approve -positions ... -cash ... "
                           "-currency USD; docs/manual/reconciliation.md)".format(
                               daily.source, "has no starting book or explained reconciliation behind it"
                               if cumulative.cashless else "differs by {} from {} and every fill, transfer and cost "
                               "recorded since".format(unexplained, cumulative.source)))
            failed = True
        return drift, unexplained, failed and not daily.own

    def _transfers(self, since, until, executions=()):
        """(total, refusal): the deposits less the withdrawals in the Flex ledger, and the costs in the costs ledger
        beside it, dated from the moment a basis as of since holds transfers until and before until, and why either
        ledger cannot be read, if it cannot.

        A cost counts at its latest record (flex.read_costs: IBKR's last restatement; a reversal is 0), its amount as
        IBKR states it, money in positive, so interest received adds and interest paid, a fee or a commission
        adjustment takes away; a commission whose transaction ID is the execution ID of one of executions, the fill
        payloads given (every fill of this run, not only those dated in the window, and both bases' fills, an
        earlier run's of the restart chain among them), or a correction of it, is that fill's own commission,
        already in the cash the fills give, and is not counted again (ADR 0019, amended 2026-12-04, and its note
        of 2026-12-26; the engine's reconcile.fillCommissions, which after a fresh run holds only its own run's
        fills). Each amount is rounded to the cent, half away
        from zero, before it is added, as the engine counts each (reconcile.Cents; book_basis.cents).

        A basis stamped at its session's close was read after the close, so it holds the rest of that New York day,
        as the reader takes it to (flex._held_until; ADR 0019, "the reading after the close counts as the close");
        any other holds what came before it, except a cost IBKR dates by day alone on that basis's own day, which
        IBKR posts that evening and so counts after it (flex.cost_counted_from). Each line is checked as the reader writes it (flex.read_ledger); one
        that is not refuses the whole ledger, and the cash check then fails rather than pass unchecked. With no
        ledger configured, or none written yet, there is nothing to subtract."""
        if self._cash_ledger is None:
            return Decimal(0), None
        try:
            ledger = flex.read_ledger(self._cash_ledger)
            costs = flex.read_costs(flex.costs_path(self._cash_ledger))
            start = flex._held_until(since)
        except flex.StatementRefused as refused:
            return Decimal(0), "the Flex ledger cannot be read, so the cash since the previous close cannot be " \
                               "checked: {}".format(refused)
        executions = {str(f.get("fill_id")) for f in executions}
        bases = {e.rpartition(".")[0] for e in executions if e.rpartition(".")[0]}
        total = Decimal(0)
        for record in list(ledger.values()) + list(costs.values()):
            payload = record["payload"]
            transaction = str(payload["transaction_id"])
            if payload.get("kind") == "commission" and (
                    transaction in executions or (transaction.rpartition(".")[0] or None) in bases):
                continue
            at = flex._parse_stamp(payload["as_of"])
            # A cost IBKR dates by day alone counts after a basis stamped at its reading time on its day
            # (flex.cost_counted_from); a transfer is placed by the reader itself (ADR 0019, amended 2026-12-04).
            if (flex.cost_counted_from(start, at) if "kind" in payload else start) <= at < until:
                total += _cents(Decimal(str(payload["amount"])))
        return total, None

    def _last_stamp(self, engine_log):
        """The latest as-of time of an account or broker snapshot engine_log holds committed, or None."""
        stamps = [datetime.fromisoformat(i.payload["as_of"].replace("Z", "+00:00"))
                  for i in engine_log.inputs
                  if i.event_type in (ACCOUNT_SNAPSHOT_TYPE, BROKER_SNAPSHOT_TYPE)]
        return max(stamps, default=None)

    def _unended(self, reading):
        """Whether reading was cut off before answers that carry no request ID ended; if so the link is dropped (see the module)."""
        if not reading.unended:
            return False
        log.info("ibkr account read: IBKR had not ended its %s when the read gave up, and a late end would "
                 "complete a later read on this link, so the link is made again and reconciled first",
                 ",".join(sorted(reading.unended)))
        self.conn.drop("untagged-read-interrupted")
        return True

    def _envelope(self, entry, engine_log):
        """The input envelope for an outbox entry: the run's identity and next sequence from the engine's log.

        A stream entry is its envelope as the data job wrote it, with the
        engine's next sequence in place of the file's own and its send time
        as its recorded time, as every input's (see the module).
        """
        if "envelope" in entry:
            envelope = dict(entry["envelope"])
            envelope["sequence"] = engine_log.next_sequence
            envelope["recorded_at"] = _stamp(self._now())
            return envelope
        encoded = json.dumps(entry["payload"], separators=(",", ":"), allow_nan=False).encode("utf-8")
        return {"id": entry["id"], "type": entry["event_type"], "envelope_version": ENVELOPE_VERSION,
                "schema_version": entry["schema_version"], "event_time": entry["event_time"],
                "recorded_at": _stamp(self._now()), "sequence": engine_log.next_sequence, "source": SOURCE,
                "strategy_version": engine_log.strategy_version,
                "configuration_hash": engine_log.configuration_hash,
                "payload_hash": hashlib.sha256(encoded).hexdigest(), "payload": entry["payload"]}

    @staticmethod
    def _is_settled_copy(entry, settled):
        """Whether the selected outbox entry matches the settled input (docs/manual/redelivery.md).

        A fresh warm-up can repeat a market-data ID across runs, configurations
        and rules versions. Only the five run and send fields may vary,
        and only at the top level. Both envelopes must state them and prove
        the same market-data kind before the rest is compared whole, hash
        included (ADR 0027, the restart model). The drain verifies the
        queued envelope's payload hash (ADR 0017) once before comparing it
        with each settlement, whose keys relay._run_ended_text sorted on
        storage.

        The fields _envelope copies from an entry without an envelope are
        compared, each through relay._same_json, type for type: the settled
        input states source as this adapter (ADR 0025 point 3), and its id,
        type, schema_version, event_time and payload equal the entry's id,
        event_type, schema_version, event_time and payload. A field the
        settled input does not state equals nothing, null included; it is
        looked for before any comparison. The entry's run and the input's
        send-time fields (its sequence, recorded time, identity and hash) are
        not compared: _envelope makes them anew at each send.
        """
        if "envelope" in entry:
            return _matches_stream_copy(entry["envelope"], settled, warm_up=True)
        for field, value in (("source", SOURCE), ("id", entry["id"]), ("type", entry["event_type"]),
                             ("schema_version", entry["schema_version"]), ("event_time", entry["event_time"]),
                             ("payload", entry["payload"])):
            if field not in settled or not _same_json(settled[field], value):
                return False
        return True

    @staticmethod
    def _check_settled_ids(settled, stop):
        """Raise stop(_UNSAFE_SETTLED_ID) when an input or listed ID in settled is not engine-safe; strike nothing.

        An ID the engine would read changed could alias another, so no
        comparison is made with it (docs/manual/redelivery.md, "What can go
        wrong").
        """
        ids = [e["input"]["id"] for e in settled]
        ids.extend(o["id"] for e in settled for o in e["outbox"])
        if not all(_engine_safe_id(ident) for ident in ids):
            raise stop(_UNSAFE_SETTLED_ID)

    def _check_settled_copy(self, entry, settled, stop):
        """Whether .run-ended names entry's ID, raising stop(reason) when it names it with other content; strike nothing.

        Never send or drop an earlier run's settled entry unseen. Under a
        settled input's ID, the entry must match every line settling that
        input (_is_settled_copy). A listed entry must match the whole saved
        copy, even a stream's envelope (relay._same_json: decoded-JSON
        equality, so it cannot see every difference in the recorded text).
        The reader allows just one listing per ID and never also as an
        input. The drain and outbox cleanup both stop on disagreement before
        any strike, batch drop or committed check; a match passes cleanup's
        candidate on to its commit check, never past it (ADR 0025 point 3;
        ADR 0027, the restart model; docs/manual/redelivery.md, "What can go
        wrong"). Call _check_settled_ids on settled first.
        """
        ident = entry["id"]
        if not any(e["input"]["id"] == ident or any(o["id"] == ident for o in e["outbox"]) for e in settled):
            return False
        inputs = [e["input"] for e in settled if e["input"]["id"] == ident]
        hash_ok = not inputs or "envelope" not in entry or _queued_payload_hash_matches(entry["envelope"])
        if not hash_ok or not all(self._is_settled_copy(entry, s) for s in inputs):
            reason = "differs from .run-ended"
            if "envelope" in entry and not all(_same_market_data_kind(entry["envelope"], s) for s in inputs):
                reason = "is no market-data copy"
            elif not hash_ok:
                reason = "fails its payload hash"
            raise stop("outbox {} {}, kept unsent".format(_shown_id(ident), reason))
        if not all(_same_json(entry, listed) for e in settled for listed in e["outbox"] if listed["id"] == ident):
            raise stop("outbox {} differs from .run-ended (listed), kept unsent".format(_shown_id(ident)))
        return True

    def _drain_stop(self, reason):
        """The drain's stop for a person: reason, then the check-IBKR line when a pending file is there and the do-not-edit list."""
        check = _CHECK_PENDING + " " if _pending_there(self.pending) else ""
        return OutboxInvalid("{}: {}{}".format(reason, check, _do_not_edit(self.pending, self.outbox, self.delivery)))

    def _settle_waiting(self):
        """Ask again, byte for byte, for the reply to the input a stop left awaiting one; strike it off the outbox.

        Only this run's input is asked for again (ADR 0027, the restart
        model: a crash resumes the same run; any other restart is a fresh
        run): one an earlier run left stops the adapter for a person
        (EarlierRunInput), and nothing of it is sent. A settlement naming
        this run's pending ID contradicts the replay even if the copies
        match. Check every ID for lone surrogates before comparing them
        (docs/manual/redelivery.md, "What can go wrong").
        """
        def stop(reason):
            raise HandoverRecordInvalid("{}: replay stopped. {} {}, {}".format(
                reason, _CHECK_PENDING, _do_not_edit(self.pending, self.outbox, self.delivery), self.pending.run_path))

        waiting = self.pending.load()
        # Check the same copy about to be replayed. Even with no pending
        # input, an interrupted strike must stop the drain before any write
        # (docs/manual/market-data.md, "What happens to the file").
        self._check_saved_batch(waiting)
        if waiting is None:
            return
        input_id = waiting.get("id")
        if not _engine_safe_id(input_id):
            stop("pending input ID must be nonempty UTF-8 text")
        ended = earlier_run(self.pending, self._engine_log_path)
        if ended is not None:
            raise EarlierRunInput(ended, self._pending_path, self._engine_log_path)
        settled = self.pending.run_ended()
        settled_ids = [e["input"]["id"] for e in settled]
        settled_ids.extend(o["id"] for e in settled for o in e["outbox"])
        if not all(_engine_safe_id(ident) for ident in settled_ids):
            stop("ID in .run-ended is not valid UTF-8 text")
        if input_id in settled_ids:
            stop("input {} is in .run-ended".format(_shown_id(input_id)))
        self._exchange(waiting)

    def _exchange(self, envelope):
        # Set before the exchange, the replay of a waiting input included, so
        # one that raises still leaves its callbacks to be settled before the
        # next input is sent (_settle_callbacks).
        self._callbacks_unsettled = True
        # The relay strikes the entry off before it clears the input
        # awaiting its reply (its settled).
        reply = self.relay.exchange(envelope)
        kinds = [d.get("type") for d in reply["payload"]["decisions"]]
        log.info("ibkr input=%s type=%s answered with %d decisions %s", envelope["id"], envelope["type"],
                 len(kinds), ",".join(kinds))
        # Every answered exchange settles its entry for the batch's outcome,
        # an input a stop left awaiting its reply and asked for again
        # (_settle_waiting) included.
        self._settled(envelope["id"], answered=True)
        self.urgent.answered(envelope, kinds)

    def _check_saved_batch(self, waiting):
        """Refuse an interrupted drop or an unsafe batch before resume, delivery or replay can change it.

        Without streams, a crash resume's new log name cannot rule out
        an interrupted drop (ADR 0027). Delivery can finish queuing or
        mark a partly staged batch dropped before the drain runs
        (docs/manual/market-data.md, "What happens to the file").
        """
        record = self.delivery.record if self.delivery is not None else DeliveryRecord(
            self._pending_path + DELIVERED_SUFFIX)
        run = self.delivery.run if self.delivery is not None else None
        text = _pending_text(self.pending) if waiting is not None else None
        entries = self.outbox.load()
        refuse_interrupted_drop(record.load(), entries, run, waiting, text)
        self._check_batch(entries, run or run_name(self._engine_log_path))

    def _check_batch(self, entries, running, settled=None):
        """Keep a settled stream input and its whole batch if any tag names another run.

        Delivery allows only one outstanding stream batch. Grouping by
        tag first could split it. Judge all its IDs before comparing any
        with a settlement (docs/manual/redelivery.md, "What it does").
        """
        batch = [e for e in entries if _batch_run(e) is not None]
        if not all(_engine_safe_id(e["id"]) for e in batch):
            raise self._drain_stop(_UNSAFE_SETTLED_ID)
        runs = {_batch_run(e) for e in batch}
        if not runs or runs == {running}:
            return
        if settled is None:
            settled = self.pending.run_ended()
        self._check_settled_ids(settled, self._drain_stop)
        inputs = {s["input"]["id"] for s in settled}
        ident = next((e["id"] for e in batch if "envelope" in e and e["id"] in inputs), None)
        if ident is None:
            return
        if len(runs) > 1:
            raise self._drain_stop(f"outbox {_shown_id(ident)} settled data with mixed run tags, kept unsent")
        for member in batch:
            self._check_settled_copy(member, settled, self._drain_stop)
        raise self._drain_stop(f"outbox {_shown_id(ident)} settled data in earlier batch, kept unsent")

    def _drop_earlier_batch(self, batch, batch_run, running):
        """Drop an earlier batch with no settled stream input whole (ADR 0027, the restart model)."""
        # Marked dropped first, then struck off whole in one
        # write, so a stop leaves the batch whole in the outbox
        # or wholly gone, never its stream without its snapshot.
        shown = _shown_name(batch_run, preserve_order_id=False)
        if self.delivery is not None:
            self.delivery.dropped(batch_run)
        try:
            self.outbox.strike_all([e["id"] for e in batch])
        except OutboxLockError:
            log.error("ibkr stream batch of run %s (%d inputs) still queued: outbox lock refused",
                      shown, len(batch))
            raise
        log.info("ibkr stream batch of run %s (%d inputs) struck off unsent: the engine now runs %s",
                 shown, len(batch), _shown_name(running, preserve_order_id=False))

    def _drain(self):
        try:
            running = self.delivery.run if self.delivery is not None else run_name(self._engine_log_path)
            self._settle_waiting()
            while True:
                # Finish the current acknowledged input before honoring a
                # stop; never start another exchange after it (ADR 0027
                # section 4: the pending input is the one awaiting a reply).
                self.conn._check_stop()
                if self._callbacks_unsettled and not self._settle_callbacks():
                    return
                # A stop may come in during the batch; never start another
                # exchange after it (ADR 0027 section 4).
                self.conn._check_stop()
                entries = self.outbox.load()
                if not entries:
                    return
                entry = _next_entry(entries)
                settled = self.pending.run_ended()
                self._check_batch(entries, running, settled)
                if not _engine_safe_id(entry["id"]):
                    raise self._drain_stop(_UNSAFE_SETTLED_ID)
                self._check_settled_ids(settled, self._drain_stop)
                settled_copy = self._check_settled_copy(entry, settled, self._drain_stop)
                settled_inputs = {s["input"]["id"] for s in settled}
                batch_run = _batch_run(entry)
                if batch_run is not None and batch_run != running:
                    # Check the whole batch before even a listed copy can
                    # be struck singly (docs/manual/redelivery.md, "What it does").
                    batch = [e for e in entries if _batch_run(e) == batch_run]
                    for member in batch:
                        if member is not entry:
                            self._check_settled_copy(member, settled, self._drain_stop)
                    if not settled_copy:
                        self._drop_earlier_batch(batch, batch_run, running)
                        continue
                # Only a settled stream input needs this run's commit. A
                # listed copy or an ordinary entry is still struck here
                # (docs/manual/redelivery.md, "What it does").
                if settled_copy and ("envelope" not in entry or entry["id"] not in settled_inputs):
                    self.outbox.strike(entry["id"])
                    self._settled(entry["id"], answered=False)
                    continue
                engine_log = self._read_followed_log()
                # A settled stream input needs intact committed history on
                # both reads, even if the log changes between them (ADR 0027).
                if settled_copy and engine_log.chain_break is not None:
                    raise ResolveRefused(
                        f"the engine's durable log {self._engine_log_path} breaks its record hash chain at "
                        f"sequence {engine_log.chain_break} (docs/runbooks/durable-log.md)")
                committed = None
                if self._followed_log.holds(entry["id"]):
                    # Its content is checked against the log read whole: the
                    # followed reading keeps no payload.
                    whole = read_engine_log(self._engine_log_path, verify_chain=settled_copy)
                    matches = [i for i in whole.inputs if i.id == entry["id"]]
                    # Re-delivery requires one input per ID (ADR 0027).
                    # A matching last commit cannot settle a duplicate.
                    if settled_copy and len(matches) > 1:
                        raise self._drain_stop("outbox {} settled data has multiple commits, kept unsent".format(
                            _shown_id(entry["id"])))
                    if matches:
                        committed = matches[-1]
                    elif not settled_copy:
                        # The log changed between reads. Retry an ordinary
                        # input, but a missing settled input stops below.
                        continue
                if committed is not None:
                    _check_committed_content(entry, committed)
                    self.outbox.strike(entry["id"])
                    self._settled(entry["id"], answered=False)
                    continue
                # Striking both bar and close would hide the session from
                # Boost's gap check (ADR 0026, point 5). Keep the input for
                # a person (docs/manual/market-data.md, "When a warm-up
                # repeats a settled input").
                if settled_copy:
                    raise self._drain_stop("outbox {} settled data absent from run log, kept unsent".format(
                        _shown_id(entry["id"])))
                if batch_run is not None and self._reconciliation_due:
                    # The reconciliation a reconcile owes goes ahead of the
                    # stream (ADR 0019): no session is decided before it.
                    log.info("ibkr stream input %s waits behind the reconciliation still to be read", entry["id"])
                    return
                if batch_run is not None and self.reports.awaiting_commission():
                    # An execution IBKR reported awaits its commission, so its
                    # fill is not recorded yet: no stream input goes ahead of
                    # it (ADR 0019: no decision on a book behind a report
                    # received). The next steps keep reading IB Gateway, and
                    # check_overdue stops the adapter for a person once the
                    # commission is commission_wait late.
                    log.info("ibkr stream input %s waits: an execution awaits its commission, so its fill is "
                             "not recorded yet", entry["id"])
                    return
                if entry["event_type"] == RETIRED_TYPE or entry["id"].startswith(RETIRED_ID):
                    # A queued retirement is checked at IBKR again just
                    # before it is sent: one IBKR shows is kept, unsent, and
                    # the adapter stops at it; a read that cannot be made in
                    # full on a reconciled link holds it (ADR 0026, amended
                    # 2026-10-22, "The adapter", and its note of 2026-12-26;
                    # ADR 0025 point 5).
                    self.relay.check_queued_retirement(entry)
                # Recorded before it is first sent, so a restart tells this
                # run's input from an earlier run's.
                self.pending.record_run(entry["id"], self._followed_log.identity(),
                                        os.path.basename(self._engine_log_path))
                self._exchange(self._envelope(entry, engine_log))
        except (NotReconciled, NotConnected, BrokerOrdersIncomplete) as err:
            self._hold(err)

    def _settle_callbacks(self):
        """Apply the callbacks IB Gateway queued while the last reply was acted on, before the next input is built.

        One bounded batch (Connection.pump_queued), then the overdue check,
        so a report IBKR sent meanwhile is recorded, and goes ahead of a
        stream entry, before the next input is chosen (ADR 0019: no decision
        on a book behind a report received). False, with the reason logged,
        when the bound cut it short: the loop stays unsettled
        (_callbacks_unsettled), so every later drain, in this step or a
        later one, takes another bounded batch first and sends nothing until
        a batch completes.
        """
        taken = self.conn.pump_queued(PAUSE_SLICE)
        self.reports.check_overdue()
        if taken:
            self._callbacks_unsettled = False
        else:
            log.warning("ibkr next input waits: the callbacks IB Gateway had queued could not all be applied "
                        "within %ss", PAUSE_SLICE)
        return taken

    def _read_followed_log(self):
        """The engine's log as the send loop reads it before each input (relay.FollowedEngineLog), saying why when a
        log read before is read whole again."""
        reading = self._followed_log.read()
        if reading.restarted and self._followed_once:
            log.info("ibkr engine log %s read whole again: %s", self._engine_log_path,
                     _WHY_WHOLE.get(reading.restarted, reading.restarted))
        self._followed_once = True
        return reading

    def _hold(self, err):
        """Hold the input due, or a queued retirement, when the link went or was not trusted, or a read for it was cut off (err); nothing was sent.

        The input stays on disk awaiting its reply and is asked for again
        (_settle_waiting) once the link is back and reconciled, whether it
        was being sent by a step or by the start (ADR 0025 point 5). A
        queued retirement has no input saved: it stays in the outbox, unsent,
        with every entry behind it, and is checked at IBKR again by the next
        _drain once the link is reconciled. Only a cut-off read counts
        towards RECONCILE_CUTOFFS (_order_due_cut_off); a hold for a link
        that went, was not reconciled or changed during the read is not
        counted, and lasts until a reconcile and a read both complete.
        """
        if isinstance(err, BrokerOrdersIncomplete) and "connection" not in err.missing:
            self._order_due_cut_off(err)
            return
        # The link went while an order was due, or while IBKR's orders were
        # read for it: nothing was marked or sent.
        log.info("ibkr input held until the link is reconciled: %s", err)
        if isinstance(err, BrokerOrdersIncomplete) and "open-orders" in err.missing:
            # IBKR's open-order list carries no request ID, and Gateway
            # restores a link it lost IBKR's servers on as the same
            # socket, where the abandoned list's late end would complete
            # the next read: the link is made again (see the module).
            self.conn.drop("untagged-read-interrupted")

    def _order_due_read(self):
        """The relay's read of IBKR's open orders and executions for an order due or a queued retirement.

        Made only on a link that is up and reconciled, and kept only if the
        link stayed so and did not change through the read: otherwise the
        read is discarded, the link is to be reconciled again, and
        NotReconciled holds the input or the queued retirement unsent (_hold),
        as the reconcile discards a read the link changed under
        (_link_unchanged; ADR 0025 point 5: matched in full, on a reconciled
        link, before anything is sent). Only a read so kept ends any run of
        cut-offs (_order_due_cut_off).
        """
        if not self.ready():
            raise NotReconciled("the link is not reconciled; IBKR's orders are not read for an order due or a queued "
                                "retirement until it is (ADR 0025 point 5)")
        changes = self.conn.link_changes
        broker = collect_broker_orders(self.conn)
        if self.conn.link_changes != changes or not self.ready():
            self.conn.require_reconciliation()
            raise NotReconciled("the link changed during the read of IBKR's orders for an order due or a queued "
                                "retirement; the read is discarded and nothing is sent until the link is reconciled "
                                "again (ADR 0025 point 5)")
        # Reset only after the read is kept: a discarded read leaves the
        # cut-offs counted (RECONCILE_CUTOFFS).
        self._order_due_cutoffs = 0
        self._reconcile_cutoffs = 0
        return broker

    def _order_due_cut_off(self, err):
        """After the relay's read for an order due, or for a queued retirement, did not end within request_timeout with the link up (err).

        Nothing was marked or sent, and the input stays awaiting its reply
        on disk, so it is asked for again (_settle_waiting) only once the
        link is reconciled again from fresh reads: no order is sent on an
        incomplete read (ADR 0025 point 5: matched in full before anything
        is sent; ADR 0019: a list not read in full is unread). The cut-off
        counts against RECONCILE_CUTOFFS with the reconciles after it, and
        stays counted until a read for the order due completes, so a
        Gateway that never ends that read stops the adapter for a person
        (ReconcileIncomplete; fail closed and tell a person, AGENTS.md).
        For a queued retirement no input is saved: it stays in the outbox,
        unsent, and is checked again by the next _drain once the link is
        reconciled; a kept read for it (_order_due_read) also ends the run
        of cut-offs.
        An unended open-order list carries no request ID, so the link is
        made again first (_read_again_unended). Inside the nightly restart
        window the read waits through it at once, as a reconcile's does.
        """
        log.info("ibkr input held until the link is reconciled: %s", err)
        if self.conn.in_nightly_restart():
            self._wait_for_nightly_reconcile(err)
            return
        self.conn.require_reconciliation()
        self._order_due_cutoffs += 1
        self._reconcile_cutoffs += 1
        self._read_again_unended(err)

    def _settled(self, entry_id, answered):
        """Tell the delivery an outbox entry is settled: answered by the engine, or struck off as committed."""
        if self.delivery is not None:
            self.delivery.settled(entry_id, answered)

    def _status(self, status):
        log.info("ibkr link %s %s", status.state, status.reason)
