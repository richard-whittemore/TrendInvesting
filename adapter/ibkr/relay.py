"""The adapter's side of re-delivery: a reply is never lost, and no order is sent twice.

ADR 0027 section 4: the engine flushes an input's decisions to its durable
log before it replies, so durable means possibly sent, and a crash between
the flush and the reply leaves a released order on disk that the adapter
never received. The adapter asks for the committed reply to an input by
sending that input again under its ID; the engine answers with the reply it
recorded, byte for byte, and never applies the input twice, so the same
input never yields a second order.

The adapter keeps the input awaiting its reply on disk (PendingInput) until
it has acted on the reply, so its own restart asks for that input again
before sending anything new. It sends its next input only once it holds the
reply to its last, which is what lets the log show the adapter has an order
(the order's state "released").

Each released order marked send is handed to the sender once, under its
client order ID (IBKR's orderRef). Write-ahead (plan.md section 5, "No order
sent twice"): once an order's request is built and just before it is handed
over, the relay records on disk that it is about to send that client order
ID, and once the sender returns, marks it sent. A request that cannot be
built leaves no hand-over mark, since it never left the process.

The relay also checks IBKR's open orders and executions under any client ID
(ADR 0025 point 5). If either carries the order's tag, the relay marks it
sent on disk under the step lock before the next order, whether unmarked,
handing over or allowed a resend. A match for an order settled as never
sent stops the relay instead (docs/manual/redelivery.md, "What it does").
An order marked sent is never handed over again. A second order with the
same tag is unknown to reconciliation. If neither list shows an order
marked about to be sent when the adapter stopped, it may have been taken
and cancelled or never arrived. The relay cannot tell which, so it raises
HandoverUnconfirmed, sends nothing more, and the adapter stops for a person
to decide. A dry-run release (send false) is never sent (ADR 0026 point 3,
"Mode").

The relay asks the sender's own check (a sender is an object with check and
send) before it marks an order, whatever to_request does, so an order the
sender would refuse is refused before any mark. One the sender refuses for
good is never marked. The owner's decision of 2026-10-22 splits it in two.
One released for a session that is over (sender.SessionOver) is retired by
the relay itself (retire_order): journalled for the engine as a refusal for
"session over" by the adapter (execution.order.retired), never a cancel of
an order at IBKR, recorded as a retirement, marked never sent, and the
relay goes on. One IBKR can never accept as it stands
(sender.UnsendableOrder: not a limit order, a fraction of a share, no
contract ID) stops every exchange (OrderUnsendable), and the owner retires
it with `relay.py retire` once the cause is found, which journals the same
refusal with the owner's reason; that is its only settlement, since only it
tells the engine. A retirement a stop left unmarked is finished on restart
before the order is judged sendable again. Any other refusal for good stops
every exchange too. Each stop records which order the relay is refusing, for
which input, beside the pending file, and the owner settles that order, and
only that one, as never sent (`resolve ... --never-sent`), a refusal kept
with its reason, never a cancel of an order at IBKR; resolve refuses it for
an order IBKR can never accept, whose remedies are fixing the cause and
`retire`. The relay
passes over a never-sent order only after the same check at IBKR as any
other: if IBKR shows an order or execution carrying its tag, the owner's
judgement that it never left the process is contradicted, so the relay
raises HandoverUnconfirmed (NeverSentAtBroker) and stops for a person, who
marks it sent once IBKR is checked. The engine still holds a never-sent
order as working: nothing at IBKR will ever report on it.

A retirement queued in the outbox is checked at IBKR again just before it
is sent, once the input that released it is no longer awaiting its reply
(Relay.check_queued_retirement; ADR 0026, amended 2026-10-22, "The
adapter", and its note of 2026-12-26). The relay's own record is read
first; then IBKR's open orders and executions are read afresh, only on a
link up and reconciled and unchanged through the read (ADR 0025 point 5).
An order the record or IBKR shows is recorded at the broker, its
retirement kept queued and unsent, and the relay stops at it at every start
until the owner's `resolve ... --sent` strikes it off; a read that cannot
be made in full holds it unsent; one the relay cannot match to one order and
its retiring input stops for a person with nothing read, sent or struck.

A sender whose send raises a HandoverUnconfirmed with handed_over False
says nothing reached the broker (the real client's socket closed before
placeOrder): the order stays marked about to be sent, and the relay records
that fact for that order and input beside the pending file
(PendingInput.not_handed_over), which only resolve's not-handed-over
decision reads. The record is removed before every hand-over, so it never
outlives a later attempt that may have reached the broker.

A person settles a stopped hand-over with the resolve command, never by
editing the record: `python3 adapter/ibkr/relay.py resolve PENDING_FILE
CLIENT_ORDER_ID --sent | --resend | --never-sent | --not-handed-over
--reason TEXT`. It writes only a known
mark, settles only an order the record marks about to be sent or allowed to
be sent again (a sent mark needs no further decision),
or, as never sent, the unmarked order the relay is refusing or a marked
order the relay recorded was not handed over, or, as sent, a never-sent
order IBKR shows after all, and appends the decision, its
reason, its UTC time and the session date it was judged against to a
sidecar file. A resend is allowed only for an order committed in today's
session (in New York): an order from an earlier session may have filled or
been cancelled where today's open orders and executions no longer show it,
so it is marked sent instead. For the same reason a resend is recorded as a
permission dated with that session, and an adapter started on a later day
does not send it: it marks the order about to be sent again and stops
(ResendExpired). A permission can be withdrawn the same way it was given,
by marking the order sent, for an owner who finds the order at IBKR after
allowing it. A permission is spent by the send it authorises; if the adapter
crashes mid-send the order reverts to handing-over, and the same day it may
be allowed again after another check at IBKR. The record is edited
read-modify-write, so each relay holds an exclusive lock on the pending
file's lock file from construction until close, and resolve holds it while
it runs, refusing while a relay has it; a closed relay neither edits the
record nor sends. The record is read strictly (fail closed on unknown, AGENTS.md): anything but a
JSON object from client order ID to a known mark, a resend permission
included only in exactly the shape resolve writes, raises
HandoverRecordInvalid, and the adapter stops before sending.

Re-delivery asks only the run the input was sent to (ADR 0027, the
restart model: a crash resumes the same run from its log; every other
restart is a fresh run that decides afresh from the reconciled account).
The adapter records which run it sends each input to (PendingInput.record_run,
run_identity); an input awaiting its reply from an earlier run is never
sent to a fresh run, and an order that run released but the adapter never
sent is never sent: the adapter stops for a person (EarlierRunInput), who
settles it with `python3 adapter/ibkr/relay.py resolve --run-ended
PENDING_FILE INPUT_ID --journal ENGINE_LOG --reason TEXT`
(resolve_run_ended), refused for an input of the run whose durable log is
ENGINE_LOG. Before the fresh run is approved, every order the ended run
released that the adapter's records show it never sent is settled for the
approval with `python3 adapter/ibkr/relay.py settle-ended-run PENDING_FILE
--journal ENDED_LOG --by NAME --reason TEXT` (settle_ended_run), so a sale
back to 98% the ended run's engine could not be told was never sent is
tried again by the fresh run (the owner's decision of 2026-10-22).

An input ID names one input (ADR 0027 section 4): a retry under the ID of
the input awaiting its reply, with other content, is refused (InputChanged)
after the saved original is settled, and never replaces it on disk.

The owner acknowledges IBKR's correction of an execution, which stops the
adapter at every start while IBKR's replay carries it (reports.py), with
`python3 adapter/ibkr/relay.py acknowledge-correction PENDING_FILE --journal
ENGINE_LOG EXEC_ID --corrects ORIGINAL_EXEC_ID --reason TEXT`, under the
same lock, into a sidecar file read strictly at start
(PendingInput.acknowledged_corrections). ENGINE_LOG is the engine's durable
log (its -log file), which it streams as it runs (ADR 0027), so it is read
while the engine runs (journalled_fills). Only a correction of an execution
the engine's durable log already holds as a committed fill is
acknowledged: the engine keeps that original fill, and one never recorded leaves the shares in no
fill, which only a reconciliation by hand can settle (ADR 0019).

The owner acknowledges a trade IBKR reported on an order after the order's
cancellation or refusal was journalled, which also stops the adapter at
every start while IBKR's replay carries it (reports.py), with
`python3 adapter/ibkr/relay.py acknowledge-late-fill PENDING_FILE --journal
ENGINE_LOG EXEC_ID --after CLIENT_ORDER_ID --reason TEXT`, under the same
lock, into a sidecar file read strictly at start
(PendingInput.acknowledged_late_fills). Only a trade the engine's durable
log does not hold as a fill, refused or counted, after an order it holds a committed
cancellation or refusal of, or the input awaiting its reply cancels or
refuses (the journal holds that input among its own, so both judge "ended"
alike), is acknowledged. The engine refuses a fill on an order already
ended (internal/event OrderReports), so the trade is never journalled: the
acknowledgement is its record for reconciliation. The next start's
reconciliation (ADR 0025 point 5) reports its shares as an unexplained
position difference and the engine goes Degraded then (ADR 0019) until the
reconciliation runbook's recovery settles it.
"""
from collections import Counter, namedtuple
import argparse
import contextlib
import errno
import fcntl
import json
import math
import os
import stat
import re
import sys
import threading
from datetime import date, datetime, timedelta, timezone
from zoneinfo import ZoneInfo

from masking import mask_account_numbers
from sender import SessionOver, UnsendableOrder
from quantities import INT64_MAX, SCALE, shares, valid_scale
import report_versions
from wire import kinds, marketdata_module

engine_log = marketdata_module("engine_log")

RELEASED = "risk.order.released"
# The versions of a release the engine writes and reads (internal/event
# OrderReleasedVersions; ADR 0015): 1 to 3 in whole shares
# (OrderReleasedInstrumentVersion, OrderReleasedSchemaVersion,
# OrderReleasedSafetyVersion) and 4 with quantity_scale 10000
# (OrderReleasedFractionalVersion; ADR 0026, D7-F).
RELEASED_WHOLE_VERSIONS = (1, 2, 3)
RELEASED_FRACTIONAL_VERSION = 4
# The owner's Run approval, a fresh run's second input: its previous_log
# names, without a directory, the durable log of the run before it, beside
# the fresh run's own (internal/event.OperatorRunApprovedPayload).
RUN_APPROVED = engine_log.RUN_APPROVED
# The input every target-weight run's log opens with, the record its Run
# approval comes straight after (ADR 0027, amended 2026-10-17). Only this
# configuration opens a chain the adapter follows: it serves only
# target-weight runs (margin_reading.py names the same type for its own use).
CONFIGURATION_TYPE = "strategy.target-weight.configuration"
# The write-ahead record holds one of five marks for a client order ID:
# HANDING_OVER, SENT, NEVER_SENT, AT_BROKER, or a resend permission
# "resend:YYYY-MM-DD".
HANDING_OVER = "handing-over"
SENT = "sent"
# The owner's settlement of an order the sender refused for good: it was
# never marked, so it never left the process, and it is never sent.
NEVER_SENT = "never-sent"
# The relay's record that IBKR shows an order settled never sent
# (NeverSentAtBroker), written before it stops: the broker's word wins over
# the settlement, so no later settlement reads the order as never sent, and
# only the owner's --sent lifts it (fail closed, AGENTS.md).
AT_BROKER = "at-broker"
MARKS = (HANDING_OVER, SENT, NEVER_SENT, AT_BROKER)
# A person's permission to send an order again, dated with the session it
# was given in: "resend:YYYY-MM-DD". It is acted on only on that date.
RESEND = "resend:"
# The only shape of a resend permission the record accepts: the one resolve
# writes, so a hand edit the interpreter's date reader happens to take (the
# basic or week-date forms) is refused, not honoured (fail closed, AGENTS.md).
RESEND_SHAPE = re.compile(r"resend:[0-9]{4}-[0-9]{2}-[0-9]{2}")
# The start of every refusal reason the adapter's hard-limit check writes,
# as "adapter-limit:<limit>: <detail>" (ADR 0026 point 3; limits.py, which
# imports this module, so the prefix is named here).
LIMIT_REFUSAL_PREFIX = "adapter-limit:"
# The trading session's calendar: a session's date is its New York date.
SESSION_ZONE = ZoneInfo("America/New_York")
# How long close waits, by default, for the step in flight (seconds).
CLOSE_TIMEOUT = 60


# The longest a close may be told to wait (seconds): far below the limit of
# threading's lock acquire, so a huge timeout is refused, never an overflow.
MAX_CLOSE_TIMEOUT = 24 * 60 * 60


def _positive_seconds(name, value):
    """value as a finite number of seconds above zero and at most MAX_CLOSE_TIMEOUT, else ValueError naming the argument."""
    if (isinstance(value, bool) or not isinstance(value, (int, float)) or value != value
            or value <= 0 or value > MAX_CLOSE_TIMEOUT):
        raise ValueError("{} must be a number of seconds above zero and at most {}, not {!r}".format(
            name, MAX_CLOSE_TIMEOUT, value))
    return value


# The person's decisions on a stopped hand-over.
DECIDE_SENT = "sent"
DECIDE_RESEND = "resend"
DECIDE_NEVER_SENT = "never-sent"
# A marked order the relay recorded its sender did not hand over: settled
# as never sent, on any day, after the owner checks IBKR's order history.
DECIDE_NOT_HANDED_OVER = "not-handed-over"
DECISIONS = (DECIDE_SENT, DECIDE_RESEND, DECIDE_NEVER_SENT, DECIDE_NOT_HANDED_OVER)
# A retirement of an order the sender can never send (retire_order), which
# the decisions file records beside the person's decisions above: the
# relay's own for an order whose session is over, the owner's (retire) for
# one IBKR can never accept as it stands. The owner's decision of 2026-10-22.
DECIDE_RETIRED = "retired"
# The relay's record, among the decisions, that IBKR showed an order settled
# never sent (AT_BROKER): kept after the mark is cleared with its input.
DECIDE_AT_BROKER = "at-broker"
RECORDED_DECISIONS = DECISIONS + (DECIDE_RETIRED, DECIDE_AT_BROKER)
# The recorded decisions that settle an order as never sent.
NEVER_SENT_DECISIONS = (DECIDE_NEVER_SENT, DECIDE_NOT_HANDED_OVER, DECIDE_RETIRED)
# The input a retirement is journalled as (internal/event OrderRetiredPayload):
# a refusal of an order that never left the adapter, never a cancel of an
# order at IBKR. Its reason is one of two, and who retired it fits the reason.
RETIRED_TYPE, RETIRED_VERSION = kinds.ORDER_RETIRED
RETIRED_FRACTIONAL_VERSION = kinds.ORDER_RETIRED_FRACTIONAL[1]
RETIRED_SESSION_OVER = "session over"
RETIRED_BY_OWNER = "owner retired"
RETIRED_BY_ADAPTER = "adapter"
# A retirement's outbox entry is named after its order, so a stop between
# recording it and marking the order retires the order again without a
# second record (Outbox.append_once).
RETIRED_ID = "order-retired:"
# The shape of a client order ID a queued retirement may name: the engine's
# prefix (internal/orderplan ClientOrderID; ADR 0026, point 2, "Order
# identity": "tw-" and hex digits) then lowercase letters, digits and
# hyphens, never a colon, so the retirement's entry ID, the order's ID and
# then an input's, reads one way only.
CLIENT_ORDER_ID_SHAPE = re.compile(r"tw-[0-9a-z]+(?:-[0-9a-z]+)*")
# The engine's own client order ID, exactly (internal/orderplan ClientOrderID;
# ADR 0026, point 2, "Order identity"): the only name a stop shows unmasked
# (_shown_name).
_ENGINE_ORDER_ID = re.compile(r"tw-[0-9a-f]{24}")
# The shape of the input ID a retirement's entry ID may end with
# (_finish_retirement): non-empty, with no space.
INPUT_ID_SHAPE = re.compile(r"\S+")
# The input an earlier engine run left awaiting its reply (resolve_run_ended),
# settled apart from the order decisions above.
DECIDE_RUN_ENDED = "run-ended"
# The fields of one acknowledged correction, as acknowledge_correction writes it.
CORRECTION_FIELDS = ("at", "corrects", "exec_id", "reason")
# The settlement of an input an earlier engine run left awaiting its reply
# (resolve_run_ended): the input and the orders it released unsent are
# refused for this reason, never sent and never sent again.
RUN_ENDED = "run ended"
# The fields of the adapter's record of which run an input was sent to
# (PendingInput.record_run), and of one settled input (record_run_ended).
RUN_FIELDS = ("input_id", "log", "run")
RUN_ENDED_FIELDS = ("at", "input", "outbox", "reason", "refused", "run", "session_date", "unsent")
# A settlement that also set aside malformed queued retirements
# (resolve_run_ended, set_aside_malformed) names them.
RUN_ENDED_SET_ASIDE_FIELDS = tuple(sorted(RUN_ENDED_FIELDS + ("set_aside",)))
# What settle_ended_run did: the client order IDs it settled and those it
# found settled already, each order whose earlier settlement it withdrew and
# each it refused to settle, as (client order ID, why), and the torn last
# line it dropped from the settlement file (None when there was none).
EndedRunSettlement = namedtuple("EndedRunSettlement", ("settled", "kept", "withdrawn", "refused", "sent", "torn"))
# The adapter's settlement of an order an ended run released and it never
# sent (settle_ended_run), one line of PendingInput.never_sent_path, as
# internal/event NeverSentSettlement reads it: its fields, its retirement's,
# and the evidence it carries (NEVER_SENT_UNMARKED: the record holds no mark
# for it; NEVER_SENT_REFUSED: the relay recorded refusing it before any mark;
# NEVER_SENT for the mark itself).
NEVER_SENT_SUFFIX = ".never-sent"
# The instance lock in the engine's state folder, the folder of its -log
# (cmd/engine lockInstance): held exclusively while the engine runs, so a
# shared lock on it proves its run has ended (settle_ended_run).
ENGINE_LOCK = "engine.lock"
NEVER_SENT_FIELDS = ("evidence", "input_id", "log", "retirement", "run")
NEVER_SENT_RETIREMENT_FIELDS = ("account_id", "client_order_id", "detail", "instrument_id", "limit_price", "quantity",
                                "reason", "retired_at", "retired_by", "side")
NEVER_SENT_UNMARKED = "unmarked"
NEVER_SENT_REFUSED = "refused"
# The source stamped on the adapter's own inputs (event.AdapterIBKR, ADR 0025 point 3).
SOURCE = "ibkr"
# The adapter's outbox (Outbox), beside the pending file, and the fields of
# one of its entries.
OUTBOX_SUFFIX = ".outbox"
# Beside the outbox, the entries resolve --run-ended --set-aside-malformed
# moved out of it (Outbox.set_aside): kept whole, never sent, never deleted.
SET_ASIDE_SUFFIX = ".set-aside"
OUTBOX_FIELDS = ("event_time", "event_type", "id", "payload", "schema_version")
# An entry from a market-data stream (delivery.py) also carries the
# envelope as the data job wrote it, which is sent as written but for its
# sequence and recorded time; a stream batch's broker snapshot carries the
# run it was read for, so neither is ever sent to another run.
OUTBOX_STREAM_FIELDS = tuple(sorted(OUTBOX_FIELDS + ("envelope",)))
OUTBOX_RUN_FIELDS = tuple(sorted(OUTBOX_FIELDS + ("run",)))
# Only delivery._entries adds the stream folder to adapter inputs (ADR 0025).
OUTBOX_BATCH_TYPES = (kinds.ACCOUNT_SNAPSHOT[0], kinds.BROKER_SNAPSHOT[0], kinds.RECONCILIATION[0],
                      kinds.MARK[0], kinds.MARK_UNAVAILABLE[0])
# An input that awaits its reply from an earlier run (earlier_run): its ID,
# the earlier run's log file name (None when no log of the chain holds it
# and the adapter recorded none), whether that run committed it, the orders
# its committed reply released that the record marks neither sent nor at
# the broker (AT_BROKER: IBKR showed it, so it was sent), as
# (client order ID, mark), and the run the adapter recorded sending it to.
EarlierRun = namedtuple("EarlierRun", ("input_id", "log", "committed", "unsent", "run"))
# The fields of the relay's record of the order it is refusing: as the relay
# first wrote it, and with whether the order is of a shape IBKR can never
# accept (unsendable) and, for one that is, the release itself (order), which
# the owner's retire command journals.
REFUSAL_FIELDS = ("client_order_id", "input_id", "reason")
REFUSAL_SHAPE_FIELDS = ("client_order_id", "input_id", "order", "reason", "unsendable")
# The engine's durable log (internal/journal durable_log.go; ADR 0027;
# docs/runbooks/durable-log.md), which the engine streams as it runs: a
# header line, then for each input one group (the input's record, the
# records of the decisions it caused, then a commit naming the group's last
# record). Only a committed group was made durable; the lines after the last
# commit are a group the engine is still writing, or a crash's torn tail.
LOG_VERSION = engine_log.LOG_VERSION
LOG_CHAIN_ALGORITHM = engine_log.LOG_CHAIN_ALGORITHM
LOG_HEADER_FIELDS = engine_log.LOG_HEADER_FIELDS
LOG_RECORD_FIELDS = engine_log.LOG_RECORD_FIELDS
LOG_COMMIT_FIELDS = engine_log.LOG_COMMIT_FIELDS
LOG_INPUT = engine_log.LOG_INPUT
LOG_DECISION = engine_log.LOG_DECISION
RECORD_HASH = engine_log.RECORD_HASH
# An event envelope (internal/event Envelope): its required fields, and the
# two it leaves out when empty.
ENVELOPE_VERSION = engine_log.ENVELOPE_VERSION
ENVELOPE_FIELDS = engine_log.ENVELOPE_FIELDS
ENVELOPE_OPTIONAL = engine_log.ENVELOPE_OPTIONAL
TIME = engine_log.TIME
TIME_PARTS = engine_log.TIME_PARTS
WHOLE_SECOND = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(Z|[+-][0-9]{2}:[0-9]{2})")
# A fill input, as the IBKR adapter journals it (reports.py; internal/event
# TargetWeightFillPayload).
FILL_TYPE, FILL_VERSION = kinds.TARGET_WEIGHT_FILL
FILL_FRACTIONAL_VERSION = kinds.TARGET_WEIGHT_FILL_FRACTIONAL[1]
FILL_FIELDS = ("account_id", "client_order_id", "commission", "fill_id", "filled_at", "instrument_id", "price",
               "quantity", "side")
# A lifecycle input, as the IBKR adapter journals it (reports.py), and the
# statuses that end an order.
LIFECYCLE_TYPE, LIFECYCLE_VERSION = kinds.ORDER_LIFECYCLE_LIMIT
LIFECYCLE_FRACTIONAL_VERSION = kinds.ORDER_LIFECYCLE_FRACTIONAL[1]
LIFECYCLE_TERMINAL = kinds.LIFECYCLE_TERMINAL
# The fields of one acknowledged late fill, as acknowledge_late_fill writes it.
LATE_FILL_FIELDS = ("after", "at", "exec_id", "reason")
# The engine first marked refused venue reports and clearances at 1.43.0,
# then broker snapshots and reconciliations at 1.46.0 (docs/manual/restart.md):
# a log of earlier rules holds none whatever its engine refused.
REFUSED_TYPE, REFUSED_VERSION = kinds.INPUT_REFUSED
REFUSED_FIELDS = ("input_id", "input_type", "reason")
# The same record saying the engine counted the report and then failed, which
# is never read as a refusal (internal/event InputProcessingFailedPayload).
PROCESSING_FAILED_VERSION = kinds.INPUT_PROCESSING_FAILED[1]
PROCESSING_FAILED_FIELDS = ("input_id", "input_type", "outcome", "reason")
PROCESSING_FAILED = "processing_failed"
# The inputs whose refusal the engine records (internal/event RecordsRefusal).
OBSERVATIONS = (kinds.BROKER_SNAPSHOT[0], kinds.RECONCILIATION[0])
MARKED_TYPES = (FILL_TYPE, LIFECYCLE_TYPE, RETIRED_TYPE, "operator.rebalance.cleared") + OBSERVATIONS
REFUSALS_FROM_RULES = (1, 43, 0)

# The strategies those engines run (internal/event, TargetWeightStrategyBoost and TargetWeightStrategyMomentum).
REFUSALS_FROM_STRATEGIES = ("boost", "momentum")
# What the engine's durable log holds of the venue's reports: the fill IDs of
# its committed fills but those it records as refused, the client order IDs
# of the orders a committed lifecycle input ended, the fill ID of each fill
# it records as refused with the engine's reason, and whether its rules
# record refusals at all. Where they do not, fills may hold refused ones too.
JournalledReports = namedtuple("JournalledReports", ("fills", "ended", "refused", "records_refusals"))
# The orders the adapter's own durable records settle (PendingInput.settled_orders),
# which no engine's log may hold a report on: the client order IDs ended, and
# each struck-off fill as fill ID to (client order ID, quantity).
SettledOrders = namedtuple("SettledOrders", ("ended", "fills"))
# One committed input in the engine's durable log, and the log as the adapter
# reads it (read_engine_log). refused is the engine's reason for refusing the input, as
# the log marks it, else None. damaged records conflicting marks or a
# processing failure on an order report or clearance. An invalid mark
# stops the read itself (docs/manual/restart.md).
CommittedInput = namedtuple("CommittedInput", ("id", "event_type", "schema_version", "sequence", "payload", "refused",
                                               "damaged"), defaults=(None, None))
# One committed risk.order.released decision: the sequence of the input whose
# group released it, and its payload as the engine wrote it.
ReleasedOutput = namedtuple("ReleasedOutput", ("sequence", "payload"))
EngineLog = namedtuple("EngineLog", ("configuration_hash", "strategy_version", "inputs", "next_sequence", "released"),
                       defaults=((),))
# The durable log as _committed_groups reads it (engine_log.CommittedLog).
CommittedLog = engine_log.CommittedLog


class EngineUnavailable(Exception):
    """The engine did not answer an exchange; its reply is asked for again on reconnect."""


class HandoverUnconfirmed(Exception):
    """An order was being handed over when the adapter stopped, and IBKR shows it neither open nor executed.

    It is never sent again: the adapter stops, and a person checks IBKR for
    an order whose orderRef is client_order_id before anything else is sent.
    handed_over is None: whether the broker has the order is not known. A
    sender's subclass sets it False only when it knows nothing reached the
    broker, which the relay records for resolve's not-handed-over decision.
    """

    handed_over = None

    def __init__(self, client_order_id):
        super().__init__(
            "order {0} was being handed to the broker when the adapter stopped, and IBKR shows it neither open "
            "nor executed; it is not sent again and nothing else is sent: check IBKR for an order whose orderRef "
            "is {0}, then settle it with relay.py resolve (docs/manual/redelivery.md)".format(client_order_id))
        self.client_order_id = client_order_id


class HandoverStalled(HandoverUnconfirmed):
    """The hand-over came too long after its clock check, so nothing was handed to IB Gateway.

    The sender times the check again at the hand-over (sender.PaperSender.send;
    ADR 0026, amended 2026-12-11: a send needs a recent passing clock check),
    after the relay's mark "about to send": the mark stays and the adapter
    stops for a person. Nothing reached IBKR, so handed_over is False, which
    the relay records beside its mark for resolve's resend or not-handed-over
    decision, as for a socket closed before placeOrder.
    """

    handed_over = False

    def __init__(self, client_order_id, problem):
        Exception.__init__(self, (
            "order {0}: {1}, so nothing was handed to IB Gateway and IBKR cannot have the order; it is not taken "
            "as sent and nothing else is sent. With the adapter stopped, settle it with python3 "
            "adapter/ibkr/relay.py resolve PENDING_FILE {0} --resend in the session the order was committed, or "
            "--not-handed-over once IBKR's order history shows no order whose orderRef is {0} "
            "(docs/manual/order-lifecycle.md)").format(client_order_id, problem))
        self.client_order_id = client_order_id


class NeverSentAtBroker(HandoverUnconfirmed):
    """An order settled as never sent appears in IBKR's open orders or executions; nothing more is sent.

    The never-sent settlement says the order never left the process; IBKR
    holding its tag contradicts that, so the relay stops for a person
    rather than pass over an order the broker has.
    """

    def __init__(self, client_order_id, on_record=False):
        """on_record: raised on the relay's record alone, with nothing read at IBKR (Relay.check_queued_retirement)."""
        if on_record:
            message = (
                "order {0} was settled as never sent, but the adapter's record says IBKR showed an open order or "
                "execution whose orderRef is {0}; its retirement is kept unsent and nothing else is sent, whatever "
                "IBKR shows now: with the adapter stopped, mark it sent with python3 adapter/ibkr/relay.py resolve "
                "PENDING_FILE {0} --sent --reason \"what IBKR showed\", or run that again to finish one a stop "
                "left part way (docs/manual/ibkr-adapter.md, \"A queued retirement is checked at IBKR before it is "
                "sent\")")
        else:
            message = (
                "order {0} was settled as never sent, but IBKR shows an open order or execution whose orderRef is "
                "{0}; nothing else is sent: check the order at IBKR, then, with the adapter stopped, mark it sent "
                "with python3 adapter/ibkr/relay.py resolve PENDING_FILE {0} --sent --reason \"what IBKR shows\" "
                "(docs/manual/redelivery.md)")
        Exception.__init__(self, message.format(client_order_id))
        self.client_order_id = client_order_id


class ResendExpired(HandoverUnconfirmed):
    """A person allowed an order to be sent again on an earlier day; it is not sent, and is unsettled again.

    The order may have filled or been cancelled since where today's open
    orders and executions no longer show it, so the permission lapses with
    its day and the adapter stops for another check.
    """

    def __init__(self, client_order_id, allowed_on, today):
        Exception.__init__(
            self,
            "order {0} was allowed to be sent again on {1}, not today ({2}); it is not sent and nothing else is "
            "sent: check IBKR's order and trade history for every day since for an order whose orderRef is {0}, "
            "then settle it again with relay.py resolve (docs/manual/redelivery.md)".format(
                client_order_id, allowed_on, today))
        self.client_order_id = client_order_id


class _Unchecked:
    """The type of UNCHECKED."""

    def __repr__(self):
        return "UNCHECKED"


# Relay's limit_check for tests and rehearsals that send with no engine
# configuration: no limit check at all. It must be passed by name; nothing
# defaults to it, so no construction sends unchecked by leaving the argument
# out (AGENTS.md rule 5: fail-closed states first).
UNCHECKED = _Unchecked()


class OrderUnsendable(ValueError):
    """An order IBKR can never accept as it stands was refused before any mark; the adapter stops at it for the owner.

    Not a limit order, a fraction of a share, or no IBKR contract ID
    (sender.UnsendableOrder): the owner's decision of 2026-10-22 stops the
    adapter at that order, and the owner, once the cause is found, retires
    it with `relay.py retire` (retire), which journals the refusal with the
    owner's reason so the adapter goes on.
    """

    def __init__(self, client_order_id, pending_path, why):
        super().__init__(
            "order {0} can never be sent as it stands ({1}); it is never sent and the adapter stops here. Find "
            "the cause, then, with the adapter stopped, retire it: python3 adapter/ibkr/relay.py retire {2} {0} "
            "--by NAME --reason \"why\" (docs/manual/paper-trading.md)".format(client_order_id, why, pending_path))
        self.client_order_id = client_order_id


class PendingInUse(Exception):
    """The pending lock is unsafe to take, another holder has it, or this relay was closed (other OS errors propagate)."""


class RelayCloseTimeout(Exception):
    """close waited for the sender or a record edit in flight and gave up; the relay still holds the pending file."""


class HandoverRecordInvalid(ValueError):
    """The write-ahead record is not a JSON object from client order ID to a known mark; nothing is sent."""


class ResolveRefused(ValueError):
    """An owner command refused without changing evidence, except for SettledNotCleared.

    Interrupted strikes after a finding or settlement raise OutboxLockError
    on lock failure, with the progress already made.
    """


class OutboxLockError(Exception):
    """The outbox lock could not be safely acquired. Stop for a person.

    Distinct from a missed reading's write error (OSError) and a refusal
    without progress (ResolveRefused). The failed operation never began.
    Earlier writes stand. Owner commands add progress and any set-aside
    notices (docs/manual/redelivery.md, "Who runs the commands").
    """

    def __init__(self, path, step, cause):
        super().__init__(f"outbox lock {path}: {step} failed: {cause}. Leave the adapter stopped and check its files.")
        self.path = path
        self.step = step
        self.progress = ""
        self.set_aside = ()

    def __str__(self):
        message = super().__str__()
        return f"{message} {self.progress}" if self.progress else message


class SettledNotCleared(ResolveRefused):
    """The settlement was recorded and its outbox entries struck, but the final pending file check failed.

    The file was left in place. set_aside holds the entry texts to show the owner
    (docs/manual/redelivery.md, "Who runs the commands").
    """

    def __init__(self, message, set_aside):
        super().__init__(message)
        self.set_aside = set_aside


class EarlierRunInput(Exception):
    """The input awaiting its reply was sent to an earlier engine run, not the one now running; nothing is sent.

    ADR 0027, amendment of 2026-10-17 (the restart model): a crash resumes
    the same run from its log, and every other restart is a fresh run that
    decides afresh from the reconciled account. A fresh run's engine refuses
    an earlier run's input as out of sequence, so it is never carried into
    one, and an order the earlier run released but the adapter never sent is
    never sent by it. An interrupted report settlement stops for a person
    before reconciliation (docs/manual/redelivery.md, "An interrupted
    report settlement"). Otherwise the owner can settle the input with
    resolve_run_ended. ended is the EarlierRun that names it.
    """

    def __init__(self, ended, pending_path, engine_log_path, *, settlement=None):
        self.ended = ended
        if settlement is not None:
            number = settlement
            # Show generated IDs whole. Other saved text could expose an
            # account number or split the stop across lines (ADR 0028).
            generated = re.fullmatch(r"ibkr:execution\.(?:order\.lifecycle|fill):[0-9a-f]{32}", ended.input_id)
            shown = ended.input_id if generated else _shown_name(ended.input_id, preserve_order_id=False)
            super().__init__(
                f"line {number} of .run-ended already settles input {shown}. The settlement stopped part way. "
                "Stop for a person. See docs/manual/redelivery.md. "
                "On this start nothing was recorded, struck or sent. IBKR was not contacted.")
            return
        if ended.committed and ended.unsent:
            orders = ", ".join("{} ({})".format(cid, "it may have reached IBKR: it was being handed over"
                                                if mark == HANDING_OVER else "never sent")
                               for cid, mark in ended.unsent)
            what = "committed it and released order(s) the adapter never sent: {}".format(orders)
        elif ended.committed:
            what = "committed it, and every order it released was sent"
        else:
            what = "did not commit it"
        super().__init__(
            "input {0} awaits its reply from an earlier engine run ({1}), not from this run ({2}); that run {3}. "
            "A fresh run never takes an earlier run's input, and never sends an earlier run's orders: nothing is "
            "sent. If this start was meant to resume a crashed run, stop and resume it instead "
            "(docs/runbooks/durable-log.md). Otherwise check IBKR for the orders named, and cancel at IBKR any of them "
            "still working, and any order the earlier run sent that is still open, confirming each is cancelled; "
            "then, with the adapter stopped, settle the input (with the inputs recorded behind it): "
            "python3 adapter/ibkr/relay.py resolve --run-ended {4} {0} --journal {2} "
            "--reason \"a fresh run after ...\" (docs/manual/paper-trading.md)".format(
                ended.input_id, ended.log or "a log the adapter has no record of", engine_log_path, what,
                pending_path))


