"""Re-delivery: a reply lost to a crash is asked for again, and its order is sent once.

ADR 0027 section 4: the engine flushes an input's decisions before it
replies, so a crash can leave a released order durable but unsent. The
adapter asks for that input's committed reply by sending the input again
under its ID; the engine answers with the reply it recorded, and never
applies the input twice. The adapter sends each released order once.
"""
import copy
import hashlib
import io
import json
import os
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

from fake_tws import unsaved
from orders import BrokerOrders
from relay import (MAX_CLOSE_TIMEOUT, OUTBOX_SUFFIX, log_chain_next, log_chain_seed, EngineUnavailable, HandoverRecordInvalid, HandoverUnconfirmed, InputChanged,
                   NeverSentAtBroker, OrderUnsendable, Outbox, PendingInput, PendingInUse, Relay, RelayCloseTimeout, ResendExpired, ResolveRefused,
                   acknowledge_correction, acknowledge_late_fill, earlier_run, journalled_fills, journalled_reports,
                   main, resolve, resolve_run_ended, retire, run_chain, run_identity, run_logs)
import relay as relay_module
from sender import (ClockUnchecked, OrderRequest, PaperSender, SendRefused, SessionOver, UnsendableOrder,
                    release_to_request)
from test_connection import Harness
from test_sender import clock_checked, wall_clock_at
from thread_guard import fail_on_thread_exceptions

TESTDATA = Path(__file__).resolve().parent / "testdata"


def released(client_order_id, send=True):
    return {"type": "risk.order.released", "payload": {
        "account_id": "DU1234567", "client_order_id": client_order_id, "instrument_id": "SPY",
        "side": "buy", "quantity": 9, "limit_price": Decimal("401.5"), "mode": "paper" if send else "dry-run",
        "send": send}}


class FakeEngine:
    """The engine's side of the exchange: a log of committed replies by input ID.

    decide commits the reply for a new input, then fails if told to crash
    before replying; an input it has committed is answered from the log.
    """

    def __init__(self, log, decisions, crash_before_reply=()):
        self.log = log
        self.decisions = decisions
        self.crash_before_reply = set(crash_before_reply)
        self.asked = []
        self.closed = False

    def close(self):
        self.closed = True

    def decide(self, envelope):
        self.asked.append(envelope["id"])
        if envelope["id"] in self.log:
            committed, reply = self.log[envelope["id"]]
            if committed != envelope:
                raise ValueError("input {} was committed with different content".format(envelope["id"]))
            return copy.deepcopy(reply)
        reply = {"id": "decisions:" + envelope["id"], "causation_id": envelope["id"],
                 "payload": {"decisions": self.decisions.get(envelope["id"], [])}}
        self.log[envelope["id"]] = (copy.deepcopy(envelope), reply)
        if envelope["id"] in self.crash_before_reply:
            self.crash_before_reply.discard(envelope["id"])
            raise EngineUnavailable("engine crashed after committing {}".format(envelope["id"]))
        return copy.deepcopy(reply)


class Restarts:
    """Connects to the engine; each reconnect is a restarted engine on the same log."""

    def __init__(self, log, decisions, crash_before_reply=()):
        self.log, self.decisions = log, decisions
        self.engines = []
        self.crash = list(crash_before_reply)

    def __call__(self):
        engine = FakeEngine(self.log, self.decisions, self.crash)
        self.crash = []
        self.engines.append(engine)
        return engine


class Tagged:
    """An open order or execution as the broker reports it, by its tag alone."""

    def __init__(self, client_order_id, client_id=7):
        self.client_order_id = client_order_id
        self.client_id = client_id


def holding(open_orders=(), executions=()):
    """A broker whose open orders and executions carry these tags."""
    return lambda: BrokerOrders(open_orders=[Tagged(c) for c in open_orders], executions=[Tagged(c) for c in executions])


class CrashingSender:
    """Records each order handed over, then fails as a process dying mid-send would."""

    def __init__(self, sent, crash_on=()):
        self.sent = sent
        self.crash_on = set(crash_on)

    def __call__(self, request):
        self.sent.append(request)
        if request.client_order_id in self.crash_on:
            self.crash_on.discard(request.client_order_id)
            raise ConnectionError("adapter stopped after handing over {}".format(request.client_order_id))


class NotHandedOver(HandoverUnconfirmed):
    """A send that knows nothing reached the broker, as the real client's socket closed before placeOrder."""

    handed_over = False

    def __init__(self, client_order_id):
        Exception.__init__(self, "socket closed before placeOrder: {}".format(client_order_id))
        self.client_order_id = client_order_id


class Sending:
    """A sender as the relay takes one: check refuses what send would, before any mark; send hands it over."""

    def __init__(self, send, check=None):
        self._send = send
        self._check = check

    def check(self, request):
        if self._check is not None:
            self._check(request)
        return request

    def send(self, request):
        return self._send(request)


def to_request(order, session=None):
    return OrderRequest(client_order_id=order["client_order_id"], account_id=order["account_id"], con_id=756733,
                        symbol=order["instrument_id"], action=order["side"].upper(), quantity=Decimal(order["quantity"]),
                        order_type="LMT", limit_price=order["limit_price"], tif="DAY", session=session)


# The fills the engine's durable log holds, for the acknowledgement tests.
FILLS = frozenset({"e.1.01"})
# The engine's durable log as internal/journal writes it (ADR 0027): a
# header, then each input's group of records closed by a commit.
LOG_CHAIN = ("seed=sha256(canonical_log_header_bytes); "
             "record=sha256(previous_record_hash||kind||canonical_envelope_bytes)")
LOG_CONFIGURATION = "sha256:" + "0" * 64
LOG_STRATEGY = "target-weight-ira/1.0.0+test"
# The session the run-chain tests are read against (New York date).
TODAY = date(2026, 10, 17)


def log_header():
    return json.dumps({"log_version": 1, "chain_algorithm": LOG_CHAIN, "configuration_hash": LOG_CONFIGURATION,
                       "strategy_version": LOG_STRATEGY}, separators=(",", ":")) + "\n"


def fill_payload(fill_id, account_id="DU1234567"):
    return {"account_id": account_id, "client_order_id": "tw-1", "fill_id": fill_id, "instrument_id": "SPY",
            "side": "buy", "quantity": 4, "price": 401.25, "commission": 1.0, "filled_at": "2026-10-17T13:30:01Z"}


def log_group(sequence, entries, committed=True, at="2026-10-17T13:30:00Z"):
    """One group of the engine's durable log from sequence on: (kind, type, schema version, payload) lines, then its commit.

    The record hashes are stand-ins: the relay reads the log's shape and each
    payload against its hash; chained gives a log the real chain, for the
    readers that verify it (testdata/engine_log.jsonl is a log the engine's
    own writer made).
    """
    lines = []
    for n, (kind, event_type, schema_version, payload) in enumerate(entries, sequence):
        raw = json.dumps(payload, separators=(",", ":"))
        envelope = json.dumps({"id": "e:{}".format(n), "type": event_type, "envelope_version": 1,
                               "schema_version": schema_version, "event_time": at,
                               "recorded_at": at, "sequence": n, "source": "ibkr-adapter",
                               "strategy_version": LOG_STRATEGY, "configuration_hash": LOG_CONFIGURATION,
                               "payload_hash": hashlib.sha256(raw.encode()).hexdigest()}, separators=(",", ":"))
        record_hash = "sha256:" + hashlib.sha256("record {}".format(n).encode()).hexdigest()
        lines.append('{{"record":{{"sequence":{},"kind":"{}","envelope":{},"payload":{}}},"record_hash":"{}"}}}}\n'
                     .format(n, kind, envelope[:-1], raw, record_hash))
    if committed:
        lines.append(json.dumps({"commit": {"sequence": sequence + len(entries) - 1, "record_hash": record_hash}},
                                separators=(",", ":")) + "\n")
    return lines


def chained(lines):
    """The log lines joined, each record's stand-in hash replaced by the one LOG_CHAIN_ALGORITHM gives, commits too.

    For a reader that verifies the record hash chain (relay.run_chain, ADR
    0027); a line that is not a record as log_group writes one is kept as it
    is, and the chain past it is left unverifiable, as a tampered log is.
    """
    text = "".join(lines)
    out = text.splitlines(keepends=True)
    if not out:
        return text
    try:
        chain = log_chain_seed(json.loads(out[0]))
    except (ValueError, KeyError, TypeError):
        return text
    real = {}
    for line in out[1:]:
        try:
            record = json.loads(line)["record"]
        except (ValueError, KeyError, TypeError):
            continue
        payload = json.dumps(record["envelope"]["payload"], separators=(",", ":")).encode("utf-8")
        chain = log_chain_next(chain, record["kind"], record["envelope"], payload)
        if chain is None:
            break
        real[record["record_hash"]] = "sha256:" + chain.hex()
    for stand_in, actual in real.items():
        text = text.replace(stand_in, actual)
    return text


def write_engine_journal(path, fill_ids):
    """The engine's durable log holding a committed input fill for each of fill_ids, among other groups."""
    lines = [log_header()]
    lines += log_group(1, [("input", "market.session.closed", 1, {"session": "2026-10-16"}),
                           ("decision", "risk.order.released", 1, {"client_order_id": "tw-1"})])
    for n, fill_id in enumerate(fill_ids, 3):
        lines += log_group(n, [("input", "execution.fill", 5, fill_payload(fill_id))])
    Path(path).write_text("".join(lines), encoding="utf-8")
    return str(path)


def lifecycle_payload(client_order_id, status, account_id="DU1234567"):
    return {"account_id": account_id, "client_order_id": client_order_id, "order_id": "order:11:7",
            "instrument_id": "SPY", "side": "buy", "status": status, "quantity": 9, "limit_price": 401.5,
            "occurred_at": "2026-10-17T13:30:00Z", "message": ""}


def write_ended_journal(path, fill_ids, statuses):
    """The engine's durable log holding committed fills, then a lifecycle input (client order ID, status) for each of statuses."""
    write_engine_journal(path, fill_ids)
    lines = []
    for n, (client_order_id, status) in enumerate(statuses, 3 + len(fill_ids)):
        lines += log_group(n, [("input", "execution.order.lifecycle", 2, lifecycle_payload(client_order_id, status))])
    with open(path, "a", encoding="utf-8") as f:
        f.write("".join(lines))
    return str(path)


def refusal(input_id, input_type="execution.fill", reason="names an order never released"):
    """The engine's decision recording that it refused input input_id, as a log_group entry."""
    return ("decision", "strategy.input.refused", 1,
            {"input_id": input_id, "input_type": input_type, "reason": reason})


def write_refused_journal(path, strategy_version, marked=True):
    """The engine's durable log: fill e.1.01 counted, order tw-1 cancelled, then fill e.5.01, refused; marked says so."""
    write_ended_journal(path, ["e.1.01"], [("tw-1", "canceled")])
    group = [("input", "execution.fill", 5, fill_payload("e.5.01"))] + ([refusal("e:5")] if marked else [])
    text = Path(path).read_text(encoding="utf-8") + "".join(log_group(5, group))
    Path(path).write_text(text.replace(LOG_STRATEGY, strategy_version), encoding="utf-8")
    return str(path)


def envelope(i):
    return {"id": "session:{}".format(i), "type": "market.session.closed", "sequence": 2 + i}


# The decision shape before resolve recorded the input (docs/manual/redelivery.md, "What it does").
INPUTLESS_SENT = {"client_order_id": "tw-1", "decision": "sent", "reason": "cancelled",
                  "at": "2026-10-16T14:10:00+00:00", "session_date": "2026-10-16"}


def fail_sent_mark(pending):
    """Stop --sent at its final write, keeping every earlier write on disk."""
    mark = pending.mark

    def fail_sent(cid, state):
        if state == relay_module.SENT:
            raise OSError("sent mark failed")
        mark(cid, state)

    return mock.patch.object(pending, "mark", side_effect=fail_sent)


class RelayTests(unittest.TestCase):
    def setUp(self):
        fail_on_thread_exceptions(self)
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.pending = PendingInput(str(Path(self.dir.name) / "pending.json"))
        self.sent = []

    def relay(self, connect, broker=holding(), reconnects=1, send=None, mapper=to_request, today=date(2026, 10, 16),
              **options):
        options.setdefault("limit_check", relay_module.UNCHECKED)
        sender = send if isinstance(send, Sending) else Sending(send or self.sent.append)
        relay = Relay(connect=connect, sender=sender, pending=self.pending, broker_orders=broker,
                      to_request=mapper, reconnects=reconnects, today=lambda: today, **options)
        self.addCleanup(relay.close)
        return relay

    def test_a_reply_lost_to_a_crash_is_asked_for_again_and_its_order_sent_once(self):
        log = {}
        connect = Restarts(log, {"session:0": [released("tw-1")]}, crash_before_reply=["session:0"])
        relay = self.relay(connect)
        reply = relay.exchange(envelope(0))
        self.assertEqual(reply["causation_id"], "session:0")
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])
        self.assertEqual(len(connect.engines), 2, "the adapter reconnects to the restarted engine")
        self.assertEqual(connect.engines[1].asked, ["session:0"], "it asks again for the same input, by its ID")
        self.assertIsNone(self.pending.load())

    def recorded_session_relay(self, connect, today, now=None, checked=True, harness=None, **options):
        # The link's clock, which the sender reads, reads now, by default
        # 10 a.m. New York on today (inside that session's regular hours),
        # with a passing clock check just made unless checked is False.
        h = harness or Harness(mode="paper", account_id="DU1234567")
        h.fake.managed_accounts = ("DU1234567",)
        wall_clock_at(h, now or datetime.combine(today, datetime.min.time(), relay_module.SESSION_ZONE).replace(hour=10))
        h.conn.connect()
        h.conn.mark_reconciled()
        if checked:
            clock_checked(h)
        sender = PaperSender(h.conn, self.sent.append, today=lambda: today, reserve=unsaved)
        return self.relay(connect, today=today, send=Sending(self.sent.append, check=sender.check),
                          mapper=lambda order, session: release_to_request(order, "paper", {"SPY": 756733}, session),
                          **options)

    def test_a_close_delivered_next_morning_sends_for_its_recorded_session(self):
        # docs/manual/paper-trading.md, "A paper day": the close's order
        # goes out for the morning's session, when the input was recorded.
        close = dict(envelope(0), event_time="2026-11-20T21:00:00Z", recorded_at="2026-11-23T11:07:53Z")
        relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1")]}), date(2026, 11, 23))
        relay.exchange(close)
        self.assertEqual([(r.client_order_id, r.session) for r in self.sent], [("tw-1", date(2026, 11, 23))])
        self.assertIsNone(self.pending.load())
        self.assertEqual(self.pending.decisions(), [])

    def test_buys_released_after_the_close_are_retired_never_sent_late(self):
        # ADR 0026, amended 2026-12-05: orders go out only within their
        # session's regular hours. An IRA
        # rebalance's last sell ended by IBKR's end-of-day cancel reaches
        # the engine after the close, and the buys it releases are retired
        # as session over through the same journalled path as an earlier
        # day's order, never handed to IBKR (docs/manual/order-lifecycle.md).
        cancel = dict(envelope(0), event_time="2026-11-24T21:04:59Z", recorded_at="2026-11-24T21:05:00Z")
        connect = Restarts({}, {"session:0": [released("tw-1"), released("tw-2")]})
        relay = self.recorded_session_relay(connect, date(2026, 11, 24),
                                            now=datetime(2026, 11, 24, 21, 5, 1, tzinfo=timezone.utc))
        relay.exchange(cancel)
        self.assertEqual(self.sent, [])
        self.assertTrue({"tw-1", "tw-2"} <= self.pending.settled_orders().ended)
        decisions = self.pending.decisions()
        self.assertEqual([(d["client_order_id"], d["retired"], d["retired_by"]) for d in decisions],
                         [("tw-1", "session over", "adapter"), ("tw-2", "session over", "adapter")])
        self.assertIn("16:00", decisions[0]["reason"])
        retired = [e for e in Outbox(self.pending.path + OUTBOX_SUFFIX).load()
                   if e["event_type"] == "execution.order.retired"]
        self.assertEqual([(e["payload"]["client_order_id"], e["payload"]["reason"]) for e in retired],
                         [("tw-1", "session over"), ("tw-2", "session over")])
        self.assertIsNone(self.pending.load())

    def test_buys_released_within_the_pre_close_margin_are_retired_never_sent(self):
        # ADR 0026, amended 2026-12-10 (owner decision): a release reaching
        # the sender within 5 minutes of its session's close is retired as
        # session over through the same journalled path as one after it.
        fill = dict(envelope(0), event_time="2026-11-24T20:55:59Z", recorded_at="2026-11-24T20:56:00Z")
        relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1")]}), date(2026, 11, 24),
                                            now=datetime(2026, 11, 24, 20, 56, 1, tzinfo=timezone.utc))
        relay.exchange(fill)
        self.assertEqual(self.sent, [])
        decisions = self.pending.decisions()
        self.assertEqual([(d["client_order_id"], d["retired"], d["retired_by"]) for d in decisions],
                         [("tw-1", "session over", "adapter")])
        self.assertIn("within 5 minutes of its session's 16:00 close", decisions[0]["reason"])
        retired = [e for e in Outbox(self.pending.path + OUTBOX_SUFFIX).load()
                   if e["event_type"] == "execution.order.retired"]
        self.assertEqual([(e["payload"]["client_order_id"], e["payload"]["reason"]) for e in retired],
                         [("tw-1", "session over")])
        self.assertIsNone(self.pending.load())

    def test_a_release_held_for_its_clock_check_is_retired_as_session_over_at_the_cut_off(self):
        # ADR 0026, amended 2026-12-11: a release held for want of a passing
        # clock check is retired as session over at the pre-close cut-off,
        # through the same journalled path, never held past it.
        fill = dict(envelope(0), event_time="2026-11-24T20:53:59Z", recorded_at="2026-11-24T20:54:00Z")
        h = Harness(mode="paper", account_id="DU1234567")
        relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1")]}), date(2026, 11, 24),
                                            now=datetime(2026, 11, 24, 20, 54, 1, tzinfo=timezone.utc),
                                            checked=False, harness=h)
        with self.assertRaises(ClockUnchecked):
            relay.exchange(fill)
        self.assertEqual((self.pending.handovers(), self.sent, self.pending.decisions()), ({}, [], []))
        h.clock.now += 60  # 15:55:01 New York, inside the margin, still no check
        relay.exchange(fill)
        self.assertEqual(self.sent, [])
        decisions = self.pending.decisions()
        self.assertEqual([(d["client_order_id"], d["retired"], d["retired_by"]) for d in decisions],
                         [("tw-1", "session over", "adapter")])
        self.assertIn("within 5 minutes of its session's 16:00 close", decisions[0]["reason"])
        retired = [e for e in Outbox(self.pending.path + OUTBOX_SUFFIX).load()
                   if e["event_type"] == "execution.order.retired"]
        self.assertEqual([(e["payload"]["client_order_id"], e["payload"]["reason"]) for e in retired],
                         [("tw-1", "session over")])
        self.assertIsNone(self.pending.load())

    def test_buys_released_before_the_pre_close_margin_are_sent_as_today(self):
        # 15:54:59 New York, the last second before the 5-minute margin.
        fill = dict(envelope(0), event_time="2026-11-24T20:54:57Z", recorded_at="2026-11-24T20:54:58Z")
        relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1")]}), date(2026, 11, 24),
                                            now=datetime(2026, 11, 24, 20, 54, 59, tzinfo=timezone.utc))
        relay.exchange(fill)
        self.assertEqual([(r.client_order_id, r.session) for r in self.sent], [("tw-1", date(2026, 11, 24))])
        self.assertEqual(self.pending.decisions(), [])

    def report_relay(self, connect, today, now, released_at="2026-11-24T11:05:00Z", **options):
        # The engine's durable log holds the morning reading that released
        # the sell tw-0 (recorded at released_at); the relay finds its
        # session there (ReleasedSessions).
        path = str(Path(self.dir.name) / "engine.jsonl")
        Path(path).write_text("".join([log_header()] + log_group(
            1, [("input", "market.session.closed", 1, {"session": "2026-11-23"}),
                ("decision", "risk.order.released", 1, released("tw-0")["payload"] | {"limit_price": 401.5,
                                                                                      "side": "sell"})],
            at=released_at)), encoding="utf-8")
        relay = self.recorded_session_relay(connect, today, now=now,
                                            released_session=relay_module.ReleasedSessions(path), **options)
        return relay

    def receipt(self, at, kind="execution.order.lifecycle", status="canceled", client_order_id="tw-0"):
        # As the adapter records a report: stamped with its receipt time,
        # first recorded at that time too.
        payload = (dict(lifecycle_payload(client_order_id, status), occurred_at=at) if kind != "execution.fill"
                   else dict(fill_payload("e.1.01"), client_order_id=client_order_id, filled_at=at))
        return dict(envelope(0), type=kind, schema_version=2 if kind != "execution.fill" else 5, payload=payload,
                    event_time=at, recorded_at=at)

    def assert_buys_retired(self, released_at, received_at, today, kind="execution.order.lifecycle", session=None):
        # ADR 0026, amended 2026-12-05 (release-dating note of 2026-12-11): the buys a
        # report ending an order releases are dated by the session that
        # order was released for, so a cancel first received after
        # midnight, at a weekend or on a holiday never sends them a day late.
        at = datetime.fromisoformat(received_at.replace("Z", "+00:00"))
        connect = Restarts({}, {"session:0": [released("tw-1"), released("tw-2")]})
        relay = self.report_relay(connect, today, at + timedelta(seconds=1), released_at=released_at)
        relay.exchange(self.receipt(received_at, kind=kind))
        self.assertEqual(self.sent, [])
        decisions = self.pending.decisions()
        self.assertEqual([(d["client_order_id"], d["retired"], d["retired_by"]) for d in decisions],
                         [("tw-1", "session over", "adapter"), ("tw-2", "session over", "adapter")])
        self.assertIn(session or released_at[:10], decisions[0]["reason"])
        self.assertIsNone(self.pending.load())

    def test_buys_a_cancel_first_received_after_midnight_releases_are_retired(self):
        # Tuesday's sell, its end-of-day cancel first received 00:30 New York Wednesday.
        self.assert_buys_retired("2026-11-24T11:05:00Z", "2026-11-25T05:30:00Z", date(2026, 11, 25))

    def test_buys_a_cancel_first_received_on_saturday_releases_are_retired(self):
        self.assert_buys_retired("2026-11-20T11:05:00Z", "2026-11-21T15:00:00Z", date(2026, 11, 21))

    def test_buys_a_cancel_first_received_on_a_holiday_releases_are_retired(self):
        # Wednesday's sell, its cancel first received on Thanksgiving (2026-11-26, no session).
        self.assert_buys_retired("2026-11-25T11:05:00Z", "2026-11-26T15:00:00Z", date(2026, 11, 26))

    def test_buys_a_cancel_first_received_after_a_gateway_outage_releases_are_retired_before_the_limit_check(self):
        # ADR 0026, release-dating note of 2026-12-11: the Gateway is down
        # from Monday 15:50 to Tuesday 06:00 New York, so the last IRA sell's
        # end-of-day cancel is first received Tuesday. The buys it releases
        # are dated by the sell's Monday session and retired session over by
        # the sender, which runs before the adapter's limit check (that
        # check dates the cancel by its receipt, ADR 0026 point 3, "how the
        # adapter's check is built", item 3, and would refuse the buys as
        # stale-decision and stop the relay). Nothing is sent, and the next
        # input carries on.
        import limits
        rebalance = "targets-decided:DU1234567:2026-11-20T21:00:00Z"
        sold = limits.client_order_id(rebalance, "SPY", "sell")
        path = str(Path(self.dir.name) / "engine.jsonl")
        Path(path).write_text("".join([log_header()] + log_group(
            1, [("input", "market.session.closed", 1, {"session": "2026-11-20"}),
                ("decision", "risk.order.released", 1, released(sold)["payload"] | {
                    "side": "sell", "tag": rebalance, "limit_price": 401.5})],
            at="2026-11-23T11:05:00Z")), encoding="utf-8")
        buys = []
        for cid in ("tw-1", "tw-2"):
            buy = released(cid)
            buy["payload"] |= {"tag": rebalance, "figures": {"reference_price": 400.0, "net_liquidation": 10000.0}}
            buys.append(buy)
        check = limits.LimitCheck(
            lambda journal_hash: limits.Limits(max_exposure=1.0, max_orders_per_decision=4, max_order_fraction=1.0,
                                               price_band=0.01, max_snapshot_age=timedelta(minutes=30),
                                               cash_account=True, max_fees_per_order=1.0),
            lambda: relay_module.EngineLog("hash", "strategy-version", (), 1))
        received = "2026-11-24T11:00:00Z"  # 06:00 New York, Tuesday
        cancel = self.receipt(received, client_order_id=sold)
        cancel["payload"]["side"] = "sell"
        relay = self.recorded_session_relay(
            Restarts({}, {"session:0": buys, "session:1": []}), date(2026, 11, 24),
            now=datetime(2026, 11, 24, 11, 0, 1, tzinfo=timezone.utc),
            released_session=relay_module.ReleasedSessions(path), limit_check=check)
        relay.exchange(cancel)
        self.assertEqual(self.sent, [])
        self.assertIsNone(self.pending.refusal())
        decisions = self.pending.decisions()
        self.assertEqual([(d["client_order_id"], d["retired"], d["retired_by"]) for d in decisions],
                         [("tw-1", "session over", "adapter"), ("tw-2", "session over", "adapter")])
        self.assertIn("2026-11-23", decisions[0]["reason"])
        self.assertIsNone(self.pending.load())
        relay.exchange(envelope(1))
        self.assertIsNone(self.pending.load())

    def test_buys_a_fill_received_the_next_morning_releases_are_retired(self):
        self.assert_buys_retired("2026-11-24T11:05:00Z", "2026-11-25T11:05:00Z", date(2026, 11, 25),
                                 kind="execution.fill")

    def test_buys_a_cancel_in_its_orders_session_releases_are_sent(self):
        connect = Restarts({}, {"session:0": [released("tw-1")]})
        relay = self.report_relay(connect, date(2026, 11, 24), datetime(2026, 11, 24, 15, 0, 2, tzinfo=timezone.utc))
        relay.exchange(self.receipt("2026-11-24T15:00:00Z"))
        self.assertEqual([(r.client_order_id, r.session) for r in self.sent], [("tw-1", date(2026, 11, 24))])
        self.assertEqual(self.pending.decisions(), [])

    def test_buys_a_cancel_in_its_orders_session_releases_still_pass_the_limit_check(self):
        # ADR 0026 point 3: a report's release that passes the sender's
        # session test, so would be sent, is still checked against the hard
        # limits before its mark; a refusal stops the relay at that order.
        from limits import LimitRefused

        def refuse(order, releases, trigger):
            raise LimitRefused("price-band", "reference price outside the band")

        connect = Restarts({}, {"session:0": [released("tw-1")]})
        relay = self.report_relay(connect, date(2026, 11, 24), datetime(2026, 11, 24, 15, 0, 2, tzinfo=timezone.utc),
                                  limit_check=refuse)
        with self.assertRaises(OrderUnsendable):
            relay.exchange(self.receipt("2026-11-24T15:00:00Z"))
        self.assertEqual(self.sent, [])
        self.assertIn("adapter-limit:price-band", self.pending.refusal()["reason"])
        self.assertNotIn("tw-1", self.pending.handovers())

    def test_a_restart_part_way_through_a_basket_holds_the_rest_to_the_same_cash_sum(self):
        # ADR 0026 point 3: the adapter stops after the first buy of an IRA
        # basket is handed over, and a restart asks the engine for the same
        # reply. The sum is rebuilt from every release of that reply in its
        # order, the one already sent included, against the cash of the
        # snapshot the basket was decided on; the first buy's fill and a
        # later snapshot without its cost, journalled before the restart,
        # count it no second time. Synthetic figures: 23 x 121.43 + 2 and
        # 18 x 187.20 + 2 sum to 6166.49.
        import test_limits as figures

        def basket_release(cid, instrument, quantity, limit):
            payload = figures.release(cid, instrument=instrument, quantity=quantity, reference=limit / 1.05)
            return {"type": "risk.order.released", "payload": dict(payload, limit_price=limit)}

        releases = [basket_release("tw-1", "AAA", 23, 121.43), basket_release("tw-2", "BBB", 18, 187.20)]
        close = dict(envelope(0), sequence=4, event_time=figures.TRIGGER_AT, recorded_at=figures.TRIGGER_AT)
        limit_values = figures.ira_limits(max_order_fraction=1.0, max_fees_per_order=2.0, cash_rule="total-cash")
        for cash, sent_after in ((6166.49, ["tw-1", "tw-2"]), (6166.48, ["tw-1"])):
            with self.subTest(cash=cash):
                self.sent.clear()
                self.pending.clear()
                inputs = [figures.snapshot_input(1, figures.AT, net=1e7, total=cash),
                          figures.mark_input(2, "AAA", 121.43 / 1.05, figures.AT),
                          figures.mark_input(3, "BBB", 187.20 / 1.05, figures.AT)]
                check = figures.limit_check(limit_values, inputs)

                def stops_at_the_second(order, replied, trigger):
                    if order["client_order_id"] == "tw-2":
                        raise ConnectionError("adapter stopped part-way through the basket")
                    check(order, replied, trigger)

                connect = Restarts({}, {"session:0": releases})
                relay = self.relay(connect, limit_check=stops_at_the_second)
                with self.assertRaises(ConnectionError):
                    relay.exchange(close)
                relay.close()
                self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])

                inputs += [figures.fill_input(5, "tw-1", "AAA", 23, 121.43, 2.0, figures.TRIGGER_AT, side="buy"),
                           figures.snapshot_input(6, figures.AT, net=1e7, positions=[("AAA", 23)], total=cash - 2794.89)]
                relay = self.relay(connect, broker=holding(executions=["tw-1"]),
                                   limit_check=figures.limit_check(limit_values, inputs))
                try:
                    if len(sent_after) == 2:
                        relay.exchange(close)
                    else:
                        with self.assertRaisesRegex(OrderUnsendable, "adapter-limit:cash"):
                            relay.exchange(close)
                finally:
                    relay.close()
                self.assertEqual([r.client_order_id for r in self.sent], sent_after)

    def test_a_reports_release_the_limit_check_refused_still_stops_a_restart_after_its_session(self):
        # ADR 0026 point 3 (docs/manual/operator.md, "Retiring an order the
        # adapter can never send"): an order the limit check refused stops the
        # relay until the owner retires it. A restart after the session's
        # close, or on a later day, stops at the same order again with the
        # same limit named; it is never retired session over by the adapter.
        from limits import LimitRefused

        def refuse(order, releases, trigger):
            raise LimitRefused("price-band", "reference price outside the band")

        connect = Restarts({}, {"session:0": [released("tw-1")]})
        cancel = self.receipt("2026-11-24T15:00:00Z")
        relay = self.report_relay(connect, date(2026, 11, 24), datetime(2026, 11, 24, 15, 0, 2, tzinfo=timezone.utc),
                                  limit_check=refuse)
        with self.assertRaises(OrderUnsendable):
            relay.exchange(cancel)
        relay.close()
        for today, now in ((date(2026, 11, 24), datetime(2026, 11, 24, 21, 5, 1, tzinfo=timezone.utc)),
                           (date(2026, 11, 25), datetime(2026, 11, 25, 15, 0, 0, tzinfo=timezone.utc))):
            with self.subTest(restart=now.isoformat()):
                relay = self.report_relay(connect, today, now, limit_check=refuse)
                try:
                    with self.assertRaises(OrderUnsendable):
                        relay.exchange(cancel)
                finally:
                    relay.close()
                self.assertEqual(self.sent, [])
                self.assertEqual(self.pending.decisions(), [])
                self.assertIn("adapter-limit:price-band", self.pending.refusal()["reason"])
                self.assertEqual(self.pending.load()["id"], cancel["id"])

    def assert_restart_after_session_retires(self, seed):
        # A restart after the session's close, with seed's refusal record in
        # place and a limit check that would refuse: the order is put to the
        # sender's session test first and retired session over by the
        # adapter, so the relay goes on (ADR 0026, release-dating note of
        # 2026-12-11; the limit check's own refusal of this order and input
        # is the only record that puts that check first).
        from limits import LimitRefused

        def refuse(order, releases, trigger):
            raise LimitRefused("stale-decision", "the report is dated after its decision's session")

        connect = Restarts({}, {"session:0": [released("tw-1")]})
        cancel = self.receipt("2026-11-24T15:00:00Z")
        seed(cancel)
        relay = self.report_relay(connect, date(2026, 11, 24), datetime(2026, 11, 24, 21, 5, 1, tzinfo=timezone.utc),
                                  limit_check=refuse)
        try:
            relay.exchange(cancel)
        finally:
            relay.close()
        self.assertEqual(self.sent, [])
        self.assertEqual([(d["client_order_id"], d["retired"], d["retired_by"]) for d in self.pending.decisions()],
                         [("tw-1", "session over", "adapter")])
        self.assertIsNone(self.pending.load())

    def test_a_reports_release_with_a_refusal_of_another_order_is_retired_after_its_session(self):
        self.assert_restart_after_session_retires(lambda cancel: self.pending.record_refusal(
            cancel["id"], "tw-9", "adapter-limit:price-band: reference price outside the band",
            order={"client_order_id": "tw-9"}))

    def test_a_reports_release_with_a_limit_refusal_of_another_input_is_retired_after_its_session(self):
        self.assert_restart_after_session_retires(lambda cancel: self.pending.record_refusal(
            "input-other", "tw-1", "adapter-limit:price-band: reference price outside the band",
            order={"client_order_id": "tw-1"}))

    def test_a_reports_release_refused_by_the_session_step_is_retired_after_its_session(self):
        # Refusals recorded by the first step or by the sender, not by the
        # limit check: an unreadable engine log, an order with no contract
        # ID, a sender refusal, and an engine configuration the check could
        # not use (the file at fault, never the order).
        for reason, order in (("the engine log cannot be read: permission denied", None),
                              ("no contract ID for XYZ", {"client_order_id": "tw-1"}),
                              ("the clock check is stale", None),
                              ("adapter-limit:configuration: the hash differs; nothing is sent", None)):
            with self.subTest(reason=reason):
                self.sent.clear()
                self.pending.clear()
                Path(self.pending.decisions_path).unlink(missing_ok=True)
                self.assert_restart_after_session_retires(
                    lambda cancel: self.pending.record_refusal(cancel["id"], "tw-1", reason, order=order))

    def test_a_malformed_refusal_record_keeps_stopping_a_reports_release_and_is_never_rewritten(self):
        # Read strictly (fail closed, AGENTS.md): a refusal record that is
        # not one the relay writes stops every start, and the relay never
        # replaces it with a refusal of its own.
        def refuse(order, releases, trigger):
            raise AssertionError("the limit check is never reached")

        connect = Restarts({}, {"session:0": [released("tw-1")]})
        cancel = self.receipt("2026-11-24T15:00:00Z")
        Path(self.pending.refused_path).write_text('{"client_order_id": "tw-1"}', encoding="utf-8")
        for attempt in range(2):
            with self.subTest(attempt=attempt):
                relay = self.report_relay(connect, date(2026, 11, 24),
                                          datetime(2026, 11, 24, 21, 5, 1, tzinfo=timezone.utc), limit_check=refuse)
                try:
                    with self.assertRaises(HandoverRecordInvalid):
                        relay.exchange(cancel)
                finally:
                    relay.close()
                self.assertEqual(Path(self.pending.refused_path).read_text(encoding="utf-8"),
                                 '{"client_order_id": "tw-1"}')
                self.assertEqual(self.sent, [])
                self.assertEqual(self.pending.decisions(), [])

    def test_a_malformed_refusal_record_stops_every_input_and_is_never_replaced_or_removed(self):
        # ADR 0026, note of 2026-12-12, item 4 (fail closed, AGENTS.md): a
        # refusal record the adapter cannot read stops every start, whatever
        # the input. A session close whose order the limit check refuses
        # never replaces it; one whose order would pass is never sent, so
        # settling the input never removes it; one that releases nothing
        # never removes it either.
        from limits import LimitRefused

        def refuse(order, releases, trigger):
            raise LimitRefused("price-band", "reference price outside the band")

        def passes(order, releases, trigger):
            pass

        malformed = '{"client_order_id": "tw-1"}'
        for name, releases, check in (("refused", [released("tw-1")], refuse),
                                      ("passes", [released("tw-1")], passes),
                                      ("releases nothing", [], passes)):
            with self.subTest(case=name):
                self.sent.clear()
                self.pending.clear()
                Path(self.pending.refused_path).write_text(malformed, encoding="utf-8")
                relay = self.relay(Restarts({}, {"session:0": releases}), limit_check=check)
                try:
                    with self.assertRaises(HandoverRecordInvalid):
                        relay.exchange(envelope(0))
                finally:
                    relay.close()
                self.assertEqual(Path(self.pending.refused_path).read_text(encoding="utf-8"), malformed)
                self.assertEqual(self.sent, [])
                self.assertEqual(self.pending.handovers(), {})

    def test_a_limit_refusal_survives_a_restart_whose_check_cannot_use_the_configuration(self):
        # ADR 0026, note of 2026-12-12, item 4: an order the limit check
        # refused keeps the order of checks it was refused under. A restart
        # whose check fails for another cause (a configuration it cannot
        # use: the file at fault, never the order) stops without rewriting
        # that refusal, so a later restart after the session still stops at
        # the order with the limit named, never retiring it session over.
        from limits import ConfigurationUnusable, LimitRefused

        def refuse(order, releases, trigger):
            raise LimitRefused("price-band", "reference price outside the band")

        def unusable(order, releases, trigger):
            raise ConfigurationUnusable("the hash differs")

        connect = Restarts({}, {"session:0": [released("tw-1")]})
        cancel = self.receipt("2026-11-24T15:00:00Z")
        relay = self.report_relay(connect, date(2026, 11, 24), datetime(2026, 11, 24, 15, 0, 2, tzinfo=timezone.utc),
                                  limit_check=refuse)
        with self.assertRaises(OrderUnsendable):
            relay.exchange(cancel)
        relay.close()
        recorded = self.pending.refusal()
        after_close = datetime(2026, 11, 24, 21, 5, 1, tzinfo=timezone.utc)
        relay = self.report_relay(connect, date(2026, 11, 24), after_close, limit_check=unusable)
        try:
            with self.assertRaises(ConfigurationUnusable):
                relay.exchange(cancel)
        finally:
            relay.close()
        self.assertEqual(self.pending.refusal(), recorded)
        relay = self.report_relay(connect, date(2026, 11, 24), after_close, limit_check=refuse)
        try:
            with self.assertRaises(OrderUnsendable):
                relay.exchange(cancel)
        finally:
            relay.close()
        self.assertEqual(self.sent, [])
        self.assertEqual(self.pending.decisions(), [])
        self.assertIn("adapter-limit:price-band", self.pending.refusal()["reason"])

    def test_a_limit_refusal_of_an_input_that_is_no_report_survives_a_failure_that_is_no_refusal(self):
        # ADR 0026, note of 2026-12-12, item 4: the limit check's recorded
        # refusal is kept whatever the input, not only for an order a report
        # released. A session close whose order the check refused, restarted
        # with a configuration the check cannot use, and again with the
        # sender's check failing after the limit check passes, stops each
        # time with that refusal still recorded.
        from limits import ConfigurationUnusable, LimitRefused

        def refuse(order, releases, trigger):
            raise LimitRefused("price-band", "reference price outside the band")

        def unusable(order, releases, trigger):
            raise ConfigurationUnusable("the hash differs")

        def passes(order, releases, trigger):
            pass

        def link_down(request):
            raise ConnectionError("the link to IB Gateway is down")

        connect = Restarts({}, {"session:0": [released("tw-1")]})
        relay = self.relay(connect, limit_check=refuse)
        with self.assertRaises(OrderUnsendable):
            relay.exchange(envelope(0))
        relay.close()
        recorded = self.pending.refusal()
        self.assertIn("adapter-limit:price-band", recorded["reason"])
        for name, check, send, raised in (
                ("configuration unusable", unusable, None, ConfigurationUnusable),
                ("sender check fails", passes, Sending(self.sent.append, check=link_down), ConnectionError)):
            with self.subTest(case=name):
                relay = self.relay(connect, limit_check=check, send=send)
                try:
                    with self.assertRaises(raised):
                        relay.exchange(envelope(0))
                finally:
                    relay.close()
                self.assertEqual(self.pending.refusal(), recorded)
                self.assertEqual(self.sent, [])
                self.assertEqual(self.pending.handovers(), {})

    def test_buys_a_sell_released_on_a_day_with_no_session_releases_work_its_next_session(self):
        # A DAY order released for a day with no NYSE session (a holiday, a
        # weekend) works the next session, so a report on it dates its
        # releases by that session (ADR 0026, amended 2026-12-05,
        # release-dating note of 2026-12-11). Friday 2027-01-01 (New Year's Day), the month-end
        # close's morning delivery; Saturday 2026-11-21.
        for released_at, filled_at, session in (("2027-01-01T11:05:00Z", "2027-01-04T15:00:00Z", date(2027, 1, 4)),
                                                ("2026-11-21T11:05:00Z", "2026-11-23T15:00:00Z", date(2026, 11, 23))):
            with self.subTest(released_at=released_at):
                self.sent.clear()
                self.pending.clear()
                at = datetime.fromisoformat(filled_at.replace("Z", "+00:00"))
                relay = self.report_relay(Restarts({}, {"session:0": [released("tw-1")]}), session,
                                          at + timedelta(seconds=1), released_at=released_at)
                relay.exchange(self.receipt(filled_at, kind="execution.fill"))
                relay.close()
                self.assertEqual([(r.client_order_id, r.session) for r in self.sent], [("tw-1", session)])
                self.assertEqual(self.pending.decisions(), [])

    def test_buys_a_no_session_days_sell_releases_after_its_next_sessions_close_are_retired(self):
        # Released on New Year's Day, cancelled at Monday 2027-01-04's
        # close and first received 00:30 New York Tuesday.
        self.assert_buys_retired("2027-01-01T11:05:00Z", "2027-01-05T05:30:00Z", date(2027, 1, 5),
                                 session="2027-01-04")

    def test_a_report_ending_an_order_the_log_does_not_hold_sends_nothing(self):
        # Fail closed: the session of the order it ends cannot be found.
        connect = Restarts({}, {"session:0": [released("tw-1")]})
        relay = self.report_relay(connect, date(2026, 11, 24), datetime(2026, 11, 24, 15, 0, 2, tzinfo=timezone.utc))
        with self.assertRaises(ValueError):
            relay.exchange(self.receipt("2026-11-24T15:00:00Z", client_order_id="tw-unknown"))
        self.assertEqual(self.sent, [])
        self.assertEqual(self.pending.handovers(), {})

    def test_an_order_with_no_session_it_was_released_in_is_settled_never_sent(self):
        # The way out of that stop (docs/manual/redelivery.md, "What can go
        # wrong"): the owner settles the order the relay is refusing as never
        # sent, and the relay then passes over it and goes on.
        connect = Restarts({}, {"session:0": [released("tw-1")]})
        now = datetime(2026, 11, 24, 15, 0, 2, tzinfo=timezone.utc)
        relay = self.report_relay(connect, date(2026, 11, 24), now)
        cancel = self.receipt("2026-11-24T15:00:00Z", client_order_id="tw-unknown")
        with self.assertRaises(ValueError) as caught:
            relay.exchange(cancel)
        self.assertIn("order tw-1 has no session it was released in", str(caught.exception))
        relay.close()
        resolve(self.pending, "tw-1", "never-sent", "the order it reports on is not in this run's log",
                today=date(2026, 11, 24))
        self.assertEqual(self.pending.handovers(), {"tw-1": "never-sent"})
        again = self.report_relay(connect, date(2026, 11, 24), now)
        again.exchange(cancel)
        self.assertEqual(self.sent, [])
        self.assertIsNone(self.pending.load())

    def test_a_morning_close_delivery_recorded_the_next_day_is_sent_as_before(self):
        # Not an order report: a close delivered the next morning dates its
        # orders by the morning's session, unchanged.
        close = dict(envelope(0), event_time="2026-11-24T21:00:00Z", recorded_at="2026-11-25T11:05:00Z")
        relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1")]}), date(2026, 11, 25),
                                            now=datetime(2026, 11, 25, 11, 5, 1, tzinfo=timezone.utc))
        relay.exchange(close)
        self.assertEqual([(r.client_order_id, r.session) for r in self.sent], [("tw-1", date(2026, 11, 25))])
        self.assertEqual(self.pending.decisions(), [])

    def test_a_close_first_recorded_after_the_next_session_is_retired(self):
        close = dict(envelope(0), event_time="2026-11-20T21:00:00Z", recorded_at="2026-11-24T11:07:53Z")
        connect = Restarts({}, {"session:0": [released("tw-1")]})
        relay = self.recorded_session_relay(connect, date(2026, 11, 24))
        relay.exchange(close)
        self.assertEqual(connect.engines[0].asked, ["session:0"])
        self.assertEqual(self.sent, [])
        [decision] = self.pending.decisions()
        self.assertEqual((decision["retired"], decision["retired_by"]), ("session over", "adapter"))
        self.assertIn("session of 2026-11-20", decision["reason"])
        self.assertIsNone(self.pending.load())

    # Friday 2027-01-15's close, first recorded Tuesday 01-19 06:05 New York,
    # before the first session after Martin Luther King Jr. Day.
    AFTER_HOLIDAY = {"event_time": "2027-01-15T21:00:00Z", "recorded_at": "2027-01-19T11:05:00Z"}

    def test_a_close_first_recorded_on_the_first_session_after_a_weekday_holiday_is_sent_that_session(self):
        # ADR 0026, release-dating note of 2026-12-15
        # (docs/manual/paper-trading.md, "A paper day").
        relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1")]}), date(2027, 1, 19),
                                            now=datetime(2027, 1, 19, 11, 5, 1, tzinfo=timezone.utc))
        relay.exchange(dict(envelope(0), **self.AFTER_HOLIDAY))
        self.assertEqual([(r.client_order_id, r.session) for r in self.sent], [("tw-1", date(2027, 1, 19))])
        self.assertEqual(self.pending.decisions(), [])

    def test_an_after_holiday_order_already_retired_is_never_sent_on_a_restart(self):
        # A relay that dated the order by its close retired it; asked again
        # that Tuesday, the order's date is today, but the retirement stands,
        # whether or not a stop came before the never-sent mark.
        for marked in (True, False):
            with self.subTest(marked=marked):
                self.sent.clear()
                self.pending = PendingInput(str(Path(self.dir.name) / "pending-{}.json".format(marked)))
                waiting = dict(envelope(0), **self.AFTER_HOLIDAY)
                self.pending.save(waiting)
                at = datetime(2027, 1, 19, 11, 5, 1, tzinfo=timezone.utc)
                with mock.patch.object(self.pending, "mark", wraps=self.pending.mark if marked else None):
                    relay_module.retire_order(self.pending, released("tw-1")["payload"],
                                              relay_module.RETIRED_SESSION_OVER, "its session is over",
                                              relay_module.RETIRED_BY_ADAPTER, at, date(2027, 1, 19), waiting["id"])
                self.assertEqual(self.pending.handovers(), {"tw-1": "never-sent"} if marked else {})
                relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1")]}),
                                                    date(2027, 1, 19), now=at + timedelta(minutes=1))
                relay.exchange(waiting)
                relay.close()
                self.assertEqual(self.sent, [])
                self.assertEqual([d["retired"] for d in self.pending.decisions()], ["session over"])

    def test_a_retirement_stopped_before_the_second_after_holiday_order_leaves_only_that_one_sendable(self):
        # A relay that dated both orders by their close retired the first and
        # stopped before the second: after the restart the first stays
        # retired and the second is sent on its own session (ADR 0026,
        # release-dating note of 2026-12-15).
        waiting = dict(envelope(0), **self.AFTER_HOLIDAY)
        self.pending.save(waiting)
        at = datetime(2027, 1, 19, 11, 5, 1, tzinfo=timezone.utc)
        relay_module.retire_order(self.pending, released("tw-1")["payload"], relay_module.RETIRED_SESSION_OVER,
                                  "its session is over", relay_module.RETIRED_BY_ADAPTER, at, date(2027, 1, 19),
                                  waiting["id"])
        relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1"), released("tw-2")]}),
                                            date(2027, 1, 19), now=at + timedelta(minutes=1))
        relay.exchange(waiting)
        self.assertEqual([(r.client_order_id, r.session) for r in self.sent], [("tw-2", date(2027, 1, 19))])
        self.assertEqual([d["client_order_id"] for d in self.pending.decisions()], ["tw-1"])

    def test_an_after_holiday_order_stopped_before_place_order_can_only_be_resent_that_session(self):
        def socket_closed(request):
            raise NotHandedOver(request.client_order_id)
        first = self.relay(Restarts({}, {"session:0": [released("tw-1")]}), send=socket_closed,
                           today=date(2027, 1, 19))
        with self.assertRaises(NotHandedOver):
            first.exchange(dict(envelope(0), **self.AFTER_HOLIDAY))
        first.close()
        with self.assertRaisesRegex(ResolveRefused, "was not committed in today's session"):
            resolve(self.pending, "tw-1", "resend", "no trace in IBKR", today=date(2027, 1, 20))
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        resolve(self.pending, "tw-1", "resend", "no trace in IBKR", today=date(2027, 1, 19))
        self.assertEqual(self.pending.handovers(), {"tw-1": "resend:2027-01-19"})

    def test_an_after_holiday_order_first_asked_for_on_a_later_day_is_retired(self):
        relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1")]}), date(2027, 1, 20),
                                            now=datetime(2027, 1, 20, 11, 5, tzinfo=timezone.utc))
        relay.exchange(dict(envelope(0), **self.AFTER_HOLIDAY))
        self.assertEqual(self.sent, [])
        [decision] = self.pending.decisions()
        self.assertEqual(decision["retired"], "session over")
        self.assertIn("session of 2027-01-19", decision["reason"])

    def test_orders_recorded_by_the_next_session_send_in_the_recorded_session(self):
        for event_at, recorded_at, today in (
                ("2026-11-20T21:00:00Z", "2026-11-21T11:00:00Z", date(2026, 11, 21)),
                ("2026-11-20T21:00:00Z", "2026-11-22T11:00:00Z", date(2026, 11, 22)),
                ("2026-11-24T21:00:00Z", "2026-11-25T11:00:00Z", date(2026, 11, 25)),
                ("2026-11-24T15:00:00Z", "2026-11-24T15:01:00Z", date(2026, 11, 24))):
            with self.subTest(today=today):
                self.sent.clear()
                relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1")]}), today)
                try:
                    relay.exchange(dict(envelope(0), event_time=event_at, recorded_at=recorded_at))
                    self.assertEqual([r.session for r in self.sent], [today])
                    self.assertEqual(self.pending.decisions(), [])
                finally:
                    relay.close()

    def test_an_order_without_readable_event_time_is_refused(self):
        for event_at in (None, "", "yesterday", "2026-11-23T11:07:53", 123):
            with self.subTest(event_at=event_at):
                relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1")]}), date(2026, 11, 23))
                try:
                    with self.assertRaisesRegex(ValueError, "has no session it was released in"):
                        relay.exchange(dict(envelope(0), event_time=event_at, recorded_at="2026-11-23T11:07:53Z"))
                    self.assertEqual(self.sent, [])
                    self.assertEqual(self.pending.handovers(), {})
                finally:
                    relay.close()
                    self.pending.clear()

    def test_a_monday_order_stopped_before_place_order_can_only_be_resent_monday(self):
        close = dict(envelope(0), event_time="2026-11-20T21:00:00Z", recorded_at="2026-11-23T11:07:53Z")
        def socket_closed(request):
            raise NotHandedOver(request.client_order_id)
        first = self.relay(Restarts({}, {"session:0": [released("tw-1")]}), send=socket_closed,
                           today=date(2026, 11, 23))
        with self.assertRaises(NotHandedOver):
            first.exchange(close)
        first.close()
        self.assertEqual(self.pending.not_handed_over()["client_order_id"], "tw-1")
        with self.assertRaisesRegex(ResolveRefused, "was not committed in today's session"):
            resolve(self.pending, "tw-1", "resend", "no trace in IBKR", today=date(2026, 11, 24))
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        resolve(self.pending, "tw-1", "resend", "no trace in IBKR", today=date(2026, 11, 23))
        self.assertEqual(self.pending.handovers(), {"tw-1": "resend:2026-11-23"})

    def test_an_input_holding_nan_is_refused_by_the_pending_file_before_the_engine_is_asked(self):
        # The file's writer and the retry's comparison both refuse it, so
        # nothing is asked and what the file holds is kept (fail closed,
        # AGENTS.md).
        connect = Restarts({}, {})
        relay = self.relay(connect)
        bad = dict(envelope(0), payload={"price": float("nan")})
        with self.assertRaisesRegex(ValueError, "Out of range float values are not JSON compliant"):
            relay.exchange(bad)
        self.assertIsNone(self.pending.load())
        held = json.dumps(bad)
        Path(self.pending.path).write_text(held, encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "Out of range float values are not JSON compliant"):
            relay.exchange(self.pending.load())
        self.assertEqual(Path(self.pending.path).read_text(encoding="utf-8"), held)
        self.assertEqual([e.asked for e in connect.engines], [])

    def test_a_close_reasked_next_day_retires_for_its_original_recorded_session(self):
        close = dict(envelope(0), event_time="2026-11-20T21:00:00Z", recorded_at="2026-11-23T11:07:53Z")
        connect = Restarts({}, {"session:0": [released("tw-1")]}, crash_before_reply=["session:0"])
        first = self.relay(connect, reconnects=0)
        with self.assertRaises(EngineUnavailable):
            first.exchange(close)
        first.close()
        again = self.recorded_session_relay(connect, date(2026, 11, 24))
        again.exchange(self.pending.load())
        self.assertEqual(self.sent, [])
        [decision] = self.pending.decisions()
        self.assertEqual((decision["decision"], decision["retired"], decision["retired_by"]),
                         ("retired", "session over", "adapter"))
        self.assertIn("2026-11-23", decision["reason"])
        self.assertIsNone(self.pending.load())

    def test_a_close_without_readable_recorded_at_is_refused(self):
        for recorded_at in (None, "", "yesterday", "2026-11-23T11:07:53", 123):
            with self.subTest(recorded_at=recorded_at):
                close = dict(envelope(0), event_time="2026-11-23T21:00:00Z")
                if recorded_at is not None:
                    close["recorded_at"] = recorded_at
                relay = self.recorded_session_relay(Restarts({}, {"session:0": [released("tw-1")]}), date(2026, 11, 23))
                try:
                    with self.assertRaisesRegex(ValueError, "has no session it was released in"):
                        relay.exchange(close)
                    self.assertEqual(self.sent, [])
                    self.assertEqual(self.pending.handovers(), {})
                    self.assertIn("has no session it was released in", self.pending.refusal()["reason"])
                finally:
                    relay.close()
                    self.pending.clear()

    def test_an_input_answered_again_never_sends_its_order_twice(self):
        log = {}
        connect = Restarts(log, {"session:0": [released("tw-1")]})
        relay = self.relay(connect)
        relay.exchange(envelope(0))
        relay.exchange(envelope(0))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])

    def test_an_order_the_broker_already_holds_is_not_sent_again(self):
        log = {}
        connect = Restarts(log, {"session:0": [released("tw-1")]}, crash_before_reply=["session:0"])
        for broker in (holding(open_orders=["tw-1"]), holding(executions=["tw-1"])):
            relay = self.relay(connect, broker=broker)
            relay.exchange(envelope(0))
            relay.close()
        self.assertEqual(self.sent, [], "an open order or an execution carrying the tag is the broker's already")

    def test_an_order_handed_over_before_a_crash_is_never_sent_again(self):
        # The adapter dies after the broker took tw-1 and before it recorded
        # the reply as acted on; by the restart tw-1 has filled, so it is not
        # an open order, and only its execution shows the broker had it.
        log = {}
        decisions = {"session:0": [released("tw-1"), released("tw-2")]}
        crashed = self.relay(Restarts(log, decisions), send=CrashingSender(self.sent, crash_on=["tw-1"]))
        with self.assertRaises(ConnectionError):
            crashed.exchange(envelope(0))
        crashed.close()

        self.relay(Restarts(log, decisions), broker=holding(executions=["tw-1"])).exchange(envelope(1))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1", "tw-2"])
        self.assertIsNone(self.pending.load())

    def test_a_handover_the_broker_does_not_show_stops_the_relay_rather_than_resend(self):
        # The order may have been taken and cancelled, or never arrived: the
        # relay cannot tell which, so it sends nothing more and a person decides.
        log = {}
        decisions = {"session:0": [released("tw-1")]}
        crashed = self.relay(Restarts(log, decisions), send=CrashingSender(self.sent, crash_on=["tw-1"]))
        with self.assertRaises(ConnectionError):
            crashed.exchange(envelope(0))
        crashed.close()

        connect = Restarts(log, decisions)
        restarted = self.relay(connect)
        for _ in range(2):
            with self.assertRaises(HandoverUnconfirmed) as raised:
                restarted.exchange(envelope(1))
            self.assertIn("tw-1", str(raised.exception))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"], "the handed-over order is never sent twice")
        self.assertEqual(self.pending.load(), envelope(0), "its input stays on disk for the person to settle")
        self.assertEqual(connect.engines[0].asked, ["session:0", "session:0"], "nothing new is sent while it is unsettled")

    def test_an_order_the_mapper_cannot_shape_leaves_no_mark_and_is_sent_after_a_restart(self):
        # Nothing reaches the sender when the request cannot be built, so the
        # order provably never left the process and a restart sends it.
        log = {}
        decisions = {"session:0": [released("tw-1")]}

        def unshapeable(order, session):
            raise ValueError("cannot shape {}".format(order["client_order_id"]))

        unshaping = self.relay(Restarts(log, decisions), mapper=unshapeable)
        with self.assertRaises(ValueError):
            unshaping.exchange(envelope(0))
        unshaping.close()
        self.assertEqual(self.pending.handovers(), {}, "no hand-over is recorded for a request never built")

        self.relay(Restarts(log, decisions)).exchange(envelope(1))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])
        self.assertIsNone(self.pending.load())

    def test_each_request_is_built_with_the_session_of_the_input_that_released_it(self):
        # docs/manual/paper-trading.md, "A paper day": the request carries
        # the input's recorded New York date within the next-session bound,
        # or none without both readable times; the sender refuses another session.
        log = {}
        decisions = {"session:0": [released("tw-1")], "session:1": [released("tw-2")]}
        relay = self.relay(Restarts(log, decisions))
        relay.exchange(dict(envelope(0), event_time="2026-10-15T20:00:00Z", recorded_at="2026-10-17T01:30:00Z"))
        relay.exchange(envelope(1))
        self.assertEqual([(r.client_order_id, r.session) for r in self.sent],
                         [("tw-1", date(2026, 10, 16)), ("tw-2", None)])

    def test_a_changed_retry_under_a_pending_id_is_refused_and_the_original_settled(self):
        log = {}
        decisions = {"session:0": [released("tw-1")]}
        crashed = self.relay(Restarts(log, decisions, crash_before_reply=["session:0"]), reconnects=0)
        with self.assertRaises(EngineUnavailable):
            crashed.exchange(envelope(0))
        crashed.close()

        changed = dict(envelope(0), sequence=99)
        connect = Restarts(log, decisions)
        with self.assertRaises(InputChanged):
            self.relay(connect).exchange(changed)
        self.assertEqual(log["session:0"][0], envelope(0), "the engine was asked for the input it committed")
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"], "the original's order is sent, once")
        self.assertIsNone(self.pending.load(), "the original is settled, never overwritten by the caller's copy")

    def test_a_restarted_adapter_asks_for_its_pending_input_before_the_next(self):
        log = {}
        decisions = {"session:0": [released("tw-1")]}
        # The adapter itself dies with the engine: no reconnect.
        crashed = self.relay(Restarts(log, decisions, crash_before_reply=["session:0"]), reconnects=0)
        with self.assertRaises(EngineUnavailable):
            crashed.exchange(envelope(0))
        crashed.close()
        self.assertEqual(self.pending.load(), envelope(0), "the input awaiting its reply survives the adapter")
        self.assertEqual(self.sent, [])

        connect = Restarts(log, decisions)
        restarted = self.relay(connect)
        restarted.exchange(envelope(1))
        self.assertEqual(connect.engines[0].asked, ["session:0", "session:1"])
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])

    def test_a_dry_run_release_is_never_sent(self):
        connect = Restarts({}, {"session:0": [released("tw-1", send=False)]})
        self.relay(connect).exchange(envelope(0))
        self.assertEqual(self.sent, [])

    def stopped_mid_send(self, inp, decisions, crash_on="tw-1", **options):
        """The adapter stops after handing crash_on over; IBKR then shows nothing, and the relay stops for a person.

        Each relay is closed as its process ending would, releasing the pending file.
        """
        log = {}
        crashed = self.relay(Restarts(log, decisions), send=CrashingSender(self.sent, crash_on=[crash_on]), **options)
        with self.assertRaises(ConnectionError):
            crashed.exchange(inp)
        crashed.close()
        restarted = self.relay(Restarts(log, decisions), **options)
        with self.assertRaises(HandoverUnconfirmed):
            restarted.exchange(envelope(1))
        restarted.close()
        return log

    def test_a_handover_record_with_an_unknown_mark_stops_the_relay_and_sends_nothing(self):
        # A hand-edited mark such as "Sent" is neither mark: it is refused,
        # never read as "no mark" and the order sent again.
        decisions = {"session:0": [released("tw-1")]}
        log = self.stopped_mid_send(envelope(0), decisions)
        for record in ({"tw-1": "Sent"}, {"tw-1": None}, ["tw-1"], "sent"):
            with open(self.pending.handover_path, "w", encoding="utf-8") as f:
                json.dump(record, f)
            restarted = self.relay(Restarts(log, decisions))
            with self.assertRaises(HandoverRecordInvalid):
                restarted.exchange(envelope(1))
            restarted.close()
        with open(self.pending.handover_path, "w", encoding="utf-8") as f:
            json.dump({"tw-1": "Sent"}, f)
        with self.assertRaises(HandoverRecordInvalid) as unknown:
            self.pending.handovers()
        for mark in ("handing-over", "sent", "never-sent", "resend:YYYY-MM-DD"):
            self.assertIn(repr(mark), str(unknown.exception), "the message names every mark the record may hold")
        with open(self.pending.handover_path, "w", encoding="utf-8") as f:
            f.write('{"tw-1": sent')
        with self.assertRaises(HandoverRecordInvalid):
            self.relay(Restarts(log, decisions)).exchange(envelope(1))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"], "an unknown mark never sends the order again")
        self.assertEqual(self.pending.load(), envelope(0))

    def test_resolving_a_handover_as_sent_lets_the_relay_go_on_without_sending_it(self):
        decisions = {"session:0": [released("tw-1")]}
        log = self.stopped_mid_send(envelope(0), decisions)
        before = datetime.now(timezone.utc).replace(microsecond=0)
        resolve(self.pending, "tw-1", "sent", "IBKR shows tw-1 cancelled unfilled", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent"})
        [recorded] = self.pending.decisions()
        at = recorded.pop("at")
        # Recorded with the input awaiting its reply, so a settlement of its
        # run reads which input's order it decides (settle_ended_run).
        self.assertEqual(recorded, {"client_order_id": "tw-1", "decision": "sent", "session_date": "2026-10-16",
                                    "reason": "IBKR shows tw-1 cancelled unfilled", "input_id": "session:0"})
        when = datetime.fromisoformat(at)
        self.assertEqual(when.utcoffset(), timedelta(0), "the decision's time is kept in UTC")
        self.assertEqual(when.microsecond, 0, "to the second")
        self.assertTrue(before <= when <= datetime.now(timezone.utc))

        self.relay(Restarts(log, decisions)).exchange(envelope(1))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"], "a resolved hand-over is never sent again")
        self.assertIsNone(self.pending.load())

    def test_resolving_a_same_session_handover_for_resend_sends_it_once_more(self):
        inp = dict(envelope(0), event_time="2026-10-16T20:00:00Z", recorded_at="2026-10-16T20:00:00Z")
        decisions = {"session:0": [released("tw-1")]}
        log = self.stopped_mid_send(inp, decisions)
        resolve(self.pending, "tw-1", "resend", "no trace in IBKR today", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": "resend:2026-10-16"}, "a resend permission, dated")
        [recorded] = self.pending.decisions()
        self.assertEqual((recorded["decision"], recorded["session_date"]), ("resend", "2026-10-16"))

        self.relay(Restarts(log, decisions)).exchange(envelope(1))
        sent = [(r.client_order_id, r.limit_price) for r in self.sent]
        self.assertEqual(sent, [("tw-1", Decimal("401.5"))] * 2, "resent once, at the original limit")

    def test_broker_confirmation_marks_an_unmarked_order_sent_before_the_next_order(self):
        decisions = {"session:0": [released("tw-1"), released("tw-2")]}
        self.assertEqual(self.pending.handovers(), {})
        self.assert_broker_confirmation_survives_restart(Restarts({}, decisions), envelope(0), ["tw-2"])

    def test_broker_confirmation_marks_a_handing_over_order_sent_before_the_next_order(self):
        decisions = {"session:0": [released("tw-1"), released("tw-2")]}
        log = self.stopped_mid_send(envelope(0), decisions)
        self.assertEqual(self.pending.handovers(), {"tw-1": relay_module.HANDING_OVER})
        self.assert_broker_confirmation_survives_restart(Restarts(log, decisions), envelope(0), ["tw-1", "tw-2"])

    def test_broker_confirmation_prevents_a_resend_after_a_later_order_stops_the_relay(self):
        inp = dict(envelope(0), event_time="2026-10-16T14:00:00Z", recorded_at="2026-10-16T14:00:00Z")
        decisions = {"session:0": [released("tw-1"), released("tw-2")]}
        log = self.stopped_mid_send(inp, decisions)
        resolve(self.pending, "tw-1", "resend", "no trace in IBKR today", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": "resend:2026-10-16"})
        self.assert_broker_confirmation_survives_restart(Restarts(log, decisions), inp, ["tw-1", "tw-2"])

    def test_earlier_stop_cannot_lose_a_later_broker_confirmation(self):
        inp = dict(envelope(0), event_time="2026-10-16T14:00:00Z", recorded_at="2026-10-16T14:00:00Z")
        connect = Restarts({}, {"session:0": [released("tw-1"), released("tw-2")]})
        self.pending.save(inp)
        self.pending.record_refusal(inp["id"], "tw-1", "no contract")
        resolve(self.pending, "tw-1", "never-sent", "no trace", today=TODAY)
        self.pending.mark("tw-2", "handing-over")
        resolve(self.pending, "tw-2", "resend", "no trace", today=date(2026, 10, 16))
        relay = self.relay(connect, broker=holding(open_orders=["tw-1"], executions=["tw-2"]))
        with self.assertRaisesRegex(NeverSentAtBroker, "tw-1"):
            relay.exchange(inp)
        relay.close()
        stopped = self.pending.handovers()
        resolve(self.pending, "tw-1", "sent", "confirmed", today=TODAY)
        self.relay(connect, broker=holding()).exchange(inp)
        self.assertEqual(self.sent, [])
        self.assertEqual(stopped, {"tw-1": "at-broker", "tw-2": "sent"})

    def assert_broker_confirmation_survives_restart(self, connect, inp, expected_sent):
        relay = self.relay(connect, broker=holding(open_orders=["tw-1"]),
                           send=CrashingSender(self.sent, crash_on=["tw-2"]))
        with self.assertRaisesRegex(ConnectionError, "tw-2"):
            relay.exchange(inp)
        relay.close()
        self.assertEqual(self.pending.handovers().get("tw-1"), relay_module.SENT)

        # Cancelled unfilled, tw-1 is in neither list on the same day's
        # restart (docs/manual/redelivery.md, "What it does").
        restarted = self.relay(connect, broker=holding())
        with self.assertRaisesRegex(HandoverUnconfirmed, "tw-2"):
            restarted.exchange(inp)
        self.assertEqual([r.client_order_id for r in self.sent], expected_sent)

    def test_a_resend_permission_expires_with_its_day_and_stops_for_another_check(self):
        # Permission is given on the committed day; an adapter started on a
        # later day must not act on it, since the order may have filled or
        # been cancelled where that day's lists no longer show it.
        inp = dict(envelope(0), event_time="2026-10-16T20:00:00Z", recorded_at="2026-10-16T20:00:00Z")
        decisions = {"session:0": [released("tw-1")]}
        log = self.stopped_mid_send(inp, decisions)
        resolve(self.pending, "tw-1", "resend", "no trace in IBKR today", today=date(2026, 10, 16))

        late = self.relay(Restarts(log, decisions), today=date(2026, 10, 17))
        with self.assertRaises(ResendExpired) as raised:
            late.exchange(envelope(1))
        late.close()
        self.assertIsInstance(raised.exception, HandoverUnconfirmed, "it stops the adapter as an unsettled hand-over")
        self.assertIn("tw-1", str(raised.exception))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"], "an expired permission sends nothing")
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"}, "the order is unsettled again")
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "resend", "still no trace", today=date(2026, 10, 17))
        resolve(self.pending, "tw-1", "sent", "IBKR history shows it cancelled on the 16th", today=date(2026, 10, 17))
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent"})

    def test_an_order_marked_sent_cannot_be_resolved(self):
        # No decision may undo a "sent" mark (docs/manual/redelivery.md).
        inp = dict(envelope(0), event_time="2026-10-16T20:00:00Z", recorded_at="2026-10-16T20:00:00Z")
        decisions = {"session:0": [released("tw-1"), released("tw-2")]}
        log = self.stopped_mid_send(inp, decisions, crash_on="tw-2")
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent", "tw-2": "handing-over"})
        for decision in ("resend", "sent"):
            with self.assertRaises(ResolveRefused) as raised:
                resolve(self.pending, "tw-1", decision, "mistyped ID", today=date(2026, 10, 16))
            self.assertIn("sent", str(raised.exception))
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent", "tw-2": "handing-over"})
        self.assertEqual(self.pending.decisions(), [])

        with self.assertRaises(HandoverUnconfirmed):
            self.relay(Restarts(log, decisions)).exchange(envelope(1))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1", "tw-2"], "nothing is sent again")

    def test_a_resend_permission_can_be_withdrawn_by_marking_the_order_sent(self):
        # The owner allowed a resend, then found the order in IBKR's audit
        # trail: the permission must be withdrawable, or the next start that
        # day sends the order again (fail closed, AGENTS.md).
        inp = dict(envelope(0), event_time="2026-10-16T14:00:00Z", recorded_at="2026-10-16T14:00:00Z")
        decisions = {"session:0": [released("tw-1")]}
        log = self.stopped_mid_send(inp, decisions)
        resolve(self.pending, "tw-1", "resend", "no trace in IBKR at 10:00", today=date(2026, 10, 16))
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "resend", "asked again", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": "resend:2026-10-16"})

        resolve(self.pending, "tw-1", "sent", "audit trail shows it accepted then cancelled", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent"}, "the permission is withdrawn")
        self.assertEqual([d["decision"] for d in self.pending.decisions()], ["resend", "sent"], "both are kept")

        self.relay(Restarts(log, decisions)).exchange(envelope(1))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"], "a withdrawn permission sends nothing")

    def stopped_hand_over(self, *, allow_resend):
        today = date(2026, 10, 16)
        inp = dict(envelope(0), event_time="2026-10-16T14:00:00Z", recorded_at="2026-10-16T14:00:00Z")
        decisions = {"session:0": [released("tw-1")]}
        log = self.stopped_mid_send(inp, decisions)
        if allow_resend:
            resolve(self.pending, "tw-1", "resend", "no trace in IBKR today", today=today)
        return Restarts(log, decisions)

    def assert_refused_unchanged(self, action, error=HandoverRecordInvalid):
        def evidence():
            return {p.name: p.read_bytes() for p in Path(self.dir.name).iterdir() if not p.name.endswith(".lock")}

        before = evidence()
        sent = list(self.sent)
        with self.assertRaisesRegex(error, "tw-1.*stop.*person.*check"):
            action()
        self.assertEqual(evidence(), before)
        self.assertEqual(self.sent, sent)

    def test_unidentified_sent_is_refused_without_promoting_or_replacing_it(self):
        for n, fields in enumerate(({}, {"input_id": None}, {"input_id": 42}, {"input_id": ""},
                                    {"input_id": "bad id"})):
            with self.subTest(fields=fields):
                self.pending = PendingInput(str(Path(self.dir.name) / str(n)))
                connect = self.stopped_hand_over(allow_resend=True)
                self.pending.record_decision(dict(INPUTLESS_SENT, **fields))
                relay = self.relay(connect)
                self.assert_refused_unchanged(lambda: relay.exchange(envelope(1)))
                relay.close()
                self.assert_refused_unchanged(lambda: resolve(self.pending, "tw-1", "sent", "checked", today=TODAY))

    def test_inputless_sent_blocks_resolution_even_with_a_hand_over_record(self):
        self.stopped_hand_over(allow_resend=False)
        self.pending.record_not_handed_over("session:0", "tw-1", "socket closed")
        self.pending.record_decision(INPUTLESS_SENT)
        for decision in ("sent", "resend", "not-handed-over"):
            with self.subTest(decision=decision):
                self.assert_refused_unchanged(lambda: resolve(self.pending, "tw-1", decision, "checked", today=TODAY))

    def test_sent_cannot_create_an_unidentified_finding(self):
        self.pending.mark("tw-1", "handing-over")
        self.assert_refused_unchanged(lambda: resolve(self.pending, "tw-1", "sent", "checked", today=TODAY))

    def test_unmarked_inputless_sent_cannot_become_broker_evidence(self):
        self.pending.save(envelope(0))
        self.pending.record_decision(INPUTLESS_SENT)
        relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}))
        self.assert_refused_unchanged(lambda: relay.exchange(envelope(0)))

    def test_unmarked_refusal_cannot_overwrite_a_sent_or_broker_finding(self):
        for finding in (INPUTLESS_SENT, dict(INPUTLESS_SENT, decision="at-broker", input_id="session:0",
                                             reason=relay_module.BROKER_OBSERVATION)):
            for command in ("never-sent", "retire"):
                with self.subTest(finding=finding, command=command):
                    pending = PendingInput(str(Path(self.dir.name) / (command + finding["decision"])))
                    pending.save(envelope(0))
                    pending.record_decision(finding)
                    order = relay_module._plain(released("tw-1")["payload"]) if command == "retire" else None
                    pending.record_refusal("session:0", "tw-1", "no contract", order)
                    error = HandoverRecordInvalid if finding == INPUTLESS_SENT else ResolveRefused
                    if command == "retire":
                        self.assert_refused_unchanged(lambda: retire(pending, "tw-1", "owner", "no contract"), error)
                    else:
                        self.assert_refused_unchanged(lambda: resolve(pending, "tw-1", command, "no contract"), error)

    def test_decision_read_cannot_lose_broker_confirmation(self):
        connect = self.stopped_hand_over(allow_resend=True)
        broker = mock.Mock(side_effect=holding(open_orders=["tw-1"]))
        relay = self.relay(connect, broker=broker)
        with mock.patch.object(self.pending, "decisions", side_effect=OSError("read failed")):
            with self.assertRaisesRegex(OSError, "read failed"):
                relay.exchange(envelope(1))
        broker.assert_not_called()
        read = self.pending.decisions

        def before_snapshot():
            if broker.called:
                raise OSError("read after confirmation")
            return read()

        with mock.patch.object(self.pending, "decisions", before_snapshot):
            with mock.patch.object(self.pending, "clear", side_effect=OSError("stopped before clear")):
                with self.assertRaisesRegex(OSError, "stopped before clear"):
                    relay.exchange(envelope(1))
        relay.close()
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent"})
        self.relay(connect, broker=holding()).exchange(envelope(1))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])

    def test_completed_sent_survives_replay_and_restart(self):
        connect = self.stopped_hand_over(allow_resend=True)
        resolve(self.pending, "tw-1", "sent", "cancelled", today=TODAY)
        self.assert_sent_retry_after_clear(connect)

    def assert_sent_retry_after_clear(self, connect):
        waiting = self.pending.load()
        relay = self.relay(connect)
        relay.exchange(waiting)
        self.assertEqual(self.pending.handovers(), {})
        relay.exchange(waiting)
        relay.close()
        self.relay(connect).exchange(waiting)
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])

    def test_sent_withdraws_resend_before_recording_the_finding(self):
        connect = self.stopped_hand_over(allow_resend=True)
        with mock.patch.object(self.pending, "record_decision", side_effect=OSError("finding failed")):
            with self.assertRaisesRegex(OSError, "finding failed"):
                resolve(self.pending, "tw-1", "sent", "IBKR shows it cancelled", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": relay_module.AT_BROKER})
        self.assertEqual([d["decision"] for d in self.pending.decisions()], ["resend"])
        restarted = self.relay(connect)
        with self.assertRaisesRegex(NeverSentAtBroker, "--sent did not finish"):
            restarted.exchange(envelope(1))
        restarted.close()
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])
        resolve(self.pending, "tw-1", "sent", "IBKR shows it cancelled", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": relay_module.SENT})
        self.assertEqual([d["decision"] for d in self.pending.decisions()], ["resend", "sent"])

    def test_sent_read_failure_stops_resend_until_the_record_can_be_checked(self):
        connect = self.stopped_hand_over(allow_resend=True)
        with mock.patch.object(self.pending, "decisions", side_effect=OSError("read failed")):
            with self.assertRaisesRegex(OSError, "read failed"):
                resolve(self.pending, "tw-1", "sent", "IBKR shows it cancelled", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": relay_module.HANDING_OVER})
        self.assertEqual([d["decision"] for d in self.pending.decisions()], ["resend"])
        relay = self.relay(connect)
        with self.assertRaises(HandoverUnconfirmed):
            relay.exchange(envelope(1))
        relay.close()
        self.assertEqual(len(self.sent), 1)
        resolve(self.pending, "tw-1", "sent", "cancelled", today=TODAY)
        self.assertEqual([d["decision"] for d in self.pending.decisions()], ["resend", "sent"])

    def test_failed_decision_read_cannot_turn_a_conflict_into_an_interrupted_sent(self):
        for resend in (True, False):
            with self.subTest(resend=resend):
                self.pending = PendingInput(str(Path(self.dir.name) / str(resend)))
                connect = self.stopped_hand_over(allow_resend=resend)
                self.pending.record_decision(dict(INPUTLESS_SENT, input_id="session:0"))
                before = self.pending.decisions()
                with mock.patch.object(self.pending, "decisions", side_effect=OSError("read failed")):
                    with self.assertRaisesRegex(OSError, "read failed"):
                        resolve(self.pending, "tw-1", "sent", "cancelled", today=TODAY)
                self.assertEqual(self.pending.decisions(), before)
                self.assert_refused_unchanged(lambda: resolve(self.pending, "tw-1", "sent", "checked", today=TODAY))
                relay = self.relay(connect)
                self.assert_refused_unchanged(lambda: relay.exchange(envelope(1)))
                relay.close()

    def test_finding_refusals_name_the_decisions_file_and_physical_line(self):
        for problem in ("no usable input ID", "contradicts"):
            with self.subTest(problem=problem):
                path = Path(self.pending.decisions_path)
                path.write_text("\n", encoding="utf-8")
                if problem == "contradicts":
                    self.pending.record_decision(dict(INPUTLESS_SENT, input_id="session:0"))
                    self.pending.record_decision(dict(INPUTLESS_SENT, input_id="session:0", decision="resend"))
                else:
                    self.pending.record_decision(INPUTLESS_SENT)
                with self.assertRaisesRegex(HandoverRecordInvalid, problem) as raised:
                    self.pending.decisions()
                line = 3 if problem == "contradicts" else 2
                self.assertIn("{} line {}".format(path, line), str(raised.exception))

    def test_interrupted_sent_refuses_conflicts_even_before_the_finding(self):
        self.stopped_hand_over(allow_resend=True)
        self.pending.record_not_handed_over("session:0", "tw-1", "socket closed before placeOrder")
        with mock.patch.object(self.pending, "record_decision", side_effect=OSError("finding failed")):
            with self.assertRaisesRegex(OSError, "finding failed"):
                resolve(self.pending, "tw-1", "sent", "IBKR shows it cancelled", today=date(2026, 10, 16))
        for decision in ("resend", "not-handed-over", "never-sent"):
            with self.subTest(decision=decision), self.assertRaisesRegex(ResolveRefused, "--sent"):
                resolve(self.pending, "tw-1", decision, "no open order", today=date(2026, 10, 16))
        self.assertEqual([d["decision"] for d in self.pending.decisions()], ["resend"])

    def queued_retirement_before_mark(self, after_decision=False):
        connect = self.stopped_hand_over(allow_resend=True)
        today = date(2026, 10, 16)
        cutoff = self.recorded_session_relay(connect, today, now=datetime(2026, 10, 16, 19, 56, tzinfo=timezone.utc))
        stop = "mark" if after_decision else "record_decision"
        with mock.patch.object(self.pending, stop, side_effect=OSError("retirement stopped")):
            with self.assertRaisesRegex(OSError, "retirement stopped"):
                cutoff.exchange(envelope(1))
        cutoff.close()
        outbox = Outbox(self.pending.path + OUTBOX_SUFFIX)
        self.assertEqual([e["id"] for e in outbox.load()], ["order-retired:tw-1"])
        self.assertEqual(self.pending.handovers(), {"tw-1": "resend:2026-10-16"})
        self.assertEqual([d["decision"] for d in self.pending.decisions()],
                         ["resend", "retired"] if after_decision else ["resend"])
        return connect, outbox

    def test_sent_strikes_a_retirement_queued_before_the_resend_was_marked_never_sent(self):
        connect, outbox = self.queued_retirement_before_mark()
        resolve(self.pending, "tw-1", "sent", "IBKR shows it working", today=date(2026, 10, 16))
        self.assertEqual(outbox.load(), [])
        self.assertEqual(self.pending.handovers(), {"tw-1": relay_module.SENT})
        self.relay(connect).exchange(envelope(1))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])

    def test_failed_sent_read_cannot_bypass_a_queued_retirement_on_restart(self):
        connect, outbox = self.queued_retirement_before_mark(after_decision=True)
        with mock.patch.object(self.pending, "decisions", side_effect=OSError("read failed")):
            with self.assertRaisesRegex(OSError, "read failed"):
                resolve(self.pending, "tw-1", "sent", "confirmed", today=TODAY)
        relay = self.relay(connect, broker=holding(open_orders=["tw-1"]))
        self.assert_refused_unchanged(lambda: relay.exchange(envelope(1)))
        relay.close()
        resolve(self.pending, "tw-1", "sent", "confirmed", today=TODAY)
        self.assertEqual(outbox.load(), [])
        self.assertEqual(self.pending.decisions()[-1]["decision"], "sent")

    def test_retirement_beside_completed_sent_is_refused_before_dispatch(self):
        for state in ("mark alone", "completed", "cleared", "broker finding after clear"):
            with self.subTest(state=state):
                self.pending = PendingInput(str(Path(self.dir.name) / state))
                connect, outbox = self.queued_retirement_before_mark()
                if state == "broker finding after clear":
                    self.pending.record_decision(dict(INPUTLESS_SENT, input_id="session:0", decision="at-broker",
                                                      reason=relay_module.BROKER_OBSERVATION))
                elif state != "mark alone":
                    self.pending.record_decision(dict(INPUTLESS_SENT, input_id="session:0"))
                self.pending.mark("tw-1", "sent")
                if state in ("cleared", "broker finding after clear"):
                    self.pending.clear()
                entry, = outbox.load()
                retirement = dict(entry, type=entry["event_type"])
                connect = Restarts(connect.log, connect.decisions)
                relay = self.relay(connect)
                self.assert_refused_unchanged(lambda: relay.exchange(retirement))
                self.assertEqual(connect.engines, [])
                relay.close()

    def test_restart_finishes_retirement_before_using_resend_permission(self):
        for recorded in (False, True):
            with self.subTest(recorded=recorded):
                self.pending = PendingInput(str(Path(self.dir.name) / str(recorded)))
                connect, outbox = self.queued_retirement_before_mark(after_decision=recorded)
                queued = outbox.load()
                relay = self.relay(connect, broker=holding(), send=Sending(self.fail, check=self.fail))
                with mock.patch.object(self.pending, "clear", side_effect=OSError("before clear")):
                    with self.assertRaisesRegex(OSError, "before clear"):
                        relay.exchange(envelope(1))
                self.assertEqual(self.pending.handovers(), {"tw-1": "never-sent"})
                relay.exchange(envelope(1))
                relay.close()
                self.assertEqual(outbox.load(), queued)
                self.assertEqual([d["decision"] for d in self.pending.decisions()], ["resend", "retired"])
                self.assertIn("tw-1", self.pending.settled_orders().ended)

    def test_broker_match_supersedes_interrupted_resend_retirement(self):
        for recorded in (False, True):
            with self.subTest(recorded=recorded):
                self.pending = PendingInput(str(Path(self.dir.name) / str(recorded)))
                connect, outbox = self.queued_retirement_before_mark(after_decision=recorded)
                relay = self.relay(connect, broker=holding(open_orders=["tw-1"]))
                with self.assertRaisesRegex(NeverSentAtBroker, "settled as never sent"):
                    relay.exchange(envelope(1))
                relay.close()
                self.assertEqual(self.pending.handovers(), {"tw-1": "at-broker"})
                self.assertEqual(self.pending.decisions()[-1]["decision"], "at-broker")
                self.assertEqual(outbox.load(), [])
                self.assertNotIn("tw-1", self.pending.settled_orders().ended)
                restarted = self.relay(connect)
                with self.assertRaises(NeverSentAtBroker):
                    restarted.exchange(envelope(1))
                restarted.close()
                resolve(self.pending, "tw-1", "sent", "confirmed", today=TODAY)
                self.pending.clear()
                self.assertNotIn("tw-1", self.pending.settled_orders().ended)

    def test_resend_retirement_refuses_conflicting_finding_or_malformed_entry(self):
        for problem in ("sent", "at-broker", "wrong order", "wrong quantity", "wrong time", "wrong permission"):
            with self.subTest(problem=problem):
                self.pending = PendingInput(str(Path(self.dir.name) / problem))
                connect, outbox = self.queued_retirement_before_mark(after_decision=True)
                if problem in ("sent", "at-broker"):
                    self.pending.record_decision(dict(INPUTLESS_SENT, input_id="session:0", decision=problem))
                elif problem == "wrong permission":
                    self.pending.mark("tw-1", "resend:2026-10-17")
                else:
                    entry, = outbox.load()
                    entry["payload"].update({"wrong order": {"client_order_id": "tw-2"},
                                             "wrong quantity": {"quantity": 8},
                                             "wrong time": {"retired_at": "2026-10-16T12:00:00Z"}}[problem])
                    Path(outbox.path).write_text(json.dumps([entry]), encoding="utf-8")
                relay = self.relay(connect)
                self.assert_refused_unchanged(lambda: relay.exchange(envelope(1)))
                relay.close()

    def test_reused_order_id_retirement_reaches_engine_after_input_clears(self):
        for kind in ("sent", "at-broker"):
            with self.subTest(kind=kind):
                self.pending = PendingInput(str(Path(self.dir.name) / kind))
                self.pending.record_decision(dict(INPUTLESS_SENT, decision=kind, input_id="session:1"))
                self.pending.save(envelope(2))
                relay_module.retire_order(self.pending, released("tw-1")["payload"], "session over", "cutoff",
                                          "adapter", RETIRED_AT, TODAY, "session:2")
                self.pending.clear()
                outbox = Outbox(self.pending.path + OUTBOX_SUFFIX)
                entry, = outbox.load()
                connect = Restarts({}, {})
                relay = self.relay(connect, settled=lambda inp: outbox.strike(inp["id"]))
                relay.exchange(dict(entry, type=entry["event_type"]))
                relay.close()
                self.assertEqual(connect.engines[0].asked, [entry["id"]])
                self.assertEqual(outbox.load(), [])
                self.assertEqual(self.sent, [])

    def test_sent_refuses_mismatched_retirement_in_either_direction(self):
        for named, payload in (("tw-1", "tw-2"), ("tw-2", "tw-1")):
            with self.subTest(named=named, payload=payload):
                self.pending = PendingInput(str(Path(self.dir.name) / named))
                connect, outbox = self.queued_retirement_before_mark()
                entry, = outbox.load()
                entry["id"] = "order-retired:" + named
                entry["payload"]["client_order_id"] = payload
                path = Path(outbox.path)
                path.write_text(json.dumps([entry]), encoding="utf-8")
                before = path.read_bytes()
                with self.assertRaisesRegex(HandoverRecordInvalid, "retirement"):
                    resolve(self.pending, "tw-1", "sent", "cancelled", today=TODAY)
                self.assertEqual(self.pending.handovers(), {"tw-1": "at-broker"})
                self.assertEqual(self.pending.decisions()[-1]["decision"], "sent")
                relay = self.relay(connect)
                with self.assertRaisesRegex(HandoverRecordInvalid, "retirement"):
                    relay.exchange(envelope(1))
                relay.close()
                self.assertEqual(path.read_bytes(), before)

    def test_legacy_sent_beside_hand_over_or_resend_is_refused_in_either_decision_order(self):
        finding = dict(INPUTLESS_SENT, input_id="session:0")
        for n, decisions in enumerate((["sent"], ["resend", "sent"], ["sent", "resend"])):
            with self.subTest(decisions=decisions):
                self.pending = PendingInput(str(Path(self.dir.name) / str(n)))
                connect = self.stopped_hand_over(allow_resend=False)
                for decision in decisions:
                    self.pending.record_decision(dict(finding, decision=decision))
                if "resend" in decisions:
                    self.pending.mark("tw-1", "resend:2026-10-16")
                relay = self.relay(connect)
                self.assert_refused_unchanged(lambda: relay.exchange(envelope(1)))
                relay.close()
                for command in ("sent", "resend"):
                    self.assert_refused_unchanged(lambda: resolve(self.pending, "tw-1", command, "checked", today=TODAY))

    def test_legacy_resend_cannot_be_replayed_after_the_pending_input_is_removed(self):
        connect = self.stopped_hand_over(allow_resend=True)
        waiting = self.pending.load()
        self.pending.record_decision(dict(INPUTLESS_SENT, input_id=waiting["id"]))
        # PendingInput.clear removes the input before the marks (ADR 0027 §4).
        Path(self.pending.path).unlink()
        relay = self.relay(connect)
        self.assert_refused_unchanged(lambda: relay.exchange(waiting))

    def stopped_before_sent_mark(self, *, allow_resend):
        connect = self.stopped_hand_over(allow_resend=allow_resend)
        with fail_sent_mark(self.pending):
            with self.assertRaisesRegex(OSError, "sent mark failed"):
                resolve(self.pending, "tw-1", "sent", "IBKR shows it cancelled", today=date(2026, 10, 16))
        self.assertEqual([d["decision"] for d in self.pending.decisions()],
                         ["resend", "sent"] if allow_resend else ["sent"])
        return connect

    def test_interrupted_sent_withdraws_permission_before_a_same_day_restart(self):
        connect = self.stopped_before_sent_mark(allow_resend=True)
        self.assertEqual(self.pending.handovers(), {"tw-1": relay_module.AT_BROKER})
        with self.assertRaisesRegex(NeverSentAtBroker, "--sent did not finish"):
            self.relay(connect).exchange(envelope(1))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])

    def test_interrupted_sent_refuses_conflicting_decisions(self):
        self.stopped_before_sent_mark(allow_resend=True)
        # A stop before placeOrder can leave this record until the next
        # send attempt (docs/manual/redelivery.md, "What can go wrong").
        self.pending.record_not_handed_over("session:0", "tw-1", "socket closed before placeOrder")
        recorded = self.pending.decisions()
        for decision in ("not-handed-over", "resend", "never-sent"):
            with self.subTest(decision=decision), self.assertRaisesRegex(ResolveRefused, "already recorded as sent.*--sent"):
                resolve(self.pending, "tw-1", decision, "no open order", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": relay_module.AT_BROKER})
        self.assertEqual(self.pending.decisions(), recorded)

    def test_interrupted_sent_retry_after_resend_permission_keeps_one_finding(self):
        self.stopped_before_sent_mark(allow_resend=True)
        self.assert_sent_retry_keeps_finding()

    def test_interrupted_sent_retry_after_stopped_hand_over_keeps_one_finding(self):
        self.stopped_before_sent_mark(allow_resend=False)
        self.assert_sent_retry_keeps_finding()

    def assert_sent_retry_keeps_finding(self):
        recorded = self.pending.decisions()
        resolve(self.pending, "tw-1", "sent", "checked again", today=date(2026, 10, 17))
        self.assertEqual(self.pending.handovers(), {"tw-1": relay_module.SENT})
        self.assertEqual(self.pending.decisions(), recorded)

    def test_a_resend_mark_is_read_only_in_the_shape_resolve_writes(self):
        # A date reader that also takes the basic and week-date forms, as
        # Python 3.11 and later do: the record's shape must not depend on it.
        import relay as relay_module

        class Lenient(date):
            @classmethod
            def fromisoformat(cls, text):
                text = text.strip()
                if len(text) == 8 and text.isdigit():
                    return date(int(text[:4]), int(text[4:6]), int(text[6:]))
                if len(text) == 10 and text[4:6] == "-W":
                    return date.fromisocalendar(int(text[:4]), int(text[6:8]), int(text[9]))
                return date.fromisoformat(text)

        original = relay_module.date
        relay_module.date = Lenient
        self.addCleanup(setattr, relay_module, "date", original)
        for mark in ("resend:20261016", "resend:2026-W42-5", "resend:2026-10-16\n", "resend: 2026-10-16",
                     "resend:2026-02-30"):
            with self.subTest(mark=mark):
                with open(self.pending.handover_path, "w", encoding="utf-8") as f:
                    json.dump({"tw-1": mark}, f)
                with self.assertRaises(HandoverRecordInvalid):
                    self.pending.handovers()
        with open(self.pending.handover_path, "w", encoding="utf-8") as f:
            json.dump({"tw-1": "resend:2026-10-16"}, f)
        self.assertEqual(self.pending.handovers(), {"tw-1": "resend:2026-10-16"})

    def test_each_relay_holds_its_own_lock_and_a_closed_relay_never_edits_or_sends(self):
        decisions = {"session:0": [released("tw-1")]}
        first = self.relay(Restarts({}, decisions))
        with self.assertRaises(PendingInUse):
            self.relay(Restarts({}, decisions))
        first.close()

        second = self.relay(Restarts({}, decisions))
        first.close()
        with self.assertRaises(ResolveRefused):
            resolve(PendingInput(self.pending.path), "tw-1", "sent", "closing the old relay", today=date(2026, 10, 16))
        with self.assertRaises(PendingInUse):
            first.exchange(envelope(0))
        self.assertEqual(self.sent, [], "a closed relay sends nothing")
        self.assertIsNone(self.pending.load(), "and edits nothing")
        second.close()

    def test_close_closes_the_engine_connection_so_the_next_adapter_can_connect(self):
        # The engine takes one connection at a time (cmd/engine), so an
        # adapter that stops closes its own before another starts.
        connect = Restarts({}, {})
        relay = self.relay(connect)
        relay.exchange(envelope(0))
        self.assertFalse(connect.engines[0].closed)
        relay.close()
        self.assertTrue(connect.engines[0].closed)

    def test_a_relay_closed_mid_settlement_sends_no_further_order(self):
        decisions = {"session:0": [released("tw-1"), released("tw-2")]}
        holder = []

        def send_then_close(request):
            self.sent.append(request)
            holder[0].close()

        holder.append(self.relay(Restarts({}, decisions), send=send_then_close))
        with self.assertRaises(PendingInUse):
            holder[0].exchange(envelope(0))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"], "the lock was released, so tw-2 waits")
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"}, "and the closed relay edits nothing")

    def test_a_relay_closed_once_the_sender_has_checked_an_order_neither_marks_nor_sends_it(self):
        # The sender's check is the last thing before the hand-over's own step.
        holder = []
        sender = Sending(self.sent.append, check=lambda request: holder[0].close())
        holder.append(self.relay(Restarts({}, {"session:0": [released("tw-1")]}), send=sender))
        with self.assertRaises(PendingInUse):
            holder[0].exchange(envelope(0))
        self.assertEqual(self.sent, [])
        self.assertEqual(self.pending.handovers(), {}, "no mark is left for an order never handed over")
        self.assertEqual(self.pending.load(), envelope(0), "the input still awaits its settlement")

    def test_a_relay_closed_during_the_broker_read_neither_marks_nor_sends_an_open_order(self):
        # An interrupted hand-over skips the retirement check for unmarked
        # orders, so the broker confirmation must itself refuse to edit after
        # close releases the lock (relay.py, Relay.close).
        self.pending.save(envelope(0))
        self.pending.mark("tw-1", relay_module.HANDING_OVER)

        def broker_orders():
            relay.close()
            return BrokerOrders(open_orders=[Tagged("tw-1")], executions=[])

        relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}), broker=broker_orders)
        with self.assertRaises(PendingInUse):
            relay.exchange(envelope(0))
        self.assertEqual(self.pending.handovers(), {"tw-1": relay_module.HANDING_OVER})
        self.assertEqual(self.pending.load(), envelope(0))
        self.assertEqual(self.sent, [])

    def test_a_relay_closed_before_the_engine_is_asked_neither_connects_nor_asks(self):
        # The engine takes one connection at a time (cmd/engine), so one a
        # closed relay opened would refuse the next adapter's start.
        for connected in (False, True):
            with self.subTest(connected=connected):
                connect = Restarts({}, {"session:0": [released("tw-1")]})
                relay = self.relay(connect)
                if connected:
                    relay.connect_engine()
                real = self.pending.save

                def save_then_close(waiting):
                    real(waiting)
                    relay.close()

                with mock.patch.object(self.pending, "save", save_then_close), self.assertRaises(PendingInUse):
                    relay.exchange(envelope(0))
                self.assertEqual(len(connect.engines), 1 if connected else 0, "the closed relay opens no connection")
                self.assertEqual([e.asked for e in connect.engines if e.asked], [], "and asks nothing")
                self.assertTrue(all(e.closed for e in connect.engines))
                self.assertEqual(self.sent, [])
                self.assertEqual(self.pending.load(), envelope(0), "the input still awaits its reply")

    def test_a_connection_opened_while_the_relay_was_being_closed_is_closed_and_never_asked(self):
        steps = {"exchange": lambda relay: relay.exchange(envelope(0)), "connect_engine": lambda relay: relay.connect_engine()}
        for name, step in steps.items():
            with self.subTest(step=name):
                connect = Restarts({}, {"session:0": [released("tw-1")]})

                def connect_as_it_closes():
                    engine = connect()
                    closing = threading.Thread(target=relay.close)
                    closing.start()
                    closing.join(timeout=5)
                    self.assertFalse(closing.is_alive(), "close does not wait for the connection being opened")
                    return engine

                relay = self.relay(connect_as_it_closes)
                with self.assertRaises(PendingInUse):
                    step(relay)
                self.assertEqual([(e.asked, e.closed) for e in connect.engines], [([], True)])
                self.assertEqual(self.sent, [])
        self.assertEqual(self.pending.load(), envelope(0), "the input still awaits its reply")

    def test_a_relay_closed_while_the_engine_is_asked_does_not_reconnect(self):
        log, decisions = {}, {"session:0": [released("tw-1")]}
        connect = Restarts(log, decisions, crash_before_reply=["session:0"])

        def connect_to_one_closed_mid_exchange():
            engine = connect()
            decide = engine.decide

            def closed_meanwhile(asked):
                relay.close()
                return decide(asked)

            engine.decide = closed_meanwhile
            return engine

        relay = self.relay(connect_to_one_closed_mid_exchange)
        with self.assertRaises(PendingInUse):
            relay.exchange(envelope(0))
        self.assertEqual([(e.asked, e.closed) for e in connect.engines], [(["session:0"], True)])
        self.assertEqual(self.sent, [])
        self.assertEqual(self.pending.load(), envelope(0), "the input still awaits its reply")

        self.relay(Restarts(log, decisions)).exchange(envelope(0))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"], "the next adapter asks again and sends it once")

    def test_only_a_closed_relay_turns_the_last_asks_failure_into_its_own_refusal(self):
        for closes, raises in ((True, PendingInUse), (False, EngineUnavailable)):
            with self.subTest(closes=closes):
                failures = []

                def connect():
                    engine = FakeEngine({}, {})

                    def fails(asked):
                        failures.append(EngineUnavailable("synthetic: the engine stopped"))
                        if closes and len(failures) == 2:
                            relay.close()
                        raise failures[-1]

                    engine.decide = fails
                    return engine

                relay = self.relay(connect)
                with self.assertRaises(raises) as raised:
                    relay.exchange(envelope(0))
                relay.close()
                self.assertEqual(len(failures), 2, "the first ask and the one reconnect allowed")
                said = raised.exception.__context__ if closes else raised.exception
                self.assertIs(said, failures[-1], "the engine's own failure is kept")
                self.assertEqual(self.pending.load(), envelope(0), "the input still awaits its reply")

    def test_a_relay_closed_by_a_send_that_handed_nothing_over_records_nothing_and_still_raises_it(self):
        def close_then_refuse(request):
            relay.close()
            raise NotHandedOver(request.client_order_id)

        relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}), send=close_then_refuse)
        with self.assertRaises(NotHandedOver) as raised:
            relay.exchange(envelope(0))
        self.assertEqual(raised.exception.client_order_id, "tw-1", "a person still sees which order to check")
        self.assertIsNone(self.pending.not_handed_over(), "the closed relay edits nothing")
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"}, "so the next start stops for a person")
        self.assertEqual(self.pending.load(), envelope(0))

    def _exchanging(self, relay):
        """A thread exchanging envelope(0) on relay, and the list its PendingInUse is put in if it is refused."""
        refused = []

        def exchange():
            try:
                relay.exchange(envelope(0))
            except PendingInUse as err:
                refused.append(err)

        return threading.Thread(target=exchange), refused

    def test_close_from_another_thread_waits_for_an_order_being_sent_and_leaves_it_marked_sent(self):
        decisions = {"session:0": [released("tw-1"), released("tw-2")]}
        in_send, let_send_return = threading.Event(), threading.Event()
        close_returned = threading.Event()

        def blocking_send(request):
            self.sent.append(request)
            in_send.set()
            let_send_return.wait(timeout=5)

        def to_request_once_closed(order, session=None):
            # tw-2 is held here, outside any step, until close has returned,
            # or 5 seconds; its hand-over is never reached.
            if order["client_order_id"] == "tw-2":
                close_returned.wait(timeout=5)
            return to_request(order, session)

        relay = self.relay(Restarts({}, decisions), send=blocking_send, mapper=to_request_once_closed)
        settling, settling_refused = self._exchanging(relay)
        closing = threading.Thread(target=lambda: (relay.close(), close_returned.set()))
        settling.start()
        self.assertTrue(in_send.wait(timeout=5))
        closing.start()
        self.assertFalse(close_returned.wait(timeout=0.3), "close waits for the send in flight to return")
        let_send_return.set()
        settling.join(timeout=5)
        closing.join(timeout=5)
        self.assertTrue(close_returned.is_set())
        self.assertFalse(settling.is_alive())
        self.assertEqual(len(settling_refused), 1, "the closed relay refuses the exchange's next step")
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"], "tw-2 is never sent once the lock is released")
        self.assertEqual(self.pending.load(), envelope(0), "the input still awaits its settlement")
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent"})
        with self.assertRaises(ResolveRefused) as refused:
            resolve(PendingInput(self.pending.path), "tw-1", "sent", "already sent", today=date(2026, 10, 16))
        self.assertNotIn("stop it first", str(refused.exception), "the lock was released once the send was marked")

    def _close_waits_inside(self, method, decisions, check, steps_left):
        """Close from another thread while the real PendingInput.<method> is running must wait for it.

        The real method runs after a pause (it is wrapped, not replaced), so
        what is covered is the file edit itself; check sees the record once
        close has returned. steps_left says whether the exchange has a step
        left after method, which the closed relay must refuse. A connection
        the exchange had begun to open when close took the lock is held until
        close has returned, only to fix the order of the two threads: the
        closed relay closes it and asks it nothing.
        """
        inside, let_go = threading.Event(), threading.Event()
        close_returned = threading.Event()
        real = getattr(self.pending, method)

        def paused(*args):
            inside.set()
            let_go.wait(timeout=5)
            return real(*args)

        restarts = Restarts({}, decisions)

        def connect():
            if steps_left:
                close_returned.wait(timeout=5)
            return restarts()

        setattr(self.pending, method, paused)
        relay = self.relay(connect)
        settling, settling_refused = self._exchanging(relay)
        closing = threading.Thread(target=lambda: (relay.close(), close_returned.set()))
        settling.start()
        self.assertTrue(inside.wait(timeout=5))
        closing.start()
        self.assertFalse(close_returned.wait(timeout=0.3), "close waits for the {} in flight".format(method))
        let_go.set()
        settling.join(timeout=5)
        closing.join(timeout=5)
        self.assertTrue(close_returned.is_set())
        self.assertFalse(settling.is_alive())
        self.assertEqual(len(settling_refused), 1 if steps_left else 0)
        if steps_left:
            self.assertEqual([e.asked for e in restarts.engines if e.asked], [], "the closed relay asks nothing")
        self.assertTrue(all(e.closed for e in restarts.engines), "no connection is left open")
        check()

    def test_close_from_another_thread_waits_for_the_input_being_saved(self):
        def saved():
            # The save finished whole before close released the lock, and the
            # closed relay clears nothing. Never a torn record.
            self.assertEqual(self.pending.load(), envelope(0))
            self.assertEqual(self.pending.handovers(), {})

        self._close_waits_inside("save", {"session:0": []}, saved, steps_left=True)

    def test_close_from_another_thread_waits_for_the_record_being_cleared(self):
        def cleared():
            self.assertIsNone(self.pending.load())
            self.assertEqual(self.pending.handovers(), {}, "both files are removed, never half")

        self._close_waits_inside("clear", {"session:0": [released("tw-1")]}, cleared, steps_left=False)

    def test_close_waits_for_the_resend_expired_mark(self):
        self.pending.save(envelope(0))
        self.pending.mark("tw-1", "resend:2026-10-15")
        inside, let_go = threading.Event(), threading.Event()
        close_returned = threading.Event()
        real = self.pending.mark

        def paused(cid, state):
            inside.set()
            let_go.wait(timeout=5)
            return real(cid, state)

        self.pending.mark = paused
        relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}))
        errors = []

        def settle():
            try:
                relay.exchange(envelope(0))
            except ResendExpired as err:
                errors.append(err)

        settling = threading.Thread(target=settle)
        closing = threading.Thread(target=lambda: (relay.close(), close_returned.set()))
        settling.start()
        self.assertTrue(inside.wait(timeout=5))
        closing.start()
        self.assertFalse(close_returned.wait(timeout=0.3), "close waits for the mark in flight")
        let_go.set()
        settling.join(timeout=5)
        closing.join(timeout=5)
        self.assertEqual(len(errors), 1)
        self.assertEqual(real.__self__.handovers(), {"tw-1": "handing-over"})

    def test_close_gives_up_after_its_timeout_while_the_sender_runs_and_works_once_it_returns(self):
        in_send, let_send_return = threading.Event(), threading.Event()

        def blocking_send(request):
            self.sent.append(request)
            in_send.set()
            let_send_return.wait(timeout=5)

        relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}), send=blocking_send, close_timeout=60)
        settling, settling_refused = self._exchanging(relay)
        settling.start()
        self.assertTrue(in_send.wait(timeout=5))
        with self.assertRaises(RelayCloseTimeout):
            relay.close(timeout=0.2)
        with self.assertRaises(ResolveRefused) as refused:
            resolve(PendingInput(self.pending.path), "tw-1", "sent", "still held", today=date(2026, 10, 16))
        self.assertIn("stop it first", str(refused.exception), "a timed-out close leaves the lock held")
        let_send_return.set()
        settling.join(timeout=5)
        self.assertFalse(settling.is_alive())
        self.assertEqual(settling_refused, [], "the relay stayed open, so the exchange finished")
        relay.close()

    def test_a_close_timeout_that_is_not_a_finite_positive_number_is_refused_at_construction(self):
        for bad in (None, -1, 0, float("nan"), float("inf"), True, "5"):
            with self.subTest(close_timeout=bad):
                with self.assertRaises(ValueError) as refused:
                    self.relay(Restarts({}, {}), close_timeout=bad)
                self.assertIn("close_timeout", str(refused.exception))
        self.relay(Restarts({}, {}), close_timeout=0.5)

    def test_a_close_timeout_that_is_not_a_finite_positive_number_is_refused_by_close(self):
        relay = self.relay(Restarts({}, {}))
        for bad in (-1, 0, float("nan"), float("inf"), True, "5"):
            with self.subTest(timeout=bad):
                with self.assertRaises(ValueError) as refused:
                    relay.close(timeout=bad)
                self.assertIn("timeout", str(refused.exception))
        with self.assertRaises(PendingInUse):
            self.relay(Restarts({}, {}))

    def test_a_timeout_above_the_stated_maximum_is_a_value_error_not_an_overflow(self):
        for too_long in (MAX_CLOSE_TIMEOUT + 1, 1e10, 10 ** 400):
            with self.subTest(timeout=too_long):
                with self.assertRaises(ValueError):
                    self.relay(Restarts({}, {}), close_timeout=too_long)
                relay = self.relay(Restarts({}, {}))
                with self.assertRaises(ValueError):
                    relay.close(timeout=too_long)
                relay.close(timeout=MAX_CLOSE_TIMEOUT)

    def test_close_uses_the_configured_timeout_by_default(self):
        in_send, let_send_return = threading.Event(), threading.Event()

        def blocking_send(request):
            in_send.set()
            let_send_return.wait(timeout=5)

        relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}), send=blocking_send, close_timeout=0.2)
        settling, settling_refused = self._exchanging(relay)
        settling.start()
        self.assertTrue(in_send.wait(timeout=5))
        with self.assertRaises(RelayCloseTimeout):
            relay.close()
        let_send_return.set()
        settling.join(timeout=5)
        self.assertFalse(settling.is_alive())
        self.assertEqual(settling_refused, [], "the relay stayed open, so the exchange finished")

    def test_resolve_is_refused_while_an_adapter_holds_the_pending_file(self):
        inp = dict(envelope(0), event_time="2026-10-16T20:00:00Z", recorded_at="2026-10-16T20:00:00Z")
        decisions = {"session:0": [released("tw-1")]}
        log = self.stopped_mid_send(inp, decisions)
        running = self.relay(Restarts(log, decisions))
        for decision in ("sent", "resend"):
            with self.assertRaises(ResolveRefused) as raised:
                resolve(PendingInput(self.pending.path), "tw-1", decision, "IBKR shows nothing",
                        today=date(2026, 10, 16))
            self.assertIn("stop it first", str(raised.exception))
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        self.assertEqual(self.pending.decisions(), [])

        running.close()
        resolve(PendingInput(self.pending.path), "tw-1", "sent", "IBKR shows it filled", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent"})

    def test_an_adapter_cannot_start_while_resolve_or_another_adapter_holds_the_pending_file(self):
        decisions = {"session:0": [released("tw-1")]}
        log = self.stopped_mid_send(envelope(0), decisions)
        blocked = []
        other = PendingInput(self.pending.path)
        record = other.record_decision

        def record_while_starting_an_adapter(decision):
            try:
                Relay(connect=Restarts(log, decisions), sender=Sending(self.sent.append), pending=PendingInput(other.path),
                      broker_orders=holding(), to_request=to_request, limit_check=relay_module.UNCHECKED)
            except PendingInUse as err:
                blocked.append(err)
            record(decision)

        other.record_decision = record_while_starting_an_adapter
        resolve(other, "tw-1", "sent", "IBKR shows it filled", today=date(2026, 10, 16))
        self.assertEqual(len(blocked), 1, "an adapter cannot start while resolve edits the record")

        first = self.relay(Restarts(log, decisions))
        with self.assertRaises(PendingInUse):
            Relay(connect=Restarts(log, decisions), sender=Sending(self.sent.append), pending=PendingInput(self.pending.path),
                  broker_orders=holding(), to_request=to_request, limit_check=relay_module.UNCHECKED)
        first.close()

    def test_a_resend_is_refused_unless_the_order_was_committed_in_todays_session(self):
        valid = dict(envelope(0), event_time="2026-10-16T20:00:00Z", recorded_at="2026-10-16T20:00:00Z")
        for inp in (dict(valid, recorded_at="2026-10-15T20:00:00Z"), envelope(0),
                    dict(valid, event_time="not a time"), dict(valid, event_time="2026-10-16T16:00:00"),
                    dict(valid, recorded_at="not a time"), dict(valid, recorded_at=None),
                    dict(valid, event_time="2026-10-13T20:00:00Z")):
            with self.subTest(inp=inp):
                self.pending.clear()
                decisions = {"session:0": [released("tw-1")]}
                self.stopped_mid_send(inp, decisions)
                with self.assertRaises(ResolveRefused):
                    resolve(self.pending, "tw-1", "resend", "no trace in IBKR", today=date(2026, 10, 16))
                self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"}, "the mark is left as it was")

    def test_a_resend_of_an_order_a_report_released_is_dated_by_the_order_it_ends(self):
        # ADR 0026, amended 2026-12-05 (release-dating note of 2026-12-11): as on exchange,
        # the session is the ended order's, read from the engine's log
        # (--journal); without it the session is unknown and the resend refused.
        path = str(Path(self.dir.name) / "engine.jsonl")
        Path(path).write_text("".join([log_header()] + log_group(
            1, [("input", "market.session.closed", 1, {"session": "2026-10-15"}),
                ("decision", "risk.order.released", 1, {"client_order_id": "tw-0", "send": True})],
            at="2026-10-16T11:05:00Z")), encoding="utf-8")
        cancel = dict(envelope(0), type="execution.order.lifecycle", schema_version=2,
                      payload=lifecycle_payload("tw-0", "canceled"), event_time="2026-10-16T20:00:00Z",
                      recorded_at="2026-10-16T20:00:00Z")
        self.stopped_mid_send(cancel, {"session:0": [released("tw-1")]},
                              released_session=relay_module.ReleasedSessions(path))
        with self.assertRaises(ResolveRefused) as caught:
            resolve(self.pending, "tw-1", "resend", "no trace in IBKR", today=date(2026, 10, 16))
        self.assertIn("--journal", str(caught.exception))
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "resend", "no trace in IBKR", today=date(2026, 10, 17), engine_log_path=path)
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        self.assertEqual(main(["resolve", self.pending.path, "tw-1", "--resend", "--journal", path, "--reason",
                               "no trace in IBKR"], today=date(2026, 10, 16)), 0)
        self.assertEqual(self.pending.handovers(), {"tw-1": "resend:2026-10-16"})

    def test_a_resend_of_a_no_session_days_sells_buys_is_dated_by_the_session_it_works(self):
        # The sell was released on Saturday 2026-10-17 and works Monday
        # 10-19; buys its fill released that Monday may be resent that day.
        path = str(Path(self.dir.name) / "engine.jsonl")
        Path(path).write_text("".join([log_header()] + log_group(
            1, [("input", "market.session.closed", 1, {"session": "2026-10-16"}),
                ("decision", "risk.order.released", 1, {"client_order_id": "tw-0", "send": True})],
            at="2026-10-17T11:05:00Z")), encoding="utf-8")
        fill = dict(envelope(0), type="execution.fill", schema_version=5,
                    payload=dict(fill_payload("e.1.01"), client_order_id="tw-0", filled_at="2026-10-19T15:00:00Z"),
                    event_time="2026-10-19T15:00:00Z", recorded_at="2026-10-19T15:00:00Z")
        self.stopped_mid_send(fill, {"session:0": [released("tw-1")]},
                              released_session=relay_module.ReleasedSessions(path))
        resolve(self.pending, "tw-1", "resend", "no trace in IBKR", today=date(2026, 10, 19), engine_log_path=path)
        self.assertEqual(self.pending.handovers(), {"tw-1": "resend:2026-10-19"})

    def test_resolving_an_order_the_record_does_not_hold_is_refused(self):
        decisions = {"session:0": [released("tw-1")]}
        self.stopped_mid_send(envelope(0), decisions)
        for cid, decision, reason in (("tw-9", "sent", "typo"), ("tw-1", "maybe", "unsure"), ("tw-1", "sent", " ")):
            with self.assertRaises(ResolveRefused):
                resolve(self.pending, cid, decision, reason, today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        self.assertEqual(self.pending.decisions(), [])

    def test_an_order_the_sender_refuses_for_good_is_settled_never_sent_and_the_relay_goes_on(self):
        # A release the sender refuses every time it is asked (one for an
        # earlier session, or one it can never shape) leaves no mark, so the
        # owner settles it as never sent: a refusal with its reason, which
        # the relay skips, never a cancel of an order at IBKR.
        log = {}
        decisions = {"session:0": [released("tw-1")]}

        def refused(order, session):
            raise ValueError("order {} was released for an earlier session".format(order["client_order_id"]))

        stuck = self.relay(Restarts(log, decisions), mapper=refused)
        with self.assertRaises(ValueError):
            stuck.exchange(envelope(0))
        stuck.close()
        self.assertEqual(self.pending.handovers(), {})
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "never-sent", " ", today=date(2026, 10, 16))
        resolve(self.pending, "tw-1", "never-sent", "released 2026-10-15, refused as stale", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": "never-sent"})
        [recorded] = self.pending.decisions()
        recorded.pop("at")
        self.assertEqual(recorded, {"client_order_id": "tw-1", "decision": "never-sent", "session_date": "2026-10-16",
                                    "reason": "released 2026-10-15, refused as stale", "input_id": "session:0"})

        goes_on = self.relay(Restarts(log, decisions), mapper=refused)
        goes_on.exchange(envelope(1))
        self.assertEqual(self.sent, [], "an order settled as never sent is never handed over")
        self.assertIsNone(self.pending.load(), "the relay went on to the next input")

    def settled_never_sent(self, log, decisions):
        """The sender refuses tw-1 for good, and the owner settles it as never sent."""
        def refused(order, session):
            raise ValueError("order {} was released for an earlier session".format(order["client_order_id"]))

        stuck = self.relay(Restarts(log, decisions), mapper=refused)
        with self.assertRaises(ValueError):
            stuck.exchange(envelope(0))
        stuck.close()
        resolve(self.pending, "tw-1", "never-sent", "IBKR shows no order tagged tw-1", today=date(2026, 10, 16))
        return refused

    def test_a_never_sent_order_ibkr_shows_open_or_executed_stops_for_a_person(self):
        # A never-sent mark is the owner's judgement that the order never
        # left the process; IBKR showing its tag contradicts it, so the relay
        # stops rather than pass over an order the broker holds.
        for where in ("open_orders", "executions"):
            with self.subTest(where=where):
                self.pending = PendingInput(str(Path(self.dir.name) / where))
                log, decisions = {}, {"session:0": [released("tw-1")]}
                refused = self.settled_never_sent(log, decisions)
                broker = holding(**{where: ["tw-1"]})
                contradicted = self.relay(Restarts(log, decisions), broker=broker, mapper=refused)
                with self.assertRaises(HandoverUnconfirmed) as raised:
                    contradicted.exchange(envelope(1))
                contradicted.close()
                self.assertIn("never sent", str(raised.exception))
                self.assertEqual(self.sent, [])
                self.assertEqual(self.pending.load(), envelope(0), "the input still awaits its reply")
                # The broker's word is recorded before the stop, under the
                # lock the relay holds, so no later settlement reads the order
                # as never sent (fail closed, AGENTS.md).
                self.assertEqual(self.pending.handovers(), {"tw-1": "at-broker"})
                last = self.pending.decisions()[-1]
                self.assertEqual((last["client_order_id"], last["decision"], last["input_id"]),
                                 ("tw-1", "at-broker", "session:0"))
                self.assertNotIn("tw-1", self.pending.settled_orders().ended)
                # Started again, it stops again whatever IBKR shows now, until
                # the owner marks it sent.
                again = self.relay(Restarts(log, decisions), mapper=refused)
                with self.assertRaises(NeverSentAtBroker):
                    again.exchange(envelope(1))
                again.close()
                for decision in ("never-sent", "not-handed-over", "resend"):
                    with self.assertRaises(ResolveRefused):
                        resolve(self.pending, "tw-1", decision, "IBKR has it", today=date(2026, 10, 16))
                # The owner, having found it at IBKR, marks it sent; then the
                # relay goes on without sending it.
                with self.assertRaises(ResolveRefused):
                    resolve(self.pending, "tw-1", "resend", "IBKR has it", today=date(2026, 10, 16))
                resolve(self.pending, "tw-1", "sent", "IBKR shows it cancelled", today=date(2026, 10, 16))
                self.assertEqual(self.pending.handovers(), {"tw-1": "sent"})
                goes_on = self.relay(Restarts(log, decisions), broker=broker, mapper=refused)
                goes_on.exchange(envelope(1))
                goes_on.close()
                self.assertEqual(self.sent, [])

    def test_never_sent_is_refused_for_any_order_but_the_one_the_relay_is_refusing(self):
        log = {}
        decisions = {"session:0": [released("tw-1"), released("tw-2")]}

        def refused(order, session):
            if order["client_order_id"] == "tw-2":
                raise ValueError("no IBKR contract for {}".format(order["instrument_id"]))
            return to_request(order, session)

        stuck = self.relay(Restarts(log, decisions), mapper=refused)
        with self.assertRaises(ValueError):
            stuck.exchange(envelope(0))
        stuck.close()
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])
        # tw-1 went out and is marked; tw-3 is a typo the relay never refused.
        for cid, named in (("tw-1", "sent"), ("tw-3", "tw-2")):
            with self.subTest(cid=cid), self.assertRaises(ResolveRefused) as raised:
                resolve(self.pending, cid, "never-sent", "a typo", today=date(2026, 10, 16))
            self.assertIn(named, str(raised.exception))
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent"})
        self.assertEqual(self.pending.decisions(), [])
        resolve(self.pending, "tw-2", "never-sent", "no contract configured", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent", "tw-2": "never-sent"})

    def test_never_sent_is_refused_when_the_relay_recorded_no_refusal_for_the_waiting_input(self):
        # An input awaits its reply because the engine did not answer, not
        # because the sender refused an order: nothing is refused, so nothing
        # can be settled as never sent.
        log = {}
        decisions = {"session:0": [released("tw-1")]}
        down = self.relay(Restarts(log, decisions, crash_before_reply=["session:0"]), reconnects=0)
        with self.assertRaises(EngineUnavailable):
            down.exchange(envelope(0))
        down.close()
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "never-sent", "guessing", today=date(2026, 10, 16))
        # A refusal recorded for another input does not carry over.
        with open(self.pending.refused_path, "w", encoding="utf-8") as f:
            json.dump({"input_id": "session:9", "client_order_id": "tw-1", "reason": "stale"}, f)
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "never-sent", "guessing", today=date(2026, 10, 16))
        for bad in ("{not json", "[]", json.dumps({"input_id": "session:0", "client_order_id": "tw-1"})):
            with self.subTest(bad=bad):
                with open(self.pending.refused_path, "w", encoding="utf-8") as f:
                    f.write(bad)
                with self.assertRaises(HandoverRecordInvalid):
                    resolve(self.pending, "tw-1", "never-sent", "guessing", today=date(2026, 10, 16))
        self.assertEqual(self.pending.handovers(), {})

    def test_never_sent_is_refused_for_an_order_with_a_mark_or_with_no_input_awaiting_its_reply(self):
        today = date(2026, 10, 16)
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "never-sent", "nothing is pending", today=today)
        decisions = {"session:0": [released("tw-1")]}
        self.stopped_mid_send(envelope(0), decisions)
        # Marked about to be sent: it may have reached IBKR, so it is settled
        # only as sent or resent, after a check at IBKR.
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "never-sent", "IBKR shows nothing", today=today)
        resolve(self.pending, "tw-1", "sent", "IBKR shows it cancelled", today=today)
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "never-sent", "too late", today=today)
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent"})
        self.assertEqual([d["decision"] for d in self.pending.decisions()], ["sent"])

    def test_the_resolve_command_settles_a_never_sent_order(self):
        log = {}
        decisions = {"session:0": [released("tw-1")]}

        def refused(order, session):
            raise ValueError("no contract ID")

        stuck = self.relay(Restarts(log, decisions), mapper=refused)
        with self.assertRaises(ValueError):
            stuck.exchange(envelope(0))
        stuck.close()
        path = self.pending.path
        self.assertEqual(main(["resolve", path, "tw-1", "--never-sent", "--reason", "no IBKR contract for SPY"],
                              today=date(2026, 10, 16)), 0)
        self.assertEqual(self.pending.handovers(), {"tw-1": "never-sent"})

    def stopped_not_handed_over(self, log, decisions):
        """The sender's send says nothing reached the broker (IB Gateway's socket closed before placeOrder)."""
        def closed_before(request):
            raise NotHandedOver(request.client_order_id)

        stopped = self.relay(Restarts(log, decisions), send=closed_before)
        with self.assertRaises(HandoverUnconfirmed):
            stopped.exchange(envelope(0))
        stopped.close()

    def test_a_send_that_says_nothing_was_handed_over_is_recorded_beside_its_mark(self):
        log, decisions = {}, {"session:0": [released("tw-1")]}
        self.stopped_not_handed_over(log, decisions)
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        self.assertEqual(self.pending.not_handed_over(), {"client_order_id": "tw-1", "input_id": "session:0",
                                                          "reason": "socket closed before placeOrder: tw-1"})

    def test_a_send_that_cannot_say_whether_it_handed_over_records_nothing_and_clears_an_earlier_record(self):
        # An earlier attempt's "before" stays true only until the order is
        # handed over again: a later attempt that may have reached IBKR must
        # not leave it behind for resolve to read.
        log, decisions = {}, {"session:0": [released("tw-1")]}
        self.stopped_not_handed_over(log, decisions)
        self.pending.mark("tw-1", "resend:2026-10-16")

        def closed_during(request):
            raise HandoverUnconfirmed(request.client_order_id)

        during = self.relay(Restarts(log, decisions), send=closed_during)
        with self.assertRaises(HandoverUnconfirmed):
            during.exchange(envelope(0))
        during.close()
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        self.assertIsNone(self.pending.not_handed_over())
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "not-handed-over", "IBKR shows nothing", today=date(2026, 10, 17))

    def test_an_order_not_handed_over_is_settled_on_a_later_day_and_the_relay_goes_on(self):
        log, decisions = {}, {"session:0": [released("tw-1")]}
        self.stopped_not_handed_over(log, decisions)
        later = date(2026, 10, 17)
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "resend", "a day late", today=later)
        self.assertEqual(main(["resolve", self.pending.path, "tw-1", "--not-handed-over", "--reason",
                               "IBKR's order history shows no order tagged tw-1"], today=later), 0)
        self.assertEqual(self.pending.handovers(), {"tw-1": "never-sent"})
        [recorded] = self.pending.decisions()
        self.assertEqual((recorded["decision"], recorded["session_date"]), ("not-handed-over", "2026-10-17"))
        goes_on = self.relay(Restarts(log, decisions), today=later)
        goes_on.exchange(envelope(1))
        goes_on.close()
        self.assertEqual(self.sent, [], "an order never handed over is not sent")
        self.assertIsNone(self.pending.load())
        self.assertIsNone(self.pending.not_handed_over(), "the record goes with its input")

    def test_not_handed_over_is_refused_without_the_relays_record_for_that_order_and_input(self):
        today = date(2026, 10, 17)
        with self.assertRaises(ResolveRefused):
            resolve(self.pending, "tw-1", "not-handed-over", "nothing is pending", today=today)
        decisions = {"session:0": [released("tw-1")]}
        # Stopped mid-send: it may be at IBKR, and the relay recorded nothing.
        self.stopped_mid_send(envelope(0), decisions)
        with self.assertRaises(ResolveRefused) as raised:
            resolve(self.pending, "tw-1", "not-handed-over", "IBKR shows nothing", today=today)
        self.assertIn("--sent", str(raised.exception))
        # Only an order marked about to be sent can have been not handed over.
        with self.assertRaises(ResolveRefused) as raised:
            resolve(self.pending, "tw-9", "not-handed-over", "a typo", today=today)
        self.assertIn("'handing-over'", str(raised.exception))
        for entry in ({"input_id": "session:9", "client_order_id": "tw-1", "reason": "before"},
                      {"input_id": "session:0", "client_order_id": "tw-2", "reason": "before"}):
            with self.subTest(entry=entry):
                with open(self.pending.not_handed_over_path, "w", encoding="utf-8") as f:
                    json.dump(entry, f)
                with self.assertRaises(ResolveRefused):
                    resolve(self.pending, "tw-1", "not-handed-over", "IBKR shows nothing", today=today)
        for bad in ("{not json", "[]", json.dumps({"input_id": "session:0", "client_order_id": "tw-1"})):
            with self.subTest(bad=bad):
                with open(self.pending.not_handed_over_path, "w", encoding="utf-8") as f:
                    f.write(bad)
                with self.assertRaises(HandoverRecordInvalid):
                    resolve(self.pending, "tw-1", "not-handed-over", "IBKR shows nothing", today=today)
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        self.assertEqual(self.pending.decisions(), [])

    def test_a_sender_without_a_check_is_refused_before_anything_is_held(self):
        # The relay itself asks the sender's check before every mark, so a
        # sender that offers none is refused rather than trusted.
        class NoCheck:
            def send(self, request):
                raise AssertionError("never called")

        for sender in (self.sent.append, NoCheck()):
            with self.subTest(sender=sender), self.assertRaises(TypeError):
                Relay(connect=Restarts({}, {}), sender=sender, pending=self.pending, broker_orders=holding(),
                      to_request=to_request, limit_check=relay_module.UNCHECKED)
        # The pending file was never held, so a well-formed relay starts.
        self.relay(Restarts({}, {}))

    def test_a_release_with_no_recent_clock_check_is_held_unmarked_and_a_restart_does_not_send_it_unchecked(self):
        # ADR 0026, amended 2026-12-11: a send needs a recent passing clock
        # check; without one the input is held (a NotReconciled refusal the
        # loop asks for again), nothing is marked or sent, and a restart's
        # new link has no check of its own until IBKR answers on it.
        log, decisions, today = {}, {"session:0": [released("tw-1")]}, date(2026, 11, 23)
        close = dict(envelope(0), event_time="2026-11-20T21:00:00Z", recorded_at="2026-11-23T11:07:53Z")
        relay = self.recorded_session_relay(Restarts(log, decisions), today, checked=False)
        with self.assertRaises(ClockUnchecked):
            relay.exchange(close)
        self.assertEqual((self.pending.handovers(), self.sent), ({}, []))
        self.assertEqual(self.pending.refusal()["client_order_id"], "tw-1")
        relay.close()
        h = Harness(mode="paper", account_id="DU1234567")
        restarted = self.recorded_session_relay(Restarts(log, decisions), today, checked=False, harness=h)
        with self.assertRaises(ClockUnchecked):
            restarted.exchange(close)
        self.assertEqual((self.pending.handovers(), self.sent), ({}, []))
        clock_checked(h)
        restarted.exchange(close)
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"], "sent once, after a fresh check passed")

    def test_a_hand_over_stalled_past_its_clock_check_is_recorded_not_handed_over_by_the_real_send(self):
        # ADR 0026, amended 2026-12-11: PaperSender.send times the clock
        # check again after the relay's mark; stalled past the allowance it
        # raises HandoverStalled, nothing reaches IB Gateway, the mark stays
        # and the relay records the order as not handed over.
        from relay import HandoverStalled
        today = date(2026, 11, 23)
        h = Harness(mode="paper", account_id="DU1234567")
        h.fake.managed_accounts = ("DU1234567",)
        wall_clock_at(h, datetime.combine(today, datetime.min.time(), relay_module.SESSION_ZONE).replace(hour=10))
        h.conn.connect()
        h.conn.mark_reconciled()
        clock_checked(h)
        sender = PaperSender(h.conn, self.sent.append, today=lambda: today, reserve=unsaved)

        def stalled(request):
            # Past the check's limit plus the hand-over allowance (120 seconds).
            h.clock.now += 121
            return sender.send(request)
        relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}), today=today,
                           send=Sending(stalled, check=sender.check))
        close = dict(envelope(0), event_time="2026-11-20T21:00:00Z", recorded_at="2026-11-23T11:07:53Z")
        with self.assertRaises(HandoverStalled):
            relay.exchange(close)
        relay.close()
        self.assertEqual((h.fake.placed, self.sent), ([], []))
        self.assertEqual(self.pending.not_handed_over()["client_order_id"], "tw-1")
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})

    def test_the_relay_asks_the_senders_check_before_the_mark_whatever_the_mapper(self):
        log = {}
        decisions = {"session:0": [released("tw-1")]}

        def refuse(request):
            raise ValueError("the link is not reconciled")

        relay = self.relay(Restarts(log, decisions), send=Sending(self.sent.append, check=refuse))
        with self.assertRaises(ValueError):
            relay.exchange(envelope(0))
        self.assertEqual(self.pending.handovers(), {}, "a request the sender refuses is never marked")
        self.assertEqual(self.sent, [])

    def test_a_correction_of_an_execution_never_journalled_as_a_fill_is_not_acknowledged(self):
        # The engine keeps the original fill only if it was recorded; a
        # correction of one never recorded (its commission had not arrived)
        # leaves the shares in no fill, so it is reconciled by hand instead.
        with self.assertRaises(ResolveRefused) as raised:
            acknowledge_correction(self.pending, "e.1.02", "e.1.01", "IBKR corrected the price", fills={"e.2.01"})
        message = str(raised.exception)
        self.assertIn("e.1.01", message)
        self.assertIn("never recorded", message)
        self.assertIn("reconcil", message)
        self.assertEqual(self.pending.acknowledged_corrections(), {})

    def test_an_acknowledged_correction_is_kept_and_read_back_exactly(self):
        self.assertEqual(self.pending.acknowledged_corrections(), {})
        acknowledge_correction(self.pending, "e.1.02", "e.1.01", "IBKR corrected the price", fills=FILLS)
        acknowledge_correction(self.pending, "e.1.02", "e.1.01", "the same, again", fills=FILLS)
        self.assertEqual(self.pending.acknowledged_corrections(), {"e.1.02": "e.1.01"})
        for exec_id, corrects, reason in (("e.1.02", "e.1.01", " "), ("e.1.01", "e.1.01", "itself"),
                                          ("e.2.02", "e.1.01", "another base"), ("nodots", "e.1.01", "no base"),
                                          ("e.1.02", "e.1.00", "another original")):
            with self.subTest(exec_id=exec_id, corrects=corrects), self.assertRaises(ResolveRefused):
                acknowledge_correction(self.pending, exec_id, corrects, reason, fills=FILLS | {corrects})
        self.assertEqual(self.pending.acknowledged_corrections(), {"e.1.02": "e.1.01"})
        running = self.relay(Restarts({}, {}))
        with self.assertRaises(ResolveRefused):
            acknowledge_correction(self.pending, "e.1.03", "e.1.01", "while the adapter runs", fills=FILLS)
        running.close()

    def test_a_corrections_file_not_as_acknowledge_correction_writes_it_is_refused(self):
        good = {"exec_id": "e.1.02", "corrects": "e.1.01", "reason": "r", "at": "2026-10-17T14:00:00+00:00"}
        for lines in (["{not json"], ["[]"], [json.dumps(dict(good, extra="x"))], [json.dumps(dict(good, reason=""))],
                      [json.dumps(dict(good, corrects=7))],
                      [json.dumps(good), json.dumps(dict(good, corrects="e.1.00"))]):
            with self.subTest(lines=lines):
                with open(self.pending.corrections_path, "w", encoding="utf-8") as f:
                    f.write("\n".join(lines) + "\n")
                with self.assertRaises(HandoverRecordInvalid):
                    self.pending.acknowledged_corrections()

    def test_the_acknowledge_correction_command_refuses_with_a_nonzero_exit(self):
        path = self.pending.path
        journal = write_engine_journal(Path(self.dir.name) / "journal.jsonl", ["e.1.01"])
        ack = ["acknowledge-correction", path, "--journal", journal]
        self.assertEqual(main(ack + ["e.2.02", "--corrects", "e.1.01", "--reason", "x"]), 1)
        self.assertEqual(main(ack + ["e.3.02", "--corrects", "e.3.01", "--reason", "never journalled"]), 1)
        self.assertEqual(main(["acknowledge-correction", path, "--journal", str(Path(self.dir.name) / "missing.jsonl"),
                               "e.1.02", "--corrects", "e.1.01", "--reason", "x"]), 1)
        self.assertEqual(self.pending.acknowledged_corrections(), {})
        self.assertEqual(main(ack + ["e.1.02", "--corrects", "e.1.01", "--reason", "x"]), 0)
        self.assertEqual(self.pending.acknowledged_corrections(), {"e.1.02": "e.1.01"})
        with open(self.pending.corrections_path, "w", encoding="utf-8") as f:
            f.write("[]\n")
        self.assertEqual(main(ack + ["e.1.03", "--corrects", "e.1.01", "--reason", "x"]), 1)

    def test_the_engines_log_names_each_order_it_recorded_ended(self):
        journal = Path(self.dir.name) / "log.jsonl"
        write_ended_journal(journal, ["e.1.01"], [("tw-1", "submitted"), ("tw-1", "canceled"), ("tw-2", "invalid"),
                                                  ("tw-3", "submitted")])
        reports = journalled_reports(str(journal))
        self.assertEqual((reports.fills, reports.ended), ({"e.1.01"}, {"tw-1", "tw-2"}))
        good = journal.read_text(encoding="utf-8")
        uncommitted = "".join(log_group(8, [("input", "execution.order.lifecycle", 2,
                                             lifecycle_payload("tw-3", "canceled"))], committed=False))
        journal.write_text(good + uncommitted, encoding="utf-8")
        self.assertEqual(journalled_reports(str(journal)).ended, {"tw-1", "tw-2"}, "a group without its commit")
        for name, payload, version in (("no client order ID", dict(lifecycle_payload("tw-3", "canceled"),
                                                                   client_order_id=""), 2),
                                       ("no status", {k: v for k, v in lifecycle_payload("tw-3", "canceled").items()
                                                      if k != "status"}, 2),
                                       ("another schema", lifecycle_payload("tw-3", "canceled"), 1)):
            with self.subTest(name):
                journal.write_text(good + "".join(log_group(8, [("input", "execution.order.lifecycle", version,
                                                                 payload)])), encoding="utf-8")
                with self.assertRaises(ResolveRefused):
                    journalled_reports(str(journal))

    def test_the_acknowledge_commands_work_on_a_log_holding_a_dry_run_engines_synthetic_reports(self):
        # A dry-run engine records a synthetic terminal report (version 3,
        # or 5 for fractional shares) for each order it releases and never
        # sends, as its own decision (CONTEXT.md, "Order lifecycle report"):
        # never IBKR's, so it ends no order, and it hides no report that is.
        journal = Path(self.dir.name) / "log.jsonl"
        write_ended_journal(journal, ["e.1.01"], [("tw-1", "canceled")])
        with open(journal, "a", encoding="utf-8") as f:
            f.write("".join(log_group(5, [
                ("input", "market.session.closed", 1, {}),
                ("decision", "execution.order.lifecycle", 3,
                 dict(lifecycle_payload("tw-dry-1", "canceled"), order_id="", synthetic=True)),
                ("decision", "execution.order.lifecycle", 5,
                 dict(lifecycle_payload("tw-dry-2", "canceled"), order_id="", synthetic=True,
                      quantity_scale=10000))])))
            f.write("".join(log_group(8, [("input", "execution.fill", 5, fill_payload("e.2.01"))])))
            f.write("".join(log_group(9, [("input", "execution.order.lifecycle", 2,
                                           lifecycle_payload("tw-2", "canceled"))])))
        reports = journalled_reports(str(journal))
        self.assertEqual((reports.fills, reports.ended), ({"e.1.01", "e.2.01"}, {"tw-1", "tw-2"}))
        path, log = self.pending.path, ["--journal", str(journal)]
        correct = ["acknowledge-correction", path] + log
        late = ["acknowledge-late-fill", path] + log
        self.assertEqual(main(correct + ["e.8.02", "--corrects", "e.8.01", "--reason", "x"]), 1, "never a fill")
        self.assertEqual(main(late + ["e.5.01", "--after", "tw-dry-1", "--reason", "x"]), 1, "IBKR ended no such order")
        self.assertEqual(main(correct + ["e.2.02", "--corrects", "e.2.01", "--reason", "x"]), 0)
        self.assertEqual(main(late + ["e.5.01", "--after", "tw-2", "--reason", "x"]), 0)
        self.assertEqual(self.pending.acknowledged_corrections(), {"e.2.02": "e.2.01"})
        self.assertEqual(self.pending.acknowledged_late_fills(), {"e.5.01": "tw-2"})

    def test_a_report_decided_but_not_marked_synthetic_is_refused_never_skipped(self):
        # The engine writes no such record, so what it reports is not known
        # (fail closed, AGENTS.md).
        journal = Path(self.dir.name) / "log.jsonl"
        for event_type, version, payload in (
                ("execution.order.lifecycle", 2, lifecycle_payload("tw-3", "canceled")),
                ("execution.fill", 5, fill_payload("e.3.01"))):
            for mark in ({}, {"synthetic": False}, {"synthetic": 1}, {"synthetic": "true"}):
                with self.subTest(event_type=event_type, mark=mark):
                    write_engine_journal(journal, ["e.1.01"])
                    with open(journal, "a", encoding="utf-8") as f:
                        f.write("".join(log_group(4, [("input", "market.session.closed", 1, {}),
                                                      ("decision", event_type, version, dict(payload, **mark))])))
                    with self.assertRaises(ResolveRefused):
                        journalled_reports(str(journal))

    def test_a_decision_marked_synthetic_but_not_as_the_engine_records_one_is_refused(self):
        # The engine records only a lifecycle report so (version 3, or 5 for
        # fractional shares), canceled and naming no venue order
        # (internal/event LimitOrderLifecyclePayload.ValidateSchema): it
        # never records a synthetic fill, so any other is not its writing
        # (fail closed, AGENTS.md).
        report = dict(lifecycle_payload("tw-3", "canceled"), order_id="", synthetic=True)
        fractional = dict(report, quantity_scale=10000)
        lifecycle = "execution.order.lifecycle"
        cases = {
            "a fill": ("execution.fill", 5, dict(fill_payload("e.3.01"), synthetic=True)),
            "a fill at version 3": ("execution.fill", 3, dict(fill_payload("e.3.01"), synthetic=True)),
            "a venue's version": (lifecycle, 2, report),
            "a venue's fractional version": (lifecycle, 4, fractional),
            "version 3 with a quantity scale": (lifecycle, 3, fractional),
            "version 5 without one": (lifecycle, 5, report),
            "another status": (lifecycle, 3, dict(report, status="invalid")),
            "a venue order ID": (lifecycle, 3, dict(report, order_id="order:11:7")),
            "no order_id field": (lifecycle, 3, {k: v for k, v in report.items() if k != "order_id"}),
        }
        journal = Path(self.dir.name) / "log.jsonl"
        for name, (event_type, version, payload) in cases.items():
            with self.subTest(name):
                write_engine_journal(journal, ["e.1.01"])
                with open(journal, "a", encoding="utf-8") as f:
                    f.write("".join(log_group(4, [("input", "market.session.closed", 1, {}),
                                                  ("decision", event_type, version, payload)])))
                with self.assertRaises(ResolveRefused):
                    journalled_reports(str(journal))

    def test_a_report_input_marked_synthetic_is_never_skipped(self):
        # Only the engine's own decision is skipped: an input is a report
        # the adapter journalled, whatever else it carries.
        journal = Path(self.dir.name) / "log.jsonl"
        write_engine_journal(journal, ["e.1.01"])
        with open(journal, "a", encoding="utf-8") as f:
            f.write("".join(log_group(4, [("input", "execution.order.lifecycle", 2,
                                           dict(lifecycle_payload("tw-3", "canceled"), synthetic=True))])))
        self.assertEqual(journalled_reports(str(journal)).ended, {"tw-3"})

    def test_a_stop_on_an_acknowledgement_line_names_the_files_own_line_number(self):
        # Blank lines count, so the number is the line the owner finds in an
        # editor.
        correction = {"exec_id": "e.1.02", "corrects": "e.1.01", "reason": "r", "at": "2026-10-17T14:00:00+00:00"}
        late = {"exec_id": "e.5.01", "after": "tw-1", "reason": "r", "at": "2026-10-17T14:00:00+00:00"}
        for path, read, good in (
                (self.pending.corrections_path, self.pending.acknowledged_corrections, correction),
                (self.pending.late_fills_path, self.pending.acknowledged_late_fills, late)):
            for bad in ("{not json", "[]"):
                with self.subTest(path=path, bad=bad):
                    Path(path).write_text("\n" + json.dumps(good) + "\n  \n" + bad + "\n", encoding="utf-8")
                    with self.assertRaises(HandoverRecordInvalid) as raised:
                        read()
                    self.assertIn("{} line 4 is not ".format(path), str(raised.exception))
            Path(path).write_text("\n" + json.dumps(good) + "\n\n", encoding="utf-8")
            self.assertEqual(len(read()), 1, "blank lines are still passed over")

    def test_a_trade_after_an_order_ended_is_acknowledged_only_as_the_engines_log_records_it(self):
        ended, fills = frozenset({"tw-1"}), frozenset({"e.1.01"})
        refusals = (("e.5.01", "tw-2", "an order the engine never recorded ended", "neither in the engine"),
                    ("e.1.01", "tw-1", "a trade the engine holds as a fill", "is recorded as a fill"),
                    ("e.5.01", "tw-1", " ", "reason"),
                    ("nodots", "tw-1", "no base", "base"),
                    ("e.5.01", "", "no order", "order"))
        for exec_id, after, reason, why in refusals:
            with self.subTest(why), self.assertRaises(ResolveRefused) as raised:
                acknowledge_late_fill(self.pending, exec_id, after, reason, fills=fills, ended=ended)
            self.assertIn(why, str(raised.exception))
        self.assertEqual(self.pending.acknowledged_late_fills(), {})
        acknowledge_late_fill(self.pending, "e.5.01", "tw-1", "IBKR shows 4 SPY bought after the cancel",
                              fills=fills, ended=ended)
        acknowledge_late_fill(self.pending, "e.5.01", "tw-1", "the same, again", fills=fills, ended=ended)
        self.assertEqual(self.pending.acknowledged_late_fills(), {"e.5.01": "tw-1"})
        with self.assertRaises(ResolveRefused):
            acknowledge_late_fill(self.pending, "e.5.01", "tw-9", "another order", fills=fills, ended=ended | {"tw-9"})
        running = self.relay(Restarts({}, {}))
        with self.assertRaises(ResolveRefused):
            acknowledge_late_fill(self.pending, "e.6.01", "tw-1", "while the adapter runs", fills=fills, ended=ended)
        running.close()
        self.assertEqual(self.pending.acknowledged_late_fills(), {"e.5.01": "tw-1"})

    def test_a_trade_after_the_cancellation_awaiting_its_reply_is_acknowledged(self):
        # The adapter journalled order tw-2's cancellation and stopped before
        # the engine committed it, so it is the input awaiting its reply and
        # not yet in the engine's log; the adapter's journal holds the order
        # ended, so a late trade on it stops every start, and the command
        # must clear that stop rather than refuse it.
        ended, fills = frozenset({"tw-1"}), frozenset()

        def waiting(client_order_id, status, event_type="execution.order.lifecycle", schema_version=2):
            self.pending.save({"id": "lifecycle:{}".format(client_order_id), "type": event_type,
                               "schema_version": schema_version,
                               "payload": lifecycle_payload(client_order_id, status)})

        for name, args in (("a working order's status", ("tw-3", "submitted")),
                           ("another type", ("tw-3", "canceled", "market.session.closed")),
                           ("another schema", ("tw-3", "canceled", "execution.order.lifecycle", 1))):
            with self.subTest(name), self.assertRaises(ResolveRefused) as raised:
                waiting(*args)
                acknowledge_late_fill(self.pending, "e.7.01", "tw-3", "IBKR shows a trade", fills=fills, ended=ended)
            self.assertIn("awaiting its reply", str(raised.exception))
            self.assertIn("docs/runbooks/reconciliation.md", str(raised.exception))
        waiting("tw-2", "canceled")
        acknowledge_late_fill(self.pending, "e.5.01", "tw-2", "IBKR shows 4 SPY bought after the cancel",
                              fills=fills, ended=ended)
        self.assertEqual(self.pending.acknowledged_late_fills(), {"e.5.01": "tw-2"})
        journal = write_ended_journal(Path(self.dir.name) / "journal.jsonl", [], [("tw-1", "canceled")])
        self.assertEqual(main(["acknowledge-late-fill", self.pending.path, "--journal", journal, "e.6.01",
                               "--after", "tw-2", "--reason", "x"]), 0)
        self.assertEqual(self.pending.acknowledged_late_fills(), {"e.5.01": "tw-2", "e.6.01": "tw-2"})

    def test_a_late_fills_file_not_as_acknowledge_late_fill_writes_it_is_refused(self):
        good = {"exec_id": "e.5.01", "after": "tw-1", "reason": "r", "at": "2026-10-17T14:00:00+00:00"}
        for lines in (["{not json"], ["[]"], [json.dumps(dict(good, extra="x"))], [json.dumps(dict(good, reason=""))],
                      [json.dumps(dict(good, after=7))], [json.dumps(dict(good, exec_id="nodots"))],
                      [json.dumps(good), json.dumps(dict(good, after="tw-2"))]):
            with self.subTest(lines=lines):
                with open(self.pending.late_fills_path, "w", encoding="utf-8") as f:
                    f.write("\n".join(lines) + "\n")
                with self.assertRaises(HandoverRecordInvalid):
                    self.pending.acknowledged_late_fills()

    def test_the_acknowledge_late_fill_command_refuses_with_a_nonzero_exit(self):
        path = self.pending.path
        journal = write_ended_journal(Path(self.dir.name) / "journal.jsonl", ["e.1.01"], [("tw-1", "canceled")])
        ack = ["acknowledge-late-fill", path, "--journal", journal]
        self.assertEqual(main(ack + ["e.5.01", "--after", "tw-2", "--reason", "x"]), 1)
        self.assertEqual(main(ack + ["e.1.01", "--after", "tw-1", "--reason", "x"]), 1)
        self.assertEqual(main(["acknowledge-late-fill", path, "--journal", str(Path(self.dir.name) / "missing.jsonl"),
                               "e.5.01", "--after", "tw-1", "--reason", "x"]), 1)
        self.assertEqual(self.pending.acknowledged_late_fills(), {})
        self.assertEqual(main(ack + ["e.5.01", "--after", "tw-1", "--reason", "x"]), 0)
        self.assertEqual(self.pending.acknowledged_late_fills(), {"e.5.01": "tw-1"})

    def test_a_fill_the_engine_refused_is_read_apart_from_those_it_counted(self):
        path = Path(self.dir.name) / "journal.jsonl"
        reports = journalled_reports(write_refused_journal(path, "momentum/1.43.0+test"))
        self.assertEqual((reports.fills, reports.refused, reports.ended, reports.records_refusals),
                         ({"e.1.01"}, {"e.5.01": "names an order never released"}, {"tw-1"}, True))
        # IBKR still reported it: what asks for every fill it made keeps it.
        self.assertEqual(journalled_fills(str(path)), {"e.1.01", "e.5.01"})
        # The same execution counted in one group and refused in another was counted.
        with open(path, "a", encoding="utf-8") as f:
            f.write("".join(log_group(7, [("input", "execution.fill", 5, fill_payload("e.1.01")), refusal("e:7")])))
        reports = journalled_reports(str(path))
        self.assertEqual((reports.fills, set(reports.refused)), ({"e.1.01"}, {"e.5.01"}))

    def test_a_refused_fill_at_a_version_never_written_still_stops_the_reading(self):
        # The engine's word that it refused the report never excuses a report
        # this build cannot read (fail closed, AGENTS.md).
        path = Path(self.dir.name) / "journal.jsonl"
        path.write_text(log_header() + "".join(log_group(1, [
            ("input", "execution.fill", 99, fill_payload("e.1.01")), refusal("e:1")])), encoding="utf-8")
        with self.assertRaises(ResolveRefused) as raised:
            journalled_reports(str(path))
        self.assertIn("execution.fill version 99", str(raised.exception))
        self.assertIn("Treat the order as sent", str(raised.exception))

    def test_only_a_log_of_rules_1_43_0_or_later_records_its_refusals(self):
        path = Path(self.dir.name) / "journal.jsonl"
        for version, records in (("boost/1.43.0+x", True), ("momentum/1.43.0+x", True), ("boost/1.100.0+x", True),
                                 ("boost/2.0.0+x", True), ("boost/1.42.0+x", False),
                                 ("momentum/1.42.0+x", False), ("boost/1.41.0+x", False), ("momentum/1.9.9+x", False),
                                 ("boost/1.43+x", False), ("boost/1.43.0", False), ("boost", False),
                                 ("momentum", False), ("turtle/1.43.0+x", False), ("target-weight-ira/1.43.0+x", False),
                                 ("Boost/1.43.0+x", False), ("/1.43.0+x", False), ("1.43.0+x", False)):
            with self.subTest(version):
                reports = journalled_reports(write_refused_journal(path, version, marked=False))
                self.assertEqual((reports.fills, reports.refused, reports.records_refusals),
                                 ({"e.1.01", "e.5.01"}, {}, records))

    def test_a_refusal_not_as_the_engine_records_one_is_never_skipped(self):
        path = Path(self.dir.name) / "journal.jsonl"
        fill = ("input", "execution.fill", 5, fill_payload("e.1.01"))
        kind, event_type, version, good = refusal("e:1")
        for name, entry in (("another input", refusal("e:9")), ("another type", refusal("e:1", "execution.order.lifecycle")),
                            ("another version", (kind, event_type, 2, good)),
                            ("no reason", refusal("e:1", reason=" ")), ("a reason not text", refusal("e:1", reason=7)),
                            ("an extra field", (kind, event_type, version, dict(good, extra=1))),
                            ("not an object", (kind, event_type, version, ["e:1"]))):
            with self.subTest(name):
                path.write_text(log_header() + "".join(log_group(1, [fill, entry])), encoding="utf-8")
                with self.assertRaises(ResolveRefused) as raised:
                    journalled_reports(str(path))
                self.assertIn("strategy.input.refused", str(raised.exception))

    def acknowledge(self, journal, exec_id):
        """The acknowledge-late-fill command's exit code and what it told the person."""
        with mock.patch("sys.stderr", new_callable=io.StringIO) as err:
            code = main(["acknowledge-late-fill", self.pending.path, "--journal", journal, exec_id,
                         "--after", "tw-1", "--reason", "x"])
        return code, err.getvalue()

    def test_a_trade_the_engine_refused_is_said_to_be_in_no_book_and_is_never_acknowledged(self):
        journal = write_refused_journal(Path(self.dir.name) / "journal.jsonl", "momentum/1.43.0+test")
        code, said = self.acknowledge(journal, "e.5.01")
        self.assertEqual(code, 1)
        for words in ("the engine refused execution e.5.01", "names an order never released", "in no book",
                      "settle-ended-run", "approved fresh run"):
            self.assertIn(words, said)
        self.assertNotIn("nothing to acknowledge", said)
        self.assertEqual(self.pending.acknowledged_late_fills(), {})
        # One it counted is still only that.
        code, said = self.acknowledge(journal, "e.1.01")
        self.assertEqual(code, 1)
        self.assertIn("nothing to acknowledge", said)
        self.assertNotIn("does not record refusals", said)

    def test_a_refusal_is_told_with_its_account_numbers_masked(self):
        # A refusal for another account names both (ADR 0028: account numbers are secrets).
        journal = Path(self.dir.name) / "journal.jsonl"
        write_refused_journal(journal, "momentum/1.43.0+test", marked=False)
        reason = 'is for account "DU0000001"; this run decides "DU0000002"'
        with open(journal, "a", encoding="utf-8") as f:
            f.write("".join(log_group(6, [("input", "execution.fill", 5, fill_payload("e.6.01")),
                                          refusal("e:6", reason=reason)])))
        code, said = self.acknowledge(str(journal), "e.6.01")
        self.assertEqual(code, 1)
        self.assertIn('is for account "<account>"; this run decides "<account>"', said)
        self.assertNotIn("DU000000", said)
        # What the log holds is read as it is.
        self.assertEqual(journalled_reports(str(journal)).refused, {"e.6.01": reason})

    def test_a_log_of_older_rules_is_said_not_to_record_refusals(self):
        # It holds the refused fill as it holds a counted one, so which it
        # was is never guessed (fail closed, AGENTS.md).
        journal = write_refused_journal(Path(self.dir.name) / "journal.jsonl", "momentum/1.42.0+test", marked=False)
        for exec_id in ("e.1.01", "e.5.01"):
            with self.subTest(exec_id):
                code, said = self.acknowledge(journal, exec_id)
                self.assertEqual(code, 1)
                self.assertIn("this log does not record refusals", said)
                self.assertIn("check whether the adapter stopped on this input", said)
                self.assertNotIn("nothing to acknowledge", said)
        self.assertEqual(self.pending.acknowledged_late_fills(), {})

    def test_a_refused_fill_still_ends_its_order_for_the_walk_of_earlier_runs(self):
        # The walk asks what IBKR reported, not what the engine counted.
        _, groups = relay_module._committed_groups(
            write_refused_journal(Path(self.dir.name) / "journal.jsonl", "momentum/1.43.0+test"))[:2]
        ended, fills = relay_module._order_ends("journal", groups, set(), {})
        self.assertEqual((ended, set(fills)), ({"tw-1"}, {"e.1.01", "e.5.01"}))

    def test_the_never_sent_at_broker_stop_names_a_resolve_command_that_runs(self):
        message = str(NeverSentAtBroker("tw-1"))
        self.assertIn("relay.py resolve PENDING_FILE tw-1 --sent --reason", message)

    def test_the_fills_are_read_from_the_engines_durable_log_as_its_own_writer_makes_it(self):
        # testdata/engine_log.jsonl was written by internal/journal's
        # LogWriter (internal/journal pins it with RecoverLog): one committed
        # fill, and a torn tail holding a fill record not yet committed,
        # which is no proof the engine recorded that fill.
        self.assertEqual(journalled_fills(str(TESTDATA / "engine_log.jsonl")), {"0001f4e8.paper.01.01"})

    def test_only_committed_fills_count_and_a_line_still_being_written_is_not_read(self):
        journal = Path(write_engine_journal(Path(self.dir.name) / "log.jsonl", ["e.1.01", "e.2.01"]))
        self.assertEqual(journalled_fills(str(journal)), {"e.1.01", "e.2.01"})
        good = journal.read_text(encoding="utf-8")
        uncommitted = "".join(log_group(5, [("input", "execution.fill", 5, fill_payload("e.3.01"))], committed=False))
        journal.write_text(good + uncommitted, encoding="utf-8")
        self.assertEqual(journalled_fills(str(journal)), {"e.1.01", "e.2.01"}, "a group without its commit")
        journal.write_text(good + uncommitted[:40], encoding="utf-8")
        self.assertEqual(journalled_fills(str(journal)), {"e.1.01", "e.2.01"}, "a line the engine is writing")

    def test_a_durable_log_not_as_the_engine_writes_it_is_reported_unreadable_never_as_no_fills(self):
        journal = Path(self.dir.name) / "log.jsonl"
        write_engine_journal(journal, ["e.1.01"])
        good = journal.read_text(encoding="utf-8").splitlines(keepends=True)
        header, groups = good[0], good[1:]

        def fill(payload, version=5, kind="input", sequence=5, committed=True):
            return "".join(log_group(sequence, [(kind, "execution.fill", version, payload)], committed=committed))

        partial = {"fill_id": "e.1.01"}
        record = json.loads(groups[-2])
        bad_hash = json.dumps(dict(record, record=dict(record["record"], envelope=dict(
            record["record"]["envelope"], payload_hash="0" * 64))), separators=(",", ":")) + "\n"
        cases = {
            "empty": "",
            "a header only being written": header[:-1],
            "an end-of-run journal": json.dumps({"journal_version": 1, "chain_algorithm": LOG_CHAIN}) + "\n",
            "another log version": header.replace('"log_version":1', '"log_version":2'),
            "a header field missing": header.replace('"strategy_version"', '"strategy"'),
            "not JSON": header + "{not json\n",
            "a bare object": header + "{}\n",
            "a record and a commit": header + json.dumps({"record": {}, "commit": {}}) + "\n",
            "a sequence gap": header + "".join(groups) + fill(fill_payload("e.2.01"), sequence=6),
            "a decision first": header + fill(fill_payload("e.2.01"), kind="decision", sequence=1),
            "a commit naming another record": header + "".join(groups[:-1]) + json.dumps(
                {"commit": {"sequence": 3, "record_hash": "sha256:" + "f" * 64}}) + "\n",
            "a commit with nothing to commit": header + "".join(groups) + groups[-1],
            "a fill with only a fill ID": header + "".join(groups) + fill(partial),
            "a fill of another schema": header + "".join(groups) + fill(fill_payload("e.2.01"), version=4),
            "a fill of no shares": header + "".join(groups) + fill(dict(fill_payload("e.2.01"), quantity=0)),
            "a fill at no price": header + "".join(groups) + fill(dict(fill_payload("e.2.01"), price=0)),
            "a fill with a negative commission": header + "".join(groups) + fill(
                dict(fill_payload("e.2.01"), commission=-1)),
            "a fill of no side": header + "".join(groups) + fill(dict(fill_payload("e.2.01"), side="short")),
            "a fill with an extra field": header + "".join(groups) + fill(dict(fill_payload("e.2.01"), extra=1)),
            "a fill time with no zone": header + "".join(groups) + fill(
                dict(fill_payload("e.2.01"), filled_at="2026-10-17T13:30:01")),
            "a fill decided, not input": header + groups[0][:0] + "".join(log_group(1, [
                ("input", "market.session.closed", 1, {}), ("decision", "execution.fill", 5,
                                                            fill_payload("e.2.01"))])),
            "a payload that does not match its hash": header + "".join(groups[:-2]) + bad_hash + groups[-1],
        }
        for name, text in cases.items():
            with self.subTest(name):
                journal.write_text(text, encoding="utf-8")
                with self.assertRaises(ResolveRefused) as raised:
                    journalled_fills(str(journal))
                self.assertIn("durable log", str(raised.exception))
        with self.assertRaises(ResolveRefused):
            journalled_fills(str(journal) + ".missing")

    def test_the_resolve_command_writes_the_decision_and_refuses_with_a_nonzero_exit(self):
        decisions = {"session:0": [released("tw-1")]}
        self.stopped_mid_send(envelope(0), decisions)
        path = self.pending.path
        self.assertEqual(main(["resolve", path, "tw-9", "--sent", "--reason", "typo"], today=date(2026, 10, 16)), 1)
        self.assertEqual(main(["resolve", path, "tw-1", "--sent", "--reason", "IBKR shows it filled"],
                              today=date(2026, 10, 16)), 0)
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent"})