class OutboxInvalid(ValueError):
    """The outbox file is not as the adapter writes it; the adapter stops before sending anything.

    At the strike's locked read, resolve --run-ended includes settlement
    progress in the message and attaches set_aside notices for the owner
    (docs/manual/redelivery.md, "Who runs the commands").
    """


class FileNotEncodable(ValueError):
    """The adapter refused to write NaN or an infinity, which JSON cannot carry, to one of its own files.

    It names the file and, where there is one, the input; the file is as it
    was. It is a stop (fail closed, AGENTS.md) and never says nothing was
    sent: an order may have gone out earlier in the session
    (docs/manual/ibkr-adapter.md, "Every stop, and the command that settles
    it").
    """

    def __init__(self, path, input_id=None):
        what = "" if input_id is None else "input {} holds it, and ".format(_shown_id(input_id))
        super().__init__(
            "cannot encode {}: it holds or would hold NaN or an infinity, which JSON cannot carry; {}the file is "
            "as it was; orders sent earlier in the session are not undone".format(path, what))


class _StatedTwice(ValueError):
    """An object in saved evidence states one name twice; name is the name, masked, escaped and cut."""

    def __init__(self, name):
        super().__init__(name)
        self.name = name


def _run_ended_text(entry, path):
    """A settlement as its one line in the run-ended record: keys sorted, no spaces (PendingInput.record_run_ended).

    resolve_run_ended encodes the line once, before it sets anything aside,
    and appends that text, so the line written is the one it checked
    (docs/manual/redelivery.md, "Who runs the commands"; fail closed,
    AGENTS.md rule 5).
    """
    return _encoded(entry, path, entry["input"].get("id"), sort_keys=True, separators=(",", ":"))


def _owner_read(read, path):
    """read(), with a pending file JSON cannot read one way refused as ResolveRefused naming path.

    The owner command refuses, before any write, a file the decoder cannot
    read (malformed, an integer past the interpreter's digit limit, nesting
    past its recursion limit), so no traceback escapes it (fail closed,
    AGENTS.md rule 5; docs/manual/redelivery.md, "Who runs the commands").
    OutboxInvalid and ResolveRefused, which are ValueErrors, already carry
    their own reason and pass through as they are.
    """
    try:
        return read()
    except (OutboxInvalid, ResolveRefused):
        raise
    except (ValueError, RecursionError) as err:
        raise ResolveRefused("{} cannot be read as JSON: {}; this command changed nothing: check it against the "
                             "engine's logs and the adapter's folder before starting".format(path, err)) from err


_JSON_TYPE = ((type(None), "null"), (bool, "true or false"), (list, "an array"), (str, "a string"),
              ((int, float), "a number"), (dict, "an object"))


def _json_type(value):
    """The JSON name of a decoded value, for a refusal that never prints the value itself.

    The value may hold an account number, so a refusal names its kind only
    (docs/manual/redelivery.md, "Who runs the commands"; fail closed,
    AGENTS.md rule 5).
    """
    return next(name for kind, name in _JSON_TYPE if isinstance(value, kind))


def _encoded(value, path, input_id=None, ids=None, **options):
    """value as JSON text, or FileNotEncodable naming path and the input, before anything is opened or written.

    ids, when value is a list, is each item's input ID: the first item that
    cannot be encoded alone is the input named.
    """
    try:
        return json.dumps(value, allow_nan=False, **options)
    except ValueError as err:
        if "not JSON compliant" not in str(err):
            raise
    if ids is not None:
        for item, ident in zip(value, ids):
            try:
                json.dumps(item, allow_nan=False)
            except ValueError:
                input_id = ident
                break
    raise FileNotEncodable(path, input_id) from None


# Scan each maximal token once, even in a very long damaged name. Unlike
# masking.mask_account_numbers, mask inside longer words too (ADR 0028).
_NAME_TOKEN = re.compile(r"[A-Z0-9]+")


def _mask_name_token(match):
    """Hide four consecutive digits, or DU or DF followed by five or more letters or digits, one of them a digit."""
    token = match.group()
    digits = 0
    paper = False
    for i, char in enumerate(token):
        if "0" <= char <= "9":
            digits += 1
            if paper or digits >= 4:
                return "<account>"
        else:
            digits = 0
            if len(token) - i >= 7 and token.startswith(("DU", "DF"), i):
                paper = True
    return token


# How a start's settlement stop says it changed nothing; resolve_run_ended
# says it in the command's own words instead.
_START_CHANGED_NOTHING = "On this start nothing was recorded, struck or sent. IBKR was not contacted."


def _shown_name(name, *, preserve_order_id=True):
    """name as a stop message shows it: account numbers masked first, then quoted and escaped, then cut to 64.

    Only a name of the engine's own client order ID shape (_ENGINE_ORDER_ID:
    internal/orderplan ClientOrderID, "tw-" and the first 24 hex digits of a
    SHA-256; ADR 0026, point 2, "Order identity") is shown whole, since the
    owner checks the order at IBKR by it (docs/manual/redelivery.md). Every
    other name is masked, a tw- one included: digits have no case, so a
    lowercase name can still hold an account number. A report ID is
    never an order ID, so its settlement stop disables the exemption.
    """
    masked = name if preserve_order_id and _ENGINE_ORDER_ID.fullmatch(name) else _NAME_TOKEN.sub(_mask_name_token, name)
    shown = json.dumps(masked)
    return shown if len(shown) <= 64 else shown[:63] + "\u2026"


def _engine_safe_id(ident):
    """A nonempty ID the engine reads unchanged on cleanup, replay or drain (docs/manual/redelivery.md, "What can go wrong").

    Go reads a lone surrogate as U+FFFD, so two IDs distinct here could name one input there.
    """
    return _is_text(ident) and not any(0xD800 <= ord(c) <= 0xDFFF for c in ident)


def _shown_id(ident):
    """An input's ID as a stop message shows it (_shown_name), or "no usable ID" when it is not nonempty text.

    A saved or logged ID is damage-prone text, and a refusal naming it can
    reach the start's stop whole, so it is shown masked (ADR 0028), quoted,
    escaped and cut: it can never break the stop into extra lines, bury its
    reason in an unbounded line or carry an account number past the stop's
    masking (docs/manual/ibkr-adapter.md, "The margin ratio").
    """
    return _shown_name(ident) if _is_text(ident) else "no usable ID"


def _stated_once(pairs):
    """json's object_pairs_hook: the object as a dict, unless it states one name twice (_StatedTwice).

    json.loads keeps the last value under a repeated name, so a saved
    open-order row stating client_order_id twice could hide a tw- ID from
    the engine's duplicate-field refusal. Names are compared after JSON
    unescaping, and identical values count too: no writer of the adapter
    writes a repeat (each dumps a dict), so a repeat is a hand edit or
    damage, and the read stops for a person (fail closed, AGENTS.md;
    docs/manual/ibkr-adapter.md, "What can go wrong"). Kept here, not
    shared with flex, because flex imports relay.
    """
    entry = {}
    for name, value in pairs:
        if name in entry:
            raise _StatedTwice(_shown_name(name))
        entry[name] = value
    return entry


class _ReadsAsZero(ValueError):
    """A number token states a nonzero digit but reads as zero; token is the text, cut to 40 characters and marked with its full length when longer."""

    def __init__(self, token):
        super().__init__(token)
        self.token = token if len(token) <= 40 else "{}\u2026 ({} characters)".format(token[:40], len(token))


def _stated_float(text):
    """json's parse_float for saved inputs: the float text states, unless a nonzero number reads as zero.

    1e-400 reads as 0.0, and every check after the load would judge it a
    stated zero, or a zero placeholder for a balance that could not be read
    (fail closed, AGENTS.md; ADR 0019, "An unavailable balance is not zero";
    docs/manual/ibkr-adapter.md, "The margin ratio"). No writer of these files
    writes such a token: json.dumps writes a float's shortest text.
    """
    value = float(text)
    if value == 0 and any(c in "123456789" for c in re.split("[eE]", text, maxsplit=1)[0]):
        raise _ReadsAsZero(text)
    return value


def _reads_as_zero(path, err):
    return "{} states the number {}, which reads as zero".format(path, err.token)


def _envelope_fault(entry):
    """Why a stream entry's envelope names could be read as other fields by the engine, else None.

    The engine matches a frame's field names case-insensitively and refuses
    a frame stating one name twice under that match, which stops the run;
    the adapter refuses the entry first (fail closed, AGENTS.md; ADR 0015).
    """
    envelope = entry.get("envelope") if isinstance(entry, dict) else None
    if not isinstance(envelope, dict):
        return None
    return engine_log._key_fault(list(envelope.items()), _shown_name)


def _strict_loads(text):
    """json.loads with every object read by _stated_once."""
    return json.loads(text, object_pairs_hook=_stated_once)


def _stated_twice(path, err):
    return "{} states the field {} twice in one object".format(path, err.name)


def _handover_json(text, location):
    """A mark record, decision or settlement must be unambiguous (docs/manual/redelivery.md)."""
    try:
        return _strict_loads(text)
    except _StatedTwice as err:
        raise HandoverRecordInvalid(_stated_twice(location, err)) from None
    except ValueError as err:
        raise HandoverRecordInvalid("{} is not JSON: {}".format(location, err)) from None
    except RecursionError:
        # A record nested past the decoder's depth is refused by name,
        # never a traceback (fail closed, AGENTS.md rule 5).
        raise HandoverRecordInvalid("{} is too deeply nested to read as JSON".format(location)) from None


# The loop creates its Outbox before Relay takes the pending lock. Other
# writers construct their own instances. Compare with live descriptors
# across those instances, even if the lock was renamed. Serialize fstat
# with close so a reused descriptor cannot stand for a held lock
# (docs/manual/redelivery.md, "Who runs the commands").
_writer_guard = threading.Lock()
_writer_locks = set()


def _register_writer(fd):
    with _writer_guard:
        _writer_locks.add(fd)


def _close_writer(fd):
    with _writer_guard:
        _writer_locks.remove(fd)
        os.close(fd)


# None means the inspection found no file (docs/manual/redelivery.md,
# "Who runs the commands"). Keep it distinct from a request to inspect.
_NOT_INSPECTED = object()


def _open_owner_record(path, flags):
    """Never follow a link or wait on a substituted FIFO before checking identity (docs/manual/redelivery.md)."""
    return os.open(path, flags | os.O_NOFOLLOW | os.O_NONBLOCK)


def _same_inspected_file(inspected, opened):
    """An inode can be reused. The set-aside file must stay unchanged until read (docs/manual/redelivery.md)."""
    return (os.path.samestat(inspected, opened)
            and inspected.st_size == opened.st_size
            and inspected.st_mtime_ns == opened.st_mtime_ns
            and inspected.st_ctime_ns == opened.st_ctime_ns)


class Outbox:
    """The inputs recorded for the engine and not yet struck off, oldest first, in a JSON file rewritten atomically.

    Every change is a read-modify-write of the whole file, made only under
    an exclusive lock on lock_path (path + ".lock"), held for that one
    change. Producers in other processes must use the same lock through
    append. Whole-file replacement allows unlocked snapshot reads, but
    settle_ended_run holds the lock from its queue read through its strike.
    Only reports recorded and still queued at acquisition count alongside
    the ended log (ADR 0019, "A sale an ended run never sent").
    OutboxLockError stops the writer before the protected operation.
    Never edit the queue or replace the lock. A substitution before open
    or after verification can escape detection.
    """

    def __init__(self, path):
        self.path = path
        self.lock_path = path + ".lock"
        self.set_aside_path = path + SET_ASIDE_SUFFIX

    def load(self):
        return self._read()[0]

    def load_texts(self, *, missing_ok=True):
        """Each entry load reads, with its own text as the file holds it, as (entry, text), oldest first.

        The file is read as bytes and decoded as UTF-8, never with a line end
        translated, so each text encodes back to the entry's own bytes, a
        "\r" included (fail closed, AGENTS.md).
        """
        entries, text = self._read(missing_ok=missing_ok)
        return list(zip(entries, _element_texts(text))) if entries else []

    def _read(self, *, missing_ok=True):
        try:
            with open(self.path, "rb") as f:
                data = f.read()
        except FileNotFoundError:
            if not missing_ok:
                raise
            return [], None
        try:
            text = data.decode("utf-8")
            entries = json.loads(text, object_pairs_hook=_stated_once, parse_float=_stated_float)
        except _StatedTwice as err:
            raise OutboxInvalid(_stated_twice(self.path, err)) from None
        except _ReadsAsZero as err:
            raise OutboxInvalid(_reads_as_zero(self.path, err)) from None
        except ValueError as err:
            raise OutboxInvalid("{} is not JSON: {}".format(self.path, err)) from None
        if not isinstance(entries, list) or not all(_is_outbox_entry(e) for e in entries):
            raise OutboxInvalid("{} is not a list of inputs as the adapter records them".format(self.path))
        _refuse_folded_envelopes(self.path, entries)
        if len({e["id"] for e in entries}) != len(entries):
            raise OutboxInvalid("{} names one input twice".format(self.path))
        return entries, text

    def append(self, entry):
        self.extend([entry])

    def extend(self, entries):
        """Add entries behind every entry already recorded, in order, in one write: all of them or none.

        The whole list is checked as load reads it before anything is
        written (OutboxInvalid), so an entry the outbox could not be read
        with is never recorded. Each entry already there is copied as the
        file holds it (_with_added), never written again from what was read.
        """
        with self._locked():
            new = list(entries)
            texts = self.load_texts()
            merged = [e for e, _ in texts] + new
            if not all(_is_outbox_entry(e) for e in merged):
                raise OutboxInvalid("an input for {} is not as the adapter records one; nothing was recorded".format(
                    self.path))
            for entry in new:
                fault = _envelope_fault(entry)
                if fault is not None:
                    raise OutboxInvalid("an input for {} has an envelope that {}; nothing was recorded".format(
                        self.path, fault))
            if len({e["id"] for e in merged}) != len(merged):
                raise OutboxInvalid("an input for {} names an input the outbox or the same write already names; "
                                    "nothing was recorded".format(self.path))
            self._with_added(texts, new)

    def append_once(self, entry):
        """Add entry behind every entry recorded, unless one under its ID is already there; True when added.

        Checked and written under the lock, as extend is, so a retirement
        recorded before a stop is never recorded twice when it is made again.
        Each entry already there is copied as the file holds it, as extend
        copies it.
        """
        with self._locked():
            texts = self.load_texts()
            if any(e["id"] == entry["id"] for e, _ in texts):
                return False
            if not _is_outbox_entry(entry) or _envelope_fault(entry) is not None:
                raise OutboxInvalid("an input for {} is not as the adapter records one; nothing was recorded".format(
                    self.path))
            self._with_added(texts, [entry])
            return True

    def strike(self, input_id):
        """Remove the entry for input_id; one not there is already struck off.

        Copies each kept entry as the file holds it, exactly as strike_all does.
        """
        self.strike_all([input_id])

    def strike_all(self, input_ids, check=None, *, missing_ok=True):
        """Remove the entries for every one of input_ids in one write: all of them or none.

        Each kept entry is copied as the file holds it (load_texts), never
        written again from what was read, so a kept entry whose numbers no
        JSON writer of the adapter writes (NaN, an exponent past a float's
        range) never makes the strike raise (fail closed, AGENTS.md).
        After seeing queued entries, resolve --run-ended sets missing_ok
        to False so a missing file fails the locked reread (docs/manual/redelivery.md).
        """
        gone = set(input_ids)
        with self._locked():
            self._strike_locked(gone, check=check, missing_ok=missing_ok)

    def _strike_locked(self, gone, check=None, *, missing_ok=True):
        """Strike the IDs in gone while the caller holds this outbox's exclusive lock.

        Give the owner check the entire snapshot or its read error before
        filtering. A write failure can follow replacement and must never
        be reported as an unperformed strike (docs/manual/redelivery.md).
        """
        try:
            texts = self.load_texts(missing_ok=missing_ok)
        except (OSError, ValueError, RecursionError) as err:
            if check is not None:
                check(None, error=err)
            raise
        if check is not None:
            check(texts)
        kept = [t for e, t in texts if e["id"] not in gone]
        if len(kept) != len(texts):
            self._write_text("[" + ",".join(kept) + "]", self.path)

    def set_aside_texts(self, *, inspected=_NOT_INSPECTED):
        """Read the inspected set-aside entries as exact texts, oldest first, before any settlement write.

        Treat a missing path as empty only if absent at inspection and open.
        Raise ResolveRefused if inspection or reading fails, a file appears
        or disappears, or the open file or path ceases to match the inspected
        regular file through the end of the read (device, inode, size, mtime
        and ctime). Raise OutboxInvalid for invalid UTF-8 or JSON, repeated
        fields, anything other than a list of objects, nesting too deep to
        decode or an entry beyond _JSON_DEPTH, counting the entry as level 1
        (docs/manual/redelivery.md, "Who runs the commands").
        """
        if inspected is _NOT_INSPECTED:
            inspected = _owner_stat(self.set_aside_path)

        def require_unchanged(found):
            if inspected is None or not stat.S_ISREG(found.st_mode) or not _same_inspected_file(inspected, found):
                raise ResolveRefused(
                    f"The set-aside file {self.set_aside_path} changed. This command changed nothing. "
                    "Keep the adapter stopped and the files intact.")

        try:
            with open(self.set_aside_path, "rb", opener=_open_owner_record) as f:
                require_unchanged(os.fstat(f.fileno()))
                data = f.read()
                require_unchanged(os.fstat(f.fileno()))
                require_unchanged(os.stat(self.set_aside_path, follow_symlinks=False))
        except OSError as err:
            if isinstance(err, FileNotFoundError) and inspected is None:
                return []
            raise ResolveRefused(
                f"Cannot read {self.set_aside_path}: {err.strerror}. This command changed nothing. "
                "Keep the adapter stopped and the files intact.") from err
        try:
            text = data.decode("utf-8")
            entries = _strict_loads(text)
            if not isinstance(entries, list) or not all(isinstance(e, dict) for e in entries):
                raise OutboxInvalid("{} is not a list of entries set aside".format(self.set_aside_path))
            for number, entry in enumerate(entries, 1):
                if _json_fault(entry, _JSON_DEPTH):
                    raise OutboxInvalid(
                        f"{self.set_aside_path} element {number} nests values more than {_JSON_DEPTH} levels deep: "
                        "it is not as the adapter sets an entry aside; nothing was set aside")
            return _element_texts(text)
        except OutboxInvalid:
            raise
        except RecursionError as err:
            raise OutboxInvalid(
                f"{self.set_aside_path} cannot be read as JSON: it is nested too deeply to read; "
                "nothing was set aside") from err
        except _StatedTwice as err:
            raise OutboxInvalid(_stated_twice(self.set_aside_path, err)) from None
        except ValueError as err:
            raise OutboxInvalid("{} is not JSON: {}".format(self.set_aside_path, err)) from None

    def set_aside(self, texts, *, inspected=_NOT_INSPECTED):
        """Copy each entry's own text (load_texts) into the set-aside file behind those already there, each once.

        Each entry's text, and each already set aside, is copied as the file
        held it (read as bytes, no line end translated), never written again
        from what was read, so an entry whose numbers no JSON writer of the
        adapter writes (NaN, an exponent past a float's range) is kept as the
        outbox held it; only the list's brackets and commas around them are
        the adapter's own. Written under the outbox's lock, as a temporary file renamed
        over the file, so a stop leaves it as it was or with every entry; an
        entry set aside is never removed from it, and nothing is struck
        here (fail closed, AGENTS.md). The caller strikes each entry off the
        outbox only after this.
        """
        texts = list(texts)
        if not all(_is_entry_text(t) for t in texts):
            # Checked before anything is written: a text that is not one
            # entry, or states a name twice, is never set aside (fail closed).
            raise OutboxInvalid("a text to set aside in {} is not one input as the adapter records it; nothing was "
                                "set aside".format(self.set_aside_path))
        # An owner command passes its own earlier inspection, so a file that
        # changes after it is refused on the locked read (docs/manual/redelivery.md,
        # "Who runs the commands").
        if inspected is _NOT_INSPECTED:
            inspected = _owner_stat(self.set_aside_path)
        with self._locked():
            kept = self.set_aside_texts(inspected=inspected)
            added = [t for t in texts if t not in kept]
            if added:
                self._write_text("[" + ",".join(kept + added) + "]", self.set_aside_path)

    @contextlib.contextmanager
    def _locked(self, *held):
        """Wait for cooperating writers only on a verified, distinct lock file."""
        fd = None
        try:
            step = "open"
            try:
                fd = os.open(self.lock_path, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
                step = "inspect before flock"
                opened = os.fstat(fd)
                if not stat.S_ISREG(opened.st_mode) or opened.st_nlink != 1:
                    raise ResolveRefused("expected a regular file with exactly one hard link")
                # A second flock on our own inode could wait forever. A
                # rename can leave just one link, so compare by descriptor.
                step = "compare held locks"
                with _writer_guard:
                    if any(os.path.samestat(opened, os.fstat(other)) for other in (*held, *_writer_locks)):
                        raise ResolveRefused("the file is already held as another lock")
                step = "flock"
                fcntl.flock(fd, fcntl.LOCK_EX)
                step = "verify after flock"
                _lock_intact(fd, self.lock_path)
            except (OSError, ResolveRefused) as err:
                raise OutboxLockError(self.lock_path, step, err) from err
            yield
        finally:
            if fd is not None:
                os.close(fd)

    def _with_added(self, texts, new):
        """Write each (entry, text) of texts as its own text, then new as the adapter encodes it, behind them.

        Only new is encoded (FileNotEncodable before anything is written): a
        queued entry is never written again from what was read, so a later
        append cannot round a figure whose text states more than its float
        holds before cleanup compares that text with its commit, nor make the
        append raise over a kept entry's NaN or an exponent past a float's
        range (fail closed, AGENTS.md; ADR 0019; docs/manual/ibkr-adapter.md,
        "Never late").
        """
        added = _encoded(new, self.path, ids=[e.get("id") for e in new], separators=(",", ":"))[1:-1]
        self._write_text("[" + ",".join([t for _, t in texts] + ([added] if new else [])) + "]", self.path)

    def _write_text(self, text, path):
        tmp = path + ".tmp"
        # As bytes, so no line end is translated (load_texts).
        with open(tmp, "wb") as f:
            f.write(text.encode("utf-8"))
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, path)
        fd = os.open(os.path.dirname(os.path.abspath(self.path)), os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)


class InputChanged(Exception):
    """A retry under the ID of the input awaiting its reply carried other content; the saved original was kept."""


def _check_settlement_ownership(path, numbered):
    """Check the IDs and retry evidence of all validated settlement lines (docs/manual/redelivery.md, "Who runs the commands").

    An input can recur unchanged. An outbox ID occurs once in the whole
    file and never as an input. A retry under the same run must add an
    entry or name a set-aside text new to that input across all runs.
    """
    inputs = {}
    outbox_lines = {}
    run_lines = {}
    named = {}
    for n, entry in numbered:
        settled = entry["input"]
        ident = settled["id"]
        if ident in outbox_lines:
            raise HandoverRecordInvalid(
                f"{path} line {n} settles input {_shown_id(ident)} listed in the outbox on line {outbox_lines[ident]}")
        first, original = inputs.setdefault(ident, (n, settled))
        try:
            differs = first != n and not _same_json(original, settled)
        except RecursionError:
            # Compared deeper in the stack than run_ended's encode of each
            # line, so refused by number too, never a traceback (fail
            # closed, AGENTS.md rule 5).
            raise HandoverRecordInvalid(f"{path} line {n} is too deeply nested to read as JSON") from None
        if differs:
            raise HandoverRecordInvalid(
                f"{path} line {first} and line {n} settle different inputs under ID {_shown_id(ident)}")

        for struck in entry["outbox"]:
            key = struck["id"]
            if key in inputs:
                where = "its own input" if key == ident else f"the input on line {inputs[key][0]}"
                raise HandoverRecordInvalid(
                    f"{path} line {n} lists {_shown_id(key)} in its outbox, but it is {where}")
            if key in outbox_lines:
                prior = outbox_lines[key]
                where = "twice" if prior == n else f"again after line {prior}"
                raise HandoverRecordInvalid(f"{path} line {n} lists {_shown_id(key)} in its outbox {where}")
            outbox_lines[key] = n

        run = entry["run"]
        prior = run_lines.setdefault((ident, run), n)
        texts = named.setdefault(ident, set())
        aside = entry.get("set_aside", ())
        if prior != n and not entry["outbox"] and texts.issuperset(aside):
            raise HandoverRecordInvalid(
                f"{path} line {n} repeats the settlement on line {prior} of input {_shown_id(ident)} "
                f"under run {_shown_id(run)} but adds no outbox entry and no newly named set-aside text")
        texts.update(aside)