# When the relay retires an order itself, and when the owner does.
RETIRED_AT = datetime(2026, 10, 17, 13, 30, 0, tzinfo=timezone.utc)


def session_over(request):
    raise SessionOver("order {} was released for the session of 2026-10-16, not today's (2026-10-17); its "
                      "session is over, so it is never sent".format(request.client_order_id))


def no_contract(order, session):
    raise UnsendableOrder("no IBKR contract ID is configured for {!r}".format(order["instrument_id"]))


class RetireTests(unittest.TestCase):
    """The owner's decision of 2026-10-22: an order IBKR can never accept is retired, never left to wedge the run."""

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.pending = PendingInput(str(Path(self.dir.name) / "pending.json"))
        self.outbox = Outbox(self.pending.path + OUTBOX_SUFFIX)
        self.sent = []

    def relay(self, connect, broker=holding(), check=None, mapper=to_request, **options):
        options.setdefault("limit_check", relay_module.UNCHECKED)
        relay = Relay(connect=connect, sender=Sending(self.sent.append, check=check), pending=self.pending,
                      broker_orders=broker, to_request=mapper, today=lambda: date(2026, 10, 17),
                      now=lambda: RETIRED_AT, **options)
        self.addCleanup(relay.close)
        return relay

    def retired_entries(self):
        return [e for e in self.outbox.load() if e["event_type"] == "execution.order.retired"]

    def test_an_order_whose_session_is_over_is_retired_by_the_relay_which_goes_on(self):
        # Refused before any mark for its session being over, the order is
        # retired without the owner: journalled for the engine as a refusal
        # for "session over" by the adapter, never a cancel of an order at
        # IBKR, settled as never sent, and the relay goes on to its next
        # order and its next input.
        log = {}
        decisions = {"session:0": [released("tw-1"), released("tw-2")]}

        def tw1_over(request):
            if request.client_order_id == "tw-1":
                session_over(request)

        relay = self.relay(Restarts(log, decisions), check=tw1_over)
        relay.exchange(envelope(0))
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-2"], "the next order still goes out")
        self.assertIsNone(self.pending.load(), "the relay went on past the input")
        [entry] = self.retired_entries()
        self.assertEqual(entry, {
            "id": "order-retired:tw-1", "event_type": "execution.order.retired", "schema_version": 1,
            "event_time": "2026-10-17T13:30:00Z",
            "payload": {"account_id": "DU1234567", "client_order_id": "tw-1", "instrument_id": "SPY", "side": "buy",
                        "quantity": 9, "limit_price": 401.5, "reason": "session over",
                        "detail": "order tw-1 was released for the session of 2026-10-16, not today's (2026-10-17); "
                                  "its session is over, so it is never sent",
                        "retired_by": "adapter", "retired_at": "2026-10-17T13:30:00Z"}})
        [decision] = self.pending.decisions()
        self.assertEqual((decision["client_order_id"], decision["decision"], decision["retired_by"]),
                         ("tw-1", "retired", "adapter"))
        self.assertIn("tw-1", self.pending.settled_orders().ended)

    def test_a_retired_order_is_never_sent_when_its_input_is_asked_for_again(self):
        # The retirement is recorded for the engine first and the order
        # marked never sent last. A stop before the mark retires it again on
        # restart without a second record; a stop after it, before the input
        # is cleared, asks for the input's reply again and passes over the
        # order marked never sent. Either way it is never sent.
        for stop in ("mark", "clear"):
            with self.subTest(stop=stop):
                self.pending.clear()
                Path(self.outbox.path).unlink(missing_ok=True)
                Path(self.pending.decisions_path).unlink(missing_ok=True)
                log = {}
                decisions = {"session:0": [released("tw-1")]}
                first = self.relay(Restarts(log, decisions), check=session_over)
                real = getattr(self.pending, stop)

                def die(*args, real=real, stop=stop):
                    if stop == "clear" or args[1:] == ("never-sent",):
                        raise OSError("stopped at the " + stop)
                    return real(*args)

                setattr(self.pending, stop, die)
                with self.assertRaises(OSError):
                    first.exchange(envelope(0))
                first.close()
                setattr(self.pending, stop, real)
                self.assertEqual(self.pending.handovers(), {} if stop == "mark" else {"tw-1": "never-sent"})
                again = self.relay(Restarts(log, decisions), check=session_over)
                again.exchange(envelope(1))
                again.close()
                self.assertEqual(len(self.retired_entries()), 1, "the retirement is journalled once")
                self.assertIsNone(self.pending.load())
                self.assertEqual(self.sent, [])

    def test_an_earlier_inputs_retirement_never_stops_a_later_order_under_the_same_id(self):
        # A retirement recorded among the decisions for another input, an
        # earlier run's under a reused client order ID, is not this input's:
        # the order released now is judged and sent as any other, never
        # marked never sent with nothing told to the engine (fail closed,
        # AGENTS.md). So too when an unmarked retirement is followed by one
        # recorded for another input, which released the order again later.
        legacy = {"client_order_id": "tw-1", "decision": "retired", "reason": "session over", "retired": "session over",
                  "retired_by": "adapter", "at": "2026-10-16T13:30:00Z", "session_date": "2026-10-16"}
        for earlier in ([dict(legacy, input_id="session:old")], [legacy, dict(legacy, input_id="session:old")]):
            with self.subTest(earlier=earlier):
                self.pending.clear()
                Path(self.pending.decisions_path).unlink(missing_ok=True)
                del self.sent[:]
                for d in earlier:
                    self.pending.record_decision(d)
                relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}))
                relay.exchange(envelope(0))
                relay.close()
                self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"])
                self.assertEqual(self.retired_entries(), [])

    def test_a_retirement_recorded_with_no_input_is_this_orders(self):
        # A retirement recorded with no input_id (by a relay before the field,
        # or edited by hand) that no later input's record follows is unknown,
        # not another input's: it is read as this order's, so the order is
        # never sent (fail closed on missing, AGENTS.md). Its outbox entry
        # has already reached the engine, so the engine is told again, of
        # this input's release, under an ID naming the input, and the
        # retirement is recorded for this input: the engine ends the order
        # and the record says whose it was (ADR 0026, amended 2026-10-22,
        # "The adapter").
        for missing in ({}, {"input_id": None}, {"input_id": ""}):
            with self.subTest(missing=missing):
                self.pending.clear()
                Path(self.pending.decisions_path).unlink(missing_ok=True)
                Path(self.outbox.path).unlink(missing_ok=True)
                del self.sent[:]
                self.pending.record_decision(dict({"client_order_id": "tw-1", "decision": "retired", "reason": "session over",
                                                   "retired": "session over", "retired_by": "adapter",
                                                   "at": "2026-10-16T13:30:00Z", "session_date": "2026-10-16"}, **missing))
                for attempt in ("first", "again"):
                    relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}))
                    relay.exchange(envelope(0))
                    relay.close()
                    self.assertEqual(self.sent, [])
                    [entry] = self.retired_entries()
                    self.assertEqual(entry["id"], "order-retired:tw-1:session:0", attempt)
                    p = entry["payload"]
                    self.assertEqual((p["client_order_id"], p["reason"], p["detail"], p["retired_by"], p["quantity"]),
                                     ("tw-1", "session over", "session over", "adapter", 9), attempt)
                    mine = [d for d in self.pending.decisions() if d.get("input_id") == "session:0"]
                    self.assertEqual([(d["client_order_id"], d["decision"]) for d in mine], [("tw-1", "retired")], attempt)

    def record_inputless_retirement(self, **fields):
        self.pending.record_decision(dict({"client_order_id": "tw-1", "decision": "retired", "reason": "session over",
                                           "retired": "session over", "retired_by": "adapter",
                                           "at": "2026-10-16T13:30:00Z", "session_date": "2026-10-16"}, **fields))

    def test_a_retirement_recorded_with_no_input_is_never_queued_for_an_order_ibkr_shows(self):
        # IBKR showing the order's tag, open or executed, wins over the
        # record: an order IBKR shows is never retired (ADR 0026, amended
        # 2026-10-22, "The adapter"), so no retirement is queued for the
        # engine, and the stop's remedy, resolve --sent, settles it.
        for broker in (holding(open_orders=["tw-1"]), holding(executions=["tw-1"])):
            with self.subTest(broker=broker):
                self.pending.clear()
                for path in (self.pending.decisions_path, self.outbox.path, self.pending.handover_path):
                    Path(path).unlink(missing_ok=True)
                self.record_inputless_retirement()
                relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}), broker=broker)
                with self.assertRaises(NeverSentAtBroker):
                    relay.exchange(envelope(0))
                relay.close()
                self.assertEqual(self.retired_entries(), [], "no retirement is queued for an order IBKR shows")
                self.assertEqual([d for d in self.pending.decisions() if d.get("input_id") and d["decision"] == "retired"], [])
                resolve(PendingInput(self.pending.path), "tw-1", "sent", "IBKR shows it", today=date(2026, 10, 17))
                self.assertEqual(self.pending.handovers(), {"tw-1": "sent"})
                self.assertEqual(self.retired_entries(), [])

    def test_a_retired_order_ibkr_shows_is_marked_at_broker_and_its_queued_retirement_struck_off(self):
        # Retired (the session over) and then found at IBKR when its input is
        # asked for again: an order IBKR shows is never retired (ADR 0026,
        # amended 2026-10-22, "The adapter"), so the queued retirement is
        # struck off, and the broker's word recorded, before the relay stops.
        log, decisions = {}, {"session:0": [released("tw-1")]}
        retired = self.relay(Restarts(log, decisions), check=session_over)
        real = self.pending.clear

        def stop(*args):
            raise OSError("stopped before the clear")

        self.pending.clear = stop
        with self.assertRaises(OSError):
            retired.exchange(envelope(0))
        retired.close()
        self.pending.clear = real
        self.assertEqual(len(self.retired_entries()), 1)
        found = self.relay(Restarts(log, decisions), broker=holding(open_orders=["tw-1"]))
        with self.assertRaises(NeverSentAtBroker):
            found.exchange(envelope(1))
        found.close()
        self.assertEqual(self.retired_entries(), [], "no retirement of an order IBKR shows reaches the engine")
        self.assertEqual(self.pending.handovers(), {"tw-1": "at-broker"})

    def test_a_damaged_decision_line_stops_the_relay_as_an_invalid_record_naming_it(self):
        # The relay reads the decisions for every released order it has not
        # sent (whether IBKR was found showing it, or a retirement begun), so
        # they are read strictly: a damaged line is HandoverRecordInvalid
        # naming it, which stops the adapter for a person, never a raw JSON
        # or attribute error, and nothing is sent (fail closed, AGENTS.md).
        for damaged in ("[]", "5", '{"client_order_id": "tw-1", "decis'):
            with self.subTest(line=damaged):
                Path(self.pending.decisions_path).write_text(damaged + "\n", encoding="utf-8")
                relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}))
                with self.assertRaises(HandoverRecordInvalid) as caught:
                    relay.exchange(envelope(0))
                relay.close()
                self.assertIn("{} line 1".format(self.pending.decisions_path), str(caught.exception))
                self.assertEqual(self.sent, [])

    def test_a_retirement_already_queued_is_struck_off_for_an_order_ibkr_shows(self):
        # A stop after the retirement was queued for the engine but before the
        # mark leaves the entry in the outbox; IBKR showing the order's tag
        # wins over it on every path (ADR 0026, amended 2026-10-22, "The
        # adapter"): every queued retirement of the order, in either ID form,
        # is struck off before the relay stops, so resolve --sent never
        # delivers a retirement of an order working at IBKR. Only that
        # order's entries are struck: one for an order whose client order ID
        # extends its own (tw-10), and one for a second order of the same
        # input that IBKR does not show (tw-2), stay queued.
        def entry(entry_id, cid="tw-1"):
            return {"id": entry_id, "event_type": "execution.order.retired", "schema_version": 1,
                    "event_time": "2026-10-16T13:30:00Z",
                    "payload": {"account_id": "joint", "client_order_id": cid, "instrument_id": "SPY", "side": "buy",
                                "quantity": 9, "limit_price": 100.0, "reason": "session over", "detail": "session over",
                                "retired_by": "adapter", "retired_at": "2026-10-16T13:30:00Z"}}
        cases = {
            "own record, old-form entry": ({"input_id": "session:0"}, ["order-retired:tw-1"]),
            "no record, old-form entry": (None, ["order-retired:tw-1"]),
            "record with no input, both forms": ({}, ["order-retired:tw-1", "order-retired:tw-1:session:0"]),
            "another input's record, old-form entry": ({"input_id": "session:9"}, ["order-retired:tw-1"]),
        }
        for name, (record, ids) in cases.items():
            for broker in (holding(open_orders=["tw-1"]), holding(executions=["tw-1"])):
                with self.subTest(name=name, broker=broker):
                    self.pending.clear()
                    for path in (self.pending.decisions_path, self.outbox.path, self.pending.handover_path):
                        Path(path).unlink(missing_ok=True)
                    if record is not None:
                        self.record_inputless_retirement(**record)
                    for i in ids:
                        self.outbox.append_once(entry(i))
                    others = ["order-retired:tw-10", "order-retired:tw-10:session:0", "order-retired:tw-2"]
                    for i in others:
                        self.outbox.append_once(entry(i, i.split(":")[1]))
                    relay = self.relay(Restarts({}, {"session:0": [released("tw-1"), released("tw-2")]}), broker=broker)
                    with self.assertRaises(NeverSentAtBroker):
                        relay.exchange(envelope(0))
                    relay.close()
                    self.assertEqual([e["id"] for e in self.retired_entries()], others,
                                     "only the retirements of the order IBKR shows are struck off")
                    self.assertEqual([d for d in self.pending.decisions() if d.get("input_id") == "session:0"
                                      and d["decision"] == "retired" and record != {"input_id": "session:0"}], [])
                    self.assertEqual(self.pending.handovers().get("tw-1"), "at-broker")
                    resolve(PendingInput(self.pending.path), "tw-1", "sent", "IBKR shows it", today=date(2026, 10, 17))
                    self.assertEqual([e["id"] for e in self.retired_entries()], others)

    def test_a_retirement_recorded_with_no_input_is_finished_only_while_the_relay_holds_the_lock(self):
        # Closed while it asks IBKR, the relay edits nothing more (Relay.close):
        # no retirement is queued, recorded or marked after the lock is gone.
        self.record_inputless_retirement()
        relays = []

        def closing_broker():
            relays[0].close()
            return holding()()

        relays.append(self.relay(Restarts({}, {"session:0": [released("tw-1")]}), broker=closing_broker))
        with self.assertRaises(PendingInUse):
            relays[0].exchange(envelope(0))
        self.assertEqual(self.retired_entries(), [])
        self.assertEqual([d for d in self.pending.decisions() if d.get("input_id")], [])
        self.assertEqual(self.pending.handovers(), {})

    def test_a_retirement_recorded_with_no_input_that_is_not_as_the_relay_writes_one_stops_the_relay(self):
        # Turned into an engine input only once it reads as a retirement
        # (internal/event OrderRetiredPayload): a reason of the two, a detail,
        # and who retired it fitting the reason; anything else stops the
        # relay with nothing queued, recorded or marked (fail closed,
        # AGENTS.md).
        for bad in ({"retired": None}, {"retired": "cancelled"}, {"reason": None}, {"reason": ""},
                    {"retired_by": None}, {"retired_by": "richard"}, {"retired": "owner retired"},
                    {"retired": "owner retired", "retired_by": ""}):
            with self.subTest(bad=bad):
                self.pending.clear()
                for path in (self.pending.decisions_path, self.outbox.path, self.pending.handover_path):
                    Path(path).unlink(missing_ok=True)
                self.record_inputless_retirement(**bad)
                relay = self.relay(Restarts({}, {"session:0": [released("tw-1")]}))
                with self.assertRaises(HandoverRecordInvalid) as stopped:
                    relay.exchange(envelope(0))
                relay.close()
                self.assertIn("tw-1", str(stopped.exception))
                self.assertEqual(self.retired_entries(), [])
                self.assertEqual(self.pending.handovers(), {})
                self.assertEqual(self.sent, [])

    def test_a_retirement_recorded_with_no_input_is_queued_once_across_a_stop(self):
        # A stop after this input's retirement was queued under the ID naming
        # the input, before it was recorded, finds that entry again: it is
        # recorded from the entry, never queued a second time, so the engine
        # is told once (ADR 0026, amended 2026-10-22, "The adapter").
        self.record_inputless_retirement()
        first = self.relay(Restarts({}, {"session:0": [released("tw-1")]}))
        real = self.pending.record_decision

        def die(decision):
            raise OSError("stopped before the retirement was recorded")

        self.pending.record_decision = die
        with self.assertRaises(OSError):
            first.exchange(envelope(0))
        first.close()
        self.pending.record_decision = real
        later = datetime(2026, 10, 17, 15, 0, 0, tzinfo=timezone.utc)
        again = Relay(connect=Restarts({}, {"session:0": [released("tw-1")]}), sender=Sending(self.sent.append),
                      pending=self.pending, broker_orders=holding(), to_request=to_request,
                      today=lambda: date(2026, 10, 17), now=lambda: later, limit_check=relay_module.UNCHECKED)
        self.addCleanup(again.close)
        again.exchange(envelope(0))
        again.close()
        [entry] = self.retired_entries()
        self.assertEqual(entry["id"], "order-retired:tw-1:session:0")
        [mine] = [d for d in self.pending.decisions() if d.get("input_id") == "session:0"]
        self.assertEqual(mine["at"], entry["payload"]["retired_at"], "recorded from the entry queued before the stop")
        self.assertEqual(self.sent, [])

    def test_an_order_whose_session_is_over_that_ibkr_shows_is_never_retired(self):
        # Checked at IBKR first, as every order is: one IBKR shows under its
        # tag was sent, so it is taken as sent, never retired.
        log = {}
        decisions = {"session:0": [released("tw-1")]}
        relay = self.relay(Restarts(log, decisions), broker=holding(executions=["tw-1"]), check=session_over)
        relay.exchange(envelope(0))
        self.assertEqual(self.retired_entries(), [])
        self.assertEqual(self.sent, [])

    def stuck_on_unsendable(self, log, decisions, mapper=no_contract):
        relay = self.relay(Restarts(log, decisions), mapper=mapper)
        with self.assertRaises(OrderUnsendable) as stopped:
            relay.exchange(envelope(0))
        relay.close()
        return stopped.exception

    def test_an_order_ibkr_can_never_accept_stops_the_relay_for_the_owner(self):
        # Not a limit order, a fraction of a share, or no contract ID: never
        # marked, never sent, and the relay stops at that order every time,
        # naming the retire command; it records the order it is refusing,
        # with the release, for that command.
        log = {}
        decisions = {"session:0": [released("tw-1")]}
        for shape in ("a market order", "a fraction of a share", "no contract ID"):
            with self.subTest(shape=shape):
                def unsendable(order, session, shape=shape):
                    raise UnsendableOrder("order {} is {}".format(order["client_order_id"], shape))

                stopped = self.stuck_on_unsendable(log, decisions, mapper=unsendable)
                self.assertIsInstance(stopped, ValueError)
                self.assertIn("relay.py retire", str(stopped))
                self.assertIn("tw-1", str(stopped))
                refusal = self.pending.refusal()
                self.assertEqual((refusal["client_order_id"], refusal["input_id"], refusal["unsendable"]),
                                 ("tw-1", "session:0", True))
                self.assertEqual(refusal["order"]["client_order_id"], "tw-1")
        self.assertEqual(self.pending.handovers(), {})
        self.assertEqual(self.sent, [])
        self.assertEqual(self.retired_entries(), [])

    def test_an_order_outside_a_hard_limit_stops_the_relay_and_is_never_handed_over(self):
        # ADR 0026 point 3: the adapter's own limit check runs before the
        # write-ahead mark; a refusal is recorded with the limit's name and
        # the relay stops at that order, on every restart, until the owner
        # retires it. It is given the reply's releases, to count each decision.
        from limits import LimitRefused
        log = {}
        decisions = {"session:0": [released("tw-1"), released("tw-2")]}
        seen = []

        def refuse_tw2(order, releases, trigger):
            seen.append((order["client_order_id"], [r["client_order_id"] for r in releases], trigger["id"]))
            if order["client_order_id"] == "tw-2":
                raise LimitRefused("price-band", "reference price outside the band")

        for attempt in ("first", "restart"):
            with self.subTest(attempt=attempt):
                relay = self.relay(Restarts(log, decisions), limit_check=refuse_tw2)
                with self.assertRaises(OrderUnsendable) as stopped:
                    relay.exchange(envelope(0))
                relay.close()
                self.assertIn("relay.py retire", str(stopped.exception))
                refusal = self.pending.refusal()
                self.assertEqual((refusal["client_order_id"], refusal["unsendable"]), ("tw-2", True))
                self.assertIn("adapter-limit:price-band", refusal["reason"])
        self.assertEqual([r.client_order_id for r in self.sent], ["tw-1"], "tw-2 is never handed to IBKR")
        self.assertNotIn("tw-2", self.pending.handovers())
        # It is also given the input whose reply released them, which the
        # check values the order at (the engine's own snapshot and time).
        self.assertEqual(seen[0], ("tw-1", ["tw-1", "tw-2"], envelope(0)["id"]))

    def test_an_unusable_engine_configuration_stops_the_relay_without_offering_retire(self):
        # ADR 0026, note of 2026-12-12, item 2: a configuration that cannot
        # be used refuses every order. The file is at fault, not the order,
        # so the stop is not an order IBKR can never accept: it is recorded
        # as refused for another cause, which the owner fixes and restarts.
        from limits import ConfigurationUnusable
        log = {}
        decisions = {"session:0": [released("tw-1")]}

        def unusable(order, releases, trigger):
            raise ConfigurationUnusable("the hash differs")

        relay = self.relay(Restarts(log, decisions), limit_check=unusable)
        with self.assertRaises(ConfigurationUnusable) as stopped:
            relay.exchange(envelope(0))
        relay.close()
        self.assertNotIsInstance(stopped.exception, OrderUnsendable)
        refusal = self.pending.refusal()
        self.assertEqual((refusal["client_order_id"], refusal["unsendable"]), ("tw-1", False))
        self.assertEqual(self.sent, [])

    def test_a_relay_is_never_built_without_a_limit_check(self):
        # No default sends unchecked (AGENTS.md rule 5: fail closed): a
        # relay without the check is only one built with UNCHECKED, by name.
        for options in ({}, {"limit_check": None}):
            with self.subTest(options=options), self.assertRaises(TypeError):
                Relay(connect=Restarts({}, {}), sender=Sending(self.sent.append), pending=self.pending,
                      broker_orders=holding(), to_request=to_request, **options)

    def test_the_owners_retire_clears_the_stopped_order_and_the_relay_goes_on(self):
        log = {}
        decisions = {"session:0": [released("tw-1")]}
        self.stuck_on_unsendable(log, decisions)
        retire(self.pending, "tw-1", "richard", "no IBKR contract for SPY configured; added for the next run",
               now=lambda: RETIRED_AT, today=date(2026, 10, 17))
        [entry] = self.retired_entries()
        self.assertEqual(entry["payload"]["reason"], "owner retired")
        self.assertEqual(entry["payload"]["retired_by"], "richard")
        self.assertEqual(entry["payload"]["detail"], "no IBKR contract for SPY configured; added for the next run")
        self.assertEqual(self.pending.handovers(), {"tw-1": "never-sent"}, "marked while its input awaits its reply")
        [decision] = self.pending.decisions()
        self.assertEqual((decision["decision"], decision["retired_by"], decision["session_date"]),
                         ("retired", "richard", "2026-10-17"))
        goes_on = self.relay(Restarts(log, decisions), mapper=no_contract)
        goes_on.exchange(envelope(1))
        self.assertEqual(self.sent, [])
        self.assertIsNone(self.pending.load(), "the relay went on to the next input")

    def test_an_owners_retirement_a_stop_left_unfinished_is_finished_and_never_sent(self):
        # The retire command records the retirement for the engine first and
        # marks the order never sent last. Stopped between the two, and the
        # cause then fixed, the adapter started again finds the retirement
        # begun and finishes it before it asks whether the order can now be
        # sent: the engine is told the order was never sent, so it is never
        # sent (the owner's decision of 2026-10-22; fail closed, AGENTS.md).
        for stop in ("record_decision", "mark"):
            with self.subTest(stop=stop):
                self.pending.clear()
                self.sent.clear()
                for path in (self.outbox.path, self.pending.decisions_path, self.pending.handover_path):
                    Path(path).unlink(missing_ok=True)
                log = {}
                decisions = {"session:0": [released("tw-1")]}
                self.stuck_on_unsendable(log, decisions)
                real = getattr(self.pending, stop)

                def die(*args, **kwargs):
                    raise OSError("stopped at the " + stop)

                setattr(self.pending, stop, die)
                with self.assertRaises(OSError):
                    retire(self.pending, "tw-1", "richard", "no IBKR contract for SPY configured",
                           now=lambda: RETIRED_AT, today=date(2026, 10, 17))
                setattr(self.pending, stop, real)
                self.assertEqual(self.pending.handovers(), {}, "the stop left the order unmarked")
                fixed = self.relay(Restarts(log, decisions), mapper=to_request)
                fixed.exchange(envelope(1))
                fixed.close()
                self.assertEqual(self.sent, [], "an order retired for the engine is never sent")
                self.assertEqual(len(self.retired_entries()), 1, "the retirement is journalled once")
                self.assertEqual([d["decision"] for d in self.pending.decisions()], ["retired"])
                self.assertIsNone(self.pending.load(), "the relay went on to the next input")

    def test_never_sent_is_refused_for_an_order_ibkr_can_never_accept(self):
        # An order of a shape IBKR can never accept is settled only by the
        # retire command, which tells the engine; settling it as never sent
        # would leave the engine holding it as released (the owner's decision
        # of 2026-10-22).
        log = {}
        decisions = {"session:0": [released("tw-1")]}
        self.stuck_on_unsendable(log, decisions)
        with self.assertRaises(ResolveRefused) as refused:
            resolve(self.pending, "tw-1", "never-sent", "no contract configured", today=date(2026, 10, 17))
        self.assertIn("relay.py retire", str(refused.exception))
        self.assertEqual(self.pending.handovers(), {})
        self.assertEqual(self.pending.decisions(), [])

    def test_the_retire_command_refuses_an_order_that_is_not_stopped_as_unsendable(self):
        today = date(2026, 10, 17)
        with self.assertRaises(ResolveRefused):
            retire(self.pending, "tw-1", "richard", "nothing is pending", today=today)
        log = {}
        decisions = {"session:0": [released("tw-1"), released("tw-2")]}

        def tw2_unsendable(order, session):
            if order["client_order_id"] == "tw-2":
                no_contract(order, session)
            return to_request(order, session)

        self.stuck_on_unsendable(log, decisions, mapper=tw2_unsendable)
        for cid, why in (("tw-1", "sent"), ("tw-3", "tw-2")):
            with self.subTest(cid=cid), self.assertRaises(ResolveRefused) as refused:
                retire(self.pending, cid, "richard", "a typo", today=today)
            self.assertIn(why, str(refused.exception))
        for by, reason in (("richard", " "), ("", "no contract"), ("adapter", "no contract")):
            with self.subTest(by=by, reason=reason), self.assertRaises(ResolveRefused):
                retire(self.pending, "tw-2", by, reason, today=today)
        holder = self.relay(Restarts(log, decisions), mapper=tw2_unsendable)
        with self.assertRaises(ResolveRefused) as held:
            retire(self.pending, "tw-2", "richard", "no contract", today=today)
        self.assertIn("stop it first", str(held.exception))
        holder.close()
        self.assertEqual(self.retired_entries(), [])
        self.assertEqual(self.pending.handovers(), {"tw-1": "sent"})
        self.assertEqual([d["decision"] for d in self.pending.decisions()], [])

    def test_the_retire_command_refuses_a_refusal_that_is_not_a_shape_ibkr_can_never_accept(self):
        # A login that does not manage the account, or no order ID yet, is
        # the link's to fix, not the order's: it is not retired.
        log = {}
        decisions = {"session:0": [released("tw-1")]}

        def unmanaged(request):
            raise SendRefused("account 'DU1234567' is not among the accounts this IBKR login manages")

        relay = self.relay(Restarts(log, decisions), check=unmanaged)
        with self.assertRaises(SendRefused):
            relay.exchange(envelope(0))
        relay.close()
        self.assertFalse(self.pending.refusal()["unsendable"])
        with self.assertRaises(ResolveRefused) as refused:
            retire(self.pending, "tw-1", "richard", "guessing", today=date(2026, 10, 17))
        self.assertIn("can never accept", str(refused.exception))
        # A refusal as the relay wrote one before retirement existed holds no
        # shape, so it is not retired either.
        with open(self.pending.refused_path, "w", encoding="utf-8") as f:
            json.dump({"input_id": "session:0", "client_order_id": "tw-1", "reason": "no contract"}, f)
        with self.assertRaises(ResolveRefused):
            retire(self.pending, "tw-1", "richard", "guessing", today=date(2026, 10, 17))
        self.assertEqual(self.retired_entries(), [])

    def test_the_retire_command_refuses_anyone_but_the_owner(self):
        # The owner runs the adapter's commands as the user that owns its
        # files (sudo -u ti-trader on the server); run as any other user, or
        # as root, the command records nothing.
        log = {}
        decisions = {"session:0": [released("tw-1")]}
        self.stuck_on_unsendable(log, decisions)
        owner = os.stat(self.pending.path).st_uid
        for user in (owner + 1, 0):
            with self.subTest(user=user), mock.patch.object(relay_module, "_effective_user", return_value=user):
                with self.assertRaises(ResolveRefused) as refused:
                    retire(self.pending, "tw-1", "richard", "no contract", today=date(2026, 10, 17))
                self.assertIn("owner", str(refused.exception))
        self.assertEqual(self.retired_entries(), [])
        self.assertEqual(self.pending.handovers(), {})

    def test_the_retire_command_line(self):
        log = {}
        decisions = {"session:0": [released("tw-1")]}
        self.stuck_on_unsendable(log, decisions)
        path = self.pending.path
        self.assertEqual(main(["retire", path, "tw-9", "--by", "richard", "--reason", "typo"],
                              today=date(2026, 10, 17)), 1)
        self.assertEqual(main(["retire", path, "tw-1", "--by", "richard", "--reason", "no contract for SPY"],
                              today=date(2026, 10, 17)), 0)
        self.assertEqual(self.pending.handovers(), {"tw-1": "never-sent"})
        self.assertEqual(len(self.retired_entries()), 1)

    def test_a_committed_retirement_ends_its_order_in_the_run_chain(self):
        # A run whose only released order was retired has no order open, so
        # the walk of earlier runs reads past it like a run whose orders
        # ended at IBKR.
        path = Path(self.dir.name) / "engine.log"
        retired = {"account_id": "DU1234567", "client_order_id": "tw-1", "instrument_id": "SPY", "side": "buy",
                   "quantity": 9, "limit_price": 401.5, "reason": "session over", "detail": "over",
                   "retired_by": "adapter", "retired_at": "2026-10-17T13:30:00Z"}
        lines = [log_header()]
        lines += log_group(1, [("input", "market.session.closed", 1, {"session": "2026-10-14"}),
                               ("decision", "risk.order.released", 3, released("tw-1")["payload"] | {"limit_price": 401.5})],
                           at="2026-10-14T20:00:00Z")
        lines += log_group(3, [("input", "execution.order.retired", 1, retired)], at="2026-10-14T21:00:00Z")
        path.write_text("".join(lines))
        self.assertIn("tw-1", journalled_reports(str(path)).ended)


class RunLogsTests(unittest.TestCase):
    """The chain of runs a fresh run's Run approvals name, read strictly."""

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)

    def write(self, name, previous=(), at="2026-10-17T13:30:00Z", final_hash=None):
        """A run's log: one Run approval per name in previous, each with that log's final record hash, else one input."""
        lines = [log_header()]
        lines += log_group(1, [("input", "operator.run.approved", 2, {
            "previous_log": p, "previous_log_final_hash": final_hash or self.final_hash(p)}) for p in previous]
                           or [("input", "market.session.closed", 1, {"session": "2026-10-16"})], at=at)
        path = Path(self.dir.name) / name
        path.write_text(chained(lines), encoding="utf-8")
        return str(path)

    def final_hash(self, name):
        """The record hash of the last commit in the log called name, or a stand-in for one not written."""
        path = Path(self.dir.name) / str(name)
        if not isinstance(name, str) or not name or not path.is_file():
            return "sha256:" + "2" * 64
        commits = [json.loads(line)["commit"] for line in path.read_text(encoding="utf-8").splitlines()
                   if line.startswith('{"commit"')]
        return commits[-1]["record_hash"] if commits else "sha256:" + "2" * 64

    def test_the_chain_runs_from_the_newest_run_back_to_the_first(self):
        first = self.write("a.log")
        second = self.write("b.log", ["a.log"])
        third = self.write("c.log", ["b.log"])
        self.assertEqual(run_logs(third, today=TODAY), [third, second, first])
        self.assertEqual(run_logs(first, today=TODAY), [first])

    def test_every_reader_of_the_chain_refuses_a_log_whose_record_hash_chain_is_broken(self):
        # A record changed in place keeps its log's stored final record hash,
        # so only the recomputed chain finds it (ADR 0027): the start
        # reconciliation and the report journal read run_logs every start,
        # long after the engine checked the chain at the run's own start.
        first = self.write("a.log")
        second = self.write("b.log", ["a.log"])
        for tampered, name in ((first, "a.log"), (second, "b.log")):
            with self.subTest(name):
                path = Path(tampered)
                text = path.read_text(encoding="utf-8")
                changed = text.replace('"envelope_version":1,"schema_version":', '"envelope_version":1,"schema_version":9', 1)
                self.assertNotEqual(changed, text, "setup: a record changed")
                path.write_text(changed, encoding="utf-8")
                for read in (lambda: run_logs(second, today=TODAY), lambda: list(run_chain(second))):
                    with self.assertRaises(ResolveRefused) as caught:
                        read()
                    self.assertIn(name, str(caught.exception))
                    self.assertIn("record hash chain", str(caught.exception))
                path.write_text(text, encoding="utf-8")

    def test_a_first_runs_approval_ends_the_chain_and_every_run_is_walked(self):
        # A first run's approval (schema version 3) names no previous log and
        # states the starting book; the comparison of a fresh run's first
        # reading walks back however old the runs are (ADR 0019 and ADR
        # 0027, amended 2026-10-18), where run_logs stops at IBKR's lists.
        lines = [log_header()] + log_group(1, [("input", "operator.run.approved", 3, {
            "previous_log": "", "previous_log_final_hash": "",
            "starting_book": {"positions": [], "total_cash": 1000.0, "currency": "USD"}})], at="2026-10-01T13:30:00Z")
        first = Path(self.dir.name) / "a.log"
        first.write_text(chained(lines), encoding="utf-8")
        second = self.write("b.log", ["a.log"])
        self.assertEqual(run_logs(second, today=date(2026, 10, 20)), [second])
        walked = [(path, approval["previous_log"] if approval else None) for path, _, approval in run_chain(second)]
        self.assertEqual(walked, [(second, "a.log"), (str(first), "")])
        self.assertEqual(run_identity(str(first)), "e:1", "the first run is named by its approval")

    def test_an_approval_naming_no_log_and_no_starting_book_is_refused(self):
        lines = [log_header()] + log_group(1, [("input", "operator.run.approved", 3, {
            "previous_log": "", "previous_log_final_hash": "", "starting_book": None})])
        path = Path(self.dir.name) / "a.log"
        path.write_text(chained(lines), encoding="utf-8")
        with self.assertRaises(ResolveRefused):
            list(run_chain(str(path)))

    def test_the_chain_stops_at_a_run_that_ended_before_yesterdays_session(self):
        # IBKR's lists reach back only to today's session (the day's DAY
        # orders, executions since midnight), and a DAY order released after
        # yesterday's close works today, so a run whose last input is of a
        # New York date before yesterday's session (the weekday before
        # today) explains nothing in them, and nothing older than it is
        # read: an archived first run does not stop a start.
        first = self.write("a.log", at="2026-10-15T15:00:00Z")
        # 03:30 UTC on the 17th is still Friday the 16th in New York.
        second = self.write("b.log", ["a.log"], at="2026-10-17T03:30:00Z")
        third = self.write("c.log", ["b.log"])
        self.assertEqual(run_logs(third, today=date(2026, 10, 16)), [third, second, first])
        # Saturday and Monday: yesterday's session is Friday's.
        self.assertEqual(run_logs(third, today=TODAY), [third, second])
        self.assertEqual(run_logs(third, today=date(2026, 10, 19)), [third, second])
        self.assertEqual(run_logs(third, today=date(2026, 10, 20)), [third])
        # The run the walk stops at is read; the runs before it never are.
        os.remove(first)
        self.assertEqual(run_logs(third, today=date(2026, 10, 20)), [third])

    def log(self, name, groups, at):
        """A run's log of the given groups of (kind, type, schema version, payload), each recorded at at."""
        lines = [log_header()]
        n = 1
        for entries in groups:
            lines += log_group(n, entries, at=at)
            n += len(entries)
        path = Path(self.dir.name) / name
        path.write_text(chained(lines), encoding="utf-8")
        return str(path)

    def test_a_run_of_yesterdays_session_with_nothing_open_never_hides_an_earlier_one_with_an_order_working(self):
        # Run a released tw-1 after Friday's close, a DAY order that works
        # Monday; run b, started the same evening, released nothing; run c
        # starts on Saturday (a reboot) or Monday. IBKR still shows tw-1, so
        # a must be read: b of yesterday's session never ends the walk.
        first = self.log("a.log", [[("input", "market.session.closed", 1, {"session": "2026-10-16"}),
                                    ("decision", "risk.order.released", 1, {"client_order_id": "tw-1", "quantity": 9,
                                                                             "send": True})]],
                         at="2026-10-16T21:00:00Z")
        second = self.log("b.log", [[("input", "operator.run.approved", 2, {
            "previous_log": "a.log", "previous_log_final_hash": self.final_hash("a.log")})]],
            at="2026-10-16T23:00:00Z")
        third = self.write("c.log", ["b.log"])
        for today in (TODAY, date(2026, 10, 19)):
            with self.subTest(today=today.isoformat()):
                self.assertEqual(run_logs(third, today=today), [third, second, first])

    def test_a_dry_run_engines_synthetic_report_in_an_earlier_log_is_its_decision_never_read_as_an_input(self):
        # The dry-run engine records a synthetic terminal report (version 3,
        # synthetic: true) for each order it releases and never sends, as its
        # own decision (CONTEXT.md, "Order lifecycle report"); the first paper
        # run's approval names that run's log.
        dry = self.log("dry.log", [[("input", "market.session.closed", 1, {"session": "2026-10-16"}),
                                    ("decision", "risk.order.released", 1, {"client_order_id": "tw-dry-1",
                                                                             "quantity": 9, "send": False}),
                                    ("decision", "execution.order.lifecycle", 3, {
                                        "client_order_id": "tw-dry-1", "status": "canceled", "synthetic": True}),
                                    ("decision", "execution.fill", 3, {"client_order_id": "tw-dry-1",
                                                                       "synthetic": True})]],
                       at="2026-10-16T21:00:00Z")
        paper = self.write("paper.log", ["dry.log"])
        self.assertEqual(run_logs(paper, today=TODAY), [paper, dry])

    def test_an_order_the_adapters_own_records_settle_has_ended_for_the_chain(self):
        # Nothing at IBKR ever reports on an order settled as never sent or
        # not handed over, or one a run-ended settlement left unsent, and a
        # report struck off at that settlement is in no engine's log: the
        # adapter's own durable records end those orders.
        canceled = {"client_order_id": "tw-1", "status": "canceled", "occurred_at": "2026-10-15T21:00:01Z"}

        def struck(*reports):
            return {"unsent": [], "outbox": [{"id": "ibkr:{}:{}".format(t, n), "event_type": t, "schema_version": v,
                                              "event_time": "2026-10-15T21:00:01Z", "payload": p}
                                             for n, (t, v, p) in enumerate(reports)]}
        cases = {
            "settled never sent": ({"decisions": ["never-sent"]}, False),
            "settled not handed over": ({"decisions": ["not-handed-over"]}, False),
            "never sent, then found at IBKR": ({"decisions": ["never-sent", "sent"]}, True),
            "marked never sent while its input waits": ({"marks": {"tw-1": "never-sent"}}, False),
            "left unsent at a run-ended settlement": ({"run_ended": {"unsent": ["tw-1"], "outbox": []}}, False),
            "a cancellation struck at a settlement": ({"run_ended": struck(("execution.order.lifecycle", 2,
                                                                           canceled))}, False),
            "fills for the whole quantity struck at a settlement": ({"run_ended": struck(
                ("execution.fill", 5, dict(fill_payload("e.1.01"), quantity=4)),
                ("execution.fill", 5, dict(fill_payload("e.1.02"), quantity=5)))}, False),
            "a working status struck at a settlement": ({"run_ended": struck(
                ("execution.order.lifecycle", 2, dict(canceled, status="submitted")))}, True),
            "a cancellation settled as the input awaiting its reply": ({"run_ended": {
                "unsent": [], "outbox": [], "input": {"id": "ibkr:execution.order.lifecycle:9",
                                                      "type": "execution.order.lifecycle", "schema_version": 2,
                                                      "payload": canceled}}}, False),
            "the last of the fills settled as the input awaiting its reply": ({"run_ended": dict(
                struck(("execution.fill", 5, dict(fill_payload("e.1.01"), quantity=4))),
                input={"id": "ibkr:execution.fill:9", "type": "execution.fill", "schema_version": 5,
                       "payload": dict(fill_payload("e.1.02"), quantity=5)})}, False),
            "a working status settled as the input awaiting its reply": ({"run_ended": {
                "unsent": [], "outbox": [], "input": {"id": "ibkr:execution.order.lifecycle:9",
                                                      "type": "execution.order.lifecycle", "schema_version": 2,
                                                      "payload": dict(canceled, status="submitted")}}}, True),
            "nothing recorded": ({}, True),
        }
        first = self.earlier_day_run("a.log")
        second = self.write("b.log", ["a.log"])
        for name, (records, kept) in cases.items():
            with self.subTest(name):
                pending = PendingInput(str(Path(self.dir.name) / (name.replace(" ", "-") + ".json")))
                for decision in records.get("decisions", ()):
                    pending.record_decision({"client_order_id": "tw-1", "decision": decision, "reason": "checked",
                                             "input_id": "e:2", "at": "2026-10-16T12:00:00+00:00", "session_date": "2026-10-16"})
                for cid, mark in records.get("marks", {}).items():
                    pending.mark(cid, mark)
                if "run_ended" in records:
                    pending.record_run_ended(dict({"input": {"id": "session:9"}}, **records["run_ended"],
                                                  refused="run ended", reason="a fresh run", run="run-0",
                                                  at="2026-10-16T12:00:00+00:00", session_date="2026-10-16"))
                self.assertEqual(run_logs(second, today=TODAY, settled=pending.settled_orders()),
                                 [second, first] if kept else [second])

    def test_a_record_line_that_cannot_be_read_is_named_by_its_line_in_the_file(self):
        # A blank line counts, so the number in the stop is the line the
        # owner finds in the file.
        never_sent = {"client_order_id": "tw-1", "decision": "never-sent", "reason": "checked",
                      "at": "2026-10-16T12:00:00+00:00", "session_date": "2026-10-16"}
        pending = PendingInput(str(Path(self.dir.name) / "numbered.json"))
        pending.record_decision(never_sent)
        with open(pending.decisions_path, "a", encoding="utf-8") as f:
            f.write("\n" + '{"client_order_id": "tw-1", "decision": "se' + "\n")
        with self.assertRaises(HandoverRecordInvalid) as raised:
            pending.settled_orders()
        self.assertIn("{} line 3 is not JSON".format(pending.decisions_path), str(raised.exception))
        pending.record_run_ended({"input": {"id": "session:9"}, "refused": "run ended", "reason": "a fresh run",
                                  "run": "run-0", "unsent": [], "outbox": [], "at": "2026-10-16T12:00:00+00:00",
                                  "session_date": "2026-10-16"})
        with open(pending.run_ended_path, "a", encoding="utf-8") as f:
            f.write("\n\n" + '{"input": {"id": "sess' + "\n")
        with self.assertRaises(HandoverRecordInvalid) as raised:
            pending.run_ended()
        self.assertIn("{} line 4 is not JSON".format(pending.run_ended_path), str(raised.exception))

    def test_a_settlement_with_no_recorded_run_is_refused_naming_its_line(self):
        # The adapter records the run an input is sent to before it saves
        # the input, so a settlement naming no run is not one resolve
        # --run-ended writes: where its records fall among the runs cannot
        # be known, and it is never guessed.
        pending = PendingInput(str(Path(self.dir.name) / "no-run.json"))
        pending.record_run_ended({"input": {"id": "session:9"}, "refused": "run ended", "reason": "a fresh run",
                                  "run": None, "unsent": [], "outbox": [], "at": "2026-10-16T12:00:00+00:00",
                                  "session_date": "2026-10-16"})
        with self.assertRaises(HandoverRecordInvalid) as raised:
            pending.run_ended()
        for part in ("{} line 1".format(pending.run_ended_path), "no recorded run"):
            self.assertIn(part, str(raised.exception))

    def test_a_decision_line_that_cannot_be_read_stops_rather_than_settling_its_order(self):
        # An order settled --never-sent and then found at IBKR (--sent): if
        # the later line were skipped, the earlier one would end the order
        # although IBKR has it. Every line is read strictly, so any damage
        # stops the start (fail closed).
        first = self.earlier_day_run("a.log")
        second = self.write("b.log", ["a.log"])
        never_sent = {"client_order_id": "tw-1", "decision": "never-sent", "reason": "checked",
                      "at": "2026-10-16T12:00:00+00:00", "session_date": "2026-10-16"}
        bad_lines = {
            "not JSON": '{"client_order_id": "tw-1", "decision": "se',
            "not an object": '["tw-1", "sent"]',
            "no client order ID": json.dumps(dict(never_sent, client_order_id=None, decision="sent")),
            "an unknown decision": json.dumps(dict(never_sent, decision="maybe")),
        }
        for name, line in bad_lines.items():
            with self.subTest(name):
                pending = PendingInput(str(Path(self.dir.name) / (name.replace(" ", "-") + ".json")))
                pending.record_decision(never_sent)
                with open(pending.decisions_path, "a", encoding="utf-8") as f:
                    f.write(line + "\n")
                with self.assertRaises(HandoverRecordInvalid) as raised:
                    pending.settled_orders()
                self.assertIn(pending.decisions_path, str(raised.exception))
        pending = PendingInput(str(Path(self.dir.name) / "readable.json"))
        pending.record_decision(never_sent)
        self.assertEqual(run_logs(second, today=TODAY, settled=pending.settled_orders()), [second])
        self.assertTrue(os.path.exists(first))

    def test_the_chain_is_read_whole_on_the_first_days_of_the_calendar(self):
        # No session before the first date the calendar holds: every run is
        # read, never a date out of range.
        first = self.write("a.log")
        second = self.write("b.log", ["a.log"])
        for today in (date.min, date.min + timedelta(days=1), date.min + timedelta(days=3)):
            with self.subTest(today=today.isoformat()):
                self.assertEqual(run_logs(second, today=today), [second, first])

    def test_an_input_awaiting_its_reply_with_no_readable_recorded_time_is_refused_not_settled(self):
        # The session the waiting input was recorded in bounds the chain an
        # earlier run is looked for in: without it, the adapter stops with a
        # reason rather than guess.
        self.write("a.log")
        second = self.write("b.log", ["a.log"])
        for recorded_at in (None, "", "yesterday", "2026-10-16T21:00:00"):
            with self.subTest(recorded_at=recorded_at):
                pending = PendingInput(str(Path(self.dir.name) / "pending-{}.json".format(abs(hash(recorded_at)))))
                waiting = {"id": "session:9", "type": "market.session.closed", "schema_version": 1,
                           "event_time": "2026-10-16T20:00:00Z", "payload": {}}
                if recorded_at is not None:
                    waiting["recorded_at"] = recorded_at
                pending.save(waiting)
                with self.assertRaises(ResolveRefused) as raised:
                    earlier_run(pending, second)
                self.assertIn("recorded_at", str(raised.exception))
                with self.assertRaises(ResolveRefused):
                    resolve_run_ended(pending, "session:9", "a fresh run", second, today=TODAY)
                self.assertEqual(pending.load()["id"], "session:9")
                self.assertEqual(pending.run_ended(), [])

    def runs_with_waiting_order(self):
        at = "2026-10-16T14:00:00Z"
        first = self.log("a.log", [[("input", "strategy.target-weight.configuration", 7, {})],
                                   [("input", "market.session.closed", 1, {}),
                                    ("decision", "risk.order.released", 1, {"client_order_id": "tw-1",
                                                                             "quantity": 9, "send": True})]], at)
        fresh = self.write("b.log", ["a.log"])
        waiting = {"id": "e:2", "type": "market.session.closed", "schema_version": 1,
                   "event_time": at, "recorded_at": at, "payload": {}}
        return first, fresh, waiting

    def pending_order(self, first, waiting, name="pending"):
        pending = PendingInput(str(Path(self.dir.name) / name))
        pending.record_run(waiting["id"], run_identity(first), "a.log")
        pending.save(waiting)
        return pending

    def test_restart_preserves_unfinished_sent_after_never_sent(self):
        first, fresh, waiting = self.runs_with_waiting_order()
        pending = self.pending_order(first, waiting)
        pending.record_refusal("e:2", "tw-1", "no contract")
        resolve(pending, "tw-1", "never-sent", "no trace", today=TODAY)
        with mock.patch.object(pending, "record_decision", side_effect=OSError("finding failed")):
            with self.assertRaisesRegex(OSError, "finding failed"):
                resolve(pending, "tw-1", "sent", "cancelled", today=TODAY)

        connect = Restarts({}, {"e:2": [released("tw-1")]})
        for start in range(2):
            relay = Relay(connect, Sending(self.fail), pending, holding(), to_request, today=lambda: TODAY,
                          limit_check=relay_module.UNCHECKED)
            try:
                with self.subTest(start=start), self.assertRaisesRegex(NeverSentAtBroker, "--sent did not finish"):
                    relay.exchange(waiting)
            finally:
                relay.close()
            self.assertEqual(pending.handovers(), {"tw-1": "at-broker"})
            self.assertEqual([d["decision"] for d in pending.decisions()], ["never-sent", "at-broker"])
            self.assertEqual(pending.decisions()[-1]["reason"], "the owner's --sent marked the order at-broker")
            self.assertNotIn("tw-1", pending.settled_orders().ended)
        with self.assertRaisesRegex(ResolveRefused, "tw-1.*--sent"):
            resolve_run_ended(pending, "e:2", "fresh run", fresh, today=TODAY)
        self.assertEqual(pending.load(), waiting)
        self.assertEqual(pending.run_ended(), [])
        resolve(pending, "tw-1", "sent", "cancelled", today=TODAY)
        resolve_run_ended(pending, "e:2", "fresh run", fresh, today=TODAY)
        self.assertEqual(pending.decisions()[-1]["reason"], "cancelled")
        self.assertEqual(pending.run_ended()[0]["unsent"], [])

    def test_unmarked_replay_with_sent_finding_is_not_never_sent(self):
        first, _, waiting = self.runs_with_waiting_order()
        pending = self.pending_order(first, waiting)
        pending.mark("tw-1", "handing-over")
        resolve(pending, "tw-1", "sent", "cancelled", today=TODAY)
        pending.clear()
        pending.record_run("e:2", run_identity(first), "a.log")
        pending.save(waiting)
        result = relay_module._settle_ended_run(pending, first, "owner", "fresh run", RETIRED_AT)
        self.assertEqual(result.sent, ("tw-1",))
        self.assertEqual(pending.never_sent(), [])
        self.assertEqual(pending.handovers(), {})

    def test_legacy_sent_prevents_settlement_even_when_unmarked(self):
        first, fresh, waiting = self.runs_with_waiting_order()
        for mark in (None, "resend:2026-10-16", "handing-over", "never-sent"):
            with self.subTest(mark=mark):
                pending = self.pending_order(first, waiting, str(mark))
                if mark:
                    pending.mark("tw-1", mark)
                pending.record_decision(INPUTLESS_SENT if mark is None else dict(INPUTLESS_SENT, input_id="e:2"))
                with self.assertRaisesRegex(HandoverRecordInvalid, "tw-1.*stop.*person.*check"):
                    resolve_run_ended(pending, "e:2", "fresh run", fresh, today=TODAY)
                with self.assertRaisesRegex(HandoverRecordInvalid, "tw-1.*stop.*person.*check"):
                    relay_module._settle_ended_run(pending, first, "owner", "fresh run", RETIRED_AT)
                self.assertEqual(pending.load(), waiting)
                self.assertEqual(pending.run_ended(), [])
                self.assertEqual(pending.never_sent(), [])

    def test_settlement_attributes_at_broker_to_relay_or_owner(self):
        first, _, waiting = self.runs_with_waiting_order()
        pending = self.pending_order(first, waiting)
        pending.mark("tw-1", "at-broker")
        result = relay_module._settle_ended_run(pending, first, "owner", "fresh run", RETIRED_AT)
        self.assertIn("relay or the owner", dict(result.refused)["tw-1"])

    def test_run_ended_waits_for_an_interrupted_sent_before_clearing_the_marks(self):
        first, fresh, waiting = self.runs_with_waiting_order()
        for stop in ("before finding", "before sent mark"):
            with self.subTest(stop=stop):
                pending = self.pending_order(first, waiting, stop)
                pending.mark("tw-1", relay_module.HANDING_OVER)
                resolve(pending, "tw-1", "resend", "no trace", today=date(2026, 10, 16))
                failure = (fail_sent_mark(pending) if stop == "before sent mark" else
                           mock.patch.object(pending, "record_decision", side_effect=OSError("finding failed")))
                with failure, self.assertRaisesRegex(OSError, "failed"):
                    resolve(pending, "tw-1", "sent", "IBKR shows it working", today=TODAY)
                before = pending.handovers(), pending.decisions()
                with self.assertRaisesRegex(ResolveRefused, "tw-1.*--sent"):
                    resolve_run_ended(pending, "e:2", "fresh run", fresh, today=TODAY)
                self.assertEqual(pending.run_ended(), [])
                self.assertEqual(pending.load(), waiting)
                self.assertEqual((pending.handovers(), pending.decisions()), before)
                self.assertEqual(earlier_run(pending, fresh).unsent, ())
                resolve(pending, "tw-1", "sent", "IBKR shows it working", today=TODAY)
                resolve_run_ended(pending, "e:2", "fresh run", fresh, today=TODAY)
                self.assertEqual(pending.run_ended()[0]["unsent"], [])
                self.assertNotIn("tw-1", pending.settled_orders().ended)

    def test_an_input_awaiting_its_reply_with_no_record_of_its_run_is_refused_not_settled(self):
        # A settlement records the run it ends, so without the adapter's
        # .run record for the input nothing is written: the line would name
        # no run, and every later start would stop on it.
        self.write("a.log")
        second = self.write("b.log", ["a.log"])
        for name, run_of in (("missing", None), ("another input", "session:8")):
            with self.subTest(name):
                pending = PendingInput(str(Path(self.dir.name) / "pending-{}.json".format(name.replace(" ", "-"))))
                if run_of is not None:
                    pending.record_run(run_of, "run-0", "a.log")
                pending.save({"id": "session:9", "type": "market.session.closed", "schema_version": 1,
                              "event_time": "2026-10-16T20:00:00Z", "recorded_at": "2026-10-16T20:00:00Z",
                              "payload": {}})
                with self.assertRaises(ResolveRefused) as raised:
                    resolve_run_ended(pending, "session:9", "a fresh run", second, today=TODAY)
                for part in ("session:9", pending.run_path):
                    self.assertIn(part, str(raised.exception))
                self.assertEqual(pending.load()["id"], "session:9")
                self.assertFalse(Path(pending.run_ended_path).exists())

    def earlier_day_run(self, name, reports=()):
        """A run of an earlier day (the 15th) whose one decision released tw-1 for 9, then the reports in reports.

        With a fill of more than 9 among reports, the release's quantity is
        written as one that cannot be read, so fills never end it.
        """
        quantity = "9" if any(r[2].get("quantity", 0) > 9 for r in reports) else 9
        lines = [log_header()]
        lines += log_group(1, [("input", "market.session.closed", 1, {"session": "2026-10-15"}),
                               ("decision", "risk.order.released", 1, {"client_order_id": "tw-1",
                                                                        "quantity": quantity, "send": True})],
                           at="2026-10-15T21:00:00Z")
        for n, (event_type, version, payload) in enumerate(reports, 3):
            lines += log_group(n, [("input", event_type, version, payload)], at="2026-10-15T21:00:00Z")
        path = Path(self.dir.name) / name
        path.write_text(chained(lines), encoding="utf-8")
        return str(path)

    def test_the_chain_keeps_an_earlier_day_run_whose_released_order_has_no_terminal_report(self):
        # A DAY order placed after the close works the next session, so
        # IBKR's open orders still show it on the day after its run's last
        # input: that run's log is read until its order ends.
        canceled = {"client_order_id": "tw-1", "status": "canceled"}
        cases = {
            "no report at all": ((), True),
            "a partial fill": ((("execution.fill", 5, dict(fill_payload("e.1.01"), quantity=4)),), True),
            "a working status only": ((("execution.order.lifecycle", 2, dict(canceled, status="submitted")),), True),
            "a cancellation": ((("execution.order.lifecycle", 2, canceled),), False),
            "a refusal": ((("execution.order.lifecycle", 2, dict(canceled, status="invalid")),), False),
            "fills for the whole quantity": ((("execution.fill", 5, dict(fill_payload("e.1.01"), quantity=4)),
                                              ("execution.fill", 5, dict(fill_payload("e.1.02"), quantity=5))), False),
            "fills beyond a quantity that cannot be read": ((("execution.fill", 5, dict(fill_payload("e.1.01"),
                                                                                         quantity=20)),), True),
        }
        for name, (reports, kept) in cases.items():
            with self.subTest(name):
                first = self.earlier_day_run("a.log", reports)
                second = self.write("b.log", ["a.log"])
                self.assertEqual(run_logs(second, today=TODAY), [second, first] if kept else [second])

    def test_the_chain_walks_on_past_each_earlier_day_run_that_still_has_an_order_open(self):
        # The report that ends an earlier run's order may be journalled into
        # a later run's log: the adapter records IBKR's reports into the run
        # now running.
        first = self.earlier_day_run("a.log")
        canceled = {"client_order_id": "tw-1", "status": "canceled"}
        for name, b_reports, kept in (("still open", [], True),
                                      ("ended in the later run", [("execution.order.lifecycle", 2, canceled)], False)):
            with self.subTest(name):
                lines = [log_header()]
                lines += log_group(1, [("input", "operator.run.approved", 2, {
                    "previous_log": "a.log", "previous_log_final_hash": self.final_hash("a.log")}),
                    ("decision", "risk.order.released", 1, {"client_order_id": "tw-2", "quantity": 1,
                                                             "send": True})], at="2026-10-16T21:00:00Z")
                for n, (event_type, version, payload) in enumerate(b_reports, 3):
                    lines += log_group(n, [("input", event_type, version, payload)], at="2026-10-16T21:00:00Z")
                second = Path(self.dir.name) / "b.log"
                second.write_text(chained(lines), encoding="utf-8")
                third = self.write("c.log", ["b.log"])
                self.assertEqual(run_logs(third, today=TODAY),
                                 [third, str(second), first] if kept else [third, str(second)])

    def test_an_approval_whose_final_hash_is_not_the_named_logs_is_refused(self):
        self.write("a.log")
        wrong = self.write("b.log", ["a.log"], final_hash="sha256:" + "f" * 64)
        with self.assertRaises(ResolveRefused) as raised:
            run_logs(wrong, today=TODAY)
        self.assertIn("final record hash", str(raised.exception))
        for bad in ("", "f" * 64, 7, None):
            with self.subTest(final_hash=bad):
                path = Path(self.dir.name) / "bad.log"
                path.write_text(chained([log_header()] + log_group(1, [("input", "operator.run.approved", 2, {
                    "previous_log": "a.log", "previous_log_final_hash": bad})])), encoding="utf-8")
                with self.assertRaises(ResolveRefused):
                    run_logs(str(path), today=TODAY)
        # A named log with no committed group has no final record to match.
        Path(self.dir.name, "empty.log").write_text(log_header(), encoding="utf-8")
        with self.assertRaises(ResolveRefused):
            run_logs(self.write("e.log", ["empty.log"]), today=TODAY)

    def test_a_log_with_two_approvals_or_a_chain_that_loops_is_refused(self):
        self.write("a.log")
        for name, previous in (("two.log", ["a.log", "a.log"]), ("self.log", ["self.log"])):
            with self.subTest(name), self.assertRaises(ResolveRefused):
                run_logs(self.write(name, previous), today=TODAY)
        self.write("x.log", ["y.log"])
        with self.assertRaises(ResolveRefused):
            run_logs(self.write("y.log", ["x.log"]), today=TODAY)

    def test_an_approval_naming_no_log_file_name_is_refused(self):
        for previous in ("", ".", "..", "../a.log", "d/a.log", 7):
            with self.subTest(previous=previous), self.assertRaises(ResolveRefused):
                run_logs(self.write("n.log", [previous]), today=TODAY)