class PendingInput:
    """The one input awaiting its reply, kept in a file that survives the adapter's restart."""

    def __init__(self, path):
        self.path = path
        self.handover_path = path + ".handover"
        self.decisions_path = path + ".handover.decisions"
        self.corrections_path = path + ".corrections"
        self.late_fills_path = path + ".late-fills"
        self.refused_path = path + ".refused"
        self.not_handed_over_path = path + ".not-handed-over"
        self.run_path = path + ".run"
        self.run_ended_path = path + ".run-ended"
        self.never_sent_path = path + NEVER_SENT_SUFFIX
        # Never removed: a lock lives on the file's inode, so deleting it
        # under a live holder would let a second writer lock a new file.
        self.lock_path = path + ".lock"

    def load(self):
        try:
            with open(self.path, encoding="utf-8") as f:
                return self._read_input(f)
        except FileNotFoundError:
            return None

    def load_for_owner(self, inspected, *, with_text=False):
        """Read only the inspected input, optionally retaining its number tokens (docs/manual/redelivery.md)."""
        def read(f):
            return self._read_input_strict(f, with_text=with_text)

        result = self._read_for_owner(self.path, "pending file", inspected, read)
        return (None, None) if with_text and result is None else result

    def _read_for_owner(self, path, what, inspected, read):
        """Read only the file inspected by the owner command (docs/manual/redelivery.md, "Who runs the commands")."""
        try:
            with open(path, encoding="utf-8", opener=_open_owner_record, newline="" if path == self.path else None) as f:
                opened = os.fstat(f.fileno())
                if inspected is None or not os.path.samestat(inspected, opened):
                    raise ResolveRefused("the {} {} changed; check the adapter's folder".format(what, path))
                # The same device and inode is not enough: a file removed after
                # the lstat may have its inode reused by a FIFO, which
                # O_NONBLOCK would let us read. Only a regular file is read
                # (fail closed, AGENTS.md rule 5).
                if not stat.S_ISREG(opened.st_mode):
                    # A link or a folder never reaches here (O_NOFOLLOW and
                    # open refuse them), so the hint names what can.
                    raise ResolveRefused("{} is not a regular file (a FIFO or a device?): the adapter's files are "
                                         "regular files; check the adapter's folder".format(path))
                return read(f)
        except OSError as err:
            if isinstance(err, FileNotFoundError) and inspected is None and path == self.path:
                return None
            raise ResolveRefused("cannot read the {} {}: {}; check the adapter's folder".format(
                what, path, err)) from err

    def _read_input(self, f):
        try:
            return json.load(f, parse_float=_stated_float)
        except _ReadsAsZero as err:
            raise OutboxInvalid(_reads_as_zero(self.path, err)) from None

    def _read_input_strict(self, f, *, with_text=False):
        """The owner commands' read: also refuses a field stated twice at any depth.

        An owner command settles only an input it can read one way
        (docs/manual/redelivery.md, "Who runs the commands"; fail closed,
        AGENTS.md rule 5). The adapter's own start read keeps its own rules
        (docs/manual/ibkr-adapter.md, "What can go wrong").
        """
        try:
            text = f.read()
            value = json.loads(text, object_pairs_hook=_stated_once, parse_float=_stated_float)
            return (value, text) if with_text else value
        except _StatedTwice as err:
            raise OutboxInvalid(_stated_twice(self.path, err)) from None
        except _ReadsAsZero as err:
            raise OutboxInvalid(_reads_as_zero(self.path, err)) from None

    def save(self, envelope):
        # No fallback encoder: the input is asked for again exactly as it was
        # sent, and the engine refuses a different input under its ID.
        self._write(self.path, envelope)

    def handovers(self):
        """The write-ahead record: each client order ID's mark, one of MARKS or "resend:YYYY-MM-DD".

        Anything else raises HandoverRecordInvalid: a mark the relay does
        not know is never read as no mark, which would send the order again.
        """
        try:
            with open(self.handover_path, encoding="utf-8") as f:
                text = f.read()
        except FileNotFoundError:
            return {}
        except UnicodeDecodeError as err:
            raise HandoverRecordInvalid("{} is not JSON: {}".format(self.handover_path, err)) from None
        marks = _handover_json(text, self.handover_path)
        if not isinstance(marks, dict):
            raise HandoverRecordInvalid("{} holds {}, not an object of marks".format(
                self.handover_path, type(marks).__name__))
        for cid, mark in marks.items():
            if mark not in MARKS and resend_date(mark) is None:
                raise HandoverRecordInvalid("{} marks order {} {!r}, which is none of {}".format(
                    self.handover_path, cid, mark, ", ".join(map(repr, MARKS + (RESEND + "YYYY-MM-DD",)))))
        return marks

    def mark(self, client_order_id, state):
        """Record an order's mark durably, before the call it precedes returns.

        The mark is HANDING_OVER (about to be handed over), SENT (the sender
        returned, or the relay or owner found it at IBKR), NEVER_SENT (a person settled
        an order the sender refused for good, or the order was retired:
        retire_order), AT_BROKER (IBKR shows an order settled never sent:
        _record_at_broker, or the owner's --sent on one, before its later
        steps: _resolve) or "resend:YYYY-MM-DD" (a person allowed it to be
        sent again in that session).
        """
        marks = self.handovers()
        marks[client_order_id] = state
        self._write(self.handover_path, marks)

    def decisions(self):
        """The decisions recorded on the orders the adapter released (record_decision), oldest first.

        Read strictly, by every reader (fail closed, AGENTS.md): a line that
        is not JSON, or not an object with a text client order ID and one of
        RECORDED_DECISIONS, raises HandoverRecordInvalid naming it, so a
        damaged decision is never read past, nor read as no decision.
        """
        try:
            with open(self.decisions_path, encoding="utf-8") as f:
                return self._read_decisions(f)
        except FileNotFoundError:
            return []

    def decisions_for_owner(self, inspected):
        """Read only the decisions inspected by settle-ended-run (docs/manual/redelivery.md, "Who runs the commands")."""
        return self._read_for_owner(self.decisions_path, "decisions file", inspected, self._read_decisions)

    def _read_decisions(self, f):
        try:
            # Numbered as the file's own lines, blank ones included, so
            # a stop names the line the owner finds.
            lines = [(n, line) for n, line in enumerate(f, 1) if line.strip()]
        except UnicodeDecodeError as err:
            raise HandoverRecordInvalid("{} is not JSON: {}".format(self.decisions_path, err)) from None
        decisions = []
        for n, line in lines:
            decision = _handover_json(line, "{} line {}".format(self.decisions_path, n))
            if (not isinstance(decision, dict) or not _is_text(decision.get("client_order_id"))
                    or decision.get("decision") not in RECORDED_DECISIONS):
                raise HandoverRecordInvalid("{} line {} is not a decision as relay.py resolve writes one".format(
                    self.decisions_path, n))
            decisions.append(decision)
        return decisions

    def record_decision(self, decision, *, sent_to=_NOT_INSPECTED):
        """Append one decision durably; the file is kept for the owner and read strictly by decisions.

        decisions' readers are settled_orders, the relay's checks of each
        released order (_settle: _finish_retirement, _found_at_broker), and
        the ended-run commands (resolve_run_ended, settle_ended_run), so a
        line that cannot be read stops the live adapter as well as every
        later resolve and settlement (fail closed, AGENTS.md).

        A decision for the input whose run is recorded (record_run) carries
        that run under "run" unless it names one, so the decisions say which
        run each was made in once the input and its run record are cleared:
        settle_ended_run reads them to tell the run that ended (fail closed,
        AGENTS.md). Owner commands pass the result of run_of_for_owner,
        including None for an absent record. Only the relay reads it here.

        Written whole or not at all: every decision recorded, byte for byte,
        then this one, to a temporary file flushed and renamed over the
        file, so a stop mid-write never leaves a torn line, which decisions
        would refuse at every later start, resolve and settlement (fail
        closed, AGENTS.md). Every writer holds the
        pending file's lock (Relay, resolve, retire, settle_ended_run), so no
        decision is lost between the read and the rename.
        """
        if sent_to is _NOT_INSPECTED:
            sent_to = self.run_of()
        if "run" not in decision and sent_to is not None and sent_to["input_id"] == decision.get("input_id"):
            decision = dict(decision, run=sent_to["run"])
        try:
            with open(self.decisions_path, "rb") as f:
                recorded = f.read()
        except FileNotFoundError:
            recorded = b""
        line = (json.dumps(decision, sort_keys=True, separators=(",", ":")) + "\n").encode("utf-8")
        tmp = self.decisions_path + ".tmp"
        with open(tmp, "wb") as f:
            f.write(recorded + line)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, self.decisions_path)
        self._sync_dir()

    def refusal(self):
        """The order the relay is refusing, as {client_order_id, input_id, reason, unsendable, order}, or None.

        unsendable says whether IBKR can never accept the order as it
        stands, and order is then its release, for the owner's retire
        command. A refusal as the relay wrote one before it recorded either
        reads as not unsendable, with no order. Read strictly (fail closed,
        AGENTS.md): anything but what record_refusal writes raises
        HandoverRecordInvalid.
        """
        try:
            with open(self.refused_path, encoding="utf-8") as f:
                entry = json.load(f)
        except FileNotFoundError:
            return None
        except ValueError as err:
            raise HandoverRecordInvalid("{} is not JSON: {}".format(self.refused_path, err)) from None
        if isinstance(entry, dict) and tuple(sorted(entry)) == REFUSAL_FIELDS:
            entry = dict(entry, unsendable=False, order=None)
        if (not isinstance(entry, dict) or tuple(sorted(entry)) != REFUSAL_SHAPE_FIELDS
                or not all(isinstance(entry[k], str) for k in REFUSAL_FIELDS)
                or not entry["client_order_id"] or not entry["input_id"]
                or not isinstance(entry["unsendable"], bool)
                or entry["unsendable"] != isinstance(entry["order"], dict)
                or entry["order"] is not None and entry["order"].get("client_order_id") != entry["client_order_id"]):
            raise HandoverRecordInvalid("{} is not a refusal as the relay writes one".format(self.refused_path))
        return entry

    def _read_entry(self, path, what):
        try:
            with open(path, encoding="utf-8") as f:
                entry = json.load(f)
        except FileNotFoundError:
            return None
        except ValueError as err:
            raise HandoverRecordInvalid("{} is not JSON: {}".format(path, err)) from None
        if (not isinstance(entry, dict) or tuple(sorted(entry)) != REFUSAL_FIELDS
                or not all(isinstance(entry[k], str) for k in REFUSAL_FIELDS)
                or not entry["client_order_id"] or not entry["input_id"]):
            raise HandoverRecordInvalid("{} is not {} as the relay writes one".format(path, what))
        return entry

    def record_refusal(self, input_id, client_order_id, reason, order=None):
        """Record durably which order of which input the relay is refusing, replacing any earlier refusal.

        order, given only for an order IBKR can never accept as it stands, is
        its release, which the owner's retire command journals.
        """
        self._write(self.refused_path, {"client_order_id": client_order_id, "input_id": input_id,
                                        "reason": reason, "unsendable": order is not None, "order": order})

    def not_handed_over(self):
        """The marked order whose last hand-over the sender said reached nothing, as {client_order_id, input_id, reason}, or None.

        Read strictly (fail closed, AGENTS.md), as refusal is.
        """
        return self._read_entry(self.not_handed_over_path, "a record of an order not handed over")

    def record_not_handed_over(self, input_id, client_order_id, reason):
        """Record durably that the sender handed nothing over for this order of this input."""
        self._write(self.not_handed_over_path, {"client_order_id": client_order_id, "input_id": input_id,
                                                "reason": reason})

    def forget_not_handed_over(self):
        """Remove the record before a hand-over, which may reach the broker."""
        try:
            os.remove(self.not_handed_over_path)
        except FileNotFoundError:
            return
        self._sync_dir()

    def record_run(self, input_id, run, log):
        """Record durably, before the input is first sent, the run it is sent to: run_identity of the log named log."""
        self._write(self.run_path, {"input_id": input_id, "log": log, "run": run})

    def run_of(self):
        """The run the input awaiting its reply was sent to, as {input_id, log, run}, or None.

        Read strictly (fail closed, AGENTS.md): anything but what record_run
        writes raises HandoverRecordInvalid.
        """
        try:
            with open(self.run_path, encoding="utf-8") as f:
                return self._read_run(f)
        except FileNotFoundError:
            return None

    def run_of_for_owner(self):
        """Read the run once under the pending lock, before an owner command changes any record.

        _owner_stat refuses a link, FIFO or folder without opening it.
        _read_for_owner opens without waiting and checks the identity and
        regular-file mode before reading, even if a FIFO took the file's
        place (docs/manual/redelivery.md, "Who runs the commands"). As in
        run_of, an absent record is None. A present record must give a
        valid run ID and a bare log file name. A crash resume can copy
        the run to another file, so the named log need not appear in
        the chain (ADR 0027 section 6).
        """
        inspected = _owner_stat(self.run_path)
        if inspected is None:
            return None
        record = self._read_for_owner(self.run_path, "run record", inspected, self._read_run)
        if not _is_run(record["run"]):
            if record["run"]:
                reason = f"{self.run_path} records a run with leading or trailing whitespace, not a run's identifier"
            else:
                reason = "input {} has no record of the run it was sent to ({} names an empty run)".format(
                    _shown_id(record["input_id"]), self.run_path)
            raise ResolveRefused(
                f"{reason}: this command changed nothing. Check the engine's logs and IBKR before starting")
        if not _is_log_name(record["log"]):
            raise ResolveRefused(
                f"{self.run_path} names log {_shown_name(record['log'], preserve_order_id=False)}, "
                "not a log file name in its directory: this command changed nothing. "
                "Check the engine's logs and IBKR before starting")
        return record

    def _read_run(self, f):
        """The record f holds, exactly as record_run writes it, else HandoverRecordInvalid (fail closed, AGENTS.md)."""
        try:
            text = f.read()
        except ValueError as err:
            raise HandoverRecordInvalid("{} is not JSON: {}".format(self.run_path, err)) from None
        # A field stated twice would let the early settlement stop trust a
        # run the record does not name unambiguously (docs/manual/redelivery.md).
        entry = _handover_json(text, self.run_path)
        if (not isinstance(entry, dict) or tuple(sorted(entry)) != RUN_FIELDS
                or not all(isinstance(entry[k], str) for k in RUN_FIELDS) or not entry["input_id"]):
            raise HandoverRecordInvalid("{} is not a record of the run an input was sent to".format(self.run_path))
        return entry

    def run_ended(self, *, numbered=False):
        """The inputs settled as left by an earlier run (resolve_run_ended), oldest first.

        Each holds the input, and under "outbox" the outbox entries struck
        off with it (IBKR's reports on orders an earlier run released),
        recorded before the settlement. With numbered, pair each entry
        with its physical line number, counting blank lines too.

        Read strictly (fail closed, AGENTS.md): a line that is not exactly
        what record_run_ended writes raises HandoverRecordInvalid, and so
        does one with no recorded run. The adapter records the run an input
        is sent to before it saves the input (record_run), so a settlement
        naming no run is hand-made or another tool's: its place among the
        runs, and so which of an order's statuses is the latest, cannot be
        known, and none is guessed.
        """
        try:
            with open(self.run_ended_path, encoding="utf-8") as f:
                # Numbered as the file's own lines, blank ones included, so
                # a stop names the line the owner finds.
                lines = [(n, line) for n, line in enumerate(f, 1) if line.strip()]
        except FileNotFoundError:
            return []
        except UnicodeDecodeError as err:
            raise HandoverRecordInvalid("{} is not JSON: {}".format(self.run_ended_path, err)) from None
        entries = []
        for n, line in lines:
            entry = _handover_json(line, "{} line {}".format(self.run_ended_path, n))
            # Judged by the fixed cap before anything compares or encodes the
            # line, so the cut-off is never the interpreter's (_json_fault).
            if _json_fault(entry, _RUN_ENDED_DEPTH):
                raise HandoverRecordInvalid("{} line {} nests values more than {} levels deep".format(
                    self.run_ended_path, n, _RUN_ENDED_DEPTH))

            def set_aside_entry(text, n=n):
                # Each quoted text is read, judged by the cap and only then
                # compared as an entry, on that same decoded value: one that
                # does not read, or states a name twice, is not an entry.
                if not isinstance(text, str):
                    return False
                try:
                    quoted = _strict_loads(text)
                except (ValueError, RecursionError):
                    return False
                if _json_fault(quoted, _JSON_DEPTH):
                    raise HandoverRecordInvalid("{} line {} names a set-aside text nested more than {} levels "
                                                "deep".format(self.run_ended_path, n, _JSON_DEPTH))
                return _is_outbox_entry(quoted)

            try:
                # Comparing copies as JSON (_same_json) encodes them again,
                # and json reads deeper nesting than it writes: a line too
                # deeply nested to encode is refused here by number. The
                # checks that follow compare its parts deeper in the stack
                # than this encode, so they are guarded too: no comparison
                # of a line is a traceback (fail closed, AGENTS.md rule 5).
                _canonical_json(entry)
                invalid = (
                    not isinstance(entry, dict)
                    or tuple(sorted(entry)) not in (RUN_ENDED_FIELDS, RUN_ENDED_SET_ASIDE_FIELDS)
                    or "set_aside" in entry and not (isinstance(entry["set_aside"], list) and entry["set_aside"]
                                                     and all(set_aside_entry(t) for t in entry["set_aside"]))
                    or not isinstance(entry["input"], dict) or not _is_text(entry["input"].get("id"))
                    or not isinstance(entry["input"].get("type", ""), str) or entry["refused"] != RUN_ENDED
                    or not all(_is_text(entry[k]) for k in ("at", "reason", "session_date"))
                    or not (entry["run"] is None or isinstance(entry["run"], str))
                    or not isinstance(entry["unsent"], list) or not all(_is_text(c) for c in entry["unsent"])
                    or not isinstance(entry["outbox"], list) or not all(_is_outbox_entry(e) for e in entry["outbox"])
                    or not all(isinstance(e["event_type"], str) for e in entry["outbox"]))
            except RecursionError:
                raise HandoverRecordInvalid("{} line {} is too deeply nested to read as JSON".format(
                    self.run_ended_path, n)) from None
            if invalid:
                raise HandoverRecordInvalid("{} line {} is not a settled input as resolve --run-ended writes "
                                            "one".format(self.run_ended_path, n))
            if not _is_text(entry["run"]):
                raise HandoverRecordInvalid(
                    "{} line {} settles input {} with no recorded run: resolve --run-ended writes the run the "
                    "input was sent to, so the line is not one the adapter wrote; check it before starting "
                    "(docs/manual/redelivery.md)".format(
                        self.run_ended_path, n, _shown_name(entry["input"]["id"], preserve_order_id=False)))
            entries.append((n, entry))
        _check_settlement_ownership(self.run_ended_path, entries)
        return entries if numbered else [entry for _, entry in entries]

    def report_settlement(self, waiting):
        """Return the number of the line settling waiting as a report, preferring one naming set-aside entries, or None.

        Either copy can identify a report, but only the input ID counts
        (docs/manual/redelivery.md, "An interrupted report settlement").
        An input with no text ID can match no settlement, so it is left to
        the replay refusal. An ID the engine would read changed
        (_engine_safe_id) could alias another, so it raises
        HandoverRecordInvalid before the start writes anything (fail
        closed, AGENTS.md rule 5): the input's own ID when it is a report,
        whatever .run-ended holds, and otherwise the input's and every
        line's that could settle it as a report, all lines read before any
        match is returned. Any other unsafe ID is left to the replay
        refusal.
        """
        if not isinstance(waiting, dict) or not _is_text(waiting.get("id")):
            return None
        reports = (LIFECYCLE_TYPE, FILL_TYPE)

        def unsafe(where):
            raise HandoverRecordInvalid(
                "{} has an ID the engine would read changed, so which report it settles cannot be known. Stop "
                "for a person. See docs/manual/redelivery.md. {}".format(where, _START_CHANGED_NOTHING))

        shown = _shown_name(waiting["id"], preserve_order_id=False)
        if waiting.get("type") in reports and not _engine_safe_id(waiting["id"]):
            unsafe("the input awaiting its reply ({})".format(shown))
        first = set_aside = None
        for number, entry in self.run_ended(numbered=True):
            saved = entry["input"]
            if not (waiting.get("type") in reports or saved.get("type") in reports):
                continue
            if not (_engine_safe_id(waiting["id"]) and _engine_safe_id(saved["id"])):
                unsafe("line {} of .run-ended or the input awaiting its reply ({})".format(number, shown))
            if saved["id"] == waiting["id"]:
                # An older file can name set-aside entries on a later line.
                if "set_aside" in entry and set_aside is None:
                    set_aside = number
                if first is None:
                    first = number
        return first if set_aside is None else set_aside

    def record_run_ended(self, entry, text=None):
        """Append one settled input durably; never removed, so it is never sent or journalled again.

        text, when given, is entry already encoded by _run_ended_text, and is
        what is appended: resolve_run_ended encodes the settlement before it
        sets anything aside, so the line written is the one it checked
        (docs/manual/redelivery.md, "Who runs the commands").
        """
        if text is None:
            text = _run_ended_text(entry, self.run_ended_path)
        with open(self.run_ended_path, "a", encoding="utf-8") as f:
            f.write(text + "\n")
            f.flush()
            os.fsync(f.fileno())
        self._sync_dir()

    def never_sent(self):
        """The settlements of orders an ended run released and the adapter never sent (settle_ended_run), oldest first.

        Read strictly (fail closed, AGENTS.md): a line that is not exactly
        what write_never_sent writes raises HandoverRecordInvalid. It is the
        evidence `operator approve -never-sent` reads.
        """
        return self.read_never_sent(repair=False)[0]

    def read_never_sent(self, repair):
        """The settlements, as never_sent reads them, and the torn last line dropped when repair is true, else None.

        A torn last line is a write cut short: the file's last bytes, with
        no line end after them, that are not a settlement. Only with repair,
        and only that line, is it dropped (settle_ended_run writes the file
        whole again under the lock); any other line that is not a
        settlement raises HandoverRecordInvalid (fail closed, AGENTS.md).
        """
        try:
            with open(self.never_sent_path, encoding="utf-8") as f:
                raw = f.read()
        except FileNotFoundError:
            return [], None
        # Numbered as the file's own lines, blank ones included, so a stop
        # names the line the owner finds.
        segments = raw.split("\n")
        torn = None
        if repair and segments[-1].strip():
            # Only the last segment, with no line end after it, can be a
            # write cut short; a damaged line that ends is evidence and is
            # refused below, never dropped (fail closed, AGENTS.md).
            try:
                self._settlement(len(segments), segments[-1])
            except HandoverRecordInvalid:
                torn = segments.pop()
        lines = [(n, line) for n, line in enumerate(segments, 1) if line.strip()]
        return [self._settlement(n, line) for n, line in lines], torn

    def _settlement(self, n, line):
        try:
            entry = json.loads(line)
        except ValueError as err:
            raise HandoverRecordInvalid("{} line {} is not JSON: {}".format(self.never_sent_path, n, err)) from None
        if (not isinstance(entry, dict) or tuple(sorted(entry)) != NEVER_SENT_FIELDS
                or not all(_is_text(entry[k]) for k in ("evidence", "input_id", "log", "run"))
                or not isinstance(entry["retirement"], dict)
                or not _quantity_fields(entry["retirement"], NEVER_SENT_RETIREMENT_FIELDS)
                or not _is_text(entry["retirement"]["client_order_id"])):
            raise HandoverRecordInvalid("{} line {} is not a settlement as settle-ended-run writes one".format(
                self.never_sent_path, n))
        return entry

    def write_never_sent(self, entries):
        """Write the settlements, one line each, whole: a temporary file flushed, then renamed over the file.

        A stop mid-write leaves the file as it was, never a torn line
        (fail closed, AGENTS.md).
        """
        text = "".join(_encoded(e, self.never_sent_path, e.get("input_id"), sort_keys=True,
                                separators=(",", ":")) + "\n" for e in entries)
        tmp = self.never_sent_path + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            f.write(text)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, self.never_sent_path)
        self._sync_dir()

    def settled_orders(self):
        """The orders the adapter's own durable records settle, as a SettledOrders (run_logs reads it).

        ended holds each client order ID whose last recorded decision
        settles it as never sent (--never-sent, --not-handed-over or a
        retirement), that
        the hand-over record marks never sent, that a run-ended settlement
        left unsent, or that a cancellation or refusal settled at such a
        settlement ends (the input it settled, or an outbox entry struck off
        with it); fills each fill settled there. A report settled there is
        in no engine's log, so only these records end such an order. An
        order left unsent at a run-ended settlement is every order its
        input's reply released that the hand-over record did not mark sent:
        one marked handing-over may have reached IBKR, and if IBKR still
        shows it once its run is left out of the chain, reconciliation stops
        on it ("no order the engine released explains"). Every record is
        read strictly, as handovers and run_ended read theirs (fail closed,
        AGENTS.md): a decision line that is not as decisions reads one
        raises HandoverRecordInvalid, so a damaged later decision never
        leaves an earlier one settling its order. So does a settled report
        at a version the adapter never wrote (report_versions): what it says
        ends no order and counts no share.

        An order the hand-over record marks AT_BROKER is never in ended,
        whatever any other record says: the mark is IBKR's word (the relay
        found it showing the order, or the owner's --sent, which marks it
        first, before its decision, so a stop between the two leaves the
        last decision still reading never sent or retired), and an order
        IBKR shows is never read as ended by the adapter's records (ADR
        0026, amended 2026-10-22, "The adapter"; fail closed, AGENTS.md).
        """
        last = {}
        for decision in self.decisions():
            last[decision["client_order_id"]] = decision["decision"]
        ended = {cid for cid, decision in last.items()
                 if decision in (DECIDE_NEVER_SENT, DECIDE_NOT_HANDED_OVER, DECIDE_RETIRED)}
        marks = self.handovers()
        ended |= {cid for cid, mark in marks.items() if mark == NEVER_SENT}
        fills = {}
        for entry in self.run_ended():
            ended.update(entry["unsent"])
            settled = entry["input"]
            reports = [(settled["id"], settled.get("type"), settled.get("schema_version"), settled.get("payload"))]
            reports += [(struck["id"], struck["event_type"], struck["schema_version"], struck["payload"])
                        for struck in entry["outbox"]]
            for input_id, event_type, version, payload in reports:
                unread = report_versions.problem(input_id, event_type, version, payload)
                if unread:
                    raise HandoverRecordInvalid("{} cannot be read: {}".format(self.run_ended_path, unread))
                cid = payload.get("client_order_id") if isinstance(payload, dict) else None
                if not _is_text(cid):
                    continue
                if event_type == LIFECYCLE_TYPE and payload.get("status") in LIFECYCLE_TERMINAL:
                    ended.add(cid)
                elif (event_type == FILL_TYPE and _is_text(payload.get("fill_id"))
                      and _is_count(payload.get("quantity"))):
                    fills[payload["fill_id"]] = (cid, shares(payload["quantity"], payload.get("quantity_scale", 0)))
        ended -= {cid for cid, mark in marks.items() if mark == AT_BROKER}
        return SettledOrders(frozenset(ended), fills)

    def acknowledged_corrections(self):
        """The owner's acknowledged corrections: each correction's execId to the execId it corrects.

        Read strictly (fail closed, AGENTS.md): a line that is not exactly
        what acknowledge_correction writes raises HandoverRecordInvalid.
        """
        try:
            with open(self.corrections_path, encoding="utf-8") as f:
                # Numbered as the file's own lines, as decisions numbers them.
                lines = [(n, line) for n, line in enumerate(f, 1) if line.strip()]
        except FileNotFoundError:
            return {}
        acknowledged = {}
        for n, line in lines:
            try:
                entry = json.loads(line)
            except ValueError as err:
                raise HandoverRecordInvalid("{} line {} is not JSON: {}".format(self.corrections_path, n, err)) from None
            if (not isinstance(entry, dict) or tuple(sorted(entry)) != CORRECTION_FIELDS
                    or not all(isinstance(entry[k], str) and entry[k] for k in CORRECTION_FIELDS)
                    or acknowledged.get(entry["exec_id"], entry["corrects"]) != entry["corrects"]):
                raise HandoverRecordInvalid("{} line {} is not an acknowledged correction as "
                                            "acknowledge-correction writes one".format(self.corrections_path, n))
            acknowledged[entry["exec_id"]] = entry["corrects"]
        return acknowledged

    def acknowledged_late_fills(self):
        """The owner's acknowledged late fills: each execId to the client order ID of the order it followed.

        Read strictly (fail closed, AGENTS.md): a line that is not exactly
        what acknowledge_late_fill writes raises HandoverRecordInvalid.
        """
        from reports import check_late_fills
        try:
            with open(self.late_fills_path, encoding="utf-8") as f:
                # Numbered as the file's own lines, as decisions numbers them.
                lines = [(n, line) for n, line in enumerate(f, 1) if line.strip()]
        except FileNotFoundError:
            return {}
        acknowledged = {}
        for n, line in lines:
            try:
                entry = json.loads(line)
            except ValueError as err:
                raise HandoverRecordInvalid("{} line {} is not JSON: {}".format(self.late_fills_path, n, err)) from None
            valid = (isinstance(entry, dict) and tuple(sorted(entry)) == LATE_FILL_FIELDS
                     and all(isinstance(entry[k], str) and entry[k] for k in LATE_FILL_FIELDS)
                     and acknowledged.get(entry["exec_id"], entry["after"]) == entry["after"])
            if valid:
                try:
                    check_late_fills({entry["exec_id"]: entry["after"]})
                except ValueError:
                    valid = False
            if not valid:
                raise HandoverRecordInvalid("{} line {} is not an acknowledged late fill as "
                                            "acknowledge-late-fill writes one".format(self.late_fills_path, n))
            acknowledged[entry["exec_id"]] = entry["after"]
        return acknowledged

    def record_late_fill(self, entry):
        """Append one acknowledged late fill durably; never removed, as IBKR's execution IDs are never reused."""
        with open(self.late_fills_path, "a", encoding="utf-8") as f:
            f.write(json.dumps(entry, sort_keys=True, separators=(",", ":")) + "\n")
            f.flush()
            os.fsync(f.fileno())
        self._sync_dir()

    def record_correction(self, entry):
        """Append one acknowledged correction durably; never removed, as IBKR's execution IDs are never reused."""
        with open(self.corrections_path, "a", encoding="utf-8") as f:
            f.write(json.dumps(entry, sort_keys=True, separators=(",", ":")) + "\n")
            f.flush()
            os.fsync(f.fileno())
        self._sync_dir()

    def clear(self):
        """Remove the input, then its write-ahead record, then the records of any order refused or not handed over for it, and of its run.

        In that order: a stop between the two leaves marks for orders whose
        input is settled, which are harmless since a client order ID names one
        order; the other order would leave an input to settle again with no
        record of what was handed over.
        """
        for path in (self.path, self.handover_path, self.refused_path, self.not_handed_over_path, self.run_path):
            try:
                os.remove(path)
            except FileNotFoundError:
                continue
            self._sync_dir()

    def _write(self, path, value):
        ident = value.get("input_id", value.get("id")) if isinstance(value, dict) else None
        text = _encoded(value, path, ident if isinstance(ident, str) else None, separators=(",", ":"))
        tmp = path + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            f.write(text)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, path)
        self._sync_dir()

    def _sync_dir(self):
        fd = os.open(os.path.dirname(os.path.abspath(self.path)), os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)


class Relay:
    """Exchanges inputs with the engine and sends each released order once.

    connect returns an engine client whose decide(envelope) returns the reply
    envelope or raises EngineUnavailable. sender has check(request), which
    raises for any request its send would refuse, and send(request); the
    relay calls check before it marks the order and send after (TypeError at
    construction for a sender without both).
    broker_orders returns IBKR's open orders and executions
    (orders.BrokerOrders, as orders.collect_broker_orders builds it); an
    open order or execution in either list carrying a released order's client
    order ID means the broker already has that order. It is also read
    afresh for each queued retirement before it is sent
    (check_queued_retirement), so it must raise NotConnected, NotReconciled
    or BrokerOrdersIncomplete, never return, for a read not made in full on
    a link reconciled and unchanged through it (ADR 0025 point 5; ADR 0026,
    note of 2026-12-26). to_request maps a
    released order's payload and the session it was released in (its
    input's recorded_at as a New York date, None when that cannot be read;
    docs/manual/paper-trading.md, "A paper day")
    to an OrderRequest; it need refuse nothing the sender's check refuses.
    reconnects bounds how often one exchange reconnects and
    asks again before EngineUnavailable reaches the caller; any other
    failure of decide (the engine's refusal, an input too large to send)
    reaches the caller at once, with the input kept awaiting its reply, and
    is never retried. settled, when
    given, is called with each input once its reply has been acted on and
    before the input awaiting its reply is cleared (the loop strikes it off
    its outbox there), so a stop between the two leaves the input awaiting
    its reply, never an outbox entry no input awaiting a reply accounts
    for. today returns the session's date (New York), against which a resend permission is
    checked. released_session (ReleasedSessions on the engine's durable log)
    dates the orders an order report releases by the session of the order
    it ends (_order_session); without it they have no session and are
    never sent. limit_check, required, is called with each released order,
    every release of its reply and the input whose reply it is (the
    envelope sent, whose sequence and event_time the check values the
    order at) before the order is marked (and before it is built, except
    that an order a fill or terminal report released is built and put to
    the sender's check first, so one whose session is over is retired as
    session over, never refused here: ADR 0026, release-dating note of
    2026-12-11; one the limit check itself has already refused, for that
    input, is checked here first again, so it stays stopped until the owner
    retires it, and a later failure that is no refusal of the order never
    replaces that refusal; a refusal record that cannot be read stops every
    input and is never replaced or removed), and
    raises limits.LimitRefused (an UnsendableOrder) for one outside a hard
    limit: the relay then stops at that order as for any order IBKR can
    never accept (ADR 0026 point 3, "how the adapter's check is built";
    docs/manual/momentum.md, "The hard limits in plain words"), or
    limits.ConfigurationUnusable when the engine's configuration cannot be
    used, recorded as a refusal for another cause than the order's shape, so
    it is fixed and the adapter started again, never retired. UNCHECKED, by
    name only, leaves the check out; None or no value is a TypeError. Each relay takes its own exclusive lock on the pending file at
    construction and holds it until close (PendingInUse if the lock file is
    unsafe or another relay or resolve has it, in this process or another); once closed it raises
    PendingInUse rather than connect to the engine, ask it, edit the record
    or send (a sender's own HandoverUnconfirmed still reaches the caller). close_timeout (a finite
    number of seconds greater than zero and at most MAX_CLOSE_TIMEOUT (24
    hours); other values raise ValueError) bounds how long close waits for
    the step in flight; a close that times out raises
    RelayCloseTimeout and keeps the lock, leaving the relay open.
    """

    def __init__(self, connect, sender, pending, broker_orders, to_request, reconnects=1, today=None,
                 close_timeout=CLOSE_TIMEOUT, settled=None, now=None, released_session=None, *, limit_check):
        _positive_seconds("close_timeout", close_timeout)
        if limit_check is not UNCHECKED and not callable(limit_check):
            raise TypeError("the relay's limit_check must be the limit check, or UNCHECKED by name: no order is sent "
                            "unchecked by default")
        if not callable(getattr(sender, "check", None)) or not callable(getattr(sender, "send", None)):
            raise TypeError("the relay's sender must have check and send: it asks check before every mark")
        try:
            self._held = _lock(pending.lock_path)
        except ResolveRefused as err:
            raise PendingInUse(str(err)) from err
        if self._held is None:
            raise PendingInUse("{} is held by another adapter or by relay.py resolve".format(pending.path))
        self._today = today or _session_today
        self._now = now or _utc_now
        self._connect = connect
        self._sender = sender
        self._pending = pending
        self._broker_orders = broker_orders
        self._to_request = to_request
        self._released_session = released_session
        self._limit_check = limit_check
        self._reconnects = reconnects
        self._settled = settled
        self._engine = None
        self._sent = set()
        # Serialises close against each step that edits the record or sends (the
        # save, the marks around a send, the clear), so the lock is never released while an order is going out
        # (resolve could otherwise settle it concurrently). Reentrant: a send
        # callback may close its own relay.
        self._step = threading.RLock()
        self._close_timeout = close_timeout
        _register_writer(self._held)

    def close(self, timeout=None):
        """Release the pending file, as the adapter stopping does; the closed relay edits and sends nothing more.

        Safe from any thread: it waits for the step in flight (an order's
        hand-over and its marks, or one edit of the record) to finish before
        it releases the lock, so it waits on the sender for as long as the
        sender runs. It waits at most timeout seconds (the relay's
        close_timeout when None) and then raises RelayCloseTimeout, leaving
        the relay open and holding the pending file, so a supervisor can
        decide what to do. The connection to the engine is closed too: the
        engine takes one connection at a time (cmd/engine), so the next
        adapter's start is never refused for this one's.
        """
        wait = self._close_timeout if timeout is None else _positive_seconds("timeout", timeout)
        if not self._step.acquire(timeout=wait):
            raise RelayCloseTimeout("close waited {} s for the step in flight (the sender, or an edit of {}) and "
                                    "gave up; the relay is still open and holds the pending file".format(
                                        wait, self._pending.path))
        try:
            if self._held is not None:
                _close_writer(self._held)
                self._held = None
            engine, self._engine = self._engine, None
            if engine is not None and hasattr(engine, "close"):
                engine.close()
        finally:
            self._step.release()

    def connect_engine(self):
        """Open the connection to the engine now, as the first exchange would; EngineUnavailable if none listens."""
        self._connected()

    def holds(self):
        """Whether this relay still holds the adapter's exclusive lock on the pending file (until close)."""
        return self._held is not None

    def exchange(self, envelope):
        """Send one input and act on its reply, after settling any input still awaiting one."""
        waiting = self._pending.load()
        if waiting is not None:
            if waiting.get("id") != envelope.get("id"):
                self._settle(waiting)
            elif (_canonical(waiting, self._pending.path)
                  != _canonical(envelope, self._pending.path)):
                self._settle(waiting)
                raise InputChanged("input {} was retried with other content; the saved original was settled and "
                                   "this copy is refused".format(envelope.get("id")))
        return self._settle(envelope)

    def _require_held(self):
        if self._held is None:
            raise PendingInUse("this relay was closed and no longer holds {}; it edits and sends nothing".format(
                self._pending.path))

    def check_queued_retirement(self, entry):
        """Check queued retirement entry at IBKR just before it is sent, with no input awaiting its reply.

        ADR 0026, amended 2026-10-22, "The adapter", and its note of
        2026-12-26: no retirement of an order IBKR shows under its tag
        reaches the engine, at send time as at queue time. In order: an
        entry that is not a retirement as retire_order queues one raises
        OutboxInvalid; the relay's own record is read
        (_queued_retirement_record), and where it already says IBKR showed
        the order the relay stops at it (NeverSentAtBroker) with no read and
        no write made twice; otherwise IBKR's open orders and executions are
        read afresh through broker_orders, which holds the retirement unsent
        (NotConnected, NotReconciled, BrokerOrdersIncomplete) unless the read
        is complete on a link reconciled and unchanged through it (ADR 0025
        point 5). If IBKR shows the order's tag, it is recorded at the broker
        (_record_found_at_broker), the entry is kept, unsent, and the relay
        stops at it: every later start reaches it first and stops again
        until the owner's --sent strikes it off. Returns when the entry may
        be sent. The read is made outside the step lock, and every write
        under it, as _settle does.
        """
        if not _is_queued_retirement(entry):
            raise OutboxInvalid(
                "the outbox entry {} is named or typed as a retirement but is not one as the relay queues it; it is "
                "neither sent nor struck off: leave the adapter stopped, change no file, and give this message to "
                "the developer (docs/manual/ibkr-adapter.md)".format(entry.get("id")))
        cid = entry["payload"]["client_order_id"]
        with self._step:
            self._require_held()
            found, retiring = _queued_retirement_record(self._pending, entry)
            if found == "at-broker":
                _record_found_at_broker(self._pending, cid, retiring, self._now(), self._today())
        if found != "read":
            raise NeverSentAtBroker(cid, on_record=True)
        if cid in _tags(self._broker_orders()):
            with self._step:
                self._require_held()
                _record_found_at_broker(self._pending, cid, retiring, self._now(), self._today())
            raise NeverSentAtBroker(cid)

    def _settle(self, envelope):
        # A refusal record that cannot be read stops every input before
        # anything is saved, sent or settled, so it is never replaced by a
        # new refusal nor removed when the input is cleared (ADR 0026, note
        # of 2026-12-12, item 4; fail closed, AGENTS.md).
        self._pending.refusal()
        with self._step:
            self._require_held()
            self._pending.save(envelope)
        reply = self._ask(envelope)
        marks = self._pending.handovers()
        broker = None
        releases = list(released_orders(reply))
        for order in releases:
            cid = order["client_order_id"]
            mark = marks.get(cid)
            if cid in self._sent or mark == SENT:
                continue
            if broker is None:
                broker = _tags(self._broker_orders())
            if mark == AT_BROKER or mark in (None, NEVER_SENT) and _found_at_broker(
                    self._pending, cid, envelope.get("id")):
                # The relay found IBKR showing it before a stop: whatever
                # IBKR shows now, it was sent, so the record is finished
                # (_record_at_broker) and only the owner's --sent lifts the
                # stop (fail closed, AGENTS.md).
                with self._step:
                    self._require_held()
                    _record_at_broker(self._pending, cid, envelope.get("id"), self._now(), self._today())
                raise NeverSentAtBroker(cid)
            if mark is None:
                # A retirement a stop left unmarked is finished before the
                # order could be judged sendable again: the engine is told it
                # was never sent, so it never is. Finished under the step, as
                # every edit of the record is, so never after close released
                # the lock (Relay.close), and judged on what IBKR shows first.
                with self._step:
                    self._require_held()
                    if _finish_retirement(self._pending, order, envelope.get("id"), self._now(), self._today(),
                                          cid in broker):
                        mark = AT_BROKER if cid in broker else NEVER_SENT
            if mark == AT_BROKER:
                # IBKR showed it: only the owner's --sent lifts the stop.
                raise NeverSentAtBroker(cid)
            if mark == NEVER_SENT:
                # Honoured only once IBKR shows no order or execution under
                # its tag: the settlement says it never left the process.
                # The broker's word is recorded first, under the step, so no
                # later settlement reads the order as never sent.
                if cid in broker:
                    with self._step:
                        self._require_held()
                        _record_at_broker(self._pending, cid, envelope.get("id"), self._now(), self._today())
                    raise NeverSentAtBroker(cid)
                continue
            if cid in broker:
                # Except for orders settled as never sent, mark every order
                # IBKR shows as sent (unmarked, handing over or holding a
                # resend permission). A later order can stop this reply and
                # a cancellation can hide the match on restart
                # (docs/manual/redelivery.md, "What it does").
                with self._step:
                    self._require_held()
                    self._pending.mark(cid, SENT)
                self._sent.add(cid)
                continue
            if mark == HANDING_OVER:
                raise HandoverUnconfirmed(cid)
            if mark is not None:
                allowed_on, today = resend_date(mark), self._today()
                if allowed_on != today:
                    with self._step:
                        self._require_held()
                        self._pending.mark(cid, HANDING_OVER)
                    raise ResendExpired(cid, allowed_on, today)
            # Built and checked by the sender before the mark: a request that
            # cannot be built, or that the sender would refuse, never reaches
            # the sender's send, so it leaves no mark to stop a restart.
            # An order a report released is built and put to the sender's
            # session test first: one whose ended order's session is over
            # (an end-of-day cancel first received after midnight, at a
            # weekend or on a holiday) is retired session over and the relay
            # goes on, never stopped by the limit check, which dates that
            # report by its receipt (ADR 0026, release-dating note of
            # 2026-12-11). Only an order the limit check itself has already
            # refused, for this input, skips that first test: the limit
            # check runs first again, so a restart after its session stops
            # at the same order and pages again until the owner retires it,
            # never retiring it session over and losing the limit it was
            # refused under (ADR 0026, note of 2026-12-12, item 4;
            # docs/manual/operator.md, "Retiring an order the adapter can
            # never send"). Any other recorded refusal keeps the session
            # test first. The record is read strictly before every input
            # (_settle) and again here for every order put to the checks,
            # before the refusal handler below, so one that cannot be read
            # stops every start and is never replaced (fail closed,
            # AGENTS.md). The limit check still runs before every mark, and
            # the sender's check after it, the last before the hand-over.
            reported = _reported_order(envelope) is not None
            limit_refused = _limit_refusal_recorded(self._pending, cid, envelope.get("id"))
            try:
                request = None
                if reported and not limit_refused:
                    request = self._to_request(order, _order_session(envelope, self._released_session))
                    self._sender.check(request)
                if self._limit_check is not UNCHECKED:
                    self._limit_check(order, releases, envelope)
                if request is None:
                    request = self._to_request(order, _order_session(envelope, self._released_session))
                self._sender.check(request)
            except SessionOver as err:
                # Its session is over, so it is never sent: retired here,
                # without the owner (the owner's decision of 2026-10-22).
                with self._step:
                    self._require_held()
                    retire_order(self._pending, order, RETIRED_SESSION_OVER, str(err), RETIRED_BY_ADAPTER,
                                 self._now(), self._today(), envelope.get("id"))
                continue
            except Exception as err:
                # Recorded so the owner can settle this order, and only this
                # one: one IBKR can never accept is the owner's to retire.
                unsendable = isinstance(err, UnsendableOrder)
                if limit_refused and not unsendable:
                    # The limit check's refusal of this order stays the
                    # record: any failure on it, from any step of the try
                    # above, that is no refusal of the order (a configuration
                    # the limit check cannot use, an engine log it cannot
                    # read, a sender's check that fails after the limit check
                    # passes, such as a link fault) never replaces it, so the
                    # next start still runs that check first and the owner
                    # still reads the limit it was refused under (ADR 0026,
                    # note of 2026-12-12, item 4; fail closed, AGENTS.md).
                    raise
                with self._step:
                    self._require_held()
                    self._pending.record_refusal(envelope.get("id"), cid, str(err),
                                                 order=_plain(order) if unsendable else None)
                if unsendable:
                    raise OrderUnsendable(cid, self._pending.path, err) from err
                raise
            with self._step:
                self._require_held()
                self._pending.forget_not_handed_over()
                self._pending.mark(cid, HANDING_OVER)
                try:
                    self._sender.send(request)
                except HandoverUnconfirmed as err:
                    # The sender's own word that nothing reached the broker:
                    # recorded so the owner can settle the order truthfully on
                    # a later day, when a resend is refused. A send that
                    # closed its own relay released the lock, so nothing is
                    # recorded: the mark stays, and the sender's error, which
                    # names the order to check, is what is raised either way
                    # (docs/manual/redelivery.md).
                    if err.handed_over is False and self.holds():
                        self._pending.record_not_handed_over(envelope.get("id"), cid, str(err))
                    raise
                self._require_held()
                self._pending.mark(cid, SENT)
            self._sent.add(cid)
        with self._step:
            self._require_held()
            if self._settled is not None:
                self._settled(envelope)
            self._pending.clear()
        return reply

    def _connected(self):
        """The connection to the engine, opened if there is none; PendingInUse, with none left open, once closed.

        Opened outside the step, so close never waits on the engine: one
        opened while the relay was being closed is closed here, since close
        could not see it and the engine takes one at a time (cmd/engine).
        One caller at a time, as exchange has (the loop's one thread): only
        close may run beside it. Two callers could each open a connection,
        and the first kept would be dropped unclosed.
        """
        with self._step:
            self._require_held()
            if self._engine is not None:
                return self._engine
        engine = self._connect()
        with self._step:
            if self._held is None and hasattr(engine, "close"):
                engine.close()
            self._require_held()
            self._engine = engine
        return engine

    def _ask(self, envelope):
        for attempt in range(self._reconnects + 1):
            # Outside the try: a closed relay's PendingInUse is no failure of
            # the engine's, so it is never answered by a reconnect.
            engine = self._connected()
            try:
                return engine.decide(envelope)
            except EngineUnavailable:
                self._engine = None
                # Closed during the ask: its own refusal, the engine's failure kept as its context.
                self._require_held()
                if attempt == self._reconnects:
                    raise
        raise AssertionError("unreachable")