class RunIdentityTests(unittest.TestCase):
    """A run's identity: its Run approval's ID, else its log's first committed input, which a resume copies."""

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)

    def write(self, name, groups, at="2026-10-16T13:30:00Z"):
        lines = [log_header()]
        n = 1
        for entries in groups:
            lines += log_group(n, entries, at=at)
            n += len(entries)
        path = Path(self.dir.name) / name
        path.write_text("".join(lines), encoding="utf-8")
        return str(path)

    def test_a_run_with_no_approval_is_named_by_its_first_committed_input_never_by_nothing(self):
        configuration = [("input", "strategy.target-weight.configuration", 7, {"strategy_id": "boost"})]
        first = self.write("a.log", [configuration])
        resumed = self.write("a-resumed.log", [configuration])
        later = self.write("b.log", [configuration], at="2026-10-17T13:30:00Z")
        self.assertNotEqual(run_identity(first), "")
        self.assertEqual(run_identity(first), run_identity(resumed))
        self.assertNotEqual(run_identity(first), run_identity(later))

    def test_a_log_with_no_committed_input_has_no_identity_and_is_refused(self):
        empty = Path(self.dir.name) / "empty.log"
        empty.write_text(log_header(), encoding="utf-8")
        with self.assertRaises(ResolveRefused) as raised:
            run_identity(str(empty))
        self.assertIn("no committed input", str(raised.exception))

    def test_a_run_with_an_approval_is_named_by_it(self):
        path = self.write("c.log", [[("input", "strategy.target-weight.configuration", 7, {})],
                                    [("input", "operator.run.approved", 2, {"previous_log": "a.log"})]])
        self.assertEqual(run_identity(path), "e:2")