def _limit_refusal_recorded(pending, client_order_id, input_id):
    """Whether the pending record holds the hard-limit check's refusal of this order of this input (read strictly, as refusal is).

    The check's refusal of an order is an unsendable one whose reason
    begins LIMIT_REFUSAL_PREFIX (ADR 0026 point 3). A configuration the
    check could not use carries that prefix too but is not unsendable: the
    file is at fault, never the order, so it does not count.
    """
    refusal = pending.refusal()
    return (refusal is not None and refusal["client_order_id"] == client_order_id
            and refusal["input_id"] == input_id and refusal["unsendable"]
            and refusal["reason"].startswith(LIMIT_REFUSAL_PREFIX))


def resend_date(mark):
    """The session date of a resend permission, or None when the mark is not one in the shape resolve writes."""
    if not isinstance(mark, str) or RESEND_SHAPE.fullmatch(mark) is None:
        return None
    text = mark[len(RESEND):]
    try:
        allowed_on = date.fromisoformat(text)
    except ValueError:
        return None
    return allowed_on if allowed_on.isoformat() == text else None


def _session_today():
    return datetime.now(SESSION_ZONE).date()


def _lock(path, *, owner=None, inspected=None):
    """Lock the pending file exclusively, returning its lock descriptor or None on contention.

    Only a single regular file may serve as the lock (docs/manual/ibkr-adapter.md,
    "Every stop, and the command that settles it"). Owner commands also pass
    the required owner and any lock they inspected before opening it
    (docs/manual/redelivery.md, "Who runs the commands").
    """
    try:
        fd = os.open(path, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
    except OSError as err:
        raise ResolveRefused("cannot open the lock {} as a regular file: {}; check the adapter's "
                             "folder".format(path, err)) from err
    try:
        opened = os.fstat(fd)
        if not stat.S_ISREG(opened.st_mode):
            raise ResolveRefused("the lock {} is not a regular file; check the adapter's folder".format(path))
        if owner is not None and opened.st_uid != owner:
            raise ResolveRefused("the lock {} is not a regular file the owner of the adapter's files holds: "
                                 "check the adapter's folder".format(path))
        if inspected is not None and not os.path.samestat(inspected, opened):
            raise ResolveRefused("the lock {} changed; check the adapter's folder".format(path))
        if opened.st_nlink != 1:
            raise ResolveRefused("the lock {} does not have exactly one hard link; check the adapter's "
                                 "folder".format(path))
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        # flock protects only the opened inode. The other caller could
        # already hold a replacement at the path, and the file's owner must
        # be the one it had when opened (AGENTS.md rule 5).
        _lock_intact(fd, path, owner=opened.st_uid)
    except BlockingIOError:
        os.close(fd)
        return None
    except BaseException:
        os.close(fd)
        raise
    return fd


def _lock_intact(fd, path, *, owner=None):
    """Raise ResolveRefused unless path is still the one regular file fd locks, with one link (and owner's, if given).

    flock holds an inode, not a path: a lock removed or replaced while it
    was being taken lets another caller lock the file now at the path. A
    second hard link or another owner breaks the single-file rule. _lock
    checks both the locked descriptor and the path once the flock is held
    and refuses to start (docs/manual/ibkr-adapter.md, "Every stop, and the
    command that settles it"; fail closed, AGENTS.md rule 5).
    """
    held = os.fstat(fd)
    current = _owner_stat(path)
    if (current is None or not os.path.samestat(current, held)
            or current.st_nlink != 1 or held.st_nlink != 1
            or owner is not None and (current.st_uid != owner or held.st_uid != owner)):
        raise ResolveRefused("the lock {} changed; check the adapter's folder".format(path))


def _tags(broker):
    """Every tag IBKR's open orders and executions carry, under any client ID."""
    return {r.client_order_id for r in list(broker.open_orders) + list(broker.executions)}


def _canonical(envelope, path=None):
    """An input's content, independent of key order, for telling a retry from a changed input.

    With path, the file the input was read from, an input holding NaN or an
    infinity (a pending file edited by hand) is FileNotEncodable, naming path
    and the input; without it, the ValueError the encoder raises.
    """
    if path is None:
        return json.dumps(envelope, sort_keys=True, separators=(",", ":"), allow_nan=False)
    return _encoded(envelope, path, envelope.get("id"), sort_keys=True, separators=(",", ":"))


def released_orders(reply):
    """The released orders a reply carries that are to be sent, in emission order, as a list.

    The whole reply is checked first: its payload is an object holding a
    decisions list, each decision is a JSON object with a non-empty text
    type, and each release, dry-run ones too, passes _release_fault.
    Anything else raises EngineUnavailable, naming the input and, for
    a bad decision, its position. Until the whole reply passes, no order
    is handed over and the input stays awaiting its reply (fail closed,
    AGENTS.md; docs/manual/ibkr-adapter.md, "Every stop, and the command that
    settles it").
    """
    payload = reply.get("payload")
    decisions = payload.get("decisions") if isinstance(payload, dict) else None
    if not isinstance(decisions, list):
        raise EngineUnavailable(
            "the engine's reply to input {} carries no decisions list the adapter can read. No order of this reply "
            "is sent and the input stays awaiting its reply (docs/manual/ibkr-adapter.md)".format(
                reply.get("causation_id")))
    for n, decision in enumerate(decisions, 1):
        if not isinstance(decision, dict) or not _is_text(decision.get("type")):
            fault = ("must have a non-empty text type" if isinstance(decision, dict) else
                     f"is not a JSON object ({type(decision).__name__})")
            raise EngineUnavailable(
                "the engine's reply to input {}: decision {} of {} {}. No order of this "
                "reply is sent and the input stays awaiting its reply: the engine and the adapter must be builds "
                "of the same release (docs/manual/ibkr-adapter.md)".format(
                    reply.get("causation_id"), n, len(decisions), fault))
        if decision.get("type") != RELEASED:
            continue
        fault = _release_fault(decision)
        if fault is not None:
            raise EngineUnavailable(
                "the engine's reply to input {} holds a {} decision {!r} (decision {} of {}) the adapter cannot read: "
                "{}. No order of this reply is sent and the input stays awaiting its reply: the engine and the "
                "adapter must be builds of the same release (docs/manual/ibkr-adapter.md)".format(
                    reply.get("causation_id"), RELEASED, decision.get("id"), n, len(decisions), fault))
    return [d["payload"] for d in decisions if d.get("type") == RELEASED and d["payload"]["send"] is True]


def _release_fault(decision):
    """Why a risk.order.released decision fails the relay's check before any hand-over, or None when it passes.

    Only these are checked, the rest of the release being left to the
    sender's and the limit check's own checks: its payload is a JSON
    object; its schema version is a whole number (never a bool) among the
    versions the engine reads (RELEASED_WHOLE_VERSIONS,
    RELEASED_FRACTIONAL_VERSION); its quantity_scale agrees with that
    version as internal/event quantitySchema requires (version 4 exactly
    when the scale is 10000; an unknown scale never falls back to whole
    shares); send is a boolean; and a release to be sent names its client
    order ID in non-empty text. A quantity_scale of null is refused, though
    Go's decoder reads it as 0: the engine never writes one (it omits a
    zero scale), so it is taken as no reply of the engine's (fail closed,
    AGENTS.md).
    """
    version, payload = decision.get("schema_version"), decision.get("payload")
    if not isinstance(payload, dict):
        return "its payload is not a JSON object"
    if type(version) is not int or version not in RELEASED_WHOLE_VERSIONS + (RELEASED_FRACTIONAL_VERSION,):
        return "its schema version {!r} is none the adapter reads (versions {} in whole shares, {} with " \
               "quantity_scale {})".format(version, ", ".join(map(str, RELEASED_WHOLE_VERSIONS)),
                                           RELEASED_FRACTIONAL_VERSION, SCALE)
    scale = payload.get("quantity_scale", 0)
    if not valid_scale(scale) or (version == RELEASED_FRACTIONAL_VERSION) != (scale != 0):
        return "its schema version {} and quantity_scale {!r} disagree (version {} exactly when the scale is " \
               "{})".format(version, scale, RELEASED_FRACTIONAL_VERSION, SCALE)
    if "send" not in payload:
        return "it states no send"
    if type(payload["send"]) is not bool:
        return "its send is {!r}, not true or false".format(payload["send"])
    if payload["send"] and not _is_text(payload.get("client_order_id")):
        return "it is to be sent but its client order ID {!r} is not text".format(payload.get("client_order_id"))
    return None


def resolve(pending, client_order_id, decision, reason, today=None, engine_log_path=None):
    """Settle a stopped hand-over: mark it sent, allow it to be sent again in today's session only, or never sent.

    not-handed-over settles, as never sent, an order the record marks
    HANDING_OVER whose last hand-over the relay recorded its sender said
    reached nothing (PendingInput.not_handed_over), for the input awaiting
    its reply; any other mark, no such record, a record for another order or
    input, or no input awaiting a reply refuses it. It is accepted on any
    day: the owner checks IBKR's order history first, and the relay passes
    over the order, as any never-sent one, only while IBKR shows nothing
    under its tag.

    never-sent settles an order the sender refused for good: the record
    holds no mark for it (it was never handed over), an input awaits its
    reply, and the order is the one the relay recorded it is refusing for
    that input; any mark, no input awaiting a reply, or any other order
    refuses it. It is kept as a refusal with its reason, and the relay
    passes over the order while IBKR shows nothing under its tag. A
    never-sent order IBKR shows after all may be marked sent.
    If the strike cannot take the outbox lock, OutboxLockError reports
    the standing AT_BROKER mark and sent finding. Retirements remain
    queued. After investigation the same decision finishes the strike
    and final SENT mark without a duplicate finding.

    Refuses (ResolveRefused, nothing changed) when run as root or as any user but the one
    that owns the adapter's files (`sudo -u ti-trader` on the server),
    while an adapter holds the
    pending file, an order the record does not hold or does not mark
    HANDING_OVER or a resend permission (a SENT mark cannot be undone),
    an unknown decision, an empty reason, a resend of
    an order already allowed one, and a resend of an order not committed in
    today's session. Before any mark or decision, PendingInput.run_of_for_owner
    refuses a .run record that is not a regular file (a link, dangling or
    not, a FIFO or a folder), has changed since inspection, names an
    empty or whitespace-padded run or lacks a bare log file name.
    A resend permission can only be withdrawn, by marking
    the order sent: the owner found it at IBKR after allowing it. The order's
    session is _order_session(input), exactly as on exchange: the recorded
    New York date if no later than the next NYSE session after the event's
    New York date, otherwise the event's date (docs/manual/paper-trading.md,
    "A paper day"); for an input that is an order report ending or filling
    an order, the session that order was released for, read from the
    engine's durable log at engine_log_path (ReleasedSessions), and with
    no engine_log_path the resend is refused. Either time missing or
    unreadable refuses the resend.
    A resend is recorded as a permission dated today, which the relay acts
    on only on that date. Each decision is
    kept with its UTC time and the session date it was judged against.
    today defaults to today in New York.
    """
    if decision not in DECISIONS:
        raise ResolveRefused("decision {!r} is not one of {}".format(decision, ", ".join(map(repr, DECISIONS))))
    if not reason or not reason.strip():
        raise ResolveRefused("a reason is required: it is kept with the decision")
    with _owner_writer(pending, "resolves an order") as inspected:
        _resolve(pending, inspected, client_order_id, decision, reason, today or _session_today(), engine_log_path)


def _resolve(pending, inspected, client_order_id, decision, reason, today, engine_log_path=None):
    marks = pending.handovers()
    # Kept with the input awaiting its reply, so a settlement of its run
    # reads which input's order each decision is on (settle_ended_run).
    waiting = pending.load_for_owner(inspected)
    # Even --sent's first AT_BROKER mark must follow the run check
    # (docs/manual/redelivery.md, "Who runs the commands").
    sent_to = pending.run_of_for_owner()
    recorded = {"client_order_id": client_order_id, "decision": decision, "reason": reason,
                "at": datetime.now(timezone.utc).isoformat(timespec="seconds"), "session_date": today.isoformat(),
                "input_id": waiting.get("id") if isinstance(waiting, dict) else None}
    if decision == DECIDE_NOT_HANDED_OVER:
        if waiting is None:
            raise ResolveRefused("no input awaits its reply in {}, so no order is stuck; check the pending "
                                 "file".format(pending.path))
        if marks.get(client_order_id) != HANDING_OVER:
            raise ResolveRefused("order {} is marked {!r}, not {!r}: only an order stopped as it was handed over can "
                                 "have been not handed over; check the client order ID".format(
                                     client_order_id, marks.get(client_order_id), HANDING_OVER))
        record = pending.not_handed_over()
        if (record is None or record["input_id"] != waiting.get("id")
                or record["client_order_id"] != client_order_id):
            raise ResolveRefused("the adapter recorded no stop before placeOrder for order {}: it may have reached "
                                 "IBKR, so settle it with --sent, or --resend in the session it was committed, after "
                                 "checking IBKR".format(client_order_id))
        pending.record_decision(recorded, sent_to=sent_to)
        pending.mark(client_order_id, NEVER_SENT)
        return
    if decision == DECIDE_NEVER_SENT:
        if waiting is None:
            raise ResolveRefused("no input awaits its reply in {}, so no order is stuck; check the pending "
                                 "file".format(pending.path))
        if client_order_id in marks:
            raise ResolveRefused("order {} is marked {!r}: it was handed over, or settled already, so it may be at "
                                 "IBKR; settle a stopped hand-over with --sent or --resend after checking "
                                 "IBKR".format(client_order_id, marks[client_order_id]))
        refusal = pending.refusal()
        if refusal is None or refusal["input_id"] != waiting.get("id"):
            raise ResolveRefused("the adapter has recorded no refused order for the input awaiting its reply ({}), "
                                 "so no order is refused for good; check the client order ID and the adapter's "
                                 "stop message".format(waiting.get("id")))
        if refusal["client_order_id"] != client_order_id:
            raise ResolveRefused("the adapter is refusing order {} ({}), not {}; check the client order ID".format(
                refusal["client_order_id"], refusal["reason"], client_order_id))
        if refusal["unsendable"]:
            raise ResolveRefused("the adapter refused order {} as a shape IBKR can never accept ({}): settle it only "
                                 "with relay.py retire once the cause is found, which tells the engine it was never "
                                 "sent (docs/manual/ibkr-adapter.md)".format(client_order_id, refusal["reason"]))
        pending.record_decision(recorded, sent_to=sent_to)
        pending.mark(client_order_id, NEVER_SENT)
        return
    if client_order_id not in marks:
        raise ResolveRefused("order {} is not in the hand-over record {}; check the client order ID".format(
            client_order_id, pending.handover_path))
    mark = marks[client_order_id]
    if mark in (NEVER_SENT, AT_BROKER) and decision == DECIDE_SENT:
        # IBKR shows the order after all (NeverSentAtBroker), so it was
        # sent. It is marked AT_BROKER durably first, the mark the relay
        # stops at on every start (finishing the strike: _record_at_broker;
        # or, for a retirement kept queued, at the check before it is sent:
        # Relay.check_queued_retirement, ADR 0026, note of 2026-12-26),
        # so a stop or a failed write at any later step leaves no settlement
        # reading it as never sent and no retirement of it deliverable; then
        # the owner's finding is recorded; then any retirement of it a stop
        # left queued is struck off; and only then is it marked sent, the
        # mark that no longer stops the relay (ADR 0026, amended 2026-10-22,
        # "The adapter": an order IBKR shows is never retired; fail closed,
        # AGENTS.md). Running --sent again finishes a stop part way, and a
        # write already made is not made again: the finding is recorded once.
        if mark != AT_BROKER:
            pending.mark(client_order_id, AT_BROKER)
        if not _last_decided(pending, client_order_id, DECIDE_SENT, recorded["input_id"]):
            pending.record_decision(recorded, sent_to=sent_to)
        _strike_retirements(pending, client_order_id, owner_sent=True)
        pending.mark(client_order_id, SENT)
        return
    if mark == AT_BROKER:
        raise ResolveRefused("order {} is marked {!r}: IBKR showed an open order or execution under its tag, so it "
                             "was sent; only --sent settles it, after checking it at IBKR".format(
                                 client_order_id, mark))
    if mark != HANDING_OVER and resend_date(mark) is None:
        raise ResolveRefused("order {} is marked {!r}, not {!r}: it is not a stopped hand-over, so there is "
                             "nothing to settle; check the client order ID".format(
                                 client_order_id, mark, HANDING_OVER))
    if mark != HANDING_OVER and decision == DECIDE_RESEND:
        raise ResolveRefused("order {} is already allowed to be sent again ({!r}); only --sent is accepted, to "
                             "withdraw that permission if IBKR shows the order".format(client_order_id, mark))
    if decision == DECIDE_RESEND:
        if _reported_order(waiting) is not None and engine_log_path is None:
            raise ResolveRefused(
                "order {} was released by an order report, whose orders are dated by the session of the order it "
                "ends: give the engine's durable log with --journal ENGINE_LOG to resend it".format(client_order_id))
        committed = _order_session(waiting, ReleasedSessions(engine_log_path) if engine_log_path else None)
        if committed != today:
            raise ResolveRefused(
                "order {} was not committed in today's session ({}; committed {}): an order from an earlier "
                "session may have filled or been cancelled where IBKR's open orders and today's trades no longer "
                "show it. Check IBKR's order and trade history for every day since, then mark it sent".format(
                    client_order_id, today, committed or "unknown"))
        pending.record_decision(recorded, sent_to=sent_to)
        pending.mark(client_order_id, RESEND + today.isoformat())
    else:
        pending.record_decision(recorded, sent_to=sent_to)
        pending.mark(client_order_id, SENT)


def _plain(order):
    """A released order's payload with every number a JSON number, as the outbox and the refusal record hold it."""
    return json.loads(json.dumps(order, default=float, allow_nan=False))


def _stamp(at):
    return at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _utc_now():
    return datetime.now(timezone.utc)


def retire_order(pending, order, reason, detail, by, at, today, input_id, entry_id=None, *, sent_to=_NOT_INSPECTED):
    """Retire a released order that never left the adapter: journal the refusal, record it, and mark it never sent.

    The owner's decision of 2026-10-22. In that order: the refusal is
    recorded first in the adapter's outbox as the engine's next
    execution.order.retired input (internal/event OrderRetiredPayload),
    named after the order (Outbox.append_once), then the retirement among
    the decisions, then the order marked never sent, so a stop before the
    mark retires the order again with no second record, and the relay passes
    over an order marked never sent, as any other, only while IBKR shows
    nothing under its tag. The queued refusal is checked at IBKR again
    before it is sent (Relay.check_queued_retirement; ADR 0026, note of
    2026-12-26). order is the release's payload; reason is
    RETIRED_SESSION_OVER (by the adapter) or RETIRED_BY_OWNER (by the owner,
    named); detail what refused it or why the owner retired it; at when;
    today the session it was judged in; input_id the input awaiting its
    reply that released it, recorded with the retirement so that only that
    input's settlement reads it as begun (_finish_retirement); entry_id the
    outbox entry's ID, named after the order unless given. Before queuing,
    use the owner's checked run record (including None for an absent
    record) or read it once for the adapter. A failed read must leave
    no new retirement queued (docs/manual/redelivery.md, "Who runs the commands").
    """
    if sent_to is _NOT_INSPECTED:
        sent_to = pending.run_of()
    order = _plain(order)
    cid = order["client_order_id"]
    stamp = _stamp(at)
    payload = {"account_id": order.get("account_id"), "client_order_id": cid,
               "instrument_id": order.get("instrument_id"), "side": order.get("side"),
               "quantity": order.get("quantity"), "limit_price": order.get("limit_price"), "reason": reason,
               "detail": detail, "retired_by": by, "retired_at": stamp}
    scale = order.get("quantity_scale", 0)
    if not valid_scale(scale):
        raise ValueError("invalid retirement quantity scale {!r}".format(scale))
    if scale:
        payload["quantity_scale"] = scale
    Outbox(pending.path + OUTBOX_SUFFIX).append_once({
        "id": entry_id or RETIRED_ID + cid, "event_type": RETIRED_TYPE, "schema_version": RETIRED_FRACTIONAL_VERSION if scale else RETIRED_VERSION,
        "event_time": stamp, "payload": payload})
    pending.record_decision({"client_order_id": cid, "decision": DECIDE_RETIRED, "reason": detail,
                             "retired": reason, "retired_by": by, "at": stamp, "session_date": today.isoformat(),
                             "input_id": input_id}, sent_to=sent_to)
    pending.mark(cid, NEVER_SENT)


def _finish_retirement(pending, order, input_id, now, today, at_broker):
    """Finish a retirement of cid that a stop left unmarked, and say whether one was begun.

    retire_order records the retirement for the engine first (the outbox),
    then among the decisions, then marks the order never sent. A stop
    before the mark leaves an order the engine will be told was never sent
    that the record does not mark, so it is finished here, before the order
    is judged sendable again: the decision recorded from the outbox entry if
    the stop came before it, and the order marked never sent (the owner's
    decision of 2026-10-22; fail closed, AGENTS.md). A retirement recorded
    for input_id, the input awaiting its reply, was begun for this order; one
    recorded for another input, an earlier run's under a reused client order
    ID, is not this order's, which is judged as any other. A retirement
    recorded with no input_id (by a relay before the field, or edited by
    hand) is unknown, not another input's: it is read as this order's unless
    a later retirement recorded for another input follows it, so the order
    is never sent on a record that cannot say whose it is (fail closed on
    missing, AGENTS.md). When such a record's outbox entry has already
    reached the engine, the engine is told of this input's release (order,
    at now) under an entry named after the order and the input, and the
    retirement is recorded for input_id, as retire_order does, so the engine
    ends the order and the record says whose it was; the entry's ID finds it
    again after a stop before the record or the mark, so it is queued once
    (ADR 0026, amended 2026-10-22, "The adapter"). at_broker says whether
    IBKR shows an order or execution under cid's tag, which wins over the
    record on every path: no retirement is queued then, every one already
    queued for cid and not yet delivered, in either ID form, is struck off
    the outbox, the order is marked AT_BROKER (_record_at_broker), and the
    relay stops at it (NeverSentAtBroker), since an order IBKR shows is
    never retired (ADR 0026, amended 2026-10-22, "The adapter").
    The record is turned into an engine input only once it reads as a
    retirement the relay records (_recorded_retirement), so the engine is
    never sent one it would refuse (fail closed, AGENTS.md).
    """
    cid = order["client_order_id"]
    retired = [d for d in pending.decisions()
               if d.get("client_order_id") == cid and d.get("decision") == DECIDE_RETIRED]
    own = any(d.get("input_id") == input_id for d in retired)
    unknown = not own and bool(retired) and not retired[-1].get("input_id")
    begun = own or unknown
    outbox = Outbox(pending.path + OUTBOX_SUFFIX)
    entries = {e["id"]: e for e in outbox.load()}
    this_input = entries.get(RETIRED_ID + cid + ":" + input_id) if unknown else None
    entry = this_input or entries.get(RETIRED_ID + cid)
    if not begun and entry is None:
        return False
    if at_broker:
        # IBKR shows the order, so it was never retired, whatever was queued
        # (ADR 0026, amended 2026-10-22, "The adapter"; fail closed, AGENTS.md).
        _record_at_broker(pending, cid, input_id, now, today)
        return True
    if unknown and entry is None:
        reason, detail, by = _recorded_retirement(pending, retired[-1])
        retire_order(pending, order, reason, detail, by, now, today, input_id,
                     entry_id=RETIRED_ID + cid + ":" + input_id)
        return True
    if not begun or this_input is not None:
        p = entry["payload"]
        pending.record_decision({"client_order_id": cid, "decision": DECIDE_RETIRED, "reason": p.get("detail"),
                                 "retired": p.get("reason"), "retired_by": p.get("retired_by"),
                                 "at": p.get("retired_at"), "session_date": today.isoformat(), "input_id": input_id})
    pending.mark(cid, NEVER_SENT)
    return True


def _retirements_of(entries, cid):
    """The outbox entries that retire cid, in either ID form: named after the order, or after the order and an input."""
    return [e for e in entries if e["event_type"] == RETIRED_TYPE
            and (e["id"] == RETIRED_ID + cid or e["id"].startswith(RETIRED_ID + cid + ":"))]


def _record_at_broker(pending, cid, input_id, now, today):
    """Record that IBKR shows cid, an order settled never sent, before the relay stops at it (NeverSentAtBroker).

    The broker's word wins over the settlement (fail closed, AGENTS.md): in
    this order, DECIDE_AT_BROKER is recorded among the decisions, for
    input_id, kept once the mark is cleared with its input; then the order
    is marked AT_BROKER; and only then is every retirement of the order
    still in the outbox, in either ID form, struck off, so none reaches the
    engine (ADR 0026, amended 2026-10-22, "The adapter": an order IBKR
    shows is never retired). The durable record comes first, so a stop or a
    failed write after any one of the three leaves the order readable as at
    the broker: no settlement of an ended run reads it as never sent
    (settle_ended_run, earlier_run), the relay stops at it on every start
    until the owner marks it sent (a retirement kept queued by
    Relay.check_queued_retirement, which records with
    _record_found_at_broker alone, brings each start to that stop before it
    is sent), and each such start, or the owner's
    --sent (_resolve), finishes what the stop left: a write already made is
    not made again, and the strike is repeated. An order marked AT_BROKER
    whose last decision is the owner's --sent for input_id is one a stop
    left part way through --sent (_resolve), whose finding already says it
    was sent, so no finding of the relay's is recorded over it.
    """
    _record_found_at_broker(pending, cid, input_id, now, today)
    _strike_retirements(pending, cid)


def _record_found_at_broker(pending, cid, input_id, now, today):
    """The first two writes of _record_at_broker, with no strike: DECIDE_AT_BROKER for input_id, then the AT_BROKER mark.

    A write already made is not made again, and none is made over the
    owner's --sent for input_id that a stop left part way (_resolve). A
    queued retirement found at IBKR before it is sent (Relay.check_queued_retirement)
    is recorded with this alone: the retirement is kept in the outbox,
    unsent, so every start reaches it first and stops at it again until the
    owner's --sent strikes it off (ADR 0026, note of 2026-12-26).
    """
    owners = (pending.handovers().get(cid) == AT_BROKER
              and _last_decided(pending, cid, DECIDE_SENT, input_id))
    if not owners and not _found_at_broker(pending, cid, input_id):
        pending.record_decision({"client_order_id": cid, "decision": DECIDE_AT_BROKER,
                                 "reason": "IBKR shows an open order or execution under its tag", "at": _stamp(now),
                                 "session_date": today.isoformat(), "input_id": input_id})
    if pending.handovers().get(cid) != AT_BROKER:
        pending.mark(cid, AT_BROKER)


def _queued_retirement_record(pending, entry):
    """What the relay's own record says of queued retirement entry: ("read", R), ("at-broker", R) or ("owners-sent", None).

    The closed table of ADR 0026's note of 2026-12-26, on the last decision
    recorded for the order (read strictly) and its mark:
    - retired, with no mark or never sent: R is the retiring input (None
      for an input-less record), which an entry named after an input must
      name; IBKR is read next ("read").
    - at the broker, with no mark, never sent or at the broker; or retired
      with the mark at the broker: the record wins, and the relay stops at
      it with no read ("at-broker").
    - the owner's sent with the mark at the broker: a --sent a stop left
      part way; nothing is written ("owners-sent").
    Anything else raises HandoverRecordInvalid naming the outbox and the
    decisions file, so the relay stops for a person with nothing read,
    sent or struck (fail closed, AGENTS.md).
    """
    cid = entry["payload"]["client_order_id"]
    last = None
    for d in pending.decisions():
        if d.get("client_order_id") == cid:
            last = d
    mark = pending.handovers().get(cid)
    decision = last.get("decision") if last is not None else None
    retiring = last.get("input_id") if last is not None else None
    suffix = entry["id"][len(RETIRED_ID + cid) + 1:] if entry["id"] != RETIRED_ID + cid else None
    if decision == DECIDE_RETIRED and (suffix is None or suffix == retiring):
        if mark in (None, NEVER_SENT):
            return "read", retiring
        if mark == AT_BROKER:
            return "at-broker", retiring
    if decision == DECIDE_AT_BROKER and mark in (None, NEVER_SENT, AT_BROKER):
        return "at-broker", retiring
    if decision == DECIDE_SENT and mark == AT_BROKER:
        return "owners-sent", None
    out = ("run relay.py settle-ended-run again for {} to finish the settlement it began; otherwise ".format(
        last.get("log")) if decision == DECIDE_NEVER_SENT and _is_text(last.get("log")) else "")
    raise HandoverRecordInvalid(
        "the outbox {} queues {} retiring order {}, but the record does not match it to one order and its retiring "
        "input (last decision {!r} for input {!r} in {}; mark {!r}); it is neither sent nor struck off and nothing is "
        "read at IBKR: {}leave the adapter stopped, change no file, and give this message to the developer "
        "(docs/manual/ibkr-adapter.md)".format(pending.path + OUTBOX_SUFFIX, entry["id"], cid, decision, retiring,
                                               pending.decisions_path, mark, out))


def _found_at_broker(pending, cid, input_id):
    """Whether the last decision recorded for cid is DECIDE_AT_BROKER for input_id: the relay found IBKR showing it."""
    return _last_decided(pending, cid, DECIDE_AT_BROKER, input_id)


def _last_decided(pending, cid, decision, input_id):
    """Whether the last decision recorded for cid is decision, recorded for input_id."""
    last = None
    for d in pending.decisions():
        if d.get("client_order_id") == cid:
            last = d
    return last is not None and last.get("decision") == decision and last.get("input_id") == input_id


def _strike_retirements(pending, cid, *, owner_sent=False):
    """Strike both retirement ID forms after recording the finding and AT_BROKER mark (ADR 0019)."""
    outbox = Outbox(pending.path + OUTBOX_SUFFIX)
    try:
        outbox.strike_all([e["id"] for e in _retirements_of(outbox.load(), cid)])
    except OutboxLockError as err:
        finding = "The owner's sent finding" if owner_sent else "The broker finding"
        err.progress = (f"Order {_shown_name(cid)} is marked at-broker. {finding} stands. "
                        "Any queued retirements remain queued.")
        if owner_sent:
            err.progress += " The final sent mark is outstanding."
        raise


def _recorded_retirement(pending, d):
    """The reason, detail and retiring identity of retirement record d, as retire_order records them.

    One of the two reasons, a detail, and who retired it fitting the reason
    (the adapter for the session over, a named owner, never the adapter, for
    the owner's), as the engine's retirement input requires (internal/event
    OrderRetiredPayload.Validate); anything else raises HandoverRecordInvalid,
    so a record that cannot be one is never sent to the engine (fail closed,
    AGENTS.md).
    """
    reason, detail, by = d.get("retired"), d.get("reason"), d.get("retired_by")
    if not _is_retirement(reason, detail, by):
        raise HandoverRecordInvalid(
            "{} records order {}'s retirement, with no input, as {!r} by {!r} because {!r}: not a retirement as the "
            "relay records one ({!r} by {!r}, or {!r} by the owner named, with its reason), so it is not sent to the "
            "engine; correct the record, then start the adapter (docs/manual/redelivery.md)".format(
                pending.decisions_path, d.get("client_order_id"), reason, by, detail, RETIRED_SESSION_OVER,
                RETIRED_BY_ADAPTER, RETIRED_BY_OWNER))
    return reason, detail, by


def _is_retirement(reason, detail, by):
    """Whether reason, detail and by are a retirement as retire_order records one.

    One of the two reasons, a detail, and who retired it fitting the reason
    (the adapter for the session over, a named owner, never the adapter, for
    the owner's), as the engine's retirement input requires (internal/event
    OrderRetiredPayload.Validate).
    """
    named = isinstance(by, str) and bool(by.strip())
    fits = (reason == RETIRED_SESSION_OVER and by == RETIRED_BY_ADAPTER
            or reason == RETIRED_BY_OWNER and named and by != RETIRED_BY_ADAPTER)
    return fits and isinstance(detail, str) and bool(detail.strip())


def _is_queued_retirement(entry):
    """Whether outbox entry entry is a retirement as retire_order queues one.

    The input's type and version, an integer (internal/event
    OrderRetiredPayload, schema version RETIRED_VERSION), the entry's
    fields and the payload's and no others, each value of its JSON type: the
    order's identity as the engine's retirement input requires it (an
    account, an instrument, buy or sell, a whole quantity above zero and a
    finite limit above zero: OrderRetiredPayload.Validate; the quantity no
    more than an int64 holds, INT64_MAX), a client order
    ID of the engine's shape (CLIENT_ORDER_ID_SHAPE), a retirement as the
    relay records one (_is_retirement), the real whole-second time the
    adapter stamps it with, an event time as real, never before the
    retirement's session (retire_order stamps both alike), and an entry ID
    named after that order (RETIRED_ID and the client order ID) or after the
    order and an input ID the engine reads unchanged (_finish_retirement;
    INPUT_ID_SHAPE, _engine_safe_id).
    """
    if tuple(sorted(entry)) != OUTBOX_FIELDS or entry["event_type"] != RETIRED_TYPE:
        return False
    if not _engine_safe_id(entry["id"]):
        return False
    if not _quantity_schema(entry["schema_version"], entry["payload"], RETIRED_VERSION, RETIRED_FRACTIONAL_VERSION):
        return False
    p = entry["payload"]
    if not _quantity_fields(p, NEVER_SENT_RETIREMENT_FIELDS):
        return False
    cid = p["client_order_id"]
    if not isinstance(cid, str) or CLIENT_ORDER_ID_SHAPE.fullmatch(cid) is None:
        return False
    if (not _is_text(p["account_id"]) or not _is_text(p["instrument_id"]) or p["side"] not in ("buy", "sell")
            or not _is_count(p["quantity"]) or p["quantity"] > INT64_MAX or not _is_number(p["limit_price"]) or p["limit_price"] <= 0):
        return False
    if not _is_retirement(p["reason"], p["detail"], p["retired_by"]):
        return False
    if not _is_time(p["retired_at"], WHOLE_SECOND) or not _is_time(entry["event_time"], WHOLE_SECOND):
        return False
    try:
        if _session_date(entry) < _session_date({"event_time": p["retired_at"]}):
            return False
    except OverflowError:
        return False
    named = RETIRED_ID + cid
    return entry["id"] == named or (entry["id"].startswith(named + ":")
                                    and INPUT_ID_SHAPE.fullmatch(entry["id"][len(named) + 1:]) is not None)


def _queued_retirements(entries):
    """The retirements among outbox entries entries, as (those as retire_order queues one, those that are not).

    An entry of the retirement's type, or named as a retirement (RETIRED_ID),
    is a queued retirement; one that is not as retire_order queues it
    (_is_queued_retirement) is not a record the relay wrote, so it can say
    whose it is no more than its own word, and no retirement is struck or
    recorded on it unread (fail closed, AGENTS.md).
    """
    queued, malformed = [], []
    for e in entries:
        if e["event_type"] != RETIRED_TYPE and not e["id"].startswith(RETIRED_ID):
            continue
        (queued if _is_queued_retirement(e) else malformed).append(e)
    return queued, malformed


def _not_a_queued_retirement(path, e):
    """HandoverRecordInvalid naming outbox entry e, at path, which is not a retirement as the relay queues one."""
    return HandoverRecordInvalid(
        "{} holds entry {} as a retirement of order {!r}, {!r} by {!r} because {!r} (type {!r} version {!r}): "
        "not a retirement as the relay queues one ({!r} by {!r}, or {!r} by the owner named, with its reason, "
        "under {!r} and the order's client order ID, or that and an input ID), so nothing is settled, struck "
        "or recorded; never edit or delete it by hand: check the order at IBKR, then settle again with "
        "--set-aside-malformed, which moves it into {} and settles the input (docs/manual/redelivery.md)".format(
            path, e["id"], e["payload"].get("client_order_id"), e["payload"].get("reason"),
            e["payload"].get("retired_by"), e["payload"].get("detail"), e["event_type"], e["schema_version"],
            RETIRED_SESSION_OVER, RETIRED_BY_ADAPTER, RETIRED_BY_OWNER, RETIRED_ID, path + SET_ASIDE_SUFFIX))


def _orders_retired(entry):
    """The client order IDs outbox entry entry may retire: its payload's, and the one its entry ID names after RETIRED_ID."""
    named = set()
    cid = entry["payload"].get("client_order_id")
    if _is_text(cid):
        named.add(cid)
    if entry["id"].startswith(RETIRED_ID):
        named.add(entry["id"][len(RETIRED_ID):].split(":", 1)[0])
    return named


def _fresh_runs_malformed_retirement(path, e, orders, engine_log_path):
    """HandoverRecordInvalid naming outbox entry e, at path, a malformed retirement of orders engine_log_path released."""
    return HandoverRecordInvalid(
        "{} holds entry {} as a retirement of order {}, which the fresh run's log {} released: it is not a "
        "retirement as the relay queues one, and it may be the fresh run's own, which its engine reads, so it is "
        "never set aside, even with --set-aside-malformed; nothing is settled, struck or recorded. Never edit or "
        "delete it by hand: keep the adapter stopped and the outbox as it is, check the order at IBKR, and have "
        "the entry repaired by someone who knows the adapter's files (docs/manual/redelivery.md)".format(
            path, e["id"], ", ".join(sorted(orders)), engine_log_path))


def _set_aside_notice(text, set_aside_path):
    """The line resolve --run-ended prints for one outbox entry set aside, its own text, into set_aside_path."""
    e = json.loads(text)
    return ("set aside outbox entry {} into {}, never sent: not a retirement as the relay queues one: {}. If it "
            "retires order {!r}, that order's sale stays attempted: check the order at IBKR and sell by hand if "
            "needed (docs/manual/redelivery.md)".format(e["id"], set_aside_path, text,
                                                        e["payload"].get("client_order_id")))


def _single_line_notice(masked):
    """Escape controls and line separators in a masked strike notice (docs/manual/redelivery.md).

    Mask first so an escape cannot join an account number to another
    token. Unlike _shown_id, keep the entire notice, including its JSON.
    """
    return re.sub(r"[\x00-\x1f\x7f-\x9f\u2028\u2029]", lambda m: json.dumps(m.group())[1:-1], masked)


def _refuse_unshowable(texts, set_aside_path):
    """Format the notice of each (where, text) in texts, or ResolveRefused naming where for one that cannot be shown.

    Before the first write, check each notice for UTF-8 and both output
    encodings. A strike refusal or lock failure sends the masked notice
    to stderr on one line. On stdout the original line endings stand.
    A stream that is missing (None) or closed, or that takes
    no text (no encoding), cannot show it either, so it is refused the
    same way.
    Name only the location on refusal (docs/manual/redelivery.md, "Who
    runs the commands"; fail closed, AGENTS.md rule 5).
    """
    for where, text in texts:
        unfit = None
        try:
            notice = _set_aside_notice(text, set_aside_path)
            encoding = "UTF-8"
            notice.encode(encoding)
            masked = mask_account_numbers(notice)
            for name, stream in (("stdout", sys.stdout), ("stderr", sys.stderr)):
                if stream is None or getattr(stream, "closed", False):
                    unfit = f"there is no {name} to print it to"
                    break
                if not hasattr(stream, "encoding"):
                    unfit = f"{name} takes no text"
                    break
                encoding = stream.encoding or "UTF-8"
                shown = _single_line_notice(masked) if name == "stderr" else masked
                shown.encode(encoding, errors="strict")
        except (RecursionError, UnicodeEncodeError) as err:
            reason = ("it is too deeply nested to print" if isinstance(err, RecursionError)
                      else f"the notice cannot be encoded as {encoding}")
        else:
            if unfit is None:
                continue
            reason = unfit
        raise ResolveRefused(
            "{} holds a set-aside text that cannot be shown: {}; this command changed nothing: check it "
            "against the engine's logs and the adapter's folder before starting".format(where, reason)) from None


def _effective_user():
    return os.geteuid()


def _refuse_unless_owner(user, owner, what):
    """ResolveRefused unless user, the effective user, is owner, the user that owns the adapter's files, and not root."""
    if user == 0 or user != owner:
        raise ResolveRefused("only the owner {}, as the user that owns the adapter's files (user {}, `sudo -u "
                             "ti-trader` on the server), never as root or another user; this runs as user {}".format(
                                 what, owner, user))


def _owner_stat(path, *, regular=True):
    """Inspect files without following links, or stat the directory (docs/manual/redelivery.md, "Who runs the commands")."""
    try:
        found = os.lstat(path) if regular else os.stat(path)
    except FileNotFoundError:
        return None
    except OSError as err:
        raise ResolveRefused("cannot determine the owner of {}: {}".format(path, err)) from err
    if regular and not stat.S_ISREG(found.st_mode):
        kinds = {stat.S_IFLNK: "a link", stat.S_IFDIR: "a folder", stat.S_IFIFO: "a FIFO",
                 stat.S_IFSOCK: "a socket", stat.S_IFCHR: "a character device", stat.S_IFBLK: "a block device"}
        found_type = kinds.get(stat.S_IFMT(found.st_mode), "unknown file type")
        raise ResolveRefused("{} is not a regular file ({}): the adapter's files are regular files; "
                             "check the adapter's folder".format(path, found_type))
    return found


def _lock_for_owner(pending, what, *, inspected=_NOT_INSPECTED):
    """Check ownership before the lock file can be created (docs/manual/redelivery.md, "Who runs the commands").

    Return the held descriptor and the pending file's lstat result (None
    if absent) for load_for_owner. Commands that must check for a waiting
    input first pass that same _owner_stat result as inspected.

    After the pending input is cleared, the lock remains. Before either
    exists, the adapter's directory identifies the owner. The pending file
    and the lock are read as they are, never through a symbolic link: an
    entry there that is not a regular file (a link, dangling or not, or a
    folder) is refused, and so is a lock that, opened without following a
    link, is not a regular file held by the owner found first: a lock owned
    by another user than the pending file is refused, never overruled, and
    a lock that cannot be opened is refused (fail closed, AGENTS.md rule 5).
    """
    if inspected is _NOT_INSPECTED:
        inspected = _owner_stat(pending.path)
    lock = _owner_stat(pending.lock_path)
    directory = _owner_stat(os.path.dirname(pending.path) or ".", regular=False)
    first = inspected or lock or directory
    if first is None:
        raise ResolveRefused("cannot determine the owner of the adapter's files for {}".format(pending.path))
    owner = first.st_uid
    _refuse_unless_owner(_effective_user(), owner, what)
    held = _lock(pending.lock_path, owner=owner, inspected=lock)
    if held is None:
        raise ResolveRefused("the adapter holds the pending file {}; stop it first".format(pending.path))
    return held, inspected


@contextlib.contextmanager
def _owner_writer(pending, what, *, inspected=_NOT_INSPECTED):
    """Hold the owner's pending lock and exclude its inode from every outbox acquisition."""
    held, inspected = _lock_for_owner(pending, what, inspected=inspected)
    _register_writer(held)
    try:
        yield inspected
    finally:
        _close_writer(held)


def retire(pending, client_order_id, by, reason, now=None, today=None):
    """The owner's retirement of the order the adapter stopped at because IBKR can never accept it as it stands.

    The owner's decision of 2026-10-22: the adapter stopped at an order that
    is not a limit order, is for a fraction of a share, or has no IBKR
    contract ID (OrderUnsendable); once the owner has found the cause, this
    journals the refusal with the owner's reason (retire_order, reason
    RETIRED_BY_OWNER, by the owner named), so the adapter, started again,
    goes on to its next input and the engine re-plans at its next decision.
    Refuses (ResolveRefused, nothing changed) an empty reason, no name or the
    adapter's own, a run as any user but the one that owns the adapter's
    files (the owner's account for them, `sudo -u ti-trader` on the server)
    or as root, while an adapter holds the pending file, no input awaiting
    its reply, any order but the one the relay recorded it is refusing for
    that input, a refusal that is not of a shape IBKR can never accept, and
    an order the record marks. An outbox lock failure also refuses before
    queuing, recording a decision or marking the order.
    Before queuing the retirement,
    PendingInput.run_of_for_owner refuses a .run record that is not a
    regular file (a link, dangling or not, a FIFO or a folder), has changed
    since inspection, names an empty or whitespace-padded run or lacks
    a bare log file name.
    now defaults to the time now, today to today in New York.
    """
    if not reason or not reason.strip():
        raise ResolveRefused("a reason is required: it is journalled with the retirement")
    if not by or not by.strip() or by == RETIRED_BY_ADAPTER:
        raise ResolveRefused("--by must name the owner retiring the order; {!r} is not a person".format(by))
    inspected = _owner_stat(pending.path)
    if inspected is None:
        raise ResolveRefused("no input awaits its reply in {}, so no order is stopped; check the pending "
                             "file".format(pending.path))
    with _owner_writer(pending, "retires an order", inspected=inspected) as inspected:
        waiting = pending.load_for_owner(inspected)
        if waiting is None:
            raise ResolveRefused("no input awaits its reply in {}, so no order is stopped; check the pending "
                                 "file".format(pending.path))
        marks = pending.handovers()
        if client_order_id in marks:
            raise ResolveRefused("order {} is marked {!r}: it was handed over or settled already, so it is not "
                                 "an order the adapter stopped at before sending".format(
                                     client_order_id, marks[client_order_id]))
        refusal = pending.refusal()
        if refusal is None or refusal["input_id"] != waiting.get("id"):
            raise ResolveRefused("the adapter has recorded no refused order for the input awaiting its reply ({}); "
                                 "check the adapter's stop message".format(waiting.get("id")))
        if refusal["client_order_id"] != client_order_id:
            raise ResolveRefused("the adapter is refusing order {} ({}), not {}; check the client order ID".format(
                refusal["client_order_id"], refusal["reason"], client_order_id))
        if not refusal["unsendable"]:
            raise ResolveRefused("the adapter refused order {} for a reason that is not a shape IBKR can never "
                                 "accept ({}): fix that cause and start the adapter again, or settle the order "
                                 "with resolve --never-sent (docs/manual/redelivery.md)".format(
                                     client_order_id, refusal["reason"]))
        sent_to = pending.run_of_for_owner()
        try:
            retire_order(pending, refusal["order"], RETIRED_BY_OWNER, reason, by, (now or _utc_now)(),
                         today or _session_today(), waiting.get("id"), sent_to=sent_to)
        except OutboxLockError as err:
            raise ResolveRefused(f"{err} This command changed nothing.") from err


def run_identity(path):
    """The identity of the run whose durable log is at path: its Run approval's ID, else its first committed input's.

    Every fresh run holds one Run approval of its own (cmd/engine records it
    before it listens), named by the run it follows; so does a first run in
    paper or live mode, which does not start without one, named by its
    declared start (as-of) and its payload's hash
    (operator-run-approved:first-run:<as-of>:<payload hash>; ADR 0027,
    amended 2026-10-18). A resumed run's log holds a copy of the crashed
    run's records, its approval included (ADR 0027, section 6), so a crash's
    resume keeps the identity and a fresh run has its own. Only a dry run's
    first run may hold no approval: it is named by its log's first committed
    input, the configuration, which a resume copies first: its ID (the
    configuration's hash) and its recorded time (the run's as-of time), so
    two unapproved starts of other configurations or other as-of times are
    two runs, never one. The residual, for a dry run only: two unapproved
    starts with the same configuration and as-of time (a first dry run
    started again the same day from the same run.env) share an identity, so
    the second is taken for a resume of the first and is asked for the
    first one's waiting input; nothing in the two logs tells them apart by
    identity (delivering market data, delivery.stream_run stops such a
    start: its log does not begin with the first run's record hash chain).
    A crashed first run is resumed, and any other restart is a fresh run
    with its approval (docs/manual/paper-trading.md, "Starting the
    adapter"). Read as journalled_reports reads the log. Fail closed
    (ResolveRefused): a log with no committed input names no run, and is
    never read as any run's.
    """
    return _identity(path, _committed_groups(path).groups)


def _identity(path, groups):
    """run_identity of the log at path from its committed groups (all of them, or its first two: head_identity)."""
    found = engine_log.identity(groups)
    if found is None:
        raise ResolveRefused("the engine's durable log {} holds no committed input, so it names no run: the engine "
                             "commits its configuration before it listens; check that this is the log of the "
                             "engine now running".format(path))
    return found


def head_identity(path):
    """The run identity the first records of the durable log at path name, read no further than its second commit.

    A run's identity is in its log's first two committed inputs: the
    configuration, and a fresh run's Run approval, which cmd/engine records
    as its second input before it listens (a resume copies both first), so
    this is run_identity's answer for every log the engine writes, read
    without the rest of the log (engine_log.head, the reader the data job
    shares). It sorts the logs beside a run's by identity without reading
    any other run's log whole: only the first lines' shape is checked, so a
    log the head names as the run's is then read strictly (run_identity,
    _committed_groups). Fail closed (ResolveRefused): first lines that
    cannot be read as the engine writes them name no run.
    """
    try:
        groups = engine_log.head(path)
    except engine_log.LogUnreadable as err:
        raise _refused(err) from None
    return _identity(path, groups)


def earlier_run(pending, engine_log_path):
    """The input awaiting its reply as an EarlierRun when it was sent to an earlier run, or None when it is this run's.

    It is this run's (the one whose durable log is engine_log_path) when
    that log commits it, or when the adapter recorded sending it to a run of
    the same identity (PendingInput.record_run, run_identity). Anything else
    is an earlier run's, an input with no record of its run included (fail
    closed, AGENTS.md): the logs of the runs the Run approvals chain back
    to, from the session it was recorded in (run_logs), say whether that run
    committed it and which orders its reply released that the write-ahead
    record marks neither sent nor at the broker. A log that cannot be read raises
    ResolveRefused.
    """
    return _earlier_run(pending, engine_log_path, pending.load())


def _classify_run(pending, engine_log_path, waiting, *, owner=False):
    """Return whether waiting belongs to an earlier run and its matching .run record if read (ADR 0027).

    Only the running log and .run decide this. Classification does not
    walk the chain of earlier logs. An interrupted report
    settlement must stop before reading earlier reports (docs/manual/redelivery.md).
    owner reads the .run record only as the regular file inspected
    (PendingInput.run_of_for_owner; fail closed, AGENTS.md rule 5).
    """
    input_id = waiting.get("id")
    if input_id in {i.id for i in read_engine_log(engine_log_path).inputs}:
        return False, None
    sent_to = pending.run_of_for_owner() if owner else pending.run_of()
    if sent_to is not None and sent_to["input_id"] != input_id:
        sent_to = None
    return sent_to is None or sent_to["run"] != run_identity(engine_log_path), sent_to


def _earlier_run(pending, engine_log_path, waiting, *, owner=False):
    """earlier_run for waiting: find what the earlier run committed and released (ADR 0027, the restart model)."""
    if waiting is None:
        return None
    earlier, sent_to = _classify_run(pending, engine_log_path, waiting, owner=owner)
    if not earlier:
        return None
    input_id = waiting.get("id")
    run = sent_to["run"] if sent_to is not None else None

    def check_run(log, groups):
        # Check the whole bounded walk before looking for a commit, including
        # the log that stops it (docs/manual/redelivery.md, "Who runs the commands").
        if os.path.basename(log) == sent_to["log"] and _identity(log, groups) != run:
            name = _shown_name(sent_to["log"], preserve_order_id=False)
            raise ResolveRefused(
                f"{pending.run_path} names a different run than log {name}. "
                "The adapter records the run and its log together, so the record is not as the adapter writes it: "
                "this command changed nothing. Check the engine's logs and IBKR before starting")

    inspect = check_run if owner and sent_to is not None else None
    for path in _earlier_logs(pending, engine_log_path, waiting, inspect=inspect):
        for group in _committed_groups(path).groups:
            if group[0][2]["id"] != input_id:
                continue
            marks = pending.handovers()
            released = [envelope["payload"]["client_order_id"] for _, kind, envelope in group[1:]
                        if kind == LOG_DECISION and envelope["type"] == RELEASED
                        and isinstance(envelope["payload"], dict) and envelope["payload"].get("send") is True
                        and _is_text(envelope["payload"].get("client_order_id"))]
            # An order the relay found IBKR showing (AT_BROKER, or its last
            # decision says so: a stop before the mark) was sent (fail
            # closed, AGENTS.md).
            unsent = tuple((cid, marks.get(cid)) for cid in released if marks.get(cid) not in (SENT, AT_BROKER)
                           and not _found_at_broker(pending, cid, input_id))
            return EarlierRun(input_id, os.path.basename(path), True, unsent, run)
    return EarlierRun(input_id, sent_to["log"] if sent_to is not None else None, False, (), run)


def _earlier_logs(pending, engine_log_path, waiting, *, inspect=None):
    """The logs of the earlier runs the chain from engine_log_path reaches, from the session waiting was recorded in (run_logs).

    The input's recorded_at (the loop's envelope always holds one) bounds
    the chain; one that cannot be read raises ResolveRefused (fail closed,
    AGENTS.md): no session is guessed for it.
    """
    since = _session_date({"event_time": waiting.get("recorded_at")})
    if since is None:
        raise ResolveRefused(
            "the input awaiting its reply in {} ({}) has no recorded_at that can be read (a time with its zone), "
            "so the session it was recorded in, and the earlier run it may belong to, cannot be found: the pending "
            "file is not as the adapter writes it; check it before starting".format(pending.path,
                                                                                   _shown_id(waiting.get("id"))))
    return run_logs(engine_log_path, since, settled=pending.settled_orders(), inspect=inspect)[1:]


def resolve_run_ended(pending, input_id, reason, engine_log_path, today=None, set_aside_malformed=False):
    """Settle the input an earlier run left awaiting its reply: refused, with what it released, for "run ended".

    The input, and every order its committed reply released that the
    write-ahead record marks neither sent nor at the broker, are recorded as refused for
    RUN_ENDED (PendingInput.record_run_ended), never sent and never sent
    again: the adapter journals nothing of the input again, strikes it off
    its outbox unsent, and the next start's reconciliation (ADR 0025 point
    5) sees the account as it is. Of the other entries the outbox holds,
    only those that provably belong to the earlier run are settled with it:
    IBKR's reports (lifecycle and fill inputs) on an order a run of the
    chain before engine_log_path released (run_logs from the input's
    session), recorded while that run's engine decided, and every
    retirement of an order the fresh run's log (engine_log_path) did not
    release, an earlier run's however old, which the fresh run's engine
    would refuse, or of an order of the input the relay found IBKR showing
    (at-broker, which a stop before its strike left queued), which no
    engine is ever told; only the fresh run's log is read for those, so no
    log older than the session-bounded walk is. Each is recorded
    with the settlement and struck off unsent, never drained into the fresh
    run under its identity. Every other entry stays in the outbox and is
    sent to the fresh run: a producer in another process (the session's
    close) may have recorded it for the fresh run while the adapter was
    stopped, and an input that may be the running run's is never discarded
    (fail closed, AGENTS.md rule 5). The pending file is then cleared, so
    the adapter goes on with the fresh run's own inputs. Refuses (ResolveRefused,
    nothing changed) when run as root or as any user but the one
    that owns the adapter's files (`sudo -u ti-trader` on the server),
    while an adapter holds the pending file, an empty
    reason, no input awaiting its reply, a pending file that is there but
    holds no input object (null included: only a missing file is no input)
    or that cannot be read as JSON at any read before the first write, a
    pending input whose type is not a string, a pending input whose ID is
    missing or not nonempty text, an ID the engine would read changed (a
    lone surrogate, _engine_safe_id) in the pending input, in any
    .run-ended line's input or outbox list or in any queued outbox entry,
    each checked before it is compared or written, and the .run-ended
    lines so checked also once the input is cleared, a settlement too deeply
    nested to encode or read back, another input than the one
    awaiting, an input of the run whose durable log is engine_log_path
    (earlier_run: that run is asked for its reply again, never settled),
    an input with no record of the run it was sent to (the settlement
    would name no run, which run_ended refuses), and a .run record that is
    not a regular file (a link, dangling or not, a FIFO or a folder), has
    changed since inspection, names an empty or whitespace-padded run
    or lacks a bare log file name (PendingInput.run_of_for_owner).
    Before settlement, the waiting input's .run record must also agree
    with the run identity of any log it names in the bounded walk, from
    the fresh log through the log that stops the walk (docs/manual/redelivery.md,
    "Who runs the commands").
    If a line already settles the waiting input as a report, the command refuses
    before checking the run or touching the outbox, stricter than rule 3:
    every retry of a report already settled refuses (ADR 0025, note of
    2026-12-31; AGENTS.md rule 5; docs/manual/redelivery.md, "An interrupted
    report settlement"). A retry for any other input must match the recorded
    input and any of its recorded outbox entries still queued,
    type for type as JSON (AGENTS.md rule 5). Before any settlement write,
    even on the first attempt, the waiting input's own copy, if still
    queued, must match its source and contents (_matches_waiting_copy).
    Its numbers must be finite and it can never be set aside as a
    malformed retirement. Neither copy may round a decimal on reading.
    Even without a queued copy, a pending marketdata input must name a
    supported kind and pass the stream envelope checks (ADRs 0015 and 0017,
    docs/manual/redelivery.md, "Who runs the commands").
    If the pending file has changed at the check before recording, the command also refuses
    without changing anything. Failure to lock for set-aside refuses
    before a new settlement. Failure to lock for the strike raises
    OutboxLockError with the set-aside notices. A read failure, invalid
    JSON or excessive nesting at the strike's locked reread raises
    OutboxInvalid with the same notices. In both cases the settlement
    and copies stand, the entries remain queued and the input still waits.
    After investigation only a non-report may be retried as above.
    A failed check just before removal raises
    SettledNotCleared with the set-aside texts. The settlement stays
    recorded, its outbox entries struck and the pending file in place.
    A refusal record that is not as record_refusal writes one
    (PendingInput.refusal) raises HandoverRecordInvalid with nothing
    recorded, struck or removed, so the
    settlement never removes a record the adapter cannot read (ADR 0026,
    note of 2026-12-12, item 4). A queued retirement that
    is not as retire_order queues one (_queued_retirements) raises
    HandoverRecordInvalid naming its outbox entry, with nothing struck or
    recorded, so no retirement is struck on a record the relay did not write
    (fail closed, AGENTS.md), unless set_aside_malformed, the owner's
    remedy: each eligible entry is then copied, byte for byte, into the
    outbox's set-aside file (Outbox.set_aside, never deleted), named in the
    settlement by that same text (its set_aside), and struck off the outbox
    with the settlement's other entries. Only entries under other IDs
    are eligible. One naming an order the fresh run's log
    released, by its payload or by its entry ID (_orders_retired), may be
    the fresh run's own, which its engine reads, so it refuses the
    settlement even so, with nothing struck or recorded. Every other is an
    earlier run's at most, which the fresh run's engine refuses
    (internal/targetweight RetirementVerdict), so nothing the fresh run
    reads is set aside; the order's sale stays attempted, for the owner to
    sell by hand if needed (ADR 0019, amended 2026-10-17, reading 4).
    Returns each distinct set-aside text once in order of first appearance,
    including on a successful rerun after a stop part way. Once the input is cleared,
    a rerun with no other input waiting returns the texts its settlements
    name, changing nothing. today defaults to today in New York.
    """
    if not reason or not reason.strip():
        raise ResolveRefused("a reason is required: it is kept with the settlement")
    with _owner_writer(pending, "settles an earlier run's input") as inspected:
        waiting, waiting_text = _owner_read(lambda: pending.load_for_owner(inspected, with_text=True), pending.path)
        # Only a pending file that is absent reads as no input: one that is
        # there and holds anything but an object (null included) is not one
        # the adapter wrote, so it never stands for a settled input (fail
        # closed, AGENTS.md rule 5).
        if inspected is not None and not isinstance(waiting, dict):
            raise ResolveRefused(
                "the pending file {} holds {}, not an input object: it is not as the adapter writes it; this "
                "command changed nothing: check it against the engine's logs and the adapter's folder before "
                "starting".format(pending.path, _json_type(waiting)))
        # Judged by the fixed cap before anything compares, formats or
        # encodes it, and never printed (_json_fault).
        if waiting is not None and _json_fault(waiting, _JSON_DEPTH):
            raise ResolveRefused(
                "the pending file {} nests values more than {} levels deep: it is not as the adapter writes it; "
                "this command changed nothing: check it against the engine's logs and the adapter's folder before "
                "starting".format(pending.path, _JSON_DEPTH))
        def refuse_unsafe(where):
            raise ResolveRefused(
                "{} has an ID the engine would read changed, so which input it settles cannot be known. Stop for a "
                "person. See docs/manual/redelivery.md. This command changed nothing.".format(where))

        def refuse_unsafe_lines():
            # Every settled input and listed outbox ID is compared with the
            # IDs being settled, so one Go would read changed could alias an
            # ID Python calls different: it refuses before any comparison or
            # write (docs/manual/redelivery.md, "What can go wrong"; fail
            # closed, AGENTS.md rule 5).
            for number, entry in pending.run_ended(numbered=True):
                if not all(_engine_safe_id(i) for i in [entry["input"]["id"]] + [o["id"] for o in entry["outbox"]]):
                    refuse_unsafe("line {} of .run-ended".format(number))

        if waiting is None:
            # A stop after the clear and before the notice is printed: the
            # input's own settlements still name what they set aside, so each
            # distinct text is printed once in first-seen order (ADR 0019, amended
            # 2026-10-17, reading 4; fail closed, AGENTS.md). Which
            # settlements are the input's is known only if no ID aliases
            # another in the engine.
            refuse_unsafe_lines()
            named = [("{} line {}".format(pending.run_ended_path, n), t) for n, e in pending.run_ended(numbered=True)
                     if e["input"]["id"] == input_id for t in e.get("set_aside", ())]
            if named:
                _refuse_unshowable(named, pending.path + OUTBOX_SUFFIX + SET_ASIDE_SUFFIX)
                return list(dict.fromkeys(t for _, t in named))
            raise ResolveRefused("no input awaits its reply in {}, so there is nothing to settle".format(pending.path))
        def shown(ident):
            # As in EarlierRunInput, only generated report IDs are safe to show whole (ADR 0028).
            generated = _is_text(ident) and re.fullmatch(r"ibkr:execution\.(?:order\.lifecycle|fill):[0-9a-f]{32}", ident)
            return ident if generated else _shown_name(ident, preserve_order_id=False) if _is_text(ident) else _shown_id(ident)

        # Checked before it is compared: a pending input with no ID as the
        # adapter writes one settles nothing, and Go reads a lone surrogate
        # as U+FFFD, so a damaged saved ID can alias another there: each is
        # refused as what it is, never as a mismatch with the ID typed
        # (fail closed, AGENTS.md rule 5).
        if not _is_text(waiting.get("id")):
            raise ResolveRefused(
                "the input awaiting its reply in {} has no usable ID: its ID is missing or unreadable, so it is not "
                "as the adapter writes it. Stop for a person. See docs/manual/redelivery.md. This command changed "
                "nothing.".format(pending.path))
        if not _engine_safe_id(waiting.get("id")):
            refuse_unsafe("the input awaiting its reply ({})".format(shown(waiting.get("id"))))
        if waiting["id"] != input_id:
            raise ResolveRefused("the input awaiting its reply is {}, not {}; check the input ID the adapter's stop "
                                 "names".format(shown(waiting["id"]), shown(input_id)))
        # run_ended refuses a settlement whose input type is not a string at
        # every later start, so none is written (fail closed, AGENTS.md
        # rule 5).
        if not isinstance(waiting.get("type", ""), str):
            raise ResolveRefused(
                "the pending input {} in {} has a type that is not a string ({}): it is not as the adapter writes "
                "it; this command changed nothing: check it against the engine's logs and the adapter's folder "
                "before starting".format(input_id, pending.path, _json_type(waiting["type"])))
        try:
            line_number = pending.report_settlement(waiting)
        except HandoverRecordInvalid as err:
            # The same masked diagnostic the start shows, in the command's own
            # words: it changed nothing (fail closed, AGENTS.md rule 5).
            text = str(err)
            if text.endswith(_START_CHANGED_NOTHING):
                text = text[:-len(_START_CHANGED_NOTHING)] + "This command changed nothing."
            else:
                text += "; this command changed nothing"
            raise ResolveRefused(text) from None
        if line_number is not None:
            raise ResolveRefused(
                f"line {line_number} of .run-ended already settles input {shown(input_id)}. The settlement stopped part way "
                "and this command changed nothing. Stop for a person to reconcile the account by hand "
                "(docs/runbooks/reconciliation.md). Do not run this command again or start the adapter.")
        refuse_unsafe_lines()
        # Read strictly before anything is recorded or struck: a refusal
        # record the adapter cannot read is never removed when the input is
        # settled, so it refuses the settlement (ADR 0026, note of
        # 2026-12-12, item 4; fail closed, AGENTS.md).
        pending.refusal()

        def check_decimals(text, path):
            # Duplicate and underflow checks run first. Rounding can still hide a cent (ADR 0019).
            try:
                engine_log.exact_loads(text)
            except engine_log.Inexact:
                raise ResolveRefused(
                    f"input {shown(input_id)} in {path} holds a number that would change when read. "
                    "This command changed nothing. Keep the adapter stopped and check the pending input and "
                    "its copy against the engine's logs (docs/manual/redelivery.md).") from None

        def unchanged():
            # Only the exact text first read may be settled or cleared.
            # JSON equality hides changes to the hashed payload's key order (ADR 0017).
            checked, checked_text = pending.load_for_owner(inspected, with_text=True)
            if checked_text != waiting_text:
                raise ResolveRefused(
                    f"input changed while being read (ID {shown(input_id)}). "
                    f"The pending file {pending.path} changed; check the adapter's folder")
            return checked

        try:
            ended = _earlier_run(pending, engine_log_path, _owner_read(unchanged, pending.path), owner=True)
        except OverflowError as err:
            # Go's zero instant falls before year one in New York (internal/event.Envelope).
            raise ResolveRefused(
                f"cannot determine the earlier run for input {shown(input_id)} in {pending.path}. "
                "This command changed nothing. Check recorded_at and the engine's logs before starting.") from err
        if ended is None:
            raise ResolveRefused(
                "input {} belongs to the run now running (its durable log {}): it is asked for its reply again "
                "from that run, never settled as run ended; start the adapter".format(input_id, engine_log_path))
        if not _is_text(ended.run):
            # The adapter records the run before it saves the input, so a
            # settlement here would name no run (an empty one is none), and
            # run_ended refuses such a line at every later start (fail
            # closed, AGENTS.md).
            raise ResolveRefused(
                "input {} has no record of the run it was sent to ({} is missing or names another input): the "
                "adapter records it before it saves the input, so the pending file is not as the adapter writes "
                "it; check it against the engine's logs and IBKR before starting".format(input_id, pending.run_path))
        outbox = Outbox(pending.path + OUTBOX_SUFFIX)
        numbered = pending.run_ended(numbered=True)
        settled = [e for _, e in numbered]
        recorded = {e["input"]["id"] for e in settled} | {o["id"] for e in settled for o in e["outbox"]}
        previous = [e for e in settled if e["input"]["id"] == input_id]
        if input_id in recorded and (not previous or any(not _same_json(waiting, e["input"]) for e in previous)):
            raise ResolveRefused(
                "the pending input {} in {} does not match the settlement record in {}; check the adapter's "
                "folder and the engine's logs before starting".format(input_id, pending.path, pending.run_ended_path))
        earlier = set()
        for path in _earlier_logs(pending, engine_log_path, waiting):
            earlier |= released_client_order_ids(path)
        # An order the relay found IBKR showing (AT_BROKER, or its decision
        # says so: a stop before the mark) is never retired, and the fresh
        # run's engine never released it, so a retirement of it a stop left
        # queued is settled with the input too (ADR 0026, amended
        # 2026-10-22, "The adapter"; fail closed, AGENTS.md).
        at_broker = {cid for cid, mark in pending.handovers().items() if mark == AT_BROKER}
        at_broker |= {d["client_order_id"] for d in pending.decisions()
                      if d["decision"] == DECIDE_AT_BROKER and d.get("input_id") == input_id}
        # A queued retirement names the order it retires, so it is judged
        # by the outbox and the fresh run's own log alone, never by walking
        # every log back to the first run: one of an order the fresh run's
        # log did not release is an earlier run's, however old, which that
        # run's engine never read and the fresh run's engine, which did not
        # release the order, refuses (internal/targetweight
        # RetirementVerdict), so it is settled with the input too; one of an
        # order the fresh run released is its own, and stays, unless the
        # relay found IBKR showing it (ADR 0026, amended 2026-10-22, "The
        # adapter"; fail closed, AGENTS.md). So a log older than the
        # session-bounded walk (run_logs) is never read here, and archiving
        # one never blocks the settlement.
        # Each queued retirement is read as retire_order queues one before
        # any is struck: one that is not refuses the whole settlement, with
        # nothing struck or recorded (_queued_retirements; fail closed,
        # AGENTS.md).
        # An outbox the reader's own stream check cannot finish (nested past
        # the recursion limit) is refused by path, never a traceback.
        texts = _owner_read(outbox.load_texts, outbox.path)
        # Each entry is judged by the fixed cap before any is compared,
        # formatted or encoded, and named by its place, so no damaged value
        # is echoed (_json_fault).
        for number, (entry, _) in enumerate(texts, 1):
            if _json_fault(entry, _JSON_DEPTH):
                raise ResolveRefused(
                    "{} element {} nests values more than {} levels deep: it is not as the adapter records an "
                    "entry; this command changed nothing: check it against the engine's logs and the adapter's "
                    "folder before starting".format(outbox.path, number, _JSON_DEPTH))
        # A queued ID is compared with the settled ones and may be written
        # into the settlement, so one Go would read changed refuses the
        # whole command first, as a settled one does (refuse_unsafe_lines).
        for number, (entry, _) in enumerate(texts, 1):
            if not _engine_safe_id(entry["id"]):
                refuse_unsafe("{} element {}".format(outbox.path, number))
        queued = [e for e, _ in texts]
        retirements, malformed = _queued_retirements(queued)
        # Classification also goes by ID, even for a stream. The same input
        # cannot be both settled and set aside (docs/manual/redelivery.md).
        if any(e["id"] == input_id for e in malformed):
            raise HandoverRecordInvalid(
                f"outbox entry {shown(input_id)} in {outbox.path} is the waiting input's own copy and is "
                "not a retirement as the relay queues one. It is never set aside, even with --set-aside-malformed. "
                "This command changed nothing. Keep the adapter stopped and the files intact. Check the copy "
                f"against {pending.path} and the engine's logs (docs/manual/redelivery.md).")
        if malformed and not set_aside_malformed:
            raise _not_a_queued_retirement(outbox.path, malformed[0])
        check_decimals(waiting_text, pending.path)
        by_id = {e["id"]: (e, text) for e, text in texts}
        if input_id in by_id:
            copy, copy_text = by_id[input_id]
            if not _finite_copy_numbers(copy):
                raise ResolveRefused(
                    f"outbox entry {shown(input_id)} in {outbox.path} holds a non-finite number or an integer "
                    "outside a float's range. This command changed nothing. Keep the adapter stopped and check "
                    f"the copy against {pending.path} and the engine's logs (docs/manual/redelivery.md).")
            check_decimals(copy_text, outbox.path)
            if not _owner_read(lambda: _matches_waiting_copy(copy, waiting), outbox.path):
                raise ResolveRefused(
                    f"outbox entry {shown(input_id)} in {outbox.path} does not match the input awaiting its reply "
                    f"in {pending.path}. This command changed nothing. Keep the adapter stopped and the files "
                    "intact. Check both against the engine's logs (docs/manual/redelivery.md).")
        elif waiting.get("source") == kinds.SOURCE:
            if not _is_market_data_kind(waiting):
                fault = "names an unsupported market-data kind"
            elif not _owner_read(lambda: _valid_owner_stream(waiting), pending.path):
                fault = "has an invalid market-data envelope"
            else:
                fault = None
            if fault:
                raise ResolveRefused(
                    f"input {shown(input_id)} in {pending.path} {fault}. "
                    "This command changed nothing. Keep the adapter stopped and check the pending input "
                    "against the engine's logs (docs/manual/redelivery.md).")
        retiring = {e["id"] for e in retirements}
        aside = {e["id"] for e in malformed}
        own = released_client_order_ids(engine_log_path) - at_broker
        # A malformed retirement that names an order the fresh run's log
        # released may be that run's own, which its engine reads, so it is
        # never set aside (fail closed, AGENTS.md rule 5).
        for e in malformed:
            if _orders_retired(e) & own:
                raise _fresh_runs_malformed_retirement(outbox.path, e, _orders_retired(e) & own, engine_log_path)
        # A stop after recording can leave this input's entries queued.
        # Finish that strike only for the same entries, never another
        # settlement's or a reused ID (fail closed, AGENTS.md rule 5), so the
        # fresh run's first book reading sees what an uninterrupted
        # settlement leaves (ADR 0019).
        prior_entries = [entry for e in previous for entry in e["outbox"]]
        unstruck = []
        if prior_entries:
            for entry in prior_entries:
                ident = entry["id"]
                if ident not in by_id:
                    continue
                if not _same_json(by_id[ident][0], entry):
                    raise ResolveRefused(
                        "outbox entry {} does not match the settlement record in {}; check the adapter's "
                        "folder before starting".format(_shown_id(ident), pending.run_ended_path))
                unstruck.append(ident)
        # Each set aside as the outbox holds it, byte for byte, never
        # written again from what was read (Outbox.set_aside).
        malformed_texts = [t for e, t in texts if e["id"] in aside]
        behind = [e for e in queued if e["id"] != input_id and e["id"] not in recorded and e["id"] not in aside
                  and ((e["event_type"] in (LIFECYCLE_TYPE, FILL_TYPE)
                        and e["payload"].get("client_order_id") in earlier)
                       or (e["id"] in retiring and e["payload"]["client_order_id"] not in own))]
        # The preserved entries are read before the first write even when
        # there is nothing new to set aside, so an unreadable side file stops
        # the settlement with nothing changed (fail closed, AGENTS.md rule 5;
        # docs/manual/redelivery.md, "Who runs the commands"). Only a regular
        # file is read: a link, dangling or not, a FIFO or a folder is refused
        # before any open, so none reads as absent or blocks the command.
        # That one inspection is kept: the read here and, when copying,
        # set_aside's locked read both verify the same file, so a file that
        # vanishes or is replaced after it is refused, never read as absent.
        set_aside_seen = _owner_stat(outbox.set_aside_path)
        if not malformed:
            try:
                _owner_read(lambda: outbox.set_aside_texts(inspected=set_aside_seen), outbox.set_aside_path)
            except OutboxInvalid as err:
                raise OutboxInvalid(
                    f"{err}. This command changed no settlement evidence. Stop for a person: leave the adapter "
                    "stopped and keep the files as they are (docs/manual/redelivery.md).") from err
        # A settlement is read at every later start (settled_orders), so a
        # report this build cannot read is never written into one (fail
        # closed, AGENTS.md).
        for report in [(waiting["id"], waiting.get("type"), waiting.get("schema_version"), waiting.get("payload"))] + [
                (e["id"], e["event_type"], e["schema_version"], e["payload"]) for e in behind]:
            unread = report_versions.problem(*report)
            if unread:
                raise ResolveRefused("nothing is settled: {}".format(unread))
        named = [t for e in previous for t in e.get("set_aside", ())]
        unnamed = [t for t in malformed_texts if t not in named]
        # A retry can find the same text on several settlement lines.
        # Report each once in the order first named (docs/manual/redelivery.md).
        strike_notices = list(dict.fromkeys(named + unnamed))
        settlement = text = None
        if input_id not in recorded or behind or unnamed:
            settlement = {
                "input": waiting, "refused": RUN_ENDED, "reason": reason, "run": ended.run,
                "unsent": [cid for cid, _ in ended.unsent], "outbox": behind,
                "at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
                "session_date": (today or _session_today()).isoformat()}
            if unnamed:
                settlement["set_aside"] = unnamed
            # Encoded before anything is set aside, recorded or struck, so a
            # pending file holding NaN or an infinity, or a value too deeply
            # nested to encode, refuses the settlement with nothing changed
            # (fail closed, AGENTS.md). The settlement's line is encoded here
            # once, as record_run_ended writes it, and that text is the one
            # appended; it is read back as run_ended reads it first, so a
            # line too deeply nested to read is never written either.
            target = outbox.path
            try:
                for report in behind:
                    _encoded(report, target, report["id"])
                target = pending.path
                _encoded(waiting, target, input_id)
                target = pending.run_ended_path
                text = _run_ended_text(settlement, target)
                _strict_loads(text)
            except RecursionError:
                raise ResolveRefused("this command changed nothing: {} would hold a value too deeply nested to "
                                     "encode or read; check it against the engine's logs and the adapter's folder "
                                     "before starting".format(target)) from None
        # Every notice this command will print is formatted once before the
        # first write, so none first fails after one (_refuse_unshowable).
        _refuse_unshowable(
            [("{} line {}".format(pending.run_ended_path, n), t) for n, e in numbered
             if e["input"]["id"] == input_id for t in e.get("set_aside", ())]
            + [("{} element {}".format(outbox.path, number), t) for number, (_, t) in enumerate(texts, 1)
               if t in unnamed], outbox.set_aside_path)
        # Set aside first, then recorded, then struck: a stop after any step
        # leaves each entry in the outbox or the set-aside file, never in
        # neither, and the rerun copies none twice (fail closed, AGENTS.md).
        _owner_read(unchanged, pending.path)
        if malformed:
            try:
                outbox.set_aside(malformed_texts, inspected=set_aside_seen)
            except OutboxInvalid as err:
                raise OutboxInvalid(
                    f"{err}. This command changed no settlement evidence: it set nothing aside, recorded nothing "
                    f"and struck nothing, and the pending input remains in {pending.path}. Any settlement already "
                    f"in {pending.run_ended_path} and any copy already in {outbox.set_aside_path} stand. Stop for "
                    "a person: leave the adapter stopped and keep the files as they are (docs/manual/redelivery.md)."
                ) from err
            except OutboxLockError as err:
                raise ResolveRefused(f"{err} Cannot set aside entries. This command changed nothing.") from err
        if settlement is not None:
            pending.record_run_ended(settlement, text=text)

        def check_strike(snapshot, *, error=None):
            """Refuse an unreadable or over-depth snapshot before striking even one entry (docs/manual/redelivery.md)."""
            if error is None:
                for number, (entry, _) in enumerate(snapshot, 1):
                    if _json_fault(entry, _JSON_DEPTH):
                        reason = (f"{outbox.path} element {number} of the strike's locked reread nests values more "
                                  f"than {_JSON_DEPTH} levels deep: it is not as the adapter records an entry")
                        break
                else:
                    return
            elif isinstance(error, OutboxInvalid):
                reason = str(error)
            elif isinstance(error, OSError):
                reason = f"{outbox.path} cannot be read at the strike's locked reread: {error.strerror}"
            else:
                reason = f"{outbox.path} cannot be read as JSON at the strike's locked reread: {error}"
            if settlement is None:
                progress = (f"The settlement already recorded in {pending.run_ended_path} stands. "
                            "No new settlement line was recorded.")
            else:
                progress = f"This command recorded the settlement in {pending.run_ended_path}."
            if strike_notices:
                progress += f" Each entry listed below is named in {pending.run_ended_path}."
            refusal = OutboxInvalid(
                f"{reason}. {progress} The strike did not run: every entry queued in {outbox.path} remains queued, "
                f"and the pending input remains in {pending.path}. Stop for a person: leave the adapter stopped "
                "and keep the files as they are (docs/manual/redelivery.md).")
            refusal.set_aside = strike_notices
            raise refusal from error

        # Recorded first, so a stop before the strike still keeps every
        # entry it names from the fresh run (the loop strikes what a
        # settlement names); struck in one write, so an entry no JSON writer
        # of the adapter writes is never written again.
        try:
            outbox.strike_all([input_id] + unstruck + [e["id"] for e in behind + malformed],
                              check=check_strike, missing_ok=not texts)
        except OutboxLockError as err:
            err.progress = (f"The settlement in {pending.run_ended_path} stands. The strike did not run. "
                            f"Queued entries remain queued and the pending input remains in {pending.path}.")
            err.set_aside = strike_notices
            raise
        try:
            unchanged()
        except (ValueError, RecursionError) as err:
            # Decode errors, OutboxInvalid and ResolveRefused are ValueErrors.
            # Even unreadable or deeply nested JSON leaves the settlement in
            # force (docs/manual/redelivery.md, "Who runs the commands").
            raise SettledNotCleared(
                "input {} is settled (recorded in {}, its outbox entries struck) but the pending file {} changed "
                "or could not be read before removal, so it is left in place: check it against the engine's logs "
                "and the adapter's folder before starting".format(input_id, pending.run_ended_path, pending.path),
                strike_notices) from err
        pending.clear()
        # Every entry this input's settlements set aside, so a rerun after a
        # stop past the strike still tells the owner of each.
        return strike_notices


def settle_ended_run(pending, engine_log_path, by, reason, now=None):
    """Settle, for the fresh run's approval, every order the ended run released that the adapter's records show never sent.

    The owner's decision of 2026-10-22, and ADR 0019's amendment of
    2026-10-17, reading 4: a sale back to 98% the adapter never sent spent
    nothing, so the fresh run may try it again; but the ended run's engine
    can no longer be told, so its log still records the attempt. With the
    adapter stopped and the run whose durable log is engine_log_path ended,
    this reads every input that log commits, the input awaiting its reply
    (which must have been sent to that run: PendingInput.run_of_for_owner,
    run_identity) and every earlier one, and writes PendingInput.never_sent_path
    (the file `operator approve -never-sent` reads, internal/restart
    ReadSettlements) whole again: one line for each order a committed reply
    released to be sent that the adapter's records show never sent, with
    the log's file name, the run, the input that released it, the evidence,
    and the retirement it amounts to, retired by the owner named by with
    reason (internal/event OrderRetiredPayload, "owner retired"). Lines of
    other logs are kept as they are, and so is a line of this log whose
    order is still never sent; a line whose order is no longer (the owner
    found it at IBKR and marked it sent) is withdrawn.

    Take the pending lock exclusively and engine lock shared without
    waiting, then wait for the exclusive outbox lock. Hold all three from
    the queue read through the strike. An unsafe outbox lock or a malformed
    queued retirement stops the command before it creates or withdraws
    evidence. The command makes no broker query. Each pass considers
    the ended log and lifecycle reports and
    fills recorded and still queued at outbox acquisition, regardless of
    event time. A producer waiting behind this command records too late
    for this pass (docs/manual/redelivery.md).

    The records that show an order never sent (fail closed, AGENTS.md):
    for the waiting input's orders, the write-ahead record leaves it
    unmarked (NEVER_SENT_UNMARKED, or NEVER_SENT_REFUSED when the relay
    recorded refusing it), or marks it never sent with the owner's or the
    adapter's decision for it the last recorded (NEVER_SENT); for an earlier
    input's, whose marks were cleared with it, the last decision recorded for
    the order is one of NEVER_SENT_DECISIONS, recorded for that input
    (NEVER_SENT). A decision is evidence only when it names its input and
    its run: one recorded with neither (by a relay before the fields, or by
    hand) never is. Every other order is refused, never settled: one marked
    handed over, allowed to be sent again, sent, or at the broker (the relay
    found IBKR showing it, AT_BROKER, or its last decision says so), one the
    log released more than once (one release may have been sent), one whose
    last decision another run recorded (its "run" is not this log's), or
    records a "run" that is not a run's identifier, a never-sent mark no
    such decision backs, a decision recorded for another input, or with no
    input or no run, and one the ended log or
    the outbox shows IBKR reported on (so it was sent) or the log already
    retires. Of these, the refusals the owner must act on carry their reason
    (EndedRunSettlement.refused); an order simply sent (marked sent,
    reported on as the records expect, retired in the log, or an earlier
    input's with no never-sent decision) is only counted
    (EndedRunSettlement.sent), so no refusal is lost among them.

    For each order settled, in this order, so a stop part way is finished by
    running it again: a decision is recorded (DECIDE_NEVER_SENT, with the
    log, and the outbox entries struck below), the file is written, the
    order is marked never sent, so no relay sends it and the owner can mark
    it sent, and every retirement of it queued in the outbox, in either ID
    form, is struck off, since the fresh run's engine must refuse one for
    an order it never released (ADR 0026, amended 2026-10-22, "The
    adapter"). A torn last line of the file (a write cut short) is dropped
    and reported. Returns an EndedRunSettlement.

    Refuses (ResolveRefused, nothing changed) an empty reason, no name or the
    adapter's own, a run as root or as any user but the one that owns the
    adapter's files (as retire), while an adapter holds the pending file,
    an engine instance lock beside engine_log_path that is missing, busy,
    cannot be inspected or locked, or is not the same single regular file
    when locked and just before writing (_ended_instance, ADR 0019), an
    input awaiting its reply sent to another run, nothing to settle from
    (no input awaiting its reply and no decision recorded), and, with no
    input awaiting its reply, a log whose run is not the run the adapter's
    decisions last record (PendingInput.record_decision), which is the run
    that ended (fail closed, AGENTS.md). Before any settlement write,
    even with no input waiting, PendingInput.run_of_for_owner refuses a
    .run record that is not a regular file (a link, dangling or not, a
    FIFO or a folder), has changed since inspection, names an empty
    or whitespace-padded run or lacks a bare log file name.
    The two lock checks cannot detect a replacement before open or
    after the last check. now, the clock the settlement is stamped
    from, defaults to the time now.
    """
    if not reason or not reason.strip():
        raise ResolveRefused("a reason is required: it is kept with each settlement and carried into the approval")
    if not by or not by.strip() or by == RETIRED_BY_ADAPTER:
        raise ResolveRefused("--by must name the owner settling the ended run's orders; {!r} is not a person".format(by))
    what = "settles an ended run's orders"
    inspected = _owner_stat(pending.path)
    decisions = None
    if inspected is None:
        decisions = _owner_stat(pending.decisions_path)
        if decisions is None:
            raise ResolveRefused(
                "no input awaits its reply in {} and the adapter recorded no decision beside it, so the "
                "ended run left no order to settle: approve the fresh run without -never-sent".format(pending.path))
        _refuse_unless_owner(_effective_user(), decisions.st_uid, what)
    held, inspected = _lock_for_owner(pending, what, inspected=inspected)
    try:
        ended = _ended_instance(engine_log_path)
        try:
            return _settle_ended_run(pending, inspected, decisions, engine_log_path, held, ended, by, reason,
                                     (now or _utc_now)())
        except OutboxLockError as err:
            raise ResolveRefused(f"{err} This command changed nothing. No settlement was created or withdrawn.") from err
        finally:
            os.close(ended)
    finally:
        os.close(held)


def _ended_instance(engine_log_path):
    """Return the shared instance lock descriptor or refuse settlement (ADR 0019).

    The engine creates ENGINE_LOCK before its log and holds it exclusively
    across the instance's logs, including a resume's new log (cmd/engine
    lockInstance). Without that file the run's end cannot be proved.
    Check its identity here just after locking and again in _settle_ended_run
    just before writing. The caller must hold the descriptor through the strike.
    Never replace the file. Neither check detects a substitution before
    open or after the last check.
    """
    path = os.path.join(os.path.dirname(engine_log_path), ENGINE_LOCK)
    irregular = ("the engine's instance lock {} is not a regular file: whether the run of {} has ended cannot be "
                 "proved, so nothing is settled".format(path, engine_log_path))
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except FileNotFoundError:
        raise ResolveRefused(
            "the engine's instance lock {} does not exist. Without it the command cannot prove that the run of {} "
            "has ended. This command neither creates nor withdraws a settlement, and any prior evidence that "
            "applies still stands (docs/manual/redelivery.md).".format(path, engine_log_path)) from None
    except OSError as err:
        if err.errno == errno.ELOOP:
            raise ResolveRefused(irregular) from err
        raise ResolveRefused("the engine's instance lock {} cannot be opened ({}): whether the run of {} has ended "
                             "cannot be proved, so nothing is settled".format(
                                 path, err.strerror or err, engine_log_path)) from None
    try:
        try:
            opened = os.fstat(fd)
        except OSError as err:
            raise ResolveRefused("the engine's instance lock {} cannot be inspected ({}): whether the run of {} has "
                                 "ended cannot be proved, so nothing is settled".format(
                                     path, err, engine_log_path)) from err
        if not stat.S_ISREG(opened.st_mode):
            raise ResolveRefused(irregular)
        try:
            fcntl.flock(fd, fcntl.LOCK_SH | fcntl.LOCK_NB)
        except BlockingIOError:
            raise ResolveRefused("the engine of {} still runs (it holds the instance lock {}, in a resume's new log "
                                 "too): that run has not ended, so nothing is settled for it; stop the engine "
                                 "first".format(engine_log_path, path)) from None
        except OSError as err:
            raise ResolveRefused("the engine's instance lock {} cannot be locked ({}): whether the run of {} has ended "
                                 "cannot be proved, so nothing is settled".format(
                                     path, err.strerror or err, engine_log_path)) from None
        _engine_lock_intact(fd, engine_log_path)
    except BaseException:
        os.close(fd)
        raise
    return fd


def _engine_lock_intact(fd, engine_log_path):
    """Require the shared lock to cover the one file at the engine's lock path (ADR 0019).

    A refusal names the engine's state folder, not the adapter's, and says
    nothing is settled or withdrawn (docs/manual/redelivery.md).
    """
    path = os.path.join(os.path.dirname(engine_log_path), ENGINE_LOCK)
    unproved = ("whether the run of {} has ended cannot be proved, so nothing is settled or withdrawn; check the "
                "engine's state folder {} (docs/manual/redelivery.md)".format(engine_log_path, os.path.dirname(path)))
    try:
        _lock_intact(fd, path)
    except ResolveRefused as err:
        raise ResolveRefused("the engine's instance lock {} changed, or is not a regular file with one link: "
                             "{}".format(path, unproved)) from err
    except OSError as err:
        raise ResolveRefused("the engine's instance lock {} cannot be inspected ({}): {}".format(
            path, err, unproved)) from err


def _settle_ended_run(pending, inspected, decisions_inspected, engine_log_path, held, ended, by, reason, now):
    log = os.path.basename(engine_log_path)
    run = run_identity(engine_log_path)
    waiting = pending.load_for_owner(inspected)
    input_id = waiting.get("id") if isinstance(waiting, dict) else None
    # Check even after clear: the decisions then identify the ended run,
    # but an unsafe .run still refuses the command (docs/manual/redelivery.md).
    sent_to = pending.run_of_for_owner()
    if inspected is not None:
        if sent_to is None or sent_to["input_id"] != input_id or sent_to["run"] != run:
            raise ResolveRefused(
                "input {} awaiting its reply was not sent to the run whose durable log is {} ({} records {}): give "
                "--journal the log of the run that ended, the one the adapter sent it to".format(
                    input_id, engine_log_path, pending.run_path, "nothing for it" if sent_to is None or
                    sent_to["input_id"] != input_id else "run {}".format(sent_to["run"])))
        decisions = None
    else:
        # With no input waiting, the run the adapter's decisions last record
        # is the run that ended: --journal must be its log. The decisions
        # are read strictly (PendingInput.decisions_for_owner), and a run that is
        # missing from every one, or malformed in the last, proves no run
        # (fail closed, AGENTS.md).
        decisions = pending.decisions_for_owner(decisions_inspected)
        recorded = [d["run"] for d in decisions if "run" in d]
        if not recorded:
            raise ResolveRefused(
                "no input awaits its reply in {}, and none of the adapter's decisions ({}) records the run it was "
                "made in (each was recorded before the field, or none was recorded), so which run ended, and which "
                "of its orders were never sent, cannot be proved: nothing is settled, so each order's sale stays "
                "attempted in the fresh run. Check IBKR for every order the ended run released, sell by hand any "
                "sale still needed, and approve the fresh run without -never-sent (docs/manual/redelivery.md)".format(
                    pending.path, pending.decisions_path))
        if not _is_run(recorded[-1]):
            raise ResolveRefused(
                "the last of the adapter's decisions ({}) to record a run records {!r}, not a run's identifier, so "
                "which run ended cannot be told: nothing is settled; check the decisions file against the engine's "
                "logs before settling (docs/manual/redelivery.md)".format(pending.decisions_path, recorded[-1]))
        if recorded[-1] != run:
            raise ResolveRefused(
                "{} is not the run that ended: no input awaits its reply, and the adapter's decisions ({}) name run "
                "{} last, not {}; give --journal the log of run {}, the run that ended".format(
                    engine_log_path, pending.decisions_path, recorded[-1], run, recorded[-1]))
    groups = _committed_groups(engine_log_path).groups
    retired, reported = set(), set()
    for g in groups:
        for _, kind, envelope in g:
            payload = envelope["payload"]
            if (kind == LOG_INPUT and isinstance(payload, dict) and _is_text(payload.get("client_order_id"))
                    and envelope["type"] in (RETIRED_TYPE, LIFECYCLE_TYPE, FILL_TYPE)):
                (retired if envelope["type"] == RETIRED_TYPE else reported).add(payload["client_order_id"])
    outbox = Outbox(pending.path + OUTBOX_SUFFIX)
    # A report queued before this acquisition defeats a never-sent claim.
    # Keep that evidence current through the strike (ADR 0019, "A sale
    # an ended run never sent").
    with outbox._locked(held, ended):
        queued = outbox.load()
        retirements, malformed = _queued_retirements(queued)
        guidance = ("Nothing was settled, withdrawn or struck. Keep the files intact and leave the adapter stopped "
                    "for a person to check IBKR and the saved records.")
        if malformed:
            raise ResolveRefused(
                f"outbox entry {_shown_id(malformed[0]['id'])} is not a retirement as the relay queues one. {guidance}")
        reported |= {e["payload"].get("client_order_id") for e in queued
                     if e["event_type"] in (LIFECYCLE_TYPE, FILL_TYPE) and isinstance(e["payload"], dict)}
        marks = pending.handovers()
        refusal = pending.refusal()
        if decisions is None:
            decisions = pending.decisions()
        last = {}
        for d in decisions:
            last[d["client_order_id"]] = d
        entries, torn = pending.read_never_sent(repair=True)
        mine = {e["retirement"]["client_order_id"]: e for e in entries if e["log"] == log}
        stamp = _stamp(now)
        today = now.astimezone(SESSION_ZONE).date()
        releases = [(g[0][2]["id"], _plain(envelope["payload"])) for g in groups for _, kind, envelope in g[1:]
                    if kind == LOG_DECISION and envelope["type"] == RELEASED and isinstance(envelope["payload"], dict)
                    and envelope["payload"].get("send") is True
                    and _is_text(envelope["payload"].get("client_order_id"))]
        times = Counter(order["client_order_id"] for _, order in releases)
        settled, kept, refused, sent, new = [], [], [], [], {}
        struck = {}
        judged = set()
        for released_by, order in releases:
            cid = order["client_order_id"]
            if cid in judged:
                # Released more than once: refused once, at its first release.
                continue
            judged.add(cid)
            why, evidence = _never_sent_evidence(cid, released_by, released_by == input_id, marks.get(cid),
                                                 last.get(cid), refusal, retired, reported, times[cid], run)
            if evidence is None:
                if why:
                    refused.append((cid, why))
                else:
                    sent.append(cid)
                continue
            # A reused order ID does not make another input's retirement
            # ours. Check the log even on retry (ADR 0026, "The adapter").
            struck[cid] = _retirements_of(retirements, cid)
            named = RETIRED_ID + cid
            for entry in struck[cid]:
                if entry["payload"]["client_order_id"] != cid or entry["id"] not in (named, named + ":" + released_by):
                    raise ResolveRefused(
                        f"outbox entry {_shown_id(entry['id'])} does not match the ended log's release of order "
                        f"{_shown_name(cid)} by input {_shown_id(released_by)}. {guidance}")
            if cid in mine:
                kept.append(cid)
                continue
            settled.append(cid)
            new[cid] = {
                "log": log, "run": run, "input_id": released_by, "evidence": evidence,
                "retirement": {"account_id": order.get("account_id"), "client_order_id": cid,
                               "instrument_id": order.get("instrument_id"), "side": order.get("side"),
                               "quantity": order.get("quantity"), "limit_price": order.get("limit_price"),
                               "reason": RETIRED_BY_OWNER, "detail": reason, "retired_by": by, "retired_at": stamp}}
            if order.get("quantity_scale", 0):
                new[cid]["retirement"]["quantity_scale"] = order["quantity_scale"]
        still = set(settled) | set(kept)
        why_not = dict(refused)
        withdrawn = [(cid, why_not.get(cid, "its order is no longer one the ended run's records show never sent"))
                     for cid in mine if cid not in still]
        # Even with no decisions to record, a withdrawal can rewrite the file (ADR 0019).
        _engine_lock_intact(ended, engine_log_path)
        # The decision first: a stop before the file leaves an order settled
        # again on the next run from the same evidence, never one marked never
        # sent with no decision behind it.
        for cid in sorted(still):
            d = last.get(cid)
            if not (d is not None and d.get("decision") == DECIDE_NEVER_SENT and d.get("log") == log):
                pending.record_decision({"client_order_id": cid, "decision": DECIDE_NEVER_SENT, "reason": reason,
                                         "settled_by": by, "log": log, "run": run,
                                         "input_id": new[cid]["input_id"] if cid in new
                                         else mine[cid]["input_id"], "at": stamp, "session_date": today.isoformat(),
                                         "outbox": struck[cid]}, sent_to=sent_to)
        if torn is not None or new or withdrawn:
            pending.write_never_sent([e for e in entries if e["log"] != log or e["retirement"]["client_order_id"] in still]
                                     + [new[cid] for cid in settled])
        for cid in sorted(still):
            if marks.get(cid) is None:
                pending.mark(cid, NEVER_SENT)
        outbox._strike_locked({e["id"] for cid in still for e in struck[cid]})
        return EndedRunSettlement(tuple(settled), tuple(kept), tuple(withdrawn), tuple(refused), tuple(sent), torn)


def _never_sent_evidence(cid, released_by, waiting, mark, last, refusal, retired, reported, times, run):
    """Whether the adapter's records show cid, released by input released_by, never sent: (why not, evidence).

    evidence is the settlement's evidence, or None when the order is not
    settled. why is then empty for an order simply sent, which the owner
    need not act on (marked sent, reported on by IBKR as the records
    expect, already retired by the ended log, or an earlier input's with no
    never-sent decision), and otherwise names the refusal the owner must act
    on (settle_ended_run reads the rules). waiting says whether released_by
    is the input awaiting its reply, whose marks the write-ahead record
    holds; last is the last decision recorded for cid, or None; times how
    often the ended log, of run run, released cid.
    """
    decided = last.get("decision") if last is not None else None
    # A finding can survive a missing mark. Only an outstanding hand-over
    # mark permits --sent (docs/manual/redelivery.md, "Who runs the commands").
    action = ("leave the adapter stopped and have a person check IBKR and the saved records"
              if mark in (None, SENT) else "mark it sent with relay.py resolve --sent once checked")
    if mark == AT_BROKER or decided == DECIDE_AT_BROKER:
        return f"the relay found IBKR showing it (at-broker), so it was sent; {action}", None
    if mark == HANDING_OVER or resend_date(mark) is not None:
        return "it is marked {!r}, so it may have reached IBKR".format(mark), None
    if times > 1:
        return ("the ended log released it more than once ({} times), so it may have been sent under one release "
                "while another was not").format(times), None
    if last is not None and "run" in last and not _is_run(last["run"]):
        return ("its last decision records run {!r}, not a run's identifier, so which run it was made in cannot be "
                "told; its sale stays attempted: check the decisions file, and IBKR, and sell by hand any sale "
                "still needed").format(last["run"]), None
    if last is not None and "run" in last and last["run"] != run:
        return ("its last decision was recorded in run {}, not the ended log's run {}, so it is not this run's "
                "evidence").format(last["run"], run), None
    claims_never_sent = (mark == NEVER_SENT or mark is None and waiting
                         or decided in NEVER_SENT_DECISIONS and last.get("input_id") == released_by)
    if cid in reported:
        if claims_never_sent:
            return ("IBKR reported on it (the ended log or the outbox holds a venue's report) though the adapter's "
                    f"records show it never sent, so it was sent; {action}"), None
        return "", None
    if cid in retired:
        return "", None
    if mark == SENT:
        return "", None
    if mark is None and waiting:
        if refusal is not None and refusal["input_id"] == released_by and refusal["client_order_id"] == cid:
            return None, NEVER_SENT_REFUSED
        return None, NEVER_SENT_UNMARKED
    if decided not in NEVER_SENT_DECISIONS:
        if mark == NEVER_SENT:
            return "it is marked never sent, but no decision recorded for it says so", None
        # An earlier input's order with no never-sent decision was sent:
        # its input was cleared only once every order it released was.
        return "", None
    owner_input = last.get("input_id")
    if not _is_text(owner_input) or "run" not in last:
        # Recorded by a relay before the fields, or edited by hand: it cannot
        # say whose release, or which run, it settled, so it is never
        # settlement evidence (fail closed, AGENTS.md).
        return ("its last decision ({}) records {}, so whose release or which run it settled cannot be told and it "
                "is not settlement evidence; its sale stays attempted: check IBKR and sell by hand any sale still "
                "needed").format(decided, "no input" if not _is_text(owner_input) else "no run"), None
    if owner_input == released_by:
        return None, NEVER_SENT
    return ("its last decision ({}) was recorded for input {}, not input {}, so whose it is cannot be told".format(
        decided, owner_input, released_by)), None


def journalled_fills(path):
    """The fill IDs of every committed fill input in the engine's durable log at path (journalled_reports).

    Those the engine refused are among them: IBKR reported every one.
    """
    reports = journalled_reports(path)
    return reports.fills | set(reports.refused)


def journalled_reports(path):
    """The committed fills and ended orders in the engine's durable log at path (the engine's -log file).

    A JournalledReports: the fill ID of every committed fill input, those
    the engine records as refused apart from the rest with its reason (a
    fill counted in one group and refused in another was counted), and the
    client order ID of every order a committed lifecycle input ended
    (cancelled or invalid) or a committed retirement input retired, refused
    or not. records_refusals is whether the log's rules version records
    refusals (docs/manual/engine.md, "A venue report the engine refuses");
    where it is False nothing here says which fills the engine counted. A
    lifecycle input not as the IBKR adapter journals one (a version it has
    written, a client order ID and a status) is refused
    like a fill. A dry-run engine's synthetic lifecycle report
    (_is_synthetic) is its own decision, never IBKR's, and is skipped; any
    other lifecycle report, and any fill, that is a decision is refused,
    since the engine records none.

    The engine streams that log as it runs (ADR 0027), so it is read while
    the engine runs: the lines after the last commit are a group not yet
    made durable, and a last line without its newline is one still being
    written; neither holds a fill the engine recorded. Everything else is
    read strictly (fail closed, AGENTS.md): a log that cannot be opened, a
    header, record or commit not exactly as internal/journal writes it, a
    broken sequence or group, an envelope whose payload does not match its
    hash, or a fill input that is not whole, at a version the adapter has written,
    raises ResolveRefused naming the line. An unreadable log is never read
    as holding no fills. The record chain is the engine's own to verify
    (engine -resume, journal-query); this reads the shape and each payload.
    """
    fills = set()
    ended = set()
    refused = {}
    header, groups = _committed_groups(path)[:2]
    for group in groups:
        reason, damage = _mark(path, group)
        if damage is not None:
            raise ResolveRefused(damage)
        for at, kind, envelope in group:
            if _is_synthetic(kind, envelope):
                continue
            if envelope["type"] == FILL_TYPE:
                fill_id = _fill_id(path, at, kind, envelope)
                if reason is None:
                    fills.add(fill_id)
                else:
                    refused[fill_id] = reason
            elif envelope["type"] == LIFECYCLE_TYPE:
                client_order_id, status = _lifecycle(path, at, kind, envelope)
                if status in LIFECYCLE_TERMINAL:
                    ended.add(client_order_id)
            elif envelope["type"] == RETIRED_TYPE and kind == LOG_INPUT:
                ended.add(_retired(path, at, envelope))
    return JournalledReports(fills, ended, {f: why for f, why in refused.items() if f not in fills},
                             _records_refusals(header["strategy_version"]))


def _mark(path, group, conflict_stops=False):
    """Read a committed group's mark as CommittedInput's (refused, damaged).

    Check every mark against its own input before discarding decisions.
    Any invalid mark, marked observation or record whose line repeats a key
    stops the reader immediately (docs/manual/restart.md). For other reports, keep a processing failure
    or conflicting marks as damage (docs/manual/engine.md); conflict_stops
    raises the conflicting marks' damage as ResolveRefused instead, for a
    walk that would otherwise count the report as if unmarked (run_chain).
    """
    source = group[0][2]
    marks = []
    for at, kind, envelope in group:
        repeated = isinstance(envelope, engine_log.Repeated)
        if envelope["type"] != REFUSED_TYPE and not repeated:
            continue
        payload = envelope["payload"]
        failed = envelope["schema_version"] == PROCESSING_FAILED_VERSION
        if repeated:
            detail = "its line repeats a key ({}), so the record it holds is ambiguous".format(envelope.why)
        elif (kind != LOG_DECISION or envelope["schema_version"] not in (REFUSED_VERSION, PROCESSING_FAILED_VERSION)
                or envelope.get("causation_id") != source["id"]
                or not isinstance(payload, dict)
                or tuple(sorted(payload)) != (PROCESSING_FAILED_FIELDS if failed else REFUSED_FIELDS)
                or failed and payload["outcome"] != PROCESSING_FAILED
                or (payload["input_id"], payload["input_type"]) != (source["id"], source["type"])
                or source["type"] not in MARKED_TYPES
                or not _is_text(payload["reason"]) or not payload["reason"].strip()):
            detail = "invalid {} mark for this group's input".format(REFUSED_TYPE)
        elif source["type"] in OBSERVATIONS:
            detail = ("the engine counted {} {} and then failed" if failed else "the engine refused {} {}").format(
                source["type"], _shown_id(source["id"]))
        else:
            marks.append((at, failed, payload["reason"]))
            continue
        raise ResolveRefused("the engine's durable log {} at line {}: {}. The run stopped for a person. "
                             "Do not start on this log. Do not quarantine the log. See docs/manual/restart.md"
                             .format(path, at, detail))
    if not marks:
        return None, None
    if len(marks) > 1:
        damage = str(_unreadable(path, marks[1][0], "its group's input carries more than one {} mark, and the engine "
                                     "records at most one, so whether it counted the report is unknown (docs/manual/"
                                     'engine.md, "A report marked more than once")'.format(REFUSED_TYPE)))
        if conflict_stops:
            raise ResolveRefused(damage)
        return None, damage
    at, failed, reason = marks[0]
    if failed:
        return None, str(_unreadable(path, at, "its state needs investigation: the engine counted {} {} and then "
                                     'failed: {} (docs/manual/engine.md, "A report counted before the engine failed")'
                                     .format(source["type"], _shown_id(source["id"]), reason)))
    return reason, None


def _records_refusals(strategy_version):
    """Whether the engine stamping strategy_version ("<strategy>/<rules>+<build>", ADR 0016) records what it refuses.

    A version that cannot be read, or of a strategy that is not Boost or
    Momentum, does not say so, and is taken as one that does not (fail
    closed, AGENTS.md).
    """
    strategy, _, rest = strategy_version.partition("/")
    rules, built, _ = rest.partition("+")
    parts = rules.split(".")
    return (strategy in REFUSALS_FROM_STRATEGIES and bool(built) and len(parts) == 3 and all(p.isascii() and p.isdigit() for p in parts)
            and tuple(int(p) for p in parts) >= REFUSALS_FROM_RULES)


def _is_synthetic(kind, envelope):
    """Whether a committed record is a dry-run engine's own lifecycle report on an order it never sent, exactly as it records one.

    A decision, version 3 (whole shares) or 5 (fractional), marked
    synthetic, canceled and with an empty venue order ID (CONTEXT.md, "Order
    lifecycle report"; ADR 0026 point 3, "Mode"; internal/event
    LimitOrderLifecyclePayload.ValidateSchema). An input is never one,
    whatever its payload carries: every report IBKR made is an input.
    """
    payload = envelope["payload"]
    return (kind == LOG_DECISION and envelope["type"] == LIFECYCLE_TYPE
            and _quantity_schema(envelope["schema_version"], payload, kinds.ORDER_LIFECYCLE_SYNTHETIC[1],
                                 kinds.ORDER_LIFECYCLE_FRACTIONAL_SYNTHETIC[1])
            and payload.get("synthetic") is True and payload.get("status") == "canceled"
            and payload.get("order_id") == "")


def released_client_order_ids(path):
    """The client order ID of every order a committed decision in the engine's durable log at path released to be sent.

    Read as journalled_reports reads the log (ResolveRefused for one that
    cannot be read). These are the orders IBKR may show under this engine's
    client ID; reconciliation matches IBKR's open orders and executions
    against them (orders.match_on_reconnect).
    """
    released = set()
    for group in _committed_groups(path).groups:
        for _, kind, envelope in group:
            payload = envelope["payload"]
            if (kind == LOG_DECISION and envelope["type"] == RELEASED and isinstance(payload, dict)
                    and payload.get("send") is True and _is_text(payload.get("client_order_id"))):
                released.add(payload["client_order_id"])
    return released


def run_logs(path, today=None, settled=None, *, inspect=None):
    """The engine's durable log at path, then the log of each earlier run its Run approvals name, newest first.

    If supplied, inspect(log, groups) sees each log run_chain yields,
    including the log that stops the walk. The owner check retains no
    additional decoded groups. The result accumulates only paths.

    A fresh run's log holds one committed Run approval, whose previous_log
    is the run before it in the same directory, with that log's final
    record hash; that run's log may hold one in turn, back to the first run,
    which holds none or a first run's approval naming no previous log
    (run_chain, which walks the chain). IBKR's lists reach back past a restart (the day's
    executions, the session's open orders), so reconciliation and the
    report journal read the earlier runs of the chain too, but only those
    IBKR's lists can still show: the walk stops at the first earlier run
    whose committed inputs all fall on a New York date before yesterday's
    session (by event time and recorded time alike; yesterday's session is
    the weekday before today) and every order it released has ended, and
    leaves it and every run before it out. Every run of today's or
    yesterday's session is read whatever it released, so a run that
    released nothing never hides an earlier run whose order released after
    yesterday's close works today. An order has ended when a committed
    report ends it (cancelled or refused) or its committed fills reach its
    quantity, in that run's log or a later one of the chain (the adapter
    journals IBKR's reports into the run now running), or when the
    adapter's own durable records settle it (settled, a SettledOrders from
    PendingInput.settled_orders: an order never sent, left unsent by a
    run-ended settlement, or ended by reports settled there). Only an
    input's reports count: a decision (the dry-run engine's synthetic
    terminal report) is the engine's own, never IBKR's. A calendar date is
    never taken as proof an order ended: an earlier day's run with an order
    not ended is kept, and the walk goes on past it. The weekday is not the
    exchange's calendar: when the weekday before today was a holiday, a run
    of the session before it can be left out although an order it released
    after that close is still working; reconciliation then stops on that
    order ("no order the engine released explains"), never sends past it
    (docs/manual/paper-trading.md). today defaults to today in New York.
    Fail closed (ResolveRefused): a log that cannot be
    read, a log whose Run approval is not its second record, straight after
    its configuration (ADR 0027, amended 2026-10-17: the engine applies only
    that one, so any other names no earlier run; cmd/engine's
    checkRecordedApproval and internal/report's appliedApproval hold the same
    rule), more than one Run approval in a log, a previous_log that is not a
    bare file name, a previous_log_final_hash that is not the named log's
    last committed record hash (the engine checks the same at the fresh
    run's start; a log that differs is not the one approved), a named log
    with no committed record, a chain that names a log twice, or a log
    whose committed records break their record hash chain (run_chain).
    """
    yesterday = _yesterdays_session(today or _session_today())
    settled = settled or SettledOrders(frozenset(), {})
    ended, fills = set(settled.ended), dict(settled.fills)
    logs = []
    for current, groups, _ in run_chain(path):
        if inspect is not None:
            inspect(current, groups)
        ended, fills = _order_ends(current, groups, ended, fills)
        if logs and _last_session(groups) < yesterday and not _open_orders(groups, ended, fills):
            return logs
        logs.append(current)
    return logs


def run_chain(path):
    """Each run of the chain from the engine's durable log at path, newest first: (log path, committed groups, approval).

    approval is the payload of the run's one committed Run approval, or None
    for a run with none. A fresh run's approval names the run before it
    (previous_log, a bare file name beside it, with its final record hash),
    and the walk goes on to it; a first run's approval (schema version 3)
    names none and states the starting book, and the chain ends there, as it
    does at a run with no approval. Unlike run_logs, every run of the chain
    is given, however old: the adapter's comparison of a run's first reading
    after a close reads back to the last account snapshot or starting book
    of the chain (ADR 0019 and ADR 0027, amended 2026-10-18). Each log is
    read only when the walk reaches it. Fail closed (ResolveRefused), as
    run_logs states. Each log's committed records must also hold their
    record hash chain (LOG_CHAIN_ALGORITHM) before its groups are given: a
    log's final record hash binds its history only when every record's own
    hash is the one the chain gives (ADR 0027), so a record changed in place
    is refused, naming the log, never read as approved history. Every reader
    of the chain verifies it, each time it reads: the comparison's walk
    (book_basis), and run_logs, so the start reconciliation's order matching
    and the report journal it seeds, which run at every adapter start long
    after the engine checked the chain at the run's own start (AGENTS.md:
    fail closed). A log's approval is followed only when it is the one the
    engine applies, its second record straight after its configuration
    (_placed); any other is refused before the log is given and before the
    log it names is opened. Because the walk is lazy, a misplaced approval
    in a log older than a reader asks for is never met, as with every other
    fault in an older log; and book_basis.previous_close without fresh may
    take its kept bases in place of the earlier logs, unchecked by this rule
    (docs/manual/ibkr-adapter.md, "The book basis").
    """
    def read(log):
        return _chain_held(log, _committed_groups(log))

    seen = {os.path.realpath(path)}
    current, groups = path, read(path).groups
    while True:
        # Check before run_logs can drop an older run (docs/manual/restart.md).
        # Conflicting marks stop here too, for every reader of the chain
        # (run_logs, flex.read_chain, the book basis, the fills-since-close
        # walk): whether the engine counted the report is unknown, and the
        # book basis counts every fill the walk passes (docs/manual/engine.md,
        # "A report marked more than once"; AGENTS.md: fail closed). A single
        # processing failure stays counted.
        for group in groups:
            _mark(current, group, conflict_stops=True)
        _placed(current, groups, path)
        approvals = [envelope for group in groups for _, kind, envelope in group
                     if kind == LOG_INPUT and envelope["type"] == RUN_APPROVED]
        if len(approvals) > 1:
            raise ResolveRefused("the engine's durable log {} holds {} Run approvals; a run holds at most one".format(
                current, len(approvals)))
        payload = approvals[0]["payload"] if approvals else None
        yield current, groups, payload
        if payload is None:
            return
        name = payload.get("previous_log") if isinstance(payload, dict) else None
        if name == "" and isinstance(payload.get("starting_book"), dict) and not payload.get(
                "previous_log_final_hash"):
            return  # a first run's approval: no run before it
        # A NUL byte names no file: refuse it here, named, before any path
        # call meets it (AGENTS.md: fail closed).
        if not _is_log_name(name):
            raise ResolveRefused("the Run approval in {} names previous_log {!r}, not a log file name in its "
                                 "directory".format(current, name))
        approved_hash = payload.get("previous_log_final_hash")
        previous = os.path.join(os.path.dirname(path), name)
        if os.path.realpath(previous) in seen:
            raise ResolveRefused("the Run approvals from {} name {} twice; the chain of runs must end at the first "
                                 "run".format(path, name))
        try:
            earlier = read(previous)
        except ResolveRefused as err:
            # An earlier run's log is evidence the comparison and the
            # reconciliation read back to (ADR 0027, amended 2026-10-18):
            # one missing or unreadable stops for a person, named.
            raise ResolveRefused(
                "the Run approval in {} names {}, the run before it, but that log cannot be read ({}): every "
                "earlier run's log of the chain stays beside the engine's, so put it back as the engine wrote it "
                "(docs/runbooks/durable-log.md)".format(current, name, err)) from None
        if earlier.final_hash is None or earlier.final_hash != approved_hash:
            raise ResolveRefused(
                "the Run approval in {} names {} with final record hash {!r}, but that log's final record hash is "
                "{}: it is not the log the owner approved, so its orders and reports are not taken as this "
                "engine's (docs/manual/paper-trading.md)".format(current, name, approved_hash,
                                                                 earlier.final_hash or "none (it holds no commit)"))
        seen.add(os.path.realpath(previous))
        current, groups = previous, earlier.groups


def _placed(current, groups, started):
    """Refuse (ResolveRefused) the log at current when its first Run approval is not its second record, straight after
    its configuration: the engine applies only that approval, so any other names no earlier run (ADR 0027, amended
    2026-10-17).

    Records are counted as the engine's recovery counts them, every committed
    record, inputs and decisions alike, so a decision in the configuration's
    group moves the approval off its place. The first approval input decides,
    as the engine's resume check meets it; a second one, after a placed
    approval, is the caller's "holds N Run approvals" refusal. started is the
    log the walk began at, so a refusal in an earlier log says which run's
    chain reaches it.
    """
    records = [(kind, envelope) for group in groups for _, kind, envelope in group]
    for i, (kind, envelope) in enumerate(records):
        if kind != LOG_INPUT or envelope["type"] != RUN_APPROVED:
            continue
        if i == 1 and records[0][0] == LOG_INPUT and records[0][1]["type"] == CONFIGURATION_TYPE:
            return
        where = ("do not start on this log" if current == started else
                 "do not start the adapter on a run whose chain reaches this log, as the chain from {} does"
                 .format(started))
        raise ResolveRefused(
            "the engine's durable log {} holds its Run approval {} as record {}, not as its second record straight "
            "after its configuration, so the engine did not apply it and it names no earlier run (ADR 0027, amended "
            "2026-10-17). The run stopped for a person: keep the log unchanged, do not restore or move the log it "
            "names, and {} (docs/manual/restart.md, \"Investigating a Boost approval\"; for an IRA, \"Resuming after "
            "a crash\")".format(current, _shown_id(envelope.get("id")), i + 1, where))


def _yesterdays_session(today):
    """The weekday before today: the session whose DAY orders released after its close may still work today.

    Near the first date the calendar holds, date.min: every run is then read.
    """
    if today <= date.min + timedelta(days=3):
        return date.min
    day = today - timedelta(days=1)
    while day.weekday() >= 5:
        day -= timedelta(days=1)
    return day


def _order_ends(path, groups, ended, fills):
    """ended and fills with the reports committed as inputs in groups (the log at path) added, as new values.

    ended is the client order IDs a committed lifecycle input ended; fills
    each committed fill input's fill ID to (client order ID, quantity), so
    a fill both struck at a settlement and committed counts once. Only an
    input is IBKR's report: a decision (the dry-run engine's synthetic
    terminal report, version 3, synthetic: true) is skipped. Each input is
    read as journalled_reports reads it (ResolveRefused for one that cannot
    be read).
    """
    ended, fills = set(ended), dict(fills)
    for group in groups:
        for at, kind, envelope in group:
            if kind != LOG_INPUT:
                continue
            if envelope["type"] == FILL_TYPE:
                fill_id = _fill_id(path, at, kind, envelope)
                fills[fill_id] = (envelope["payload"]["client_order_id"],
                                  shares(envelope["payload"]["quantity"], envelope["payload"].get("quantity_scale", 0)))
            elif envelope["type"] == LIFECYCLE_TYPE:
                client_order_id, status = _lifecycle(path, at, kind, envelope)
                if status in LIFECYCLE_TERMINAL:
                    ended.add(client_order_id)
            elif envelope["type"] == RETIRED_TYPE:
                ended.add(_retired(path, at, envelope))
    return ended, fills


def _open_orders(groups, ended, fills):
    """The client order IDs of the orders the decisions in groups released to be sent that have not ended.

    An order has ended when it is in ended, or when its fills in fills
    reach its released quantity; a release whose quantity cannot be read
    as a count is never taken as filled (fail closed: the run is kept).
    """
    filled = {}
    for cid, quantity in fills.values():
        filled[cid] = filled.get(cid, 0) + quantity
    still = set()
    for group in groups:
        for _, kind, envelope in group:
            payload = envelope["payload"]
            if not (kind == LOG_DECISION and envelope["type"] == RELEASED and isinstance(payload, dict)
                    and payload.get("send") is True and _is_text(payload.get("client_order_id"))):
                continue
            cid = payload["client_order_id"]
            whole = released_quantity(payload)
            if cid in ended or (whole is not None and filled.get(cid, 0) >= whole):
                continue
            still.add(cid)
    return still


def released_quantity(payload):
    """The whole quantity, in shares, a risk.order.released decision's payload released, or None.

    None when its quantity and quantity_scale cannot be read as a count at a
    valid scale: such an order is never taken as filled (fail closed). The
    one reading of a release's quantity for both judges of whether an order
    has ended (_open_orders here, and the adapter loop's order-due check).
    """
    quantity = payload.get("quantity")
    scale = payload.get("quantity_scale", 0)
    if _is_count(quantity) and valid_scale(scale) and quantity <= INT64_MAX:
        return shares(quantity, scale)
    return None


def _last_session(groups):
    """The latest New York date among the event and recorded times of the committed inputs in groups.

    A time that cannot be read counts as no earlier than any day, so the
    walk goes on past it rather than leave a run out.
    """
    latest = date.min
    for group in groups:
        envelope = group[0][2]
        for k in ("event_time", "recorded_at"):
            latest = max(latest, _session_date({"event_time": envelope[k]}) or date.max)
    return latest


class ReleasedContracts:
    """The IBKR contract the marks before each release name (ADR 0026 point 3).

    Reuse the shared committed-log reader; refresh only when the file changes.
    Every version-3 mark for the stock committed before the release counts,
    the ones the engine refused included (it commits a refused input too), so
    the adapter never repeats the engine's rules for keeping a mark
    (targetweight momentum_run applyMark). Marks that all name one contract
    name it; marks that differ in any field refuse the order rather than
    choose. A mark after the release never counts.
    """

    def __init__(self, path):
        self._path = path
        self._stamp = None
        self._contracts = {}

    def __call__(self, order):
        try:
            stat = os.stat(self._path)
        except OSError as e:
            raise ResolveRefused("cannot read the engine's durable log {}: {}".format(self._path, e)) from e
        stamp = (stat.st_dev, stat.st_ino, stat.st_size, stat.st_mtime_ns, stat.st_ctime_ns)
        if stamp != self._stamp:
            self._contracts = _released_contracts(_committed_groups(self._path).groups)
            self._stamp = stamp
        named = self._contracts.get((order["client_order_id"], order["instrument_id"]))
        if named is None:
            return None
        if len(named) > 1:
            raise UnsendableOrder("recorded marks name more than one contract for {!r}: {}".format(
                order["instrument_id"], ", ".join(sorted(named))))
        # A version-3 mark without a contract names an empty one, which the sender refuses.
        return json.loads(next(iter(named))) or {}


def _released_contracts(groups):
    """{(client_order_id, instrument_id): the distinct contracts, as JSON, named before it}, or None when no mark names one."""
    seen, contracts = {}, {}
    for group in groups:
        for _, kind, envelope in group:
            payload = envelope["payload"]
            if (kind == LOG_INPUT and (envelope["type"], envelope["schema_version"]) == kinds.MARK_CONTRACT):
                # A payload that is not an object, or names no stock by a
                # string, is one the engine refused; it names no stock.
                if not isinstance(payload, dict) or not isinstance(payload.get("instrument_id"), str):
                    continue
                contract = payload.get("contract")
                seen.setdefault(payload["instrument_id"], set()).add(json.dumps(contract, sort_keys=True))
            elif kind == LOG_DECISION and envelope["type"] == RELEASED:
                named = seen.get(payload["instrument_id"])
                contracts[(payload["client_order_id"], payload["instrument_id"])] = frozenset(named) if named else None
    return contracts


def read_engine_log(path, verify_chain=False):
    """The run's identity and every committed input in the engine's durable log at path, read as journalled_reports reads it.

    An EngineLog: the header's configuration hash and strategy version,
    which every input the adapter sends carries (ADR 0016), and each
    committed group's input in log order. next_sequence is the sequence the
    engine expects of its next input: one past the last committed input's
    (1 for a log with none). released is each committed risk.order.released
    decision in log order, with the sequence of the input whose group
    released it, sent or not: the limit check bounds a sell's fills by its
    release (ADR 0026 point 3). A group not yet committed holds no input and
    releases nothing. A log that cannot be read as the engine writes it
    raises ResolveRefused, never read as holding no inputs. Each input
    carries the engine's mark that it refused it (docs/manual/engine.md, "A
    venue report the engine refuses"); a log of rules before 1.43.0 marks
    none, whatever its engine refused, so no mark never means counted.
    verify_chain also refuses a log whose committed records break their
    record hash chain, as run_logs does (ADR 0027); off by default.
    """
    found = _committed_groups(path)
    if verify_chain:
        _chain_held(path, found)
    header, groups = found[:2]
    inputs, released = [], []
    for group in groups:
        envelope = group[0][2]
        inputs.append(CommittedInput(envelope["id"], envelope["type"], envelope["schema_version"],
                                     envelope["sequence"], envelope["payload"], *_mark(path, group)))
        released.extend(ReleasedOutput(envelope["sequence"], decision["payload"]) for _, kind, decision in group
                        if kind == LOG_DECISION and decision["type"] == RELEASED)
    last = max((i.sequence for i in inputs), default=0)
    return EngineLog(header["configuration_hash"], header["strategy_version"], tuple(inputs), last + 1,
                     tuple(released))


# What FollowedEngineLog.read gives: the header's configuration hash and
# strategy version, the engine's next sequence (as read_engine_log's), the
# last commit's record hash and where the chain first breaks (as
# engine_log.read's), and why the log was read whole, or None
# (engine_log.Appended's restarted).
FollowedReading = namedtuple("FollowedReading", ("configuration_hash", "strategy_version", "next_sequence",
                                                 "final_hash", "chain_break", "restarted"))


class FollowedEngineLog:
    """The engine's durable log at path, read before each input the send loop sends, parsing only what was appended.

    Each read gives what read_engine_log gives of the log as it stands, and
    holds and identity what its inputs and run_identity give, read by
    engine_log.Follower: the log's earlier bytes are hashed again, never
    parsed again, and a log whose earlier bytes changed, that shrank or
    that is another file is read whole again, so a log a full read refuses
    is refused with the same ResolveRefused (fail closed, AGENTS.md). It
    keeps each committed input's ID and the two inputs a run's identity
    is read from, never the payloads (docs/live-trading/lessons-2026-10.md
    L1), so a caller that needs a committed input's content reads the log
    whole (read_engine_log).
    """

    def __init__(self, path):
        self.path = path
        self._follower = engine_log.Follower(path, keep=self._input_head)
        self._clear()

    def _input_head(self, group):
        """Check the committed group's marks before discarding decisions (docs/manual/restart.md)."""
        _mark(self.path, group)
        n, kind, envelope = group[0]
        return [(n, kind, {k: envelope[k] for k in ("id", "type", "recorded_at", "sequence")})]

    def _clear(self):
        self._ids, self._last = set(), 0
        self._first = self._approval = None

    def read(self):
        """A FollowedReading of the log as it stands now; ResolveRefused when read_engine_log would refuse it."""
        try:
            found = self._follower.read()
        except ResolveRefused:
            self._clear()
            raise
        except engine_log.LogUnreadable as err:
            self._clear()
            raise _refused(err) from None
        if found.restarted:
            self._clear()
        for group in found.groups:
            envelope = group[0][2]
            self._ids.add(envelope["id"])
            self._last = max(self._last, envelope["sequence"])
            if self._first is None:
                self._first = group
            if self._approval is None and envelope["type"] == RUN_APPROVED:
                self._approval = group
        header = found.header
        return FollowedReading(header["configuration_hash"], header["strategy_version"], self._last + 1,
                               found.final_hash, found.chain_break, found.restarted)

    def holds(self, input_id):
        """Whether the log, at the last read, commits an input under input_id."""
        return input_id in self._ids

    def identity(self):
        """run_identity of the log at the last read; ResolveRefused, as run_identity's, when it names no run."""
        return _identity(self.path, [g for g in (self._approval, self._first) if g is not None])


def _committed_groups(path):
    """The durable log at path as an engine_log.CommittedLog, read strictly by the reader the data job shares.

    Its header, its committed groups (each a list of (line number, kind,
    envelope)), its last commit's record hash (None for a log with no
    commit), every committed record's hash and where the chain first breaks.
    Fail closed (ResolveRefused) on a log not as the engine writes it.
    """
    try:
        return engine_log.read(path)
    except engine_log.LogUnreadable as err:
        raise _refused(err) from None


def _chain_held(path, found):
    """found, _committed_groups(path)'s, unless a committed record breaks its record hash chain (ADR 0027)."""
    if found.chain_break is not None and found.chain_break <= len(found.record_hashes):
        raise ResolveRefused(
            "the engine's durable log {} breaks its record hash chain at sequence {}: a record there is not "
            "the one the engine wrote, so its history is not read as approved (docs/runbooks/durable-log.md)"
            .format(path, found.chain_break))
    return found


def _refused(err):
    """ResolveRefused for the shared reader's engine_log.LogUnreadable."""
    if err.line is None:
        return ResolveRefused("cannot read the engine's durable log {}: {}".format(err.path, err.why))
    return _unreadable(err.path, err.line, err.why)


def _unreadable(path, n, why):
    return ResolveRefused(
        "the engine's durable log {} cannot be read at line {}: {}. It is not read as holding no fills, and "
        "nothing is acknowledged: give the engine's -log file as the engine writes it "
        "(docs/runbooks/durable-log.md)".format(path, n, why))


# The record hash chain (LOG_CHAIN_ALGORITHM), as the shared reader computes it.
log_chain_seed = engine_log.chain_seed
log_chain_next = engine_log.chain_next
_canonical_bytes = engine_log.canonical_bytes
_utc = engine_log.utc


def _quantity_fields(payload, fields):
    """Exact legacy or fractional record fields (ADR 0015; ADR 0026, D7-F)."""
    if not isinstance(payload, dict) or not valid_scale(payload.get("quantity_scale", 0)):
        return False
    expected = fields + (("quantity_scale",) if payload.get("quantity_scale", 0) else ())
    return tuple(sorted(payload)) == tuple(sorted(expected))


def _quantity_schema(version, payload, legacy, fractional):
    """A schema and its quantity scale agree; an unknown scale never falls back to whole shares."""
    if type(version) is not int or not isinstance(payload, dict):
        return False
    scale = payload.get("quantity_scale", 0)
    return valid_scale(scale) and version == (fractional if scale else legacy)


def _refuse_unlisted(path, n, kind, envelope):
    """ResolveRefused, naming the way out, for a committed report of IBKR's at a version the adapter never wrote."""
    unlisted = kind == LOG_INPUT and report_versions.unlisted(
        envelope.get("id"), envelope.get("type"), envelope["schema_version"], envelope["payload"])
    if unlisted:
        raise ResolveRefused("the engine's durable log {} cannot be read at line {}: {}".format(path, n, unlisted))


def _fill_id(path, n, kind, envelope):
    """The fill ID of a committed fill input exactly as the engine reads one, else ResolveRefused."""
    payload = envelope["payload"]
    _refuse_unlisted(path, n, kind, envelope)
    if kind != LOG_INPUT or not report_versions.reads(FILL_TYPE, envelope["schema_version"], payload) or not is_fill(payload):
        raise _unreadable(path, n, "it is a fill but not an input {} version {} (whole shares) or "
                                   "version {} (quantity_scale integer 10000) as the engine reads one".format(
            FILL_TYPE, FILL_VERSION, FILL_FRACTIONAL_VERSION))
    return payload["fill_id"]


def is_fill(payload):
    """Whether payload is a fill input's payload exactly as the engine reads one (internal/event TargetWeightFillPayload)."""
    return (isinstance(payload, dict) and _quantity_fields(payload, FILL_FIELDS)
            and all(_is_text(payload[k]) for k in ("account_id", "client_order_id", "fill_id", "instrument_id"))
            and payload["side"] in ("buy", "sell") and _is_count(payload["quantity"])
            and payload["quantity"] <= INT64_MAX
            and _is_number(payload["price"]) and payload["price"] > 0
            and _is_number(payload["commission"]) and payload["commission"] >= 0
            and _is_time(payload["filled_at"], WHOLE_SECOND))


def _lifecycle(path, n, kind, envelope):
    """(client order ID, status) of a committed lifecycle input as the IBKR adapter journals one, else ResolveRefused."""
    payload = envelope["payload"]
    _refuse_unlisted(path, n, kind, envelope)
    if (kind != LOG_INPUT or not report_versions.reads(LIFECYCLE_TYPE, envelope["schema_version"], payload)
            or not _is_text(payload.get("client_order_id")) or not _is_text(payload.get("status"))):
        raise _unreadable(path, n, "it is a lifecycle report but not an input {} version {} (whole shares) or "
                                   "version {} (quantity_scale integer 10000) as the adapter journals one".format(
            LIFECYCLE_TYPE, LIFECYCLE_VERSION, LIFECYCLE_FRACTIONAL_VERSION))
    return payload["client_order_id"], payload["status"]


def _retired(path, n, envelope):
    """The client order ID a committed retirement input names, else ResolveRefused."""
    payload = envelope["payload"]
    if (not _quantity_schema(envelope["schema_version"], payload, RETIRED_VERSION, RETIRED_FRACTIONAL_VERSION) or not isinstance(payload, dict)
            or not _is_text(payload.get("client_order_id"))):
        raise _unreadable(path, n, "it is a retirement but not an input {} version {} (whole shares) or "
                                   "version {} (quantity_scale integer 10000) as the adapter journals one".format(
            RETIRED_TYPE, RETIRED_VERSION, RETIRED_FRACTIONAL_VERSION))
    return payload["client_order_id"]


_is_text = engine_log.is_text


def _is_run(value):
    """Whether value can be a run's identity (run_identity): a non-empty string with no surrounding space."""
    return _is_text(value) and value == value.strip()


def _is_log_name(name):
    """Whether name is a bare log file name: text, no folder part, not . or .., and no NUL byte.

    A NUL byte names no file, so it is refused before any path call meets it
    (AGENTS.md: fail closed). Both a Run approval's previous_log (ADR 0027,
    amended 2026-10-17: the approval names the latest earlier log's file
    name) and a .run record's log must pass (docs/manual/redelivery.md,
    "Who runs the commands").
    """
    return _is_text(name) and os.path.basename(name) == name and name not in (".", "..") and "\x00" not in name


def _is_outbox_entry(entry):
    """Whether entry is one outbox entry as Outbox writes it.

    A stream entry's envelope must name the same input as the entry itself:
    its ID, type, schema version, event time and payload, each stated in the
    envelope and equal to the entry's own as JSON (_same_json): false is
    never 0 and 1 is never 1.0 (docs/manual/ibkr-adapter.md, "The margin
    ratio").
    """
    if not isinstance(entry, dict) or tuple(sorted(entry)) not in (OUTBOX_FIELDS, OUTBOX_STREAM_FIELDS,
                                                                   OUTBOX_RUN_FIELDS):
        return False
    if not _is_text(entry["id"]) or not isinstance(entry["payload"], dict):
        return False
    if "run" in entry:
        return _is_text(entry["run"])
    if "envelope" not in entry:
        return True
    return _matches_entry_fields(entry, entry["envelope"])


def _matches_entry_fields(entry, envelope):
    """Match all five fields AdapterLoop._envelope takes from an entry (docs/manual/redelivery.md)."""
    if not isinstance(envelope, dict):
        return False
    for key, field in (
            ("id", "id"), ("type", "event_type"), ("schema_version", "schema_version"),
            ("event_time", "event_time"), ("payload", "payload")):
        if key not in envelope or not _same_json(envelope[key], entry[field]):
            return False
    return True


def _is_market_data_kind(envelope):
    """Whether the envelope names the data job and a type and version it writes (ADR 0015)."""
    version = envelope.get("schema_version")
    return (envelope.get("source") == kinds.SOURCE and type(version) is int and _is_text(envelope.get("type"))
            and (envelope["type"], version) in kinds.KINDS)


def _same_market_data_kind(queued, other):
    """Both copies must name the same kind the data job writes (ADR 0015, docs/manual/redelivery.md)."""
    return (_is_market_data_kind(queued) and _is_market_data_kind(other)
            and _same_json([queued["type"], queued["schema_version"]], [other["type"], other["schema_version"]]))


_STREAM_TEXT = ("correlation_id", "recorded_at", "configuration_hash", "strategy_version")


def _valid_owner_stream(envelope):
    """Validate a supported market-data envelope before settlement (internal/event.Envelope, ADRs 0015 and 0017)."""
    if tuple(sorted(envelope)) != engine_log.STREAM_FIELDS:
        return False
    # Only the adapter's extra full snapshot ends an ID so; a market-data
    # input that does is never settled (docs/manual/market-data.md, "A file
    # the adapter would refuse").
    if not _is_text(envelope["id"]) or envelope["id"].endswith(kinds.URGENT_SNAPSHOT_ID_SUFFIXES):
        return False
    zero = (datetime.min.replace(tzinfo=timezone.utc), 0)
    return (all(_is_text(envelope[k]) for k in _STREAM_TEXT)
            and _is_count(envelope["sequence"]) and envelope["sequence"] < 2 ** 64
            and _is_count(envelope["envelope_version"]) and envelope["envelope_version"] == ENVELOPE_VERSION
            and all(_is_time(envelope[k], TIME) and engine_log._exact(envelope[k]) != zero
                    for k in ("event_time", "recorded_at"))
            and isinstance(envelope["payload"], dict) and engine_log.stream_payload_hash_matches(envelope))


def _queued_payload_hash_matches(envelope):
    """Verify the payload in the queued envelope's key order (ADR 0017, docs/manual/redelivery.md).

    Settlement storage sorts keys, so only the queued copy retains the order
    the adapter would send. A missing hash or a non-finite number fails closed.
    """
    if "payload_hash" not in envelope:
        return False
    try:
        return engine_log.stream_payload_hash_matches(envelope)
    except ValueError:
        return False


def _matches_stream_copy(queued, other, *, warm_up):
    """Compare stream envelopes of the same supported kind (ADR 0015, docs/manual/redelivery.md).

    The owner (warm_up=False) validates both envelopes' metadata and payload
    hashes and compares every field except sequence and recorded_at.
    The drain (warm_up=True, ADR 0027) verifies the queued hash once
    before comparing settlements. Here it requires an integer sequence
    and four nonempty run and send text fields, exempting all five from
    comparison across runs.
    """
    if not _same_market_data_kind(queued, other):
        return False
    if warm_up:
        for envelope in (queued, other):
            if type(envelope.get("sequence")) is not int or not all(_is_text(envelope.get(k)) for k in _STREAM_TEXT):
                return False
        exempt = (*_STREAM_TEXT, "sequence")
    else:
        if not _valid_owner_stream(queued) or not _valid_owner_stream(other):
            return False
        exempt = ("sequence", "recorded_at")
    return _same_json({k: v for k, v in queued.items() if k not in exempt},
                      {k: v for k, v in other.items() if k not in exempt})


def _matches_waiting_copy(entry, waiting):
    """Match a loaded outbox entry to the input awaiting a reply (docs/manual/redelivery.md, "Who runs the commands").

    AdapterLoop._envelope stamps ordinary and batch inputs with SOURCE
    and replaces only sequence and recorded_at on a stream.
    A batch's run names the stream folder, never the engine identity in .run.
    """
    source = waiting.get("source")
    if source == kinds.SOURCE:
        return "envelope" in entry and _matches_stream_copy(entry["envelope"], waiting, warm_up=False)
    if source != SOURCE or "envelope" in entry:
        return False
    if "run" in entry and entry["event_type"] not in OUTBOX_BATCH_TYPES:
        return False
    return _matches_entry_fields(entry, waiting)


def _finite_copy_numbers(entry):
    """Check every number, including send-time fields omitted from comparison (docs/manual/redelivery.md).

    The waiting copy is excluded from the settlement's outbox list, so
    encoding the settlement cannot check it. JSON encoding alone also
    accepts integers past a float's range (_is_number).
    """
    remaining = [entry]
    while remaining:
        value = remaining.pop()
        if isinstance(value, dict):
            remaining.extend(value.values())
        elif isinstance(value, list):
            remaining.extend(value)
        elif type(value) in (int, float) and not _is_number(value):
            return False
    return True


# The deepest nesting of objects and arrays resolve --run-ended judges in a
# pending input, each outbox entry (including the strike's locked reread)
# and each set-aside entry (on file or quoted in a settlement). The top
# level counts as 1, as the market-data recorder bounds its rows
# (adapter/marketdata/record.py, STREAM_DEPTH). A saved .run-ended line
# holds the input at level 2 and each struck entry at level 3, so it is
# allowed two more. A fixed cap, not the interpreter's recursion limit,
# decides what is refused, so every comparison, format and encode that
# follows stays well inside the stack (docs/manual/redelivery.md, "Who runs
# the commands"; fail closed, AGENTS.md rule 5).
_JSON_DEPTH = 64
_RUN_ENDED_DEPTH = _JSON_DEPTH + 2


def _json_fault(value, limit):
    """Whether the decoded JSON value nests objects and arrays more than limit levels deep, the top level 1.

    Walked with an explicit stack, as _finite_copy_numbers walks, never by
    recursion, so the walk itself never meets the recursion limit. It judges
    depth only.
    """
    remaining = [(value, 1)]
    while remaining:
        item, depth = remaining.pop()
        if isinstance(item, (dict, list)):
            if depth > limit:
                return True
            remaining.extend((child, depth + 1) for child in (item.values() if isinstance(item, dict) else item))
    return False


def _refuse_folded_envelopes(path, entries):
    """OutboxInvalid naming the first of entries (element N, from 1) whose envelope names fold (_envelope_fault)."""
    for n, entry in enumerate(entries, 1):
        fault = _envelope_fault(entry)
        if fault is not None:
            raise OutboxInvalid("{} element {}'s envelope {}".format(path, n, fault))


def _same_json(a, b):
    """Whether a and b are the same JSON value: type for type (false is never 0, 1 never 1.0), key order aside.

    Every "as JSON" comparison of saved copies goes through this one helper,
    so no two drift. It takes decoded JSON values only (a Decimal or other
    non-JSON value raises TypeError); a NaN in both copies is equal here and
    refused where amounts are judged.
    """
    return _canonical_json(a) == _canonical_json(b)


def _canonical_json(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"))


def _is_entry_text(text):
    """Whether text is the text of one outbox entry (Outbox.load_texts), as a settlement's set_aside names it."""
    if not isinstance(text, str):
        return False
    try:
        entry = _strict_loads(text)
        # Past the cap it is not an entry, and is never compared as one.
        return not _json_fault(entry, _JSON_DEPTH) and _is_outbox_entry(entry)
    except (ValueError, RecursionError):  # _StatedTwice included: a text stating a name twice is not an entry
        # Nested too deeply to read is not an entry either, so its line is
        # refused by number, never a traceback (fail closed, AGENTS.md).
        return False


_is_count = engine_log.is_count


def _is_number(value):
    """Whether value is a finite JSON number (not a bool); an integer past a float's range is not (fail closed, AGENTS.md)."""
    if not isinstance(value, (int, float)) or isinstance(value, bool):
        return False
    try:
        return math.isfinite(value)
    except OverflowError:
        return False


# JSON's whitespace, and one decoder, for _element_texts.
_JSON_SPACE = re.compile(r"[ \t\n\r]*")
_JSON_DECODER = json.JSONDecoder()


def _element_texts(text):
    """The text of each element of text, a JSON list json.loads reads, exactly as written there, in order."""
    at = _JSON_SPACE.match(text).end()
    if text[at:at + 1] != "[":
        raise ValueError("not a JSON list")
    at = _JSON_SPACE.match(text, at + 1).end()
    texts = []
    if text[at:at + 1] == "]":
        return texts
    while True:
        _, end = _JSON_DECODER.raw_decode(text, at)
        texts.append(text[at:end])
        at = _JSON_SPACE.match(text, end).end()
        if text[at:at + 1] == "]":
            return texts
        if text[at:at + 1] != ",":
            raise ValueError("not a JSON list")
        at = _JSON_SPACE.match(text, at + 1).end()


_is_time = engine_log.is_time


def acknowledge_correction(pending, exec_id, corrects, reason, fills):
    """Record the owner's acknowledgement that IBKR's execution exec_id corrects execution corrects.

    fills holds the fill IDs the engine's durable log holds (journalled_fills).
    Refuses (ResolveRefused, nothing changed) when run as root or as any user but the one
    that owns the adapter's files (`sudo -u ti-trader` on the server),
    while an adapter holds the
    pending file, an empty reason, a pair that is not a correction (the same
    execId base, another last segment: reports.check_acknowledged), a
    correction of an execution the journal does not hold as a fill (the
    engine has no original to keep, so the shares are reconciled by hand),
    and a correction already acknowledged as correcting another execution. The
    journal then passes over that correction on every start; it is never a
    fill, so the engine keeps the original's figures and the owner
    reconciles the difference (ADR 0019).
    """
    from reports import check_acknowledged
    if not reason or not reason.strip():
        raise ResolveRefused("a reason is required: it is kept with the acknowledgement")
    try:
        check_acknowledged({exec_id: corrects})
    except ValueError as err:
        raise ResolveRefused(str(err)) from None
    if corrects not in fills:
        raise ResolveRefused(
            "execution {} was never recorded as a fill in the engine's durable log, so there is no original fill for "
            "the engine to keep: the correction is not acknowledged. Reconcile the order's shares by hand "
            "(docs/runbooks/reconciliation.md) before the adapter starts again".format(corrects))
    held, _ = _lock_for_owner(pending, "acknowledges a correction")
    try:
        known = pending.acknowledged_corrections().get(exec_id)
        if known is not None and known != corrects:
            raise ResolveRefused("execution {} is already acknowledged as a correction of {}".format(exec_id, known))
        pending.record_correction({"exec_id": exec_id, "corrects": corrects, "reason": reason,
                                   "at": datetime.now(timezone.utc).isoformat(timespec="seconds")})
    finally:
        os.close(held)


def acknowledge_late_fill(pending, exec_id, after, reason, fills, ended, refused=None, records_refusals=False):
    """Record the owner's acknowledgement that IBKR's execution exec_id was reported after order after ended.

    fills, ended, refused and records_refusals are what the engine's durable
    log holds (journalled_reports). A trade the engine refused is never
    acknowledged: the stop is the engine refusing the saved input again at
    every start, which no acknowledgement ends, so the person is told it is
    in no book and what does end it, with the engine's reason, its account
    numbers masked (ADR 0028); in a log whose rules do not record
    refusals, only that the log cannot say (docs/manual/redelivery.md).
    Refuses (ResolveRefused, nothing changed) when run as root or as any user but the one
    that owns the adapter's files (`sudo -u ti-trader` on the server),
    while an
    adapter holds the pending file, an empty reason, an execId without the
    base and last segment IBKR's have or an empty order
    (reports.check_late_fills), a trade the log holds as a fill, an order
    neither the log holds a committed cancellation or refusal of nor the
    input awaiting its reply in pending cancels or refuses (the journal
    seeds its ended orders from that input too, so a stop before the engine
    commits it is still cleared here), and a trade already acknowledged as
    after another order. The journal then passes over that trade on every
    start. The engine refuses a fill on an order already ended
    (internal/event OrderReports), so it is never a fill: the next start's
    reconciliation (ADR 0025 point 5) reports its shares as a position
    difference, the engine goes Degraded then, and the reconciliation
    runbook's recovery settles it (ADR 0019), with this record as the
    trade's evidence.
    """
    from reports import check_late_fills
    if not reason or not reason.strip():
        raise ResolveRefused("a reason is required: it is kept with the acknowledgement")
    try:
        check_late_fills({exec_id: after})
    except ValueError as err:
        raise ResolveRefused(str(err)) from None
    if refused and exec_id in refused:
        raise ResolveRefused(
            "the engine refused execution {} ({}): it is in no book, and acknowledging it would not help, since the "
            "engine refuses it again at every start, so nothing is acknowledged. Check the trade in IBKR, settle the "
            "ended run (relay.py settle-ended-run) and start an approved fresh run "
            "(docs/manual/redelivery.md)".format(exec_id, mask_account_numbers(refused[exec_id])))
    if exec_id in fills and not records_refusals:
        raise ResolveRefused(
            "execution {} is recorded as a fill in the engine's durable log, but this log does not record refusals "
            "(its rules version is not {} or later), so it cannot say whether the engine counted the trade or refused it: "
            "nothing is acknowledged; check whether the adapter stopped on this input. If it did, the trade is in no "
            "book: check it in IBKR, settle the ended run (relay.py settle-ended-run) and start an approved fresh "
            "run (docs/manual/redelivery.md)".format(exec_id, ".".join(map(str, REFUSALS_FROM_RULES))))
    if exec_id in fills:
        raise ResolveRefused("execution {} is recorded as a fill in the engine's durable log: it is not a trade "
                             "after its order ended, so there is nothing to acknowledge".format(exec_id))
    held, inspected = _lock_for_owner(pending, "acknowledges a late fill")
    try:
        if after not in ended and not _ends(pending.load_for_owner(inspected), after):
            raise ResolveRefused(
                "order {0} is recorded as cancelled or refused neither in the engine's durable log nor as the input "
                "awaiting its reply in {1}, so execution {2} is not a trade after it ended and is not acknowledged. "
                "Give --after the order the adapter's stop names; if it is that order, the adapter and the engine "
                "disagree on it: leave the adapter stopped, check order {0}'s trades in IBKR and reconcile the "
                "account by hand (docs/runbooks/reconciliation.md)".format(after, pending.path, exec_id))
        known = pending.acknowledged_late_fills().get(exec_id)
        if known is not None and known != after:
            raise ResolveRefused("execution {} is already acknowledged as a trade after order {}".format(
                exec_id, known))
        pending.record_late_fill({"exec_id": exec_id, "after": after, "reason": reason,
                                  "at": datetime.now(timezone.utc).isoformat(timespec="seconds")})
    finally:
        os.close(held)


def _ends(envelope, client_order_id):
    """Whether envelope, the input awaiting its reply, is a lifecycle input cancelling or refusing client_order_id.

    The adapter's journal seeds its ended orders from every input it
    journalled, the one awaiting its reply among them, while the engine's
    log holds that one only once it is committed; reading it here keeps the
    command's judgement of "ended" the same as the journal's.
    """
    if not isinstance(envelope, dict) or envelope.get("type") != LIFECYCLE_TYPE:
        return False
    payload = envelope.get("payload")
    return (report_versions.reads(LIFECYCLE_TYPE, envelope.get("schema_version"), payload)
            and payload.get("client_order_id") == client_order_id and payload.get("status") in LIFECYCLE_TERMINAL)


def _order_session(envelope, released_session=None):
    """Date sends and resends alike (docs/manual/paper-trading.md, "A paper day").

    An order report that ends or fills an order (a fill, or a lifecycle
    report cancelling or refusing it) dates the orders it releases by the
    session that order was released for, released_session(client order ID)
    (ReleasedSessions), never by the report's own times: a lifecycle
    report's event time is the adapter's receipt time, so a cancel at a
    session's close first received after midnight, at a weekend or on a
    holiday would otherwise date buys a day late, on stale limits (ADR
    0026, amended 2026-12-05, release-dating note of 2026-12-11). With no released_session,
    or none known for that order, it has no session (fail closed: the
    sender never takes it). An order released for a day with no NYSE
    session (a holiday, a weekend: a morning delivery's) works the next
    session, so that session dates the report's releases (_working_session).
    Every other input is dated as follows.

    Use the recorded New York date only on or before the next NYSE session
    after the event's New York date (ADR 0026, release-dating note of
    2026-12-15), by the calendar the data job shares; otherwise use the
    event's date so the sender refuses a stale order. Both times must be
    readable and both dates in the calendar's years; never guess a date.
    """
    ended = _reported_order(envelope)
    if ended is not None:
        released_on = released_session(ended) if released_session is not None and _is_text(ended) else None
        return None if released_on is None else _working_session(released_on)
    event = _session_date(envelope)
    recorded = _session_date({"event_time": (envelope or {}).get("recorded_at")})
    if event is None or recorded is None:
        return None
    calendar = marketdata_module("nyse_calendar")
    try:
        calendar.is_trading_day(event)  # raises OutOfRange outside the calendar's years
        calendar.is_trading_day(recorded)
        following = calendar.sessions_after(event, 1)[0]
    except calendar.OutOfRange:
        return None
    return recorded if recorded <= following else event


def _working_session(day):
    """The NYSE session a DAY order released for day works: day itself, else the next trading day after it.

    By the NYSE calendar the data job shares; a day outside its years has
    none (None, fail closed: never guessed).
    """
    calendar = marketdata_module("nyse_calendar")
    try:
        return day if calendar.is_trading_day(day) else calendar.sessions_after(day, 1)[0]
    except calendar.OutOfRange:
        return None


def _reported_order(envelope):
    """The client order ID a fill or a terminal lifecycle input reports on (False when it names none), else None."""
    if not isinstance(envelope, dict):
        return None
    payload = envelope.get("payload")
    payload = payload if isinstance(payload, dict) else {}
    if envelope.get("type") == FILL_TYPE or (envelope.get("type") == LIFECYCLE_TYPE
                                             and payload.get("status") in LIFECYCLE_TERMINAL):
        return payload.get("client_order_id") or False
    return None


class ReleasedSessions:
    """The session each order a committed decision in the engine's durable log released to be sent was dated by.

    Called with a client order ID, it returns that session, or None when
    the log holds no such release or its session cannot be read. Each
    release is dated by its input exactly as the relay dated it
    (_order_session), a report's by the order it ends, found earlier in the
    same log. Read by the shared committed-log reader, refreshed only when
    the file changes; a log that cannot be read raises ResolveRefused (fail
    closed, AGENTS.md).
    """

    def __init__(self, path):
        self._path = path
        self._stamp = None
        self._sessions = {}

    def __call__(self, client_order_id):
        try:
            stat = os.stat(self._path)
        except OSError as e:
            raise ResolveRefused("cannot read the engine's durable log {}: {}".format(self._path, e)) from e
        stamp = (stat.st_dev, stat.st_ino, stat.st_size, stat.st_mtime_ns, stat.st_ctime_ns)
        if stamp != self._stamp:
            self._sessions = _released_sessions(_committed_groups(self._path).groups)
            self._stamp = stamp
        return self._sessions.get(client_order_id)


def _released_sessions(groups):
    """{client order ID: the session its release was dated by, or None} for every release to be sent, in log order."""
    sessions = {}
    for group in groups:
        source = group[0][2] if group and group[0][1] == LOG_INPUT else None
        for _, kind, envelope in group:
            payload = envelope.get("payload")
            if (kind == LOG_DECISION and envelope.get("type") == RELEASED and isinstance(payload, dict)
                    and payload.get("send") is True and _is_text(payload.get("client_order_id"))):
                sessions.setdefault(payload["client_order_id"],
                                    _order_session(source, sessions.get) if source is not None else None)
    return sessions


def _session_date(envelope):
    """The New York date of an input's event time, or None when it has none that can be read."""
    text = (envelope or {}).get("event_time")
    if not isinstance(text, str):
        return None
    try:
        at = datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError:
        return None
    if at.tzinfo is None:
        return None
    return at.astimezone(SESSION_ZONE).date()


def _say(text, file=None, *, single_line=False):
    """Print one line of the operator command's output with every account number masked as <account>.

    Rule: ADR 0028 (the account numbers are secrets): what main prints is pasted into tickets and chats. Only the
    printed line is masked; the files the command writes keep their full evidence.
    """
    masked = mask_account_numbers(text)
    print(_single_line_notice(masked) if single_line else masked, file=file)


def main(argv=None, today=None):
    """The relay's operator command; returns the process exit status."""
    parser = argparse.ArgumentParser(prog="relay.py",
                                     description="The owner's settlements while the adapter is stopped.")
    commands = parser.add_subparsers(dest="command", required=True)
    cmd = commands.add_parser("resolve", help="mark a stopped hand-over sent, allow it to be sent again, or "
                                              "settle an order the sender refused for good as never sent")
    cmd.add_argument("pending_file", help="the adapter's pending-input file (not the .handover file)")
    cmd.add_argument("client_order_id", metavar="ID", help="the client order ID; with --run-ended, the input ID")
    which = cmd.add_mutually_exclusive_group(required=True)
    which.add_argument("--sent", dest="decision", action="store_const", const=DECIDE_SENT,
                       help="IBKR shows the order at all (working, filled or cancelled): never send it again; "
                            "also for a never-sent order IBKR shows after all")
    which.add_argument("--resend", dest="decision", action="store_const", const=DECIDE_RESEND,
                       help="IBKR has no trace of it and it was committed today: send it again at its original limit")
    which.add_argument("--never-sent", dest="decision", action="store_const", const=DECIDE_NEVER_SENT,
                       help="the order the adapter is refusing before any mark, which it always will: never "
                            "send it")
    which.add_argument("--not-handed-over", dest="decision", action="store_const", const=DECIDE_NOT_HANDED_OVER,
                       help="an order the adapter stopped on before placeOrder (it recorded that nothing was handed "
                            "to IB Gateway), once IBKR's order history shows no order under its tag: never send it")
    which.add_argument("--run-ended", dest="decision", action="store_const", const=DECIDE_RUN_ENDED,
                       help="the input an earlier engine run left awaiting its reply, which the adapter stopped on at "
                            "a fresh run's start: refuse it and the orders it released unsent, never send them")
    cmd.add_argument("--journal", metavar="ENGINE_LOG",
                     help="with --run-ended or --resend: the durable log of the engine run now running (its -log "
                          "file); --resend needs it for an order an order report released")
    cmd.add_argument("--set-aside-malformed", action="store_true",
                     help="with --run-ended: move malformed retirements to the outbox's .set-aside file "
                          "(kept, never sent), print them and settle the input. Set aside only eligible entries, "
                          "never the waiting input's own copy or a retirement naming an order of the fresh run")
    cmd.add_argument("--reason", required=True, help="what IBKR showed, or why it was refused; kept with the decision")
    ack = commands.add_parser("acknowledge-correction",
                              help="acknowledge IBKR's correction of an execution, so the adapter can start again")
    ack.add_argument("pending_file", help="the adapter's pending-input file")
    ack.add_argument("--journal", required=True, metavar="ENGINE_LOG",
                     help="the engine's durable log (its -log file, which it writes as it runs; ADR 0027), which "
                          "must hold the corrected execution as a committed fill")
    ack.add_argument("exec_id", help="the correction's execution ID")
    ack.add_argument("--corrects", required=True, help="the execution ID it corrects (the fill the engine holds)")
    ack.add_argument("--reason", required=True, help="what IBKR's trades show; kept with the acknowledgement")
    late = commands.add_parser("acknowledge-late-fill",
                               help="acknowledge a trade IBKR reported after its order was recorded cancelled or "
                                    "refused, so the adapter can start again; it is left to reconciliation")
    late.add_argument("pending_file", help="the adapter's pending-input file")
    late.add_argument("--journal", required=True, metavar="ENGINE_LOG",
                      help="the engine's durable log (its -log file), which must hold the order's cancellation or "
                           "refusal and not the trade as a fill")
    late.add_argument("exec_id", help="the trade's execution ID")
    late.add_argument("--after", required=True, metavar="CLIENT_ORDER_ID",
                      help="the client order ID of the order the trade was reported after")
    late.add_argument("--reason", required=True, help="what IBKR's trades show; kept with the acknowledgement")
    ret = commands.add_parser("retire", help="retire the order the adapter stopped at because IBKR can never "
                                             "accept it as it stands, once its cause is found, so the adapter "
                                             "goes on; journalled as a refusal with your reason")
    ret.add_argument("pending_file", help="the adapter's pending-input file")
    ret.add_argument("client_order_id", metavar="ID", help="the client order ID the adapter's stop names")
    ret.add_argument("--by", required=True, help="your name, the owner retiring it; journalled with it")
    ret.add_argument("--reason", required=True, help="why it is retired and what was fixed; journalled with it")
    ended = commands.add_parser("settle-ended-run",
                                help="once the engine run the adapter's waiting input was sent to has ended, settle "
                                     "each order it released that the adapter never sent, for the fresh run's "
                                     "approval (operator approve -never-sent), and never send it")
    ended.add_argument("pending_file", help="the adapter's pending-input file")
    ended.add_argument("--journal", required=True, metavar="ENGINE_LOG",
                       help="the durable log of the engine run that ended (its -log file), the one the waiting "
                            "input was sent to")
    ended.add_argument("--by", required=True, help="your name, the owner settling them; kept with each settlement")
    ended.add_argument("--reason", required=True, help="why the run ended before they were sent; kept with each")
    args = parser.parse_args(argv)
    pending = PendingInput(args.pending_file)
    try:
        if args.command == "settle-ended-run":
            done = settle_ended_run(pending, args.journal, args.by, args.reason)
            if done.torn is not None:
                _say("dropped a torn last line of {} (a write cut short): {!r}".format(pending.never_sent_path,
                                                                                      done.torn))
            for cid, why in done.withdrawn:
                _say("order {}'s settlement withdrawn: {}".format(cid, why))
            # Only the refusals the owner must act on are listed, so none is
            # lost among the orders simply sent, which are counted.
            for cid, why in done.refused:
                _say("order {} not settled: {}".format(cid, why))
            if done.sent:
                _say("{} order(s) the ended run sent or its log already retires: nothing to settle".format(
                    len(done.sent)))
            if done.refused:
                _say("{} order(s) not settled above: each one's sale stays attempted in the fresh run until you act "
                     "on it as its line says".format(len(done.refused)))
            _say("{} order(s) settled as never sent in {} ({} already settled); {}".format(
                len(done.settled), pending.never_sent_path, len(done.kept),
                "approve the fresh run with operator approve -never-sent {}".format(pending.never_sent_path)
                if done.settled or done.kept else "approve the fresh run without -never-sent"))
            return 0
        if args.command == "retire":
            retire(pending, args.client_order_id, args.by, args.reason, today=today)
            _say("order {} retired: journalled for the engine as a refusal ({}), never sent; start the adapter "
                 "and it goes on".format(args.client_order_id, RETIRED_BY_OWNER))
            return 0
        if args.command == "acknowledge-late-fill":
            reports = journalled_reports(args.journal)
            acknowledge_late_fill(pending, args.exec_id, args.after, args.reason, reports.fills, reports.ended,
                                  reports.refused, reports.records_refusals)
            _say("execution {} acknowledged as a trade after order {} ended; it is not recorded as a fill: "
                 "reconcile the account".format(args.exec_id, args.after))
            return 0
        if args.command == "acknowledge-correction":
            acknowledge_correction(pending, args.exec_id, args.corrects, args.reason,
                                   journalled_fills(args.journal))
            _say("execution {} acknowledged as a correction of {}".format(args.exec_id, args.corrects))
            return 0
        if args.decision == DECIDE_RUN_ENDED:
            if not args.journal:
                raise ResolveRefused("--run-ended needs --journal, the durable log of the engine run now running, to "
                                     "tell an earlier run's input from that run's")

            def show_set_aside(texts, file=None):
                for text in texts:
                    _say(_set_aside_notice(text, pending.path + OUTBOX_SUFFIX + SET_ASIDE_SUFFIX),
                         file=file, single_line=file is not None)

            try:
                aside = resolve_run_ended(pending, args.client_order_id, args.reason, args.journal, today=today,
                                          set_aside_malformed=args.set_aside_malformed)
            except OutboxInvalid as err:
                _say(f"refused: {err}", file=sys.stderr)
                show_set_aside(getattr(err, "set_aside", ()), file=sys.stderr)
                return 1
            except SettledNotCleared as err:
                show_set_aside(err.set_aside)
                raise
            show_set_aside(aside)
            _say("input {} settled: refused for {}; nothing of it is sent".format(args.client_order_id, RUN_ENDED))
            return 0
        if args.journal and args.decision != DECIDE_RESEND:
            raise ResolveRefused("--journal is only for --run-ended or --resend")
        if args.set_aside_malformed:
            raise ResolveRefused("--set-aside-malformed is only for --run-ended")
        resolve(pending, args.client_order_id, args.decision, args.reason, today=today, engine_log_path=args.journal)
    except OutboxLockError as err:
        _say(f"stopped: {err}", file=sys.stderr)
        for text in err.set_aside:
            _say(_set_aside_notice(text, pending.path + OUTBOX_SUFFIX + SET_ASIDE_SUFFIX),
                 file=sys.stderr, single_line=True)
        return 1
    except (ResolveRefused, HandoverRecordInvalid, OutboxInvalid, FileNotEncodable) as err:
        _say("refused: {}".format(err), file=sys.stderr)
        return 1
    _say("order {} resolved: {}".format(args.client_order_id, args.decision))
    return 0


if __name__ == "__main__":
    sys.exit(main())