class _UTCServerClock(datetime):
    """A clock on a machine whose own zone is UTC, at 01:00 UTC on 2026-10-16: still the 15th in New York."""

    @classmethod
    def now(cls, tz=None):
        instant = datetime(2026, 10, 16, 1, 0, tzinfo=timezone.utc)
        return instant.astimezone(tz) if tz is not None else instant.replace(tzinfo=None)


class SessionDateTests(unittest.TestCase):
    """A session's date is its New York date, never the machine's (docs/manual/paper-trading.md, "A paper day")."""

    def test_today_is_new_yorks_date_on_a_utc_machine(self):
        with mock.patch.object(relay_module, "datetime", _UTCServerClock):
            self.assertEqual(relay_module._session_today(), date(2026, 10, 15))

    def test_an_event_time_is_dated_in_new_york_whatever_the_machines_zone(self):
        saved = os.environ.get("TZ")
        os.environ["TZ"] = "UTC"
        time.tzset()
        try:
            self.assertEqual(relay_module._session_date({"event_time": "2026-10-16T02:00:00Z"}), date(2026, 10, 15))
        finally:
            if saved is None:
                del os.environ["TZ"]
            else:
                os.environ["TZ"] = saved
            time.tzset()

    def test_a_send_is_dated_by_its_recording_only_up_to_the_next_session(self):
        # Released Monday 2026-10-12: recorded Tuesday it is Tuesday's order; recorded Wednesday it is stale and keeps
        # Monday's date, so the sender refuses it. An event on Saturday 10-17 is good up to Monday 10-19 only.
        def envelope(event, recorded):
            return {"event_time": event + "T21:00:00Z", "recorded_at": recorded + "T14:00:00Z"}
        self.assertEqual(relay_module._order_session(envelope("2026-10-12", "2026-10-13")), date(2026, 10, 13))
        self.assertEqual(relay_module._order_session(envelope("2026-10-12", "2026-10-14")), date(2026, 10, 12))
        self.assertEqual(relay_module._order_session(envelope("2026-10-17", "2026-10-19")), date(2026, 10, 19))
        self.assertEqual(relay_module._order_session(envelope("2026-10-17", "2026-10-20")), date(2026, 10, 17))

    def test_a_sends_next_session_is_the_nyse_calendars(self):
        # ADR 0026, release-dating note of 2026-12-15: a weekday
        # holiday does not end the days a recording counts for
        # (docs/manual/paper-trading.md, "A paper day").
        for why, event, recorded, session in (
                ("first session after Martin Luther King Jr. Day", "2027-01-15", "2027-01-19", "2027-01-19"),
                ("the holiday itself", "2027-01-15", "2027-01-18", "2027-01-18"),
                ("after that session: stale", "2027-01-15", "2027-01-20", "2027-01-15"),
                ("early close, Friday Christmas, weekend", "2026-12-24", "2026-12-28", "2026-12-28"),
                ("the Saturday after a Friday holiday", "2026-12-24", "2026-12-26", "2026-12-26"),
                ("the Sunday after a Friday holiday", "2026-12-24", "2026-12-27", "2026-12-27"),
                ("after that session: stale", "2026-12-24", "2026-12-29", "2026-12-24"),
                ("Thanksgiving itself", "2026-11-25", "2026-11-26", "2026-11-26"),
                ("the Friday after Thanksgiving", "2026-11-25", "2026-11-27", "2026-11-27"),
                ("the Saturday after that session: stale", "2026-11-25", "2026-11-28", "2026-11-25"),
                ("an ordinary weekend", "2026-11-20", "2026-11-23", "2026-11-23"),
                ("after an ordinary weekend's Monday: stale", "2026-11-20", "2026-11-24", "2026-11-20"),
                ("into the next year", "2026-12-31", "2027-01-04", "2027-01-04")):
            with self.subTest(why, event=event, recorded=recorded):
                self.assertEqual(relay_module._order_session({"event_time": event + "T18:00:00Z",
                                                              "recorded_at": recorded + "T11:05:00Z"}),
                                 date.fromisoformat(session))

    def test_a_send_dated_outside_the_calendars_years_has_no_session(self):
        # Fail closed (AGENTS.md): never guessed from weekdays.
        for event, recorded in (("2031-01-02", "2031-01-03"), ("2021-06-01", "2021-06-02"),
                                ("2030-12-31", "2030-12-31"), ("2021-12-31", "2022-01-03"),
                                ("2030-12-30", "2031-01-02")):
            with self.subTest(event=event, recorded=recorded):
                self.assertIsNone(relay_module._order_session({"event_time": event + "T18:00:00Z",
                                                               "recorded_at": recorded + "T18:05:00Z"}))

    def test_a_committed_release_after_a_holiday_is_dated_as_the_relay_dates_it(self):
        close = {"id": "c", "type": "market.session.closed", "schema_version": 1, "payload": {},
                 "event_time": "2027-01-15T21:00:00Z", "recorded_at": "2027-01-19T11:05:00Z"}
        release = {"type": "risk.order.released", "payload": {"send": True, "client_order_id": "tw-1"}}
        groups = [[(1, relay_module.LOG_INPUT, close), (2, relay_module.LOG_DECISION, release)]]
        self.assertEqual(relay_module._released_sessions(groups), {"tw-1": date(2027, 1, 19)})

    def test_an_order_reports_send_is_dated_by_the_session_of_the_order_it_ends(self):
        # ADR 0026, amended 2026-12-05 (release-dating note of 2026-12-11): a fill or a
        # terminal lifecycle report dates its releases by the session the
        # order it reports on was released for, never by its receipt; with
        # no way to find that session it has none (fail closed).
        sessions = {"tw-0": date(2026, 11, 24)}.get
        def report(kind, status="canceled", cid="tw-0"):
            return {"type": kind, "event_time": "2026-11-25T05:30:00Z", "recorded_at": "2026-11-25T05:30:00Z",
                    "payload": {"client_order_id": cid, "status": status}}
        for kind in ("execution.order.lifecycle", "execution.fill"):
            with self.subTest(kind=kind):
                self.assertEqual(relay_module._order_session(report(kind), sessions), date(2026, 11, 24))
                self.assertIsNone(relay_module._order_session(report(kind, cid="tw-9"), sessions))
                self.assertIsNone(relay_module._order_session(report(kind)))
        # An order released for a day with no session works the next one.
        for released_on, works in ((date(2027, 1, 1), date(2027, 1, 4)), (date(2026, 11, 21), date(2026, 11, 23)),
                                   (date(2026, 11, 26), date(2026, 11, 27))):
            self.assertEqual(relay_module._order_session(report("execution.fill"), {"tw-0": released_on}.get), works)
        # A release outside the calendar's years cannot be placed: no session.
        self.assertIsNone(relay_module._order_session(report("execution.fill"), {"tw-0": date(2031, 1, 1)}.get))
        # A lifecycle report that ends nothing keeps the recording rule.
        self.assertEqual(relay_module._order_session(report("execution.order.lifecycle", "submitted"), sessions),
                         date(2026, 11, 25))

    def test_released_sessions_follow_a_chain_of_reports(self):
        # A sell released by Monday's reading; buys released by its cancel,
        # received Tuesday: the buys are Monday's orders too.
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        path = str(Path(folder.name) / "engine.jsonl")
        lines = [log_header()]
        lines += log_group(1, [("input", "market.session.closed", 1, {"session": "2026-11-20"}),
                               ("decision", "risk.order.released", 1, {"client_order_id": "tw-0", "send": True})],
                           at="2026-11-23T11:05:00Z")
        lines += log_group(3, [("input", "execution.order.lifecycle", 2, lifecycle_payload("tw-0", "canceled")),
                               ("decision", "risk.order.released", 1, {"client_order_id": "tw-1", "send": True}),
                               ("decision", "risk.order.released", 1, {"client_order_id": "tw-2", "send": False})],
                           at="2026-11-24T05:30:00Z")
        Path(path).write_text("".join(lines), encoding="utf-8")
        sessions = relay_module.ReleasedSessions(path)
        self.assertEqual(sessions("tw-0"), date(2026, 11, 23))
        self.assertEqual(sessions("tw-1"), date(2026, 11, 23))
        self.assertIsNone(sessions("tw-2"))
        self.assertIsNone(sessions("tw-9"))

    def test_yesterdays_session_skips_the_weekend(self):
        self.assertEqual(relay_module._yesterdays_session(date(2026, 10, 19)), date(2026, 10, 16))  # Monday
        self.assertEqual(relay_module._yesterdays_session(date(2026, 10, 18)), date(2026, 10, 16))  # Sunday
        self.assertEqual(relay_module._yesterdays_session(date(2026, 10, 16)), date(2026, 10, 15))  # Friday


if __name__ == "__main__":
    unittest.main()
