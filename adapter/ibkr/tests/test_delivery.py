"""The day's market-data stream, delivered to the engine through the adapter's outbox, after the broker snapshot.

The data job (adapter/marketdata/tidata.py) writes each run's stream files
to STREAMS/<run>/<engine>-<last session>.jsonl, one envelope per line in
delivery order, each file's sequence a file-local ordinal 1..N. The adapter
picks up each file it has not delivered, in session order, reads the
account and IBKR's marks for its holdings, and records the broker snapshot
and then every envelope of the file in its outbox in one write, so the
snapshot reaches the engine first and the session closes after its bars
(ADR 0019's snapshot rule, ADR 0021). The engine's sequence is set as each
envelope is sent; every other field goes as written. Synthetic figures
only; nothing here reaches IBKR.
"""
import contextlib
import copy
import functools
import hashlib
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from datetime import date, datetime, timedelta, timezone
from pathlib import Path
from unittest import mock

tests_dir = Path(__file__).resolve().parent
# The longest any `go build`, `go run` or boost-demo run may take here, in
# seconds (TI_TEST_GO_TIMEOUT): generous, so a cold runner passes; a process
# that outlasts it is killed and the test fails with what it printed. The
# engine's own start and stop are bounded by ENGINE_TIMEOUT.
GO_TIMEOUT = float(os.environ.get("TI_TEST_GO_TIMEOUT", "300"))
# How long a real engine may take to listen, and to stop (TI_TEST_ENGINE_TIMEOUT).
ENGINE_TIMEOUT = float(os.environ.get("TI_TEST_ENGINE_TIMEOUT", "120"))
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

from decimal import Decimal

from engine_double import CONFIGURATION_HASH, STRATEGY_VERSION, LoggedEngine, run_approval
from fake_tws import ACCOUNT, FakeTWS, contract, execution
from test_connection import Clock, config
from test_loop import COMMISSION_WAIT, RECEIVED, SUMMARY, Ids, Unanswered
from delivery import (DELIVERED_SUFFIX, DeliveryRecordInvalid, SnapshotRefused, StreamRefused, market_open,
                      read_stream)
from loop import UNCHECKED, BROKER_SNAPSHOT_ATTEMPTS, AdapterLoop, Outbox, ReconcileIncomplete, ReconcileMismatch
from relay import RELEASED, EngineUnavailable, OutboxInvalid, PendingInput, ResolveRefused, read_engine_log
from reports import FILL_TYPE, UnreportableOrder
from snapshot import ACCOUNT_SNAPSHOT_TYPE, BROKER_SNAPSHOT_TYPE, RECONCILIATION_TYPE
from sender import SESSION_ZONE
import delivery
import loop as loop_module
import outbox_guard
import relay
from wire import kinds

RUN = "engine"
MASKED_RUNS = (
    ("prior-U1234567\nrun", '"prior-<account>\\nrun"'),
    ("tw-12345678abcdefabcdefabca", '"tw-<account>abcdefabcdefabca"'),
)
BAR = "market.bar.completed"
CLOSED = "market.session.closed"
ACCOUNT_SNAPSHOT = "account.snapshot"
MARK = "market.mark.recorded"
RECONCILIATION = "account.reconciliation"
# What one account read puts ahead of a batch's lines: the engine's account
# snapshot and the broker snapshot, and, in a run's first batch (the engine
# holding no book yet), the start-of-run reconciliation; and the last
# session of a batch, its mark between its bar and its close (the owner's
# decision of 2026-10-18; delivery.py).
HEAD = [ACCOUNT_SNAPSHOT, BROKER_SNAPSHOT_TYPE]
FIRST = HEAD + [RECONCILIATION]
# A later batch: the reading's reconciliation against the engine's book
# first, then the snapshots that replace it (ADR 0019).
LATER = [RECONCILIATION] + HEAD
DAY = [BAR, MARK, CLOSED]
SPY_CON_ID = 756733
# The fake's server time is 2027-01-15 08:00 UTC, before the open in New York.
FRIDAY = date(2027, 1, 14)
# The account's first run is approved with the book the owner checked in
# IBKR, what the fake shows, so its first batch is compared with it (ADR 0019
# and ADR 0027, amended 2026-10-18).
FIRST_RUN = run_approval(ACCOUNT, starting_book=({"SPY": 147}, 100000.0))


def _envelope(kind, version, ident, event_time, payload, sequence, run=RUN, configuration_hash=CONFIGURATION_HASH,
              strategy_version=STRATEGY_VERSION):
    raw = json.dumps(payload, separators=(",", ":"), allow_nan=False)
    return {"id": ident, "type": kind, "envelope_version": 1, "schema_version": version, "event_time": event_time,
            "recorded_at": "2027-01-14T22:05:00Z", "sequence": sequence, "correlation_id": run, "source": "marketdata",
            "strategy_version": strategy_version, "configuration_hash": configuration_hash,
            "payload_hash": hashlib.sha256(raw.encode()).hexdigest(), "payload": payload}


def session_envelopes(sessions, **identity):
    """The Boost stream's envelopes for sessions, as the encoder writes them: each session's bar, then its close,
    stamped at the session's NYSE close (engine_log.read_stream refuses a close anywhere else)."""
    import delivery
    out = []
    for day in sessions:
        closed = delivery.nyse_calendar.session_close(day).astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        out.append((BAR, 2, "marketdata:bar:SPY:{}".format(day), closed,
                    {"instrument_id": "SPY", "period_end": closed, "raw": {"close": 400.5}}))
        out.append((CLOSED, 1, "marketdata:session-closed:{}".format(day), closed,
                    {"period_end": closed, "instrument_ids": ["SPY"]}))
    return [_envelope(*e, sequence=n, **identity) for n, e in enumerate(out, 1)]


def write_stream(folder, last, envelopes, prefix="boost"):
    folder.mkdir(parents=True, exist_ok=True)
    path = folder / "{}-{}.jsonl".format(prefix, last.isoformat())
    path.write_text("".join(json.dumps(e, separators=(",", ":")) + "\n" for e in envelopes))
    return path


def commit(engine, ident, kind="test.input", payload=None, version=1):
    """An input committed to engine's durable log under ident, as the engine commits one."""
    payload = payload or {"input": ident}
    raw = json.dumps(payload, separators=(",", ":"))
    engine.decide({"id": ident, "type": kind, "envelope_version": 1, "schema_version": version,
                   "event_time": "2027-01-14T22:05:00Z", "recorded_at": "2027-01-14T22:05:00Z",
                   "sequence": engine.next_sequence, "source": "engine",
                   "configuration_hash": engine.configuration_hash, "strategy_version": engine.strategy_version,
                   "payload": payload, "payload_hash": hashlib.sha256(raw.encode()).hexdigest()})


def commit_bar(engine, ident):
    """A market input as the data job writes one, committed as a stream's copy in a resumed log holds it."""
    commit(engine, ident, kind="market.bar.completed", version=2)


def approve(engine, previous_log):
    """The run's Run approval committed second, straight after its configuration, naming previous_log, as cmd/engine
    records a fresh run's (ADR 0027, amended 2026-10-17)."""
    assert engine.next_sequence == 2, "setup: the approval is the run's second record"
    lines = Path(previous_log).read_text(encoding="utf-8").splitlines()
    final = [json.loads(line)["commit"]["record_hash"] for line in lines if line.startswith('{"commit"')][-1]
    commit(engine, "operator-run-approved:" + final, kind="operator.run.approved", payload={
        "account_id": ACCOUNT, "previous_log": Path(previous_log).name, "previous_log_final_hash": final,
        "incident_id": "", "approved_by": "owner", "approved_at": "2027-01-14T14:00:00Z",
        "boost": {"latched": False}, "incident_in_force": None})


class DeliveryTests(unittest.TestCase):
    def setUp(self, run=RUN):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        root = Path(self.dir.name)
        self.pending = str(root / "pending.json")
        self.engine_log = str(root / (run + ".log"))
        self.streams = root / "streams"
        self.folder = self.streams / run
        self.folder.mkdir(parents=True)
        self.engine = LoggedEngine(self.engine_log, approval=FIRST_RUN)
        self.fake = FakeTWS()
        self.fake.summary = list(SUMMARY)
        self.fake.positions = [(ACCOUNT, contract(), Decimal("147"), 312.5)]
        self.fake.marks = {SPY_CON_ID: 401.17}
        self.new_id = Ids()  # one sequence of input IDs across restarts, as uuid4 gives

    def loop(self, engine=None, fake=None, streams=True, engine_log=None, now=RECEIVED):
        clock = Clock()

        gateway = fake or self.fake

        def sleep(seconds):
            clock.now += seconds
            gateway.waited()
        loop = AdapterLoop(config(mode="paper", paper_sending_enabled=True, commission_wait=COMMISSION_WAIT),
                           gateway, engine or self.engine, self.pending, engine_log or self.engine_log,
                           now=now if callable(now) else (lambda: now),
                           today=lambda: (now() if callable(now) else now).astimezone(SESSION_ZONE).date(),
                           sleep=sleep, monotonic=clock, poll=0,
                           new_id=self.new_id, streams=str(self.streams) if streams else None, engine_config=UNCHECKED)
        self.addCleanup(loop.close)
        return loop

    def ibkr_clock(self, gateway=None, later=lambda: timedelta(0)):
        """A wall clock on gateway's (by default the fake's) server time, moved on by later().

        A release is sent only after a recent clock check of the server's
        clock against IBKR's passes (sender.send_clock_problem), so a test
        that places an order runs the loop on IBKR's own clock, as a server
        whose clock is right does.
        """
        gateway = gateway or self.fake
        return lambda: datetime.fromtimestamp(gateway.server_time, timezone.utc) + later()

    def assert_unpaired_stop(self, loop, engine=None):
        """loop's start stops for a person on the committed snapshot whose reconciliation is still queued.

        Nothing is replayed, resumed or struck first, and the files stay as
        the stop left them (docs/manual/ibkr-adapter.md, "The book basis").
        """
        engine = engine or self.engine
        files = [Path(self.pending), Path(self.pending + ".outbox"), Path(self.pending + DELIVERED_SUFFIX)]
        before = [f.read_bytes() if f.exists() else None for f in files]
        received, sequence = len(engine.received), read_engine_log(str(engine.path)).next_sequence
        calls = len(self.fake.calls)
        with self.assertRaisesRegex(ResolveRefused, "daily book in [^ ]+[.]log, input [^ ]+:account[.]snapshot "
                                                    "has no readable total_cash [(]unpaired[)]"):
            loop.start()
        loop.close()
        # No Gateway connect, read, subscription or placement; a cleanup
        # disconnect is allowed (docs/manual/ibkr-adapter.md, "The book basis").
        self.assertEqual([c for c in self.fake.calls[calls:] if c != ("disconnect",)], [], "the Gateway is not used")
        self.assertEqual(len(engine.received), received, "nothing replayed or sent")
        self.assertEqual(read_engine_log(str(engine.path)).next_sequence, sequence)
        self.assertEqual([f.read_bytes() if f.exists() else None for f in files], before)

    def settle(self, loop, steps=40):
        for _ in range(steps):
            loop.step()

    def types(self):
        return [e["type"] for e in self.engine.inputs()]

    def ids(self):
        return [e["id"] for e in self.engine.inputs()]

    def brokers(self):
        return self.engine.inputs(BROKER_SNAPSHOT_TYPE)

    # -- a delivery waiting behind an incomplete read is named in the episode record --
    # (ADR 0019 and ADR 0025, amended 2026-12-14, clarifications 2 and 3.)
    def test_a_stream_file_that_arrives_during_the_wait_is_named_at_once_not_at_the_next_read(self):
        self.fake.end_positions = False  # IBKR never ends the positions list: the read stays incomplete
        loop = self.loop()
        loop.start()
        loop.step()
        episode = self.pending + ".incomplete-read"
        self.assertEqual(json.loads(Path(episode).read_text())["deliveries_waiting"], [])
        attempts = json.loads(Path(episode).read_text())["attempts"]
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        for _ in range(3):
            loop.step()
        record = json.loads(Path(episode).read_text())
        self.assertEqual(record["attempts"], attempts, "named within the back-off, with no read taken")
        self.assertEqual(record["deliveries_waiting"], ["stream file boost-{}.jsonl".format(FRIDAY.isoformat())])
        self.assertEqual(self.types(), [], "nothing is delivered while the read is incomplete")

    def test_a_stream_file_reaches_the_engine_after_the_broker_snapshot_in_file_order_as_written(self):
        written = session_envelopes([date(2027, 1, 13), FRIDAY])
        write_stream(self.folder, FRIDAY, written)
        loop = self.loop()
        loop.start()
        self.settle(loop)
        self.assertEqual(self.types(), FIRST + [BAR, CLOSED] + DAY)
        sent = self.engine.inputs()
        # The engine's sequence, set as each is sent: its configuration is 1.
        self.assertEqual([e["sequence"] for e in sent], list(range(3, 11)), "after the configuration and the approval")
        for want, got in zip(written, [e for e in sent if e["source"] == "marketdata"]):
            self.assertEqual({k: v for k, v in got.items() if k not in ("sequence", "recorded_at")},
                             {k: v for k, v in want.items() if k not in ("sequence", "recorded_at")},
                             "sent as written")
        snapshot = self.brokers()[0]["payload"]
        self.assertEqual(snapshot["account_id"], ACCOUNT)
        # Read on a later New York date, the snapshot is stamped at its read
        # time and is IBKR's own reading: the holding is marked at IBKR's
        # last price, the basis of its net liquidation (ADR 0019, amended
        # 2026-10-18: one price basis per rule).
        self.assertFalse(snapshot["as_of_close"])
        self.assertEqual(snapshot["positions"], [{"instrument_id": "SPY", "quantity": 147, "mark": 401.17,
                                                  "mark_set": True}])
        self.assertIs(snapshot["market_open"], False, "08:00 UTC is before the open")
        self.assertEqual(snapshot["unreadable"], [])
        self.assertEqual(self.brokers()[0]["event_time"], snapshot["as_of"])
        self.assertEqual(loop.outbox.load(), [])
        self.assertIsNone(PendingInput(self.pending).load())

    def test_the_mark_is_asked_of_ibkr_for_each_holding_by_its_contract(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.settle(loop)
        asked = self.fake.called("req_mkt_data")
        self.assertEqual([(c[2].conId, c[2].symbol, c[2].secType, c[2].currency, c[2].exchange) for c in asked],
                         [(SPY_CON_ID, "SPY", "STK", "USD", "SMART")])

    def test_a_holding_ibkr_gives_no_last_price_for_is_still_marked_at_the_official_close(self):
        # A reading as of the close needs no IBKR market-data permission (the
        # owner's decision of 2026-10-18): it is marked at the official close.
        self.fake.server_time = int(datetime(2027, 1, 14, 22, 5, tzinfo=timezone.utc).timestamp())
        self.fake.marks = {}
        self.fake.mark_errors = {SPY_CON_ID: (354, "synthetic: requested market data is not subscribed")}
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.settle(loop)
        snapshot = self.brokers()[0]["payload"]
        self.assertEqual(snapshot["positions"], [{"instrument_id": "SPY", "quantity": 147, "mark": 400.5,
                                                  "mark_set": True}])

    def test_a_holding_with_no_contract_number_is_stated_without_a_mark_and_not_asked_for(self):
        Path(self.engine_log).unlink()
        self.engine = LoggedEngine(self.engine_log, approval=run_approval(
            ACCOUNT, starting_book=({"IEF": 5, "SPY": 147}, 100000.0)))
        self.fake.positions.append((ACCOUNT, contract(con_id=8314, symbol="IEF"), Decimal("5"), 95.1))
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.settle(loop)
        # IEF has no bar in the stream, so no official close to mark it at.
        positions = self.brokers()[0]["payload"]["positions"]
        self.assertEqual([(p["instrument_id"], p["mark_set"]) for p in positions], [("IEF", False), ("SPY", True)])
        self.assertEqual([c[2].conId for c in self.fake.called("req_mkt_data")], [SPY_CON_ID])

    def test_files_go_in_session_order_once_each_and_a_later_file_follows_its_own_snapshot(self):
        first, second, third = date(2027, 1, 12), date(2027, 1, 13), FRIDAY
        envelopes = session_envelopes([first, second, third])
        write_stream(self.folder, second, [dict(e, sequence=n) for n, e in enumerate(envelopes[2:4], 1)])
        write_stream(self.folder, first, [dict(e, sequence=n) for n, e in enumerate(envelopes[:2], 1)])
        # Both files are read on the evening of the 13th, before the next
        # session (the 14th) closes, so the batch is not held for its file.
        self.fake.server_time = int(datetime(2027, 1, 13, 22, 5, tzinfo=timezone.utc).timestamp())
        loop = self.loop()
        loop.start()
        self.settle(loop)
        snapshot = "ibkr:account.broker.snapshot:1"
        self.assertEqual(self.ids(), [
            snapshot + ":account.snapshot", snapshot, snapshot + ":account.reconciliation",
            "marketdata:bar:SPY:2027-01-12", "marketdata:session-closed:2027-01-12",
            "marketdata:bar:SPY:2027-01-13", snapshot + ":market.mark.recorded:SPY",
            "marketdata:session-closed:2027-01-13"])
        loop.close()
        again = self.loop()
        again.start()
        self.settle(again)
        # The restart reconciles against the engine's book; nothing of the
        # stream goes twice.
        self.assertEqual(self.types()[8:], [RECONCILIATION], "nothing delivered twice across a restart")
        # The 14th's file is read on its own evening.
        self.fake.server_time = int(datetime(2027, 1, 14, 22, 5, tzinfo=timezone.utc).timestamp())
        write_stream(self.folder, third, [dict(e, sequence=n) for n, e in enumerate(envelopes[4:], 1)])
        self.settle(again)
        self.assertEqual(self.types()[9:], LATER + DAY)
        snapshots = self.engine.inputs(BROKER_SNAPSHOT_TYPE)
        self.assertLess(snapshots[0]["payload"]["as_of"], snapshots[1]["payload"]["as_of"])

    def test_files_that_are_not_streams_are_left_alone(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        (self.folder / "tmpab12.part").write_text("{not json")
        (self.folder / "README").write_text("synthetic")
        loop = self.loop()
        loop.start()
        self.settle(loop)
        self.assertEqual(self.types(), FIRST + DAY)

    def test_without_a_streams_folder_nothing_is_delivered(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop(streams=False)
        loop.start()
        self.settle(loop)
        self.assertEqual(self.types(), [])

    def test_an_ordinary_mark_submitted_without_streams_goes_once_without_a_run_tag(self):
        loop = self.loop(streams=False)
        loop.start()
        close = "2027-01-14T21:00:00Z"
        payload = dict(instrument_id="SPY", price=400.5, as_of=close, source="test",
                       contract=dict(con_id=SPY_CON_ID, exchange="SMART", primary_exchange="ARCA", currency="USD"))
        loop.submit(MARK, 3, payload, close, input_id="ordinary-mark")
        self.assertNotIn("run", loop.outbox.load()[0])
        self.settle(loop)
        self.assertEqual(self.types(), [MARK])
        self.assertEqual(self.ids(), ["ordinary-mark"])
        self.assertEqual(loop.outbox.load(), [])

    def test_a_run_with_no_stream_folder_yet_stops_at_start_naming_the_warm_up(self):
        self.folder.rmdir()
        loop = self.loop()
        with self.assertRaises(StreamRefused) as caught:
            loop.start()
        self.assertIn(str(self.folder), str(caught.exception))
        self.assertIn("--backfill-from", str(caught.exception))

    def test_a_partly_delivered_file_resumes_exactly_where_it_stopped_after_a_crash(self):
        write_stream(self.folder, FRIDAY, session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY]))

        class StopsAtThird:
            def __init__(self, engine):
                self.engine, self.n = engine, 0

            def __call__(self):
                return self

            def decide(self, envelope):
                self.n += 1
                if self.n >= 3:
                    raise EngineUnavailable("synthetic: the engine stopped")
                return self.engine.decide(envelope)
        loop = self.loop(engine=StopsAtThird(self.engine))
        loop.start()
        with self.assertRaises(EngineUnavailable):
            self.settle(loop)
        self.assertEqual(len(self.ids()), 2)
        self.assertEqual(self.types(), HEAD, "A and B committed")
        self.assertEqual(PendingInput(self.pending).load()["type"], RECONCILIATION, "R pending")
        loop.close()
        # The committed snapshot's reconciliation is still queued, so
        # the restart stops for a person before sending even the saved R.
        self.assert_unpaired_stop(self.loop())

    def test_a_partly_delivered_file_whose_reconciliation_committed_resumes_where_it_stopped(self):
        write_stream(self.folder, FRIDAY, session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY]))
        loop = self.loop(engine=self.stopping(3, commits=True))
        loop.start()
        with self.assertRaises(EngineUnavailable):
            self.settle(loop)
        waiting = PendingInput(self.pending).load()
        self.assertEqual(waiting["type"], RECONCILIATION)
        loop.close()
        restarted = self.loop()
        restarted.start()
        self.settle(restarted)
        # The saved R is replayed once, byte for byte; the restart's
        # reconciliation, against the book the engine now holds, goes ahead
        # of the stream's next line.
        self.assertEqual(self.engine.received.count(waiting), 2)
        self.assertEqual(self.types(), FIRST + [RECONCILIATION] + [BAR, CLOSED] * 2 + DAY)
        self.assertEqual(len(set(self.ids())), 11)
        self.assertEqual([e["sequence"] for e in self.engine.inputs()], list(range(3, 14)))

    def check_late_bad_basis(self, retry):
        loop = self.loop()
        loop.start()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        if retry:
            with mock.patch.object(Outbox, "extend", side_effect=OSError("synthetic stop")):
                with self.assertRaises(OSError):
                    loop.step()
            self.assertEqual(self.records(), [(RUN, "queuing")])
        commit(self.engine, "bad:account.snapshot", kind=ACCOUNT_SNAPSHOT, version=3,
               payload={"as_of": "2027-01-13T21:00:00Z", "positions": []})
        with mock.patch.object(loop.delivery.staged, "write", wraps=loop.delivery.staged.write) as stage, mock.patch.object(
                loop.delivery, "_waiting") as waiting:
            with self.assertRaisesRegex(ResolveRefused, "daily book in engine[.]log, input bad:account[.]snapshot "
                                                        "has no readable total_cash [(]unpaired[)]"):
                loop.step()
            stage.assert_not_called()
            waiting.assert_not_called()
        self.assertEqual(loop.outbox.load(), [])

    def test_late_bad_basis(self):
        self.check_late_bad_basis(retry=False)

    def test_late_bad_basis_queuing_retry(self):
        self.check_late_bad_basis(retry=True)

    def test_a_crash_after_the_record_and_before_the_outbox_write_delivers_once_from_a_fresh_snapshot(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        with mock.patch.object(Outbox, "extend", side_effect=OSError("synthetic: the machine stopped")):
            with self.assertRaises(OSError):
                loop.step()
        self.assertEqual(loop.outbox.load(), [])
        self.assertTrue(Path(self.pending + DELIVERED_SUFFIX).exists(), "the record is written before the outbox")
        loop.close()
        restarted = self.loop()
        restarted.start()
        self.settle(restarted)
        self.assertEqual(self.types(), FIRST + DAY)

    def test_a_crash_after_the_outbox_write_and_before_the_record_closes_queues_nothing_twice(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        import delivery
        with mock.patch.object(delivery.DeliveryRecord, "mark_queued",
                               side_effect=OSError("synthetic: the machine stopped")):
            with self.assertRaises(OSError):
                loop.step()
        self.assertEqual(len(loop.outbox.load()), 6)
        loop.close()
        restarted = self.loop()
        restarted.start()
        self.settle(restarted)
        self.assertEqual(self.types(), FIRST + DAY)
        self.assertEqual(len(self.fake.called("req_mkt_data")), 1, "one snapshot: the one recorded")

    def test_a_crash_before_the_record_closes_on_a_reading_never_checked_queues_nothing_twice(self):
        # The reading is not the starting book, so the batch's
        # reconciliation goes alone, its snapshots withheld (delivery.py):
        # the reconciliation, not the broker snapshot, shows it was queued.
        Path(self.engine_log).unlink()
        self.engine = LoggedEngine(self.engine_log, approval=run_approval(
            ACCOUNT, starting_book=({"SPY": 100}, 100000.0)))
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        import delivery
        with mock.patch.object(delivery.DeliveryRecord, "mark_queued",
                               side_effect=OSError("synthetic: the machine stopped")):
            with self.assertRaises(OSError):
                loop.step()
        self.assertEqual(len(loop.outbox.load()), 4)
        loop.close()
        restarted = self.loop()
        restarted.start()
        self.settle(restarted)
        self.assertEqual(self.types(), [RECONCILIATION] + DAY)

    def test_a_crash_after_the_engine_committed_and_before_the_reply_asks_again_under_the_same_id(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop(engine=Unanswered(self.engine, commits=True))
        loop.start()
        with self.assertRaises(EngineUnavailable):
            loop.step()
        waiting = PendingInput(self.pending).load()
        self.assertEqual(waiting["type"], ACCOUNT_SNAPSHOT)
        loop.close()
        # A committed, its reconciliation still queued: stop before replay.
        self.assert_unpaired_stop(self.loop())

    def test_a_lost_reply_to_a_committed_reconciliation_asks_again_under_the_same_id(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop(engine=self.stopping(3, commits=True))
        loop.start()
        with self.assertRaises(EngineUnavailable):
            self.settle(loop)
        waiting = PendingInput(self.pending).load()
        self.assertEqual(waiting["type"], RECONCILIATION)
        loop.close()
        restarted = self.loop()
        restarted.start()
        self.settle(restarted)
        # The re-delivery is the committed-reply request: the same
        # envelope, byte for byte, answered from the log and applied once.
        self.assertIn(waiting, self.engine.received[1:])
        self.assertEqual(self.types(), FIRST + [RECONCILIATION] + DAY)
        self.assertEqual(read_engine_log(self.engine_log).next_sequence, 10)

    def test_a_file_of_another_run_is_refused_naming_it_and_nothing_is_sent(self):
        for identity in ({"run": "run-other"}, {"configuration_hash": "sha256:" + "2" * 64},
                         {"strategy_version": "target-weight-boost/0.9.0"}):
            with self.subTest(**identity):
                for p in self.folder.iterdir():
                    p.unlink()
                path = write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY], **identity))
                loop = self.loop()
                loop.start()
                with self.assertRaises(StreamRefused) as caught:
                    self.settle(loop)
                loop.close()
                self.assertIn(str(path), str(caught.exception))
                self.assertIn("not this run's", str(caught.exception))
                self.assertEqual(self.types(), [])
                self.assertEqual(Outbox(self.pending + ".outbox").load(), [])

    def test_a_file_that_fails_the_strict_read_is_refused_and_nothing_from_it_is_sent(self):
        good = session_envelopes([FRIDAY])
        bad = {
            "not JSON": lambda lines: lines[:1] + ["{not json"],
            "a line that is not an object": lambda lines: lines[:1] + ["[1]"],
            "a missing field": lambda lines: [json.dumps({k: v for k, v in good[0].items() if k != "source"})]
            + lines[1:],
            "an unknown field": lambda lines: [json.dumps(dict(good[0], extra=1))] + lines[1:],
            "a sequence that skips": lambda lines: [lines[0], json.dumps(dict(good[1], sequence=3))],
            "a sequence not from 1": lambda lines: [json.dumps(dict(e, sequence=n + 2)) for n, e in enumerate(good)],
            "a payload that does not match its hash": lambda lines: [lines[0], json.dumps(dict(
                good[1], payload={"period_end": "2027-01-14T21:00:00Z", "instrument_ids": []}))],
            "an ID twice": lambda lines: [lines[0], json.dumps(dict(good[0], sequence=2))],
            "no envelopes": lambda lines: [],
            "a torn last line": lambda lines: [lines[0], lines[1][:20]],
        }
        for why, mangle in bad.items():
            with self.subTest(why):
                for p in self.folder.iterdir():
                    p.unlink()
                lines = mangle([json.dumps(e, separators=(",", ":")) for e in good])
                path = self.folder / "boost-{}.jsonl".format(FRIDAY)
                path.write_text("".join(line + "\n" for line in lines) if why != "a torn last line"
                                else lines[0] + "\n" + lines[1])
                loop = self.loop()
                loop.start()
                with self.assertRaises(StreamRefused) as caught:
                    self.settle(loop)
                loop.close()
                self.assertIn(str(path), str(caught.exception))
                self.assertEqual(self.types(), [])
                self.assertEqual(Outbox(self.pending + ".outbox").load(), [])

    def refused_in(self, instance):
        """The refusal of a file that is not JSON in the stream folder of the data job's instance."""
        path = self.streams / instance / RUN / "{}-{}.jsonl".format(instance, FRIDAY)
        path.parent.mkdir(parents=True)
        path.write_text("{not json\n")
        with self.assertRaises(StreamRefused) as caught:
            read_stream(str(path), RUN, self.engine.configuration_hash, self.engine.strategy_version)
        return str(caught.exception)

    def test_boosts_refused_file_is_moved_out_and_its_data_job_run_again(self):
        said = self.refused_in("boost")
        for step in ("move the file out of the run's stream folder", "sudo systemctl start ti-data.service",
                     "sudo systemctl start ti-adapter-boost"):
            self.assertIn(step, said)
        for wrong in ("ti-data@", "ti-adapter@", "manifest.json"):
            self.assertNotIn(wrong, said)

    def test_an_iras_refused_file_is_left_where_it_is_and_the_manual_followed(self):
        # The IRA's data job never writes a file its manifest lists again, and stops while one is gone (ADR 0027). A
        # run of it may be about to list this one, so a file is moved only by the manual's steps, which stop the
        # job's timer and wait for a running job first (docs/manual/market-data.md, "What happens to the file").
        said = self.refused_in("trad-ira")
        for part in ("do not move the file", "leave the adapter ti-adapter@trad-ira stopped",
                     "start nothing by hand until you have followed the IRA steps",
                     "docs/manual/market-data.md, \"What happens to the file\""):
            self.assertIn(part, said)
        for wrong in ("move the file out", "systemctl", "read manifest.json", "boost", "<instance>", "in place of"):
            self.assertNotIn(wrong, said)

    def test_an_ira_whose_units_the_manual_does_not_name_is_told_to_put_its_own_name_in_them(self):
        # The manual's steps name the Traditional IRA's units; followed as written for another IRA they would stop
        # and start the wrong account's (docs/manual/market-data.md, "What happens to the file").
        said = self.refused_in("roth-ira")
        for part in ("leave the adapter ti-adapter@roth-ira stopped",
                     "the IRA steps, with this account's name (roth-ira) in place of trad-ira"):
            self.assertIn(part, said)

    def test_a_file_older_than_one_already_delivered_is_refused(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.settle(loop)
        late = write_stream(self.folder, date(2027, 1, 13), session_envelopes([date(2027, 1, 13)]))
        with self.assertRaises(StreamRefused) as caught:
            self.settle(loop)
        self.assertIn(str(late), str(caught.exception))
        self.assertEqual(self.types(), FIRST + DAY)

    def test_nothing_is_recorded_or_sent_when_the_link_drops_during_the_snapshot_and_all_of_it_goes_once_back(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.fake.drop_on_mark = True
        loop.step()
        self.assertEqual(self.types(), [])
        self.assertEqual(loop.outbox.load(), [])
        self.assertFalse(Path(self.pending + DELIVERED_SUFFIX).exists())
        self.fake.drop_on_mark = False
        self.settle(loop)
        self.assertEqual(self.types(), FIRST + DAY)
        self.assertEqual(self.brokers()[0]["payload"]["unreadable"], [])

    def test_the_delivery_record_is_read_strictly(self):
        for text in ("{not json", "[]", json.dumps({"batches": [], "extra": 1}),
                     json.dumps({"batches": [{"run": RUN, "snapshot": "s", "files": [], "state": "queued"}]}),
                     json.dumps({"batches": [{"run": RUN, "snapshot": "s", "state": "maybe",
                                              "files": [{"name": "boost-2027-01-14.jsonl", "sha256": "0" * 64,
                                                         "lines": 2}]}]}),
                     json.dumps({"batches": [{"run": RUN, "snapshot": "s", "state": "queued",
                                              "journal_checked": "something-else",
                                              "files": [{"name": "boost-2027-01-14.jsonl", "sha256": "0" * 64,
                                                         "lines": 2}]}]})):
            with self.subTest(text):
                Path(self.pending + DELIVERED_SUFFIX).write_text(text)
                loop = self.loop()
                with self.assertRaises(DeliveryRecordInvalid):
                    loop.start()
                    loop.step()
                loop.close()
                self.assertEqual(self.types(), [])

    def test_every_batch_is_recorded_as_journal_checked_and_an_earlier_adapters_batch_is_read_unmarked(self):
        # A batch this adapter records ran the journal check of the close window (ADR 0019, amended 2026-10-28); an
        # earlier adapter's carries no mark, is still read, and bounds nothing (loop._journal_fills).
        from delivery import DeliveryRecord, JOURNAL_CHECKED
        record = DeliveryRecord(self.pending + DELIVERED_SUFFIX)
        record.begin({"run": RUN, "snapshot": "legacy", "files": [{"name": "boost-2027-01-13.jsonl",
                                                                  "sha256": "0" * 64, "lines": 1}]})
        record.mark_queued()
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.settle(loop)
        batches = record.load()
        self.assertNotIn("journal_checked", batches[0])
        self.assertEqual(batches[-1]["journal_checked"], JOURNAL_CHECKED)
        self.assertEqual(loop.delivery.journal_checked_snapshots(), frozenset([batches[-1]["snapshot"]]))

    def record_settlement(self, envelope, run="run-a"):
        PendingInput(self.pending).record_run_ended({
            "input": envelope, "refused": relay.RUN_ENDED, "reason": "a fresh run", "run": run,
            "unsent": [], "outbox": [], "at": "2027-01-15T07:30:00+00:00", "session_date": "2027-01-15"})

    def assert_stream_kept(self, loop, ident, provenance, pending):
        """A quiet turn reaches the selected copy and stops there (docs/manual/redelivery.md, "What can go wrong")."""
        def evidence():
            # All saved inputs (including absent files), stream files and the engine log.
            return {p: (p.stat().st_ino, p.stat().st_mtime_ns, p.read_bytes())
                    for p in Path(self.dir.name).rglob("*") if p.is_file()}

        self.assertEqual([e["id"] for e in loop.outbox.load()], [ident])
        before = evidence()
        received, placed = list(self.engine.received), list(self.fake.placed)
        watched = [(loop.outbox, "strike"), (loop.outbox, "strike_all"), (loop.pending, "record_run"),
                   (loop.relay, "exchange"), (loop, "_settled")]
        if loop.delivery is not None:
            tracking = copy.deepcopy(loop.delivery._tracking)
            self.assertIn(ident, tracking["ids"])
            watched.extend([(loop.delivery, "settled"), (loop.delivery, "dropped")])
        with contextlib.ExitStack() as stack:
            spies = {name: stack.enter_context(mock.patch.object(obj, name, wraps=getattr(obj, name)))
                     for obj, name in watched}
            selected = stack.enter_context(mock.patch.object(loop_module, "_next_entry", wraps=loop_module._next_entry))
            if pending:
                stack.enter_context(mock.patch.object(loop_module, "_pending_there", return_value=True))
            try:
                loop.step()
            except OutboxInvalid as err:
                self.assertIs(type(err), OutboxInvalid)
                message = str(err)
            else:
                spies["strike"].assert_called_once_with(ident)
                spies["_settled"].assert_called_once_with(ident, answered=False)
                self.assertEqual(loop.outbox.load(), [])
                self.fail(f"{ident!r} struck and settled with answered=False instead of OutboxInvalid")
        selected.assert_called_once()
        self.assertEqual(selected.call_args.args[0][0]["id"], ident)
        for spy in spies.values():
            spy.assert_not_called()
        self.assertEqual(evidence(), before)
        self.assertEqual(self.engine.received, received)
        self.assertEqual(self.fake.placed, placed)
        if loop.delivery is not None:
            self.assertEqual(loop.delivery._tracking, tracking)
        reason = "is no market-data copy" if provenance else "differs from .run-ended"
        summary = f"outbox {relay._shown_id(ident)} {reason}, kept unsent: "
        self.assertLessEqual(len(summary), 120)
        warning = outbox_guard._CHECK_PENDING + " " if pending else ""
        stop = outbox_guard._do_not_edit(loop.pending, loop.outbox, loop.delivery)
        self.assertEqual(message, summary + warning + stop)
        self.assertIn(loop.outbox.path, stop)
        self.assertIn(loop.pending.run_ended_path, stop)
        self.assertNotIn("resolve --run-ended", message)
        self.assertNotIn(ACCOUNT, message)
        self.assertNotIn("\n", message)
        if "\n" in ident:
            self.assertIn("\\n", summary)
        self.assertIn(summary + warning.rstrip(), ("adapter stopped: OutboxInvalid: " + message)[:300])

    def test_a_market_data_copy_under_a_settled_id_with_a_changed_close_stops_the_adapter(self):
        # The three bar views and history as the encoder writes them (adapter/marketdata/encode.py).
        bar, close = session_envelopes([FRIDAY])
        views = {"raw": "raw", "split_adjusted": "split-adjusted", "adjusted": "split-and-dividend-adjusted"}
        prices = {key: dict(view=label, open=400.0, high=402.0, low=399.5, close=400.5, volume=1000.0)
                  for key, label in views.items()}
        base = "2027-01-12"
        bar = _envelope(*kinds.BAR, bar["id"], bar["event_time"],
                        dict(bar["payload"], adjusted_base=base, **prices), 1)
        history = _envelope(*kinds.HISTORY, f"marketdata:history:SPY:{FRIDAY}", bar["event_time"],
                            dict(instrument_id="SPY", session=str(FRIDAY), adjusted_base=base,
                                 closes=[dict(session=str(FRIDAY), close=400.5)]), 1)
        old_config = {"configuration_hash": "sha256:" + "2" * 64}
        old_rules = {"strategy_version": "target-weight-boost/0.9.0"}

        def earlier(envelope, **fields):
            return dict(envelope, correlation_id="run-a", sequence=7, recorded_at="2027-01-14T22:06:00Z", **fields)

        def changed(envelope, **fields):
            return _envelope(envelope["type"], envelope["schema_version"], envelope["id"], envelope["event_time"],
                             dict(envelope["payload"], **fields), envelope["sequence"])

        def refuse(name, queued, settled, *, fresh=True, provenance=False, tracked=False, pending=False):
            with self.subTest(variant=name):
                self.setUp()
                self.record_settlement(settled)
                loop = self.loop(streams=tracked)
                if fresh:
                    # Check the entire new file against the new run. Damaged saved copies bypass fresh ingress.
                    lines = [bar, queued] if queued["type"] == CLOSED else [queued, close]
                    path = write_stream(self.folder, FRIDAY, lines)
                    stream = read_stream(str(path), RUN, self.engine.configuration_hash, self.engine.strategy_version)
                    queued = next(e for e in stream.envelopes if e["id"] == queued["id"])
                    if tracked:
                        loop.delivery.record.begin({"run": RUN, "snapshot": "snapshot",
                                                    "files": [{"name": stream.name, "sha256": stream.sha256,
                                                               "lines": len(lines)}]})
                        loop.delivery.record.mark_queued()
                loop.outbox.append(dict(id=queued["id"], event_type=queued["type"], event_time=queued["event_time"],
                                        schema_version=queued["schema_version"], payload=queued["payload"],
                                        envelope=queued))
                if not relay._is_text(queued.get("correlation_id")):
                    self.assertFalse(loop._is_settled_copy(loop.outbox.load()[0], settled))
                    self.assert_drop_refused(loop, page="correlation_id")
                    return
                loop.start()
                self.assert_stream_kept(loop, queued["id"], provenance, pending)
                if tracked:
                    loop.close()
                    again = self.loop()
                    again.start()
                    self.assert_stream_kept(again, queued["id"], provenance, pending)

        corrected = changed(bar, **{key: dict(view, close=401.0) for key, view in prices.items()})
        for name, identity in (("same", {}), ("configuration", old_config), ("rules", old_rules),
                               ("both", dict(old_config, **old_rules))):
            refuse("corrected close " + name, corrected, earlier(bar, **identity))
        for key, view in prices.items():
            refuse(key + " close", changed(bar, **{key: dict(view, close=401.0)}), earlier(bar))
        refuse("tracked and restarted", corrected, earlier(bar), tracked=True)
        refuse("volume", changed(bar, raw=dict(prices["raw"], volume=999.0)), earlier(bar))
        refuse("adjusted_base", changed(bar, adjusted_base="2027-01-11"), earlier(bar))
        refuse("new warm_up_start", changed(bar, adjusted_base="2027-01-11",
                                            adjusted=dict(prices["adjusted"], close=401.0)), earlier(bar, **old_config))
        refuse("history closes", changed(history, closes=[dict(session=str(FRIDAY), close=401.0)]), earlier(history))
        instruments = changed(close, instrument_ids=["IEF", "SPY"])
        refuse("instrument_ids", instruments, earlier(close))
        refuse("new instruments", instruments, earlier(close, **old_config))
        refuse("history session", history, earlier(history, payload=dict(history["payload"], session=base)))
        refuse("period_end", bar, earlier(bar, payload=dict(bar["payload"], period_end="2027-01-13T21:00:00Z")))
        for name, fields, other in (("false vs zero", {"flag": False}, {"flag": 0}),
                                    ("int vs float", {"n": 1}, {"n": 1.0}), ("absent vs null", {}, {"n": None}),
                                    ("nested sequence", {"sequence": 1}, {"sequence": 2})):
            queued = changed(bar, **fields)
            refuse(name, queued, earlier(queued, payload=dict(bar["payload"], **other)))

        def without(envelope, field):
            return {k: v for k, v in envelope.items() if k != field}

        prior = earlier(bar)
        for field, value in (("event_time", "2027-01-14T21:00:01Z"), ("envelope_version", 2),
                             ("payload_hash", "0" * 64)):
            refuse(field, bar, dict(prior, **{field: value}))
            refuse("missing " + field, bar, without(prior, field))
        refuse("extra settled key", bar, dict(prior, extra=None))
        refuse("extra queued key", dict(bar, extra=None), prior, fresh=False)
        long_id = "bar:" + ACCOUNT + "\n" + "x" * 80
        refuse("masked ID and pending warning", dict(corrected, id=long_id), dict(prior, id=long_id), pending=True)
        refuse("provenance, masked ID and pending warning", dict(bar, id=long_id),
               dict(prior, id=long_id, source="ibkr"), provenance=True, pending=True)

        missing = object()

        def damage(envelope, field, value):
            return without(envelope, field) if value is missing else dict(envelope, **{field: value})

        for value in ("ibkr", "unknown", missing, None):
            q, s = damage(bar, "source", value), damage(prior, "source", value)
            label = "missing" if value is missing else repr(value)
            refuse("queued source " + label, q, prior, fresh=False, provenance=True)
            refuse("settled source " + label, bar, s, provenance=True)
            refuse("both sources " + label, q, s, fresh=False, provenance=True)
        ordinary = without(dict(prior, source="ibkr", type="account.cost", schema_version=1), "correlation_id")
        refuse("ordinary IBKR", bar, ordinary, provenance=True)
        refuse("other type", history, earlier(history, type=kinds.CALENDAR[0]), provenance=True)
        refuse("other version", bar, earlier(bar, schema_version=1), provenance=True)
        refuse("other pair", bar, earlier(bar, type=kinds.HISTORY[0], schema_version=1), provenance=True)
        for field in ("type", "schema_version"):
            refuse("missing " + field, bar, without(prior, field), provenance=True)
        for envelope, kind, version in ((bar, "unknown", 2), (bar, BAR, 1), (bar, BAR, 2.0),
                                        (history, kinds.HISTORY[0], True), (bar, *kinds.MARK)):
            q = dict(envelope, type=kind, schema_version=version)
            refuse(f"both {kind} v{version}", q, earlier(q), fresh=False, provenance=True)
        # The outbox and settlement readers refuse a type that is not text before the drain. The kind
        # check refuses it on its own too, even against a hashed kind table, rather than raise TypeError.
        listed = dict(bar, type=[BAR])
        with mock.patch.object(loop_module.kinds, "KINDS", frozenset(kinds.KINDS)):
            for queued, settled in ((listed, prior), (bar, earlier(listed)), (listed, earlier(listed))):
                with self.subTest(variant="list type", queued=queued["type"], settled=settled["type"]):
                    self.assertIs(loop_module._same_market_data_kind(queued, settled), False)

        for field in ("correlation_id", "recorded_at", "configuration_hash", "strategy_version", "sequence"):
            values = (missing, None, True, 1.0, "1") if field == "sequence" else (missing, None, "", 1)
            for value in values:
                label = field + (" missing" if value is missing else f" {value!r}")
                refuse("queued " + label, damage(bar, field, value), prior, fresh=False)
                refuse("settled " + label, bar, damage(prior, field, value))

    def assert_warm_up_repeats(self, **earlier):
        """The first session is settled twice. Its copies count once each and the next session goes through."""
        self.setUp()
        written = session_envelopes([date(2027, 1, 13), FRIDAY])
        for envelope in written[:2]:
            for run in ("run-a", "run-before-a"):
                self.record_settlement(dict(envelope, **earlier), run)
        write_stream(self.folder, FRIDAY, written)
        loop = self.loop()
        loop.start()
        with mock.patch.object(loop, "_settled", wraps=loop._settled) as settled, \
                mock.patch.object(loop.outbox, "strike", wraps=loop.outbox.strike) as strike, \
                self.assertLogs("ibkr", level="INFO") as logs:
            self.settle(loop)
        for e in written[:2]:
            ident = e["id"]
            self.assertNotIn(ident, [r["id"] for r in self.engine.received])
            self.assertEqual([c for c in strike.call_args_list if c.args[0] == ident], [mock.call(ident)])
            self.assertEqual([c for c in settled.call_args_list if c.args[0] == ident],
                             [mock.call(ident, answered=False)])
        self.assertEqual(self.types(), FIRST + DAY)
        self.assertEqual(self.ids()[-1], written[-1]["id"])
        self.assertEqual(loop.outbox.load(), [])
        outcome = [line for line in logs.output if "outcome=delivered" in line]
        self.assertEqual(len(outcome), 1, outcome)
        self.assertIn("inputs=8 answered=6 struck=2", outcome[0])

    def test_a_fresh_warm_up_that_repeats_settled_market_data_ids_exactly_is_struck_unsent_and_never_stops(self):
        send = dict(correlation_id="run-a", sequence=8, recorded_at="2027-01-14T22:06:00Z")
        for fields in ({}, *({k: v} for k, v in send.items()), send):
            with self.subTest(changed=list(fields)):
                self.assert_warm_up_repeats(**fields)

    def test_a_fresh_run_under_a_new_configuration_repeats_settled_sessions_unsent(self):
        identity = dict(configuration_hash="sha256:" + "2" * 64, strategy_version="target-weight-boost/0.9.0")
        all_five = dict(identity, correlation_id="run-a", sequence=8, recorded_at="2027-01-14T22:06:00Z")
        for fields in ({"configuration_hash": identity["configuration_hash"]},
                       {"strategy_version": identity["strategy_version"]}, identity, all_five):
            with self.subTest(changed=list(fields)):
                self.assert_warm_up_repeats(**fields)

    def test_an_earlier_runs_stream_left_in_the_outbox_is_struck_off_unsent(self):
        # The owner started a fresh run before the last run's stream was
        # sent: the new run's own stream carries its history again.
        loop = self.loop()
        stale = session_envelopes([FRIDAY], run="run-earlier")[0]
        loop.outbox.extend([{"id": stale["id"], "event_type": stale["type"], "schema_version": 2,
                             "event_time": stale["event_time"], "payload": stale["payload"], "envelope": stale}])
        loop.start()
        self.settle(loop)
        self.assertEqual(self.types(), [])
        self.assertEqual(loop.outbox.load(), [])

    def test_an_earlier_runs_batch_a_stop_left_unqueued_is_dropped_and_this_runs_files_go(self):
        # The adapter stopped between recording an earlier run's batch and
        # its outbox write, and the owner then started a fresh run: nothing
        # of that batch was ever recorded or sent, and it is never sent now.
        Path(self.pending + DELIVERED_SUFFIX).write_text(json.dumps({"batches": [{
            "run": "run-earlier", "snapshot": "ibkr:account.broker.snapshot:old", "state": "queuing",
            "files": [{"name": "boost-2027-01-13.jsonl", "sha256": "0" * 64, "lines": 2}]}]}))
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.settle(loop)
        self.assertEqual(self.types(), FIRST + DAY)
        batches = json.loads(Path(self.pending + DELIVERED_SUFFIX).read_text())["batches"]
        self.assertEqual([(b["run"], b["state"]) for b in batches], [("run-earlier", "dropped"), (RUN, "queued")])

    def test_a_payload_that_is_not_finite_json_is_refused(self):
        line = json.dumps(session_envelopes([FRIDAY])[0], separators=(",", ":")).replace('"close":400.5',
                                                                                          '"close":NaN')
        path = self.folder / "boost-{}.jsonl".format(FRIDAY)
        path.write_text(line + "\n")
        loop = self.loop()
        loop.start()
        with self.assertRaises(StreamRefused) as caught:
            self.settle(loop)
        self.assertIn(str(path), str(caught.exception))
        self.assertEqual(self.types(), [])

    # -- one batch, read whole before anything is written ------------------
    def assert_refused_and_nothing_recorded(self, path):
        loop = self.loop()
        try:
            loop.start()
            with self.assertRaises(StreamRefused) as caught:
                self.settle(loop)
        finally:
            loop.close()
        self.assertIn(str(path), str(caught.exception))
        self.assertEqual(self.types(), [])
        self.assertEqual(Outbox(self.pending + ".outbox").load(), [])
        self.assertFalse(Path(self.pending + DELIVERED_SUFFIX).exists(), "nothing of the batch is recorded")
        return caught.exception

    def test_two_files_of_one_session_in_one_batch_are_refused_and_nothing_is_recorded(self):
        envelopes = session_envelopes([FRIDAY])
        write_stream(self.folder, FRIDAY, envelopes)
        copy = write_stream(self.folder, FRIDAY, envelopes, prefix="boost-copy")
        self.assert_refused_and_nothing_recorded(copy)

    def test_files_sharing_an_input_id_in_one_batch_are_refused_before_anything_is_written(self):
        thursday = date(2027, 1, 13)
        first = session_envelopes([thursday])
        write_stream(self.folder, thursday, first)
        second = write_stream(self.folder, FRIDAY, [dict(e, sequence=n) for n, e in enumerate(
            first[:1] + session_envelopes([FRIDAY]), 1)])
        refused = self.assert_refused_and_nothing_recorded(second)
        self.assertIn(first[0]["id"], str(refused))

    def test_a_catch_up_batch_whose_earlier_file_has_a_bar_with_an_unreadable_period_end_is_refused(self):
        # Only the last file's bars give the marks, so the check that a bar's session can be read is made on every
        # file's own read (ADR 0015, fail closed).
        thursday = date(2027, 1, 13)
        first = session_envelopes([thursday])
        bar = dict(first[0]["payload"], period_end="9999-12-31T23:59:59-23:59")
        first[0] = dict(first[0], payload=bar, payload_hash=hashlib.sha256(
            json.dumps(bar, separators=(",", ":")).encode()).hexdigest())
        earlier = write_stream(self.folder, thursday, first)
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        refused = self.assert_refused_and_nothing_recorded(earlier)
        self.assertIn("its bar {} has a period_end that cannot be read".format(first[0]["id"]), str(refused))

    def test_a_file_whose_name_is_not_the_session_its_content_closes_is_refused(self):
        cases = {
            "it closes another session": session_envelopes([date(2027, 1, 13)]),
            "it does not end with a session's close": session_envelopes([FRIDAY])[:1],
            "its close has no period_end that can be read": session_envelopes([FRIDAY])[:1] + [_envelope(
                CLOSED, 1, "marketdata:session-closed:2027-01-14", "2027-01-14T21:00:00Z",
                {"period_end": "Friday", "instrument_ids": ["SPY"]}, sequence=2)],
        }
        for why, envelopes in cases.items():
            with self.subTest(why):
                for p in self.folder.iterdir():
                    p.unlink()
                Path(self.pending + DELIVERED_SUFFIX).unlink(missing_ok=True)
                path = write_stream(self.folder, FRIDAY, envelopes)
                self.assert_refused_and_nothing_recorded(path)

    def test_an_event_type_schema_version_or_source_the_data_job_does_not_write_is_refused(self):
        good = session_envelopes([FRIDAY])
        cases = {
            "an unknown type": dict(good[0], type="market.bar.unknown"),
            "an unknown schema version": dict(good[0], schema_version=999),
            "another type's version": dict(good[1], schema_version=2),
            "another source": dict(good[0], source="ibkr"),
        }
        for why, line in cases.items():
            with self.subTest(why):
                for p in self.folder.iterdir():
                    p.unlink()
                envelopes = [line, good[1]] if line["id"] == good[0]["id"] else [good[0], line]
                path = write_stream(self.folder, FRIDAY, envelopes)
                self.assert_refused_and_nothing_recorded(path)

    # -- the snapshot's time against its trigger's ----------------------------
    def test_every_stream_input_is_recorded_at_its_send_time_never_before_its_snapshot(self):
        # The data job wrote the file at 22:05 UTC; IBKR's clock reads the
        # snapshot at 08:00 UTC the next day, and the adapter sends at 08:30.
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        sending = datetime(2027, 1, 15, 8, 30, tzinfo=timezone.utc)
        loop = self.loop(now=sending)
        loop.start()
        self.settle(loop)
        sent = self.engine.inputs()
        self.assertEqual(self.types(), FIRST + DAY)
        self.assertEqual([e["recorded_at"] for e in sent], ["2027-01-15T08:30:00Z"] * 6)
        as_of = self.brokers()[0]["payload"]["as_of"]
        for e in sent[2:]:
            self.assertLessEqual(as_of, e["recorded_at"], "the snapshot is never after the input it serves")

    # -- an earlier run's batch ---------------------------------------------
    def queue_unsent(self, count=6):
        """This run's batch recorded in the outbox, and the adapter stopped before sending any of it."""
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY], run=self.folder.name))
        loop = self.loop()
        loop.start()
        with mock.patch.object(AdapterLoop, "_drain"):
            loop.step()
        loop.close()
        self.assertEqual(len(loop.outbox.load()), count)

    def fresh_run(self, name="run-b"):
        """A fresh run after this one: its own Run approval, so its own identity, and its warm-up's folder."""
        log = str(Path(self.dir.name) / (name + ".log"))
        engine = LoggedEngine(log)
        approve(engine, self.engine_log)
        write_stream(self.streams / name, FRIDAY, session_envelopes([FRIDAY], run=name))
        return log, engine

    def test_drop_message_reports_only_the_delivery_record(self):
        self.queue_unsent()
        loop = self.loop()
        before = loop.outbox.load()
        with self.assertLogs("ibkr", level="INFO") as journal:
            loop.delivery.dropped(RUN)
        self.assertEqual(self.records(), [(RUN, "dropped")])
        self.assertEqual(loop.outbox.load(), before)
        message = "\n".join(journal.output)
        self.assertNotIn("struck off unsent", message)
        self.assertIn(f"stream batch of run {json.dumps(RUN)} marked dropped", message)

    def test_tracked_drop_masks_and_quotes_the_run_on_each_line(self):
        for run, shown in MASKED_RUNS:
            with self.subTest(run=run):
                self.setUp(run)
                self.queue_unsent()
                deliverer = self.loop().delivery
                deliverer.resume()
                with self.assertLogs("ibkr", level="INFO") as journal:
                    deliverer.dropped(run)
                outcome, marked = [record.getMessage() for record in journal.records]
                with self.subTest(line="outcome"):
                    self.assertIn(f"outcome=dropped reason=the engine now runs another run, so run {shown} "
                                  "gets it again if resumed", outcome)
                    self.assertEqual(outcome.splitlines(), [outcome])
                with self.subTest(line="marked"):
                    self.assertEqual(marked, f"ibkr stream batch of run {shown} marked dropped, so a resumed run "
                                     f"{shown} gets its files again")

    def test_prior_batch_strike_masks_and_quotes_both_runs(self):
        for (prior, shown), (running, current) in zip(MASKED_RUNS, reversed(MASKED_RUNS)):
            with self.subTest(prior=prior):
                self.setUp(prior)
                self.queue_unsent()
                log, engine = self.fresh_run(running)
                fresh = self.loop(engine=engine, engine_log=log)
                with self.assertLogs("ibkr", level="INFO") as journal:
                    fresh.start()
                    self.settle(fresh)
                self.assertEqual([r.getMessage() for r in journal.records if "struck off unsent" in r.getMessage()],
                                 [f"ibkr stream batch of run {shown} (6 inputs) struck off unsent: "
                                  f"the engine now runs {current}"])

    def test_prior_batch_completion_logged_only_after_strike(self):
        self.queue_unsent()
        log, engine = self.fresh_run()
        fresh = self.loop(engine=engine, engine_log=log)
        earlier = [e["id"] for e in fresh.outbox.load()]
        strike_all = fresh.outbox.strike_all
        completion = f"stream batch of run {json.dumps(RUN)} ({len(earlier)} inputs) struck off unsent"
        strikes = []

        def strike(ids):
            strike_all(ids)
            if ids == earlier:
                self.assertEqual(self.records(), [(RUN, "dropped")])
                self.assertNotIn(completion, "\n".join(journal.output))
                strikes.append(ids)

        with self.assertLogs("ibkr", level="INFO") as journal, mock.patch.object(fresh.outbox, "strike_all", strike):
            fresh.start()
            self.settle(fresh)
        self.assertEqual(strikes, [earlier])
        self.assertEqual("\n".join(journal.output).count(completion), 1)

    def test_an_earlier_runs_whole_batch_left_in_the_outbox_never_reaches_a_fresh_run(self):
        self.queue_unsent()
        log, engine = self.fresh_run()
        fresh = self.loop(engine=engine, engine_log=log)
        fresh.start()
        self.settle(fresh)
        sent = engine.inputs()[1:]  # after its Run approval
        self.assertEqual([e["type"] for e in sent], FIRST + DAY)
        self.assertEqual([e["id"] for e in sent if e["source"] == "marketdata"],
                         ["marketdata:bar:SPY:2027-01-14", "marketdata:session-closed:2027-01-14"])
        self.assertEqual(len(engine.inputs(BROKER_SNAPSHOT_TYPE)), 1, "only the fresh run's own snapshot")
        self.assertEqual(self.types(), [], "nothing reached the earlier run either")
        self.assertEqual(fresh.outbox.load(), [])

    def test_a_resumed_run_gets_the_files_a_fresh_run_struck_off_unsent(self):
        self.queue_unsent()
        log, engine = self.fresh_run()
        fresh = self.loop(engine=engine, engine_log=log)
        fresh.start()
        self.settle(fresh)
        fresh.close()
        resumed = self.loop()
        resumed.start()
        self.settle(resumed)
        self.assert_day_once(self.engine, 3)
        batches = json.loads(Path(self.pending + DELIVERED_SUFFIX).read_text())["batches"]
        self.assertEqual([(b["run"], b["state"]) for b in batches],
                         [(RUN, "dropped"), ("run-b", "queued"), (RUN, "queued")])

    def test_a_resumed_run_gets_the_files_of_its_batch_a_fresh_run_dropped_unqueued(self):
        earlier = "run-earlier"
        path = write_stream(self.streams / earlier, date(2027, 1, 13), session_envelopes([date(2027, 1, 13)],
                                                                                           run=earlier))
        Path(self.pending + DELIVERED_SUFFIX).write_text(json.dumps({"batches": [{
            "run": earlier, "snapshot": "ibkr:account.broker.snapshot:old", "state": "queuing",
            "files": [{"name": path.name, "sha256": hashlib.sha256(path.read_bytes()).hexdigest(), "lines": 2}]}]}))
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.settle(loop)
        loop.close()
        log = str(Path(self.dir.name) / (earlier + ".log"))
        # The earlier run: another as-of time, so another identity.
        engine = LoggedEngine(log, started_at="2027-01-13T13:30:00Z", approval=FIRST_RUN)
        # The earlier run reads its batch, through the 13th, before the next
        # session (the 14th) closes, so the batch is not held for its file.
        self.fake.server_time = int(datetime(2027, 1, 13, 22, 5, tzinfo=timezone.utc).timestamp())
        resumed = self.loop(engine=engine, engine_log=log)
        resumed.start()
        self.settle(resumed)
        self.assertEqual([e["type"] for e in engine.inputs()], FIRST + DAY)
        self.assertEqual(engine.inputs()[3]["id"], "marketdata:bar:SPY:2027-01-13")

    # -- a crash resume and a fresh run ------------------------------------
    def crash_resume(self, name="run-c"):
        """The crashed run resumed (engine -resume) under a new TI_RUN: a new log holding the crashed log's copy."""
        log = str(Path(self.dir.name) / (name + ".log"))
        return log, LoggedEngine.resumed(self.engine_log, log)

    def records(self):
        return [(b["run"], b["state"]) for b in json.loads(Path(self.pending + DELIVERED_SUFFIX).read_text())["batches"]]

    def test_a_crash_resume_keeps_the_saved_batch_and_delivers_the_rest_of_it_once(self):
        write_stream(self.folder, FRIDAY, session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY]))

        class StopsAtThird:
            def __init__(self, engine):
                self.engine, self.n = engine, 0

            def __call__(self):
                return self

            def decide(self, envelope):
                self.n += 1
                if self.n >= 3:
                    raise EngineUnavailable("synthetic: the engine crashed")
                return self.engine.decide(envelope)
        loop = self.loop(engine=StopsAtThird(self.engine))
        loop.start()
        with self.assertRaises(EngineUnavailable):
            self.settle(loop)
        loop.close()
        self.assertEqual(self.types(), HEAD, "the account and broker snapshots")
        self.assertEqual(PendingInput(self.pending).load()["type"], RECONCILIATION, "R pending and queued")
        log, engine = self.crash_resume()
        reads = len(self.fake.called("req_mkt_data"))
        # On a copied log: the copy commits A and B without R, so the
        # resumed run's start stops for a person.
        self.assert_unpaired_stop(self.loop(engine=engine, engine_log=log), engine)
        self.assertEqual(len(self.fake.called("req_mkt_data")), reads, "no new reading")
        self.assertEqual(self.records(), [(RUN, "queued")], "the batch is kept for a person, never dropped")

    def test_a_crash_resume_after_every_input_was_committed_sends_nothing_again(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))

        class CrashesAfterTheLast:
            def __init__(self, engine):
                self.engine, self.n = engine, 0

            def __call__(self):
                return self

            def decide(self, envelope):
                self.n += 1
                if self.n > len(FIRST + DAY):
                    raise EngineUnavailable("synthetic: the engine is down")
                reply = self.engine.decide(envelope)
                if self.n == len(FIRST + DAY):
                    raise EngineUnavailable("synthetic: the engine crashed after committing, before replying")
                return reply
        loop = self.loop(engine=CrashesAfterTheLast(self.engine))
        loop.start()
        with self.assertRaises(EngineUnavailable):
            self.settle(loop)
        loop.close()
        self.assertEqual(self.types(), FIRST + DAY)
        self.assertEqual(len(loop.outbox.load()), 1, "the close is committed but not yet struck off")
        log, engine = self.crash_resume()
        reads = len(self.fake.called("req_mkt_data"))
        resumed = self.loop(engine=engine, engine_log=log)
        resumed.start()
        self.settle(resumed)
        # Only the resume's reconciliation, against the copied book, is new.
        self.assertEqual([e["type"] for e in engine.inputs()], [RECONCILIATION], "nothing is committed twice")
        self.assertEqual([e["id"] for e in engine.received][:1], ["marketdata:session-closed:2027-01-14"],
                         "only the input awaiting its reply is asked for again, answered from the copied log")
        self.assertEqual(len(self.fake.called("req_mkt_data")), reads, "no new snapshot")
        self.assertEqual(resumed.outbox.load(), [])
        self.assertEqual(self.records(), [(RUN, "queued")])
        # The next day's file goes to the resumed run from the same folder.
        write_stream(self.folder, date(2027, 1, 15), session_envelopes([date(2027, 1, 15)]))
        self.settle(resumed)
        self.assertEqual([e["type"] for e in engine.inputs()], [RECONCILIATION] + LATER + DAY)
        self.assertEqual(self.records(), [(RUN, "queued"), (RUN, "queued")])

    def test_a_fresh_run_drops_the_earlier_runs_batch_and_needs_its_own_warm_up_folder(self):
        self.queue_unsent()
        log = str(Path(self.dir.name) / "run-b.log")
        # A fresh run after the owner's approval: a new identity.
        engine = LoggedEngine(log, started_at="2027-01-15T13:30:00Z", approval=FIRST_RUN)
        fresh = self.loop(engine=engine, engine_log=log)
        with self.assertRaises(StreamRefused) as caught:
            fresh.start()
        self.assertIn(str(self.streams / "run-b"), str(caught.exception))
        fresh.close()
        write_stream(self.streams / "run-b", FRIDAY, session_envelopes([FRIDAY], run="run-b"))
        fresh = self.loop(engine=engine, engine_log=log)
        fresh.start()
        self.settle(fresh)
        self.assertEqual([e["type"] for e in engine.inputs()], FIRST + DAY)
        self.assertEqual(self.types(), [])
        self.assertEqual(self.records(), [(RUN, "dropped"), ("run-b", "queued")])

    def test_a_log_beside_another_stream_folder_that_cannot_be_read_stops_the_start_with_a_warning(self):
        (self.streams / "run-x").mkdir()
        Path(self.dir.name, "run-x.log").write_text("not a durable log\n")
        loop = self.loop()
        with self.assertLogs("ibkr", level="WARNING") as logs, self.assertRaises(StreamRefused) as caught:
            loop.start()
        self.assertIn(str(self.streams / "run-x"), "\n".join(logs.output))
        self.assertIn("cannot be matched to any run", str(caught.exception))

    def test_two_stream_folders_of_one_run_stop_the_start(self):
        log, _ = self.crash_resume()
        other = str(Path(self.dir.name) / "run-d.log")
        Path(other).write_bytes(Path(self.engine_log).read_bytes())
        (self.streams / "run-d").mkdir()
        loop = self.loop(engine_log=log)
        with self.assertRaises(StreamRefused) as caught:
            loop.start()
        self.assertIn(str(self.folder), str(caught.exception))
        self.assertIn(str(self.streams / "run-d"), str(caught.exception))

    def test_a_resume_with_a_folder_of_its_own_name_and_the_first_runs_stops_the_start(self):
        commit(self.engine, "input-2")
        log, _ = self.crash_resume()
        (self.streams / "run-c").mkdir()
        loop = self.loop(engine_log=log)
        with self.assertRaises(StreamRefused) as caught:
            loop.start()
        self.assertIn(str(self.folder), str(caught.exception))
        self.assertIn(str(self.streams / "run-c"), str(caught.exception))

    def test_an_unapproved_second_start_of_the_first_run_never_takes_its_folder(self):
        # A first run started without an approval (a dry run's), named by its
        # configuration and as-of time.
        Path(self.engine_log).unlink()
        self.engine = LoggedEngine(self.engine_log)
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.settle(loop)
        loop.close()
        # The same configuration and as-of time, no Run approval: not a
        # resume (its log holds no copy of the first run's inputs).
        log = str(Path(self.dir.name) / "run-b.log")
        engine = LoggedEngine(log)
        again = self.loop(engine=engine, engine_log=log)
        with self.assertRaises(StreamRefused) as caught:
            again.start()
        self.assertIn(self.engine_log, str(caught.exception))
        self.assertIn(log, str(caught.exception))
        self.assertEqual(engine.inputs(), [])

    def test_the_folder_is_found_from_the_log_only_once_the_engine_listens_after_its_copy(self):
        # An approved fresh run crashed; its resume is still copying its log.
        first, _ = self.fresh_run()
        log = str(Path(self.dir.name) / "run-c.log")
        engine = LoggedEngine.resumed(first, log)
        whole = Path(log).read_bytes()
        # engine -resume is still copying: only the configuration so far.
        Path(log).write_bytes(b"".join(whole.splitlines(keepends=True)[:3]))

        class CopiesThenListens:
            def __call__(self):
                Path(log).write_bytes(whole)
                return engine()
        loop = self.loop(engine=CopiesThenListens(), engine_log=log)
        loop.start()
        self.settle(loop)
        self.assertEqual(loop.delivery.run, "run-b")
        self.assertEqual([e["type"] for e in engine.inputs()], FIRST + DAY)
        self.assertFalse((self.streams / "run-c").exists())

    # -- the account read the snapshot is made from -----------------------
    def test_a_partial_account_read_is_read_again_and_never_delivered_as_the_snapshot(self):
        class PartialOnce(FakeTWS):
            reads = 0

            def req_account_updates(self, subscribe, account_id):
                # The second read (the first is the start's reconciliation)
                # times out: IBKR never ends the account values.
                self.reads += subscribe
                self.end_summary = self.reads != 2
                super().req_account_updates(subscribe, account_id)
        fake = PartialOnce()
        fake.summary, fake.positions, fake.marks = self.fake.summary, self.fake.positions, self.fake.marks
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop(fake=fake)
        loop.start()
        self.settle(loop)
        self.assertEqual(self.types(), FIRST + DAY)
        self.assertEqual(self.brokers()[0]["payload"]["unreadable"], [])
        # The start's reconciliation and the partial read; its values never
        # ended (their end carries no request ID), so the link is made again
        # and reconciled (the third), then a complete read and the read
        # after the marks that confirms nothing changed.
        self.assertEqual(fake.reads, 5)
        self.assertEqual(len(fake.called("connect")), 2)

    def test_an_account_read_that_stays_partial_stops_for_a_person_and_records_nothing(self):
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.fake.end_summary = False
        import delivery
        # The values never end: the link is made again and its reconcile
        # finds them unread too, so with an order due the adapter stops
        # (ADR 0025, amended 2026-12-14; with none it waits).
        with mock.patch.object(loop, "_order_due", return_value="an input awaits the engine's reply"), \
                self.assertRaises((getattr(delivery, "SnapshotRefused", StreamRefused), ReconcileIncomplete)) as caught:
            self.settle(loop)
        self.assertIn("net-liquidation", str(caught.exception))
        self.assertEqual(self.types(), [])
        self.assertEqual(loop.outbox.load(), [])
        self.assertFalse(Path(self.pending + DELIVERED_SUFFIX).exists())

    def test_the_reconcile_and_both_snapshot_reads_on_one_connection_are_complete_and_delivered(self):
        # The server's dry-run start of 2026-10-25, after a fresh IB Gateway
        # restart: the reconcile's account summary and the snapshot's first
        # were answered, and every later one on the connection was refused
        # with error 322 for minutes, although each had been cancelled (the
        # fake gateway answers two summaries a connection, as IB Gateway
        # 10.50 did), so the adapter stopped (SnapshotRefused). The balances
        # never depend on IBKR honouring a cancel (ADR 0019: a fresh reading).
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.settle(loop)
        self.assertEqual(self.types(), FIRST + DAY)
        self.assertEqual(self.brokers()[0]["payload"]["unreadable"], [])
        self.assertEqual(self.fake.called("connect"), [self.fake.calls[0]], "one connection throughout")

    def test_the_snapshots_attempts_are_spaced_and_each_logs_why_the_summary_was_not_read(self):
        class Timed(FakeTWS):
            asked_at = []

            def req_account_updates(self, subscribe, account_id):
                if subscribe:
                    self.asked_at.append(self.clock())
                super().req_account_updates(subscribe, account_id)
        fake = Timed()
        fake.summary, fake.positions, fake.marks = self.fake.summary, self.fake.positions, self.fake.marks
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop(fake=fake)
        fake.clock = loop._monotonic
        loop.start()
        fake.summary = [row for row in fake.summary if row[1] != "ExcessLiquidity"]
        import delivery
        with self.assertLogs("ibkr", level="INFO") as logs, \
                self.assertRaises(getattr(delivery, "SnapshotRefused", StreamRefused)) as caught:
            self.settle(loop)
        attempts = fake.asked_at[1:]  # the first is the start's reconcile
        gaps = [later - earlier for earlier, later in zip(attempts, attempts[1:])]
        self.assertEqual(len(attempts), 4, attempts)
        for gap, wait in zip(gaps, (5, 15, 30)):
            self.assertGreaterEqual(gap, wait, gaps)
        self.assertLessEqual(attempts[-1] - attempts[0], 60, "the stated total")
        self.assertIn("ExcessLiquidity missing", "\n".join(o for o in logs.output if "read again" in o))
        self.assertIn("ExcessLiquidity missing", str(caught.exception))

    def test_a_link_lost_and_restored_during_the_reconciles_account_read_reconciles_again(self):
        # Gateway loses IBKR's servers and restores the same socket while
        # the start's reconcile downloads the account values, and an order
        # placed by hand executes meanwhile: the reconcile's orders and
        # executions, read before the outage, are not matched with an
        # account read after it; the restored link is reconciled again from
        # fresh reads, which find the execution (ADR 0025 point 5).
        ask, fired = self.fake.req_account_updates, []

        def with_outage(subscribe, account_id):
            if subscribe and not fired:
                fired.append(True)
                self.fake.executions.append((contract(), execution(exec_id="0000beef.h.01.01", order_id=0,
                                                                   perm_id=777, order_ref="", client_id=0)))
                self.fake.callbacks.error(-1, 1100, "Connectivity between IB and Trader Workstation has been lost.")
                self.fake.callbacks.error(-1, 1101, "Connectivity between IB and Trader Workstation has been "
                                                    "restored - data lost.")
            ask(subscribe, account_id)
        self.fake.req_account_updates = with_outage
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        with self.assertRaises(ReconcileMismatch) as caught:
            loop.start()
            self.settle(loop)
        self.assertEqual(fired, [True])
        self.assertIn("0000beef.h.01.01", str(caught.exception))
        self.assertEqual(self.types(), [])

    def test_a_link_restored_while_the_reconcile_pumps_the_open_orders_quiet_reconciles_again(self):
        # The account read was complete and unchanged; then, while the
        # reconcile pumps the open orders quiet after it, Gateway reports
        # its link to IBKR's servers restored with data lost (1101), a loss
        # the reads never saw begin, and an order placed by hand executed
        # during it. The link is connected throughout the pump (an 1100
        # there stops it at once, NotConnected), so only the link's change
        # of state shows the outage: the orders, executions and account
        # read before it are not matched, and the link is reconciled again
        # from fresh reads, which find the execution (ADR 0025 point 5;
        # ADR 0019: one cutoff).
        import loop as loop_module
        from connection import Connection
        armed, fired = [], []
        read_account, resync = loop_module.read_account, Connection.resync_open_orders

        def read_then_arm(conn):
            reading = read_account(conn)
            armed.append(True)
            return reading

        def resync_with_an_outage(conn):
            if armed and not fired:
                fired.append(True)
                self.fake.executions.append((contract(), execution(exec_id="0000beef.h.01.02", order_id=0,
                                                                   perm_id=778, order_ref="", client_id=0)))
                self.fake.callbacks.error(-1, 1101, "Connectivity between IB and Trader Workstation has been "
                                                    "restored - data lost.")
            return resync(conn)
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        with mock.patch.object(loop_module, "read_account", read_then_arm), \
                mock.patch.object(Connection, "resync_open_orders", resync_with_an_outage), \
                self.assertRaises(ReconcileMismatch) as caught:
            loop.start()
            self.settle(loop)
        self.assertEqual(fired, [True], "the restoration came while the reconcile pumped the open orders quiet")
        self.assertIn("0000beef.h.01.02", str(caught.exception))
        self.assertEqual(self.types(), [])

    def place_and_short_the_next_values(self, fill):
        """The day's order is placed and accepted; the next day's first account values lack a balance, fill at the wait after."""
        self.place_the_days_order()
        loop = self.loop(now=self.ibkr_clock())
        loop.start()
        self.settle(loop)
        self.assertEqual(len(self.fake.placed), 1)
        snapshots = self.types().count(BROKER_SNAPSHOT_TYPE)

        waits = []

        def filled():
            waits.append(True)
            fill()
            self.fake.positions = [(ACCOUNT, contract(), Decimal("156"), 312.5)]
        self.fake.omit_next = "ExcessLiquidity"
        self.fake.after_refusal = filled
        write_stream(self.folder, date(2027, 1, 15), session_envelopes([date(2027, 1, 15)]))
        with self.assertLogs("ibkr", level="INFO") as logs:
            self.settle(loop)
        self.assertEqual(waits, [True], "the fill came during the wait after the refusal")
        self.assertIn("ibkr broker snapshot read again (attempt 1 of", "\n".join(logs.output))
        types = self.types()
        later = [n for n, t in enumerate(types) if t == BROKER_SNAPSHOT_TYPE][snapshots:]
        self.assertEqual(len(later), 1, "one snapshot for the day")
        self.assertLess(types.index(FILL_TYPE), later[0], "the fill is journalled before the snapshot")
        self.assertEqual(self.engine.inputs()[later[0]]["payload"]["positions"][0]["quantity"], 156,
                         "the snapshot was read again after the fill, so it holds it")

    def day_fill(self):
        self.fake.fill(7, shares="9", price=401.25, exec_id="0001f4e8.t.01.01", cum_qty="9",
                       time="20270114 15:59:00 US/Eastern")

    def test_a_fill_during_the_wait_between_snapshot_attempts_is_journalled_before_the_snapshot(self):
        # A first attempt left a balance unread, and a fill arrives during
        # the 5 s wait before the next.
        self.place_and_short_the_next_values(self.day_fill)

    def test_the_snapshots_stop_states_the_time_its_attempts_took(self):
        # IBKR's values lack a balance every time: the attempts take the
        # 50 s of waits between them and the reads' own time.
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.start()
        self.fake.summary = [row for row in self.fake.summary if row[1] != "ExcessLiquidity"]
        started = loop._monotonic()
        with self.assertRaises(SnapshotRefused) as caught:
            self.settle(loop)
        took = loop._monotonic() - started
        self.assertGreaterEqual(took, 50)
        self.assertIn("over {:.0f} seconds".format(took), str(caught.exception))

    def test_a_position_naming_no_account_after_the_close_delivers_nothing_and_stops_for_a_person(self):
        # ADR 0019: the positions are a component IBKR did not give, so the attempts are bounded and the stop says why.
        for account in ("", None):
            with self.subTest(account=account):
                self.setUp()
                write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
                loop = self.loop()
                loop.start()
                self.fake.positions = list(self.fake.positions) + [(account, contract(con_id=8314, symbol="IEF"),
                                                                    Decimal("9"), 1.0)]
                with self.assertRaises(SnapshotRefused) as caught:
                    self.settle(loop)
                self.assertIn("in 4 attempts", str(caught.exception))
                self.assertIn("names no account", str(caught.exception))
                self.assertEqual((self.types(), loop.outbox.load()), ([], []))

    # -- the broker's reports and the stream --------------------------------
    def place_the_days_order(self):
        """FRIDAY's close releases the paper order; IBKR accepts it."""
        released = json.loads((tests_dir / "testdata" / "paper_released.json").read_text())
        self.engine.decisions = {"marketdata:session-closed:{}".format(FRIDAY): [{"type": RELEASED,
                                                                               "payload": released}]}
        self.fake.on_place = self.fake.accept
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))

    def test_a_fill_during_the_snapshots_reads_makes_the_adapter_read_the_account_again(self):
        class FillsDuringMarks(FakeTWS):
            fill_next = False

            def req_mkt_data(self, req_id, contract_):
                if self.fill_next:
                    self.fill_next = False
                    self.fill(7, shares="9", price=401.25, exec_id="0001f4e8.t.01.01", cum_qty="9",
                              time="20270114 15:59:00 US/Eastern")
                    self.positions = [(ACCOUNT, contract(), Decimal("156"), 312.5)]
                super().req_mkt_data(req_id, contract_)
        fake = FillsDuringMarks()
        fake.summary, fake.positions, fake.marks = self.fake.summary, self.fake.positions, self.fake.marks
        self.fake = fake
        self.place_the_days_order()
        loop = self.loop(fake=fake, now=self.ibkr_clock(fake))
        loop.start()
        self.settle(loop)
        self.assertEqual(len(fake.placed), 1)
        fake.fill_next = True
        write_stream(self.folder, date(2027, 1, 15), session_envelopes([date(2027, 1, 15)]))
        self.settle(loop)
        types = self.types()
        second = [n for n, t in enumerate(types) if t == BROKER_SNAPSHOT_TYPE][1]
        self.assertLess(types.index(FILL_TYPE), second, "the fill is journalled before the snapshot")
        self.assertEqual(self.engine.inputs()[second]["payload"]["positions"][0]["quantity"], 156,
                         "the snapshot was read again after the fill, so it holds it")

    def test_a_snapshot_overtaken_by_reports_on_every_attempt_waits_for_the_next_step(self):
        class FillsDuringEveryMark(FakeTWS):
            fills = 0

            def req_mkt_data(self, req_id, contract_):
                # One fill during every attempt's marks: two shares of the
                # nine each time, so every attempt is overtaken.
                if 0 < self.fills <= BROKER_SNAPSHOT_ATTEMPTS:
                    n = self.fills
                    self.fills += 1
                    self.fill(7, shares="2", price=401.25, exec_id="0001f4e8.t.0{}.01".format(n), cum_qty=str(2 * n),
                              time="20270114 15:59:00 US/Eastern")
                super().req_mkt_data(req_id, contract_)
        fake = FillsDuringEveryMark()
        fake.summary, fake.positions, fake.marks = self.fake.summary, self.fake.positions, self.fake.marks
        self.fake = fake
        self.place_the_days_order()
        loop = self.loop(fake=fake, now=self.ibkr_clock(fake))
        loop.start()
        self.settle(loop)
        fake.fills = 1
        write_stream(self.folder, date(2027, 1, 15), session_envelopes([date(2027, 1, 15)]))
        loop.step()
        self.assertEqual(self.types().count(BROKER_SNAPSHOT_TYPE), 1, "no snapshot overtaken by a fill is sent")
        self.assertEqual(self.types().count(FILL_TYPE), BROKER_SNAPSHOT_ATTEMPTS)
        self.settle(loop)
        self.assertEqual(self.types()[-6:], LATER + DAY)

    def test_no_snapshot_is_taken_while_an_execution_awaits_its_commission(self):
        self.place_the_days_order()
        loop = self.loop(now=self.ibkr_clock())
        loop.start()
        self.settle(loop)
        self.fake.fill(7, shares="9", price=401.25, exec_id="0001f4e8.t.01.01", cum_qty="9", commission=None,
                       time="20270114 15:59:00 US/Eastern")
        write_stream(self.folder, date(2027, 1, 15), session_envelopes([date(2027, 1, 15)]))
        self.settle(loop, steps=5)
        self.assertEqual(self.types().count(BROKER_SNAPSHOT_TYPE), 1, "the snapshot waits for the fill")
        self.fake.callbacks.commission_report(mock.Mock(execId="0001f4e8.t.01.01", commissionAndFees=Decimal("1.00"),
                                                        currency="USD"))
        self.settle(loop)
        types = self.types()
        self.assertLess(types.index(FILL_TYPE), len(types) - 5)
        self.assertEqual(types[-6:], LATER + DAY)

    def test_a_file_naming_an_input_the_outbox_already_holds_is_refused(self):
        path = write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop()
        loop.outbox.append({"id": "marketdata:bar:SPY:2027-01-14", "event_type": "t", "schema_version": 1,
                            "event_time": "2027-01-14T21:00:00Z", "payload": {}})
        loop.start()
        with self.assertRaises(StreamRefused) as caught:
            loop.step()
        self.assertIn(str(path), str(caught.exception))
        self.assertIn("outbox already holds", str(caught.exception))
        self.assertEqual(self.types(), [])

    def test_a_fill_received_during_a_bar_reaches_the_engine_before_the_next_stream_input(self):
        class FillsOn:
            def __init__(self, engine, input_id, act):
                self.engine, self.input_id, self.act = engine, input_id, act

            def __call__(self):
                self.engine()
                return self

            def decide(self, envelope):
                if envelope["id"] == self.input_id and self.act is not None:
                    act, self.act = self.act, None
                    act()
                return self.engine.decide(envelope)
        self.place_the_days_order()
        later = [date(2027, 1, 15), date(2027, 1, 19)]
        engine = FillsOn(self.engine, "marketdata:bar:SPY:2027-01-15", lambda: self.fake.fill(
            7, shares="9", price=401.25, exec_id="0001f4e8.t.01.01", cum_qty="9", time="20270114 15:59:00 US/Eastern"))
        loop = self.loop(engine=engine, now=self.ibkr_clock())
        loop.start()
        self.settle(loop)
        self.assertEqual(len(self.fake.placed), 1)
        write_stream(self.folder, later[-1], session_envelopes(later))
        self.settle(loop)
        ids = self.ids()
        self.assertLess(self.types().index(FILL_TYPE), ids.index("marketdata:session-closed:2027-01-15"),
                        "the fill reached the engine before the session it arrived in closed")

    def test_the_released_order_of_the_days_close_goes_out_once(self):
        released = json.loads((tests_dir / "testdata" / "paper_released.json").read_text())
        self.engine.decisions = {"marketdata:session-closed:{}".format(FRIDAY): [{"type": RELEASED,
                                                                               "payload": released}]}
        self.fake.on_place = self.fake.accept
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop(now=self.ibkr_clock())
        loop.start()
        self.settle(loop)
        self.assertEqual(len(self.fake.placed), 1)
        self.assertEqual(self.types()[:6], FIRST + DAY)


    # -- an execution whose commission is still to come ---------------------
    def fill_awaiting_commission_during_a_bar(self):
        """FRIDAY's order is placed; during the next file's first bar it executes, its commission not yet sent."""
        class FillsOn:
            def __init__(self, engine, input_id, act):
                self.engine, self.input_id, self.act = engine, input_id, act

            def __call__(self):
                self.engine()
                return self

            def decide(self, envelope):
                if envelope["id"] == self.input_id and self.act is not None:
                    act, self.act = self.act, None
                    act()
                return self.engine.decide(envelope)
        self.place_the_days_order()
        later = [date(2027, 1, 15), date(2027, 1, 19)]
        return FillsOn(self.engine, "marketdata:bar:SPY:2027-01-15", lambda: self.fake.fill(
            7, shares="9", price=401.25, exec_id="0001f4e8.t.01.01", cum_qty="9", commission=None,
            time="20270114 15:59:00 US/Eastern")), later

    def test_the_stream_waits_while_an_execution_awaits_its_commission_and_the_fill_goes_first(self):
        engine, later = self.fill_awaiting_commission_during_a_bar()
        loop = self.loop(engine=engine, now=self.ibkr_clock())
        loop.start()
        self.settle(loop)
        write_stream(self.folder, later[-1], session_envelopes(later))
        self.settle(loop, steps=10)
        self.assertNotIn("marketdata:session-closed:2027-01-15", self.ids(),
                         "no stream input goes ahead of a fill the engine has not been told about")
        self.fake.callbacks.commission_report(mock.Mock(execId="0001f4e8.t.01.01", commissionAndFees=Decimal("1.00"),
                                                        currency="USD"))
        self.settle(loop)
        ids = self.ids()
        self.assertLess(self.types().index(FILL_TYPE), ids.index("marketdata:session-closed:2027-01-15"))
        self.assertEqual(ids[-1], "marketdata:session-closed:2027-01-19")

    def test_a_commission_that_never_comes_stops_the_adapter_with_the_stream_still_held(self):
        engine, later = self.fill_awaiting_commission_during_a_bar()
        waited = {"for": timedelta(0)}
        loop = self.loop(engine=engine, now=self.ibkr_clock(later=lambda: waited["for"]))
        loop.start()
        self.settle(loop)
        write_stream(self.folder, later[-1], session_envelopes(later))
        self.settle(loop, steps=5)
        waited["for"] = timedelta(seconds=COMMISSION_WAIT)
        with self.assertRaises(UnreportableOrder):
            self.settle(loop, steps=5)
        self.assertNotIn("marketdata:session-closed:2027-01-15", self.ids())

    # -- activity in the account outside this adapter's orders ----------------
    def test_a_trade_placed_outside_the_adapter_during_the_snapshots_reads_makes_it_read_again(self):
        class TradedByHandDuringMarks(FakeTWS):
            trade_next = False
            reads = 0

            def req_positions(self):
                self.reads += 1
                super().req_positions()

            def req_mkt_data(self, req_id, contract_):
                traded = self.trade_next
                if traded:
                    # An order placed in IBKR's own app fills: IBKR reports
                    # its execution to that app, not to this client, and the
                    # account's holdings and cash change all the same.
                    self.trade_next = False
                    self.positions = [(ACCOUNT, contract(), Decimal("156"), 312.5)]
                    self.summary = [(a, t, "96388.75" if t == "TotalCashValue" else v, c) for a, t, v, c in
                                    self.summary]
                super().req_mkt_data(req_id, contract_)
                if traded:
                    # The price moves after this mark, so only marks read
                    # again after the trade carry the new one.
                    self.marks = {SPY_CON_ID: 402.5}
        fake = TradedByHandDuringMarks()
        fake.summary, fake.positions, fake.marks = self.fake.summary, self.fake.positions, self.fake.marks
        self.fake = fake
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop(fake=fake)
        loop.start()
        self.settle(loop)
        fake.trade_next, fake.reads = True, 0
        write_stream(self.folder, date(2027, 1, 15), session_envelopes([date(2027, 1, 15)]))
        self.settle(loop)
        snapshots = self.engine.inputs(BROKER_SNAPSHOT_TYPE)
        self.assertEqual(len(snapshots), 2)
        self.assertEqual(fake.reads, 4, "read, confirm, then read and confirm again: the reads differed")
        self.assertEqual(snapshots[1]["payload"]["positions"],
                         [{"instrument_id": "SPY", "quantity": 156, "mark": 402.5, "mark_set": True}],
                         "the snapshot is the second attempt's, holding the trade; stamped at its read time, it is "
                         "marked at IBKR's last price of that attempt")
        self.assertEqual(self.engine.inputs(MARK)[1]["payload"]["broker_last"], 402.5,
                         "IBKR's last price beside the mark is the second attempt's")

    def test_an_execution_of_another_clients_order_between_the_snapshots_reads_makes_it_read_again(self):
        class ForeignExecutionDuringMarks(FakeTWS):
            execute_next = False
            reads = 0

            def req_positions(self):
                self.reads += 1
                super().req_positions()

            def req_mkt_data(self, req_id, contract_):
                if self.execute_next:
                    # Another client's order in the account executes; this
                    # client sees its execution but the holdings it reads
                    # are the same both times.
                    self.execute_next = False
                    self.callbacks.exec_details(-1, contract(), execution(
                        exec_id="0001f4e8.other.01.01", order_id=3, perm_id=5005, order_ref="", client_id=42,
                        time="20270115 15:59:00 US/Eastern"))
                super().req_mkt_data(req_id, contract_)
        fake = ForeignExecutionDuringMarks()
        fake.summary, fake.positions, fake.marks = self.fake.summary, self.fake.positions, self.fake.marks
        self.fake = fake
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop(fake=fake)
        loop.start()
        self.settle(loop)
        fake.execute_next, fake.reads = True, 0
        write_stream(self.folder, date(2027, 1, 15), session_envelopes([date(2027, 1, 15)]))
        self.settle(loop)
        self.assertEqual(len(self.engine.inputs(BROKER_SNAPSHOT_TYPE)), 2)
        self.assertEqual(fake.reads, 4, "the execution came between the reads, so the account was read again")

    # -- a read whose answers carry no request ID -----------------------------
    def test_an_open_order_read_that_timed_out_is_never_retried_on_the_same_link(self):
        class LateOrderEnd(FakeTWS):
            connects = 0
            stall = False
            stalled_on = None

            def connect(self, *args):
                self.connects += 1
                super().connect(*args)

            def req_all_open_orders(self):
                if self.stall:
                    # IBKR is slow: the list's end comes after the read gave up.
                    self.stall, self.stalled_on = False, self.connects
                    self.calls.append(("req_all_open_orders",))
                    return
                if self.stalled_on == self.connects:
                    # The abandoned read's end arrives first, on the same link,
                    # ahead of this read's rows.
                    self.stalled_on = None
                    self.callbacks.open_order_end()
                super().req_all_open_orders()
        fake = LateOrderEnd()
        fake.summary, fake.positions, fake.marks = self.fake.summary, self.fake.positions, self.fake.marks
        self.fake = fake
        self.place_the_days_order()
        loop = self.loop(fake=fake, now=self.ibkr_clock(fake))
        loop.start()
        self.settle(loop)
        self.assertEqual(len(fake.placed), 1)
        fake.stall = True
        write_stream(self.folder, date(2027, 1, 15), session_envelopes([date(2027, 1, 15)]))
        self.settle(loop)
        snapshots = self.engine.inputs(BROKER_SNAPSHOT_TYPE)
        self.assertEqual(len(snapshots), 2)
        self.assertEqual([o["client_order_id"] for o in snapshots[1]["payload"]["open_orders"]],
                         [json.loads((tests_dir / "testdata" / "paper_released.json").read_text())["client_order_id"]],
                         "the working order is in the snapshot: no late answer completed a later read")
        self.assertGreater(fake.connects, 1, "the link was made again before the account was read again")

    def test_an_account_read_cut_off_by_gateway_losing_ibkrs_servers_is_never_followed_on_the_same_link(self):
        class LosesIbkrDuringOrders(FakeTWS):
            connects = 0
            lose = False
            lost_on = None

            def connect(self, *args):
                self.connects += 1
                super().connect(*args)

            def req_all_open_orders(self):
                if self.lose:
                    # Gateway loses IBKR's servers mid-list and restores
                    # them on the same socket; the list's end comes later.
                    self.lose, self.lost_on = False, self.connects
                    self.calls.append(("req_all_open_orders",))
                    self.callbacks.error(-1, 1100, "Connectivity between IB and Trader Workstation has been lost.")
                    self.callbacks.error(-1, 1102, "Connectivity between IB and Trader Workstation has been "
                                                   "restored - data maintained.")
                    return
                if self.lost_on == self.connects:
                    # The abandoned list's end arrives first, on the same
                    # link, ahead of this read's rows.
                    self.lost_on = None
                    self.callbacks.open_order_end()
                super().req_all_open_orders()
        fake = LosesIbkrDuringOrders()
        fake.summary, fake.positions, fake.marks = self.fake.summary, self.fake.positions, self.fake.marks
        self.fake = fake
        self.place_the_days_order()
        loop = self.loop(fake=fake, now=self.ibkr_clock(fake))
        loop.start()
        self.settle(loop)
        self.assertEqual(len(fake.placed), 1)
        fake.lose = True
        write_stream(self.folder, date(2027, 1, 15), session_envelopes([date(2027, 1, 15)]))
        self.settle(loop)
        self.assertGreater(fake.connects, 1, "the link was made again, not taken back as Gateway restored it")
        snapshots = self.engine.inputs(BROKER_SNAPSHOT_TYPE)
        self.assertEqual(len(snapshots), 2)
        self.assertEqual([o["client_order_id"] for o in snapshots[1]["payload"]["open_orders"]],
                         [json.loads((tests_dir / "testdata" / "paper_released.json").read_text())["client_order_id"]],
                         "the working order is in the snapshot: no late answer completed a later read")

    def test_a_reconcile_cut_off_during_its_positions_is_never_read_again_on_the_same_link(self):
        class LosesIbkrDuringPositions(FakeTWS):
            connects = 0
            lose = True
            lost_on = None

            def connect(self, *args):
                self.connects += 1
                super().connect(*args)

            def req_positions(self):
                if self.lose:
                    # Gateway loses IBKR's servers during the start's
                    # reconcile's positions and restores them on the same
                    # socket; the positions' end comes later.
                    self.lose, self.lost_on = False, self.connects
                    self.calls.append(("req_positions",))
                    self.callbacks.error(-1, 1100, "Connectivity between IB and Trader Workstation has been lost.")
                    self.callbacks.error(-1, 1102, "Connectivity between IB and Trader Workstation has been "
                                                   "restored - data maintained.")
                    return
                if self.lost_on == self.connects:
                    # The abandoned read's end arrives first, on the same
                    # link; this read's own positions come after the rest
                    # of its answers.
                    self.lost_on = None
                    self.calls.append(("req_positions",))
                    self.callbacks.position_end()
                    for account, con, pos, avg in self.positions:
                        self._later.append(lambda a=account, c=con, p=pos, v=avg: self.callbacks.position(a, c, p, v))
                    self._later.append(self.callbacks.position_end)
                    return
                super().req_positions()
        fake = LosesIbkrDuringPositions()
        fake.summary, fake.positions, fake.marks = self.fake.summary, self.fake.positions, self.fake.marks
        self.fake = fake
        write_stream(self.folder, FRIDAY, session_envelopes([FRIDAY]))
        loop = self.loop(fake=fake)
        with self.assertLogs("ibkr", level="INFO") as logs:
            loop.start()
            self.settle(loop)
        reconciled = [o for o in logs.output if "ibkr reconciled" in o]
        self.assertTrue(reconciled, logs.output)
        self.assertIn("positions=1 ", reconciled[0],
                      "the reconcile holds the account's position: no late end completed a later read")
        self.assertGreater(fake.connects, 1, "the link was made again, not taken back as Gateway restored it")

    # -- a fresh run strikes an earlier run's batch -------------------------
    def interrupt_drop(self, count=6):
        """Stop the fresh run after the dropped write, before the strike replaces the outbox."""
        self.queue_unsent(count)
        outbox = self.pending + ".outbox"
        earlier = [e["id"] for e in Outbox(outbox).load()]
        log, engine = self.fresh_run()
        fresh = self.loop(engine=engine, engine_log=log)

        class Stop(Exception):
            pass
        real = Outbox._write_text
        struck = []

        def stop_at_the_strike(box, text, path):
            # The power goes as the one write removing the earlier batch is
            # made, before it replaces the file (Outbox._write_text).
            if path == outbox and not struck and set(earlier) <= {e["id"] for e in box.load()} and \
                    not set(earlier) & {e["id"] for e in json.loads(text)}:
                struck.append(text)
                raise Stop("the power went")
            real(box, text, path)
        with mock.patch.object(Outbox, "_write_text", stop_at_the_strike):
            with self.assertRaises(Stop):
                fresh.start()
                self.settle(fresh)
        fresh.close()
        self.assertEqual(len(struck), 1, "the earlier batch's strike was made, and stopped")
        self.assertEqual([e["id"] for e in Outbox(outbox).load()], earlier,
                         "the earlier batch is whole in the outbox")
        self.assertEqual(self.records(), [(RUN, "dropped")])
        return log, engine

    def evidence(self):
        """The outbox, delivery record, staged file and pending input, byte for byte (None when absent)."""
        paths = [self.pending + ".outbox", self.pending + DELIVERED_SUFFIX,
                 self.pending + DELIVERED_SUFFIX + delivery.STAGED_SUFFIX, self.pending, self.pending + ".run"]
        return [Path(p).read_bytes() if os.path.exists(p) else None for p in paths]

    def assert_drop_refused(self, resumed, engine=None, page="restart the fresh run once"):
        """The start stops for a person before any outbox, record or pending write, and nothing is sent."""
        before = self.evidence()
        calls = len(self.fake.calls)
        with contextlib.closing(resumed), mock.patch.object(resumed, "_exchange", wraps=resumed._exchange) as exchange:
            with self.assertRaises(DeliveryRecordInvalid) as stopped:
                resumed.start()
            exchange.assert_not_called()
            self.assertEqual(len(self.fake.calls), calls)
        self.assertIn(page, str(stopped.exception).lower())
        alert = ("adapter stopped: DeliveryRecordInvalid: " + str(stopped.exception))[:300]
        self.assertIn("Check IBKR for orders a pending input may have released", alert)
        self.assertEqual((engine or self.engine).received, [])
        self.assertEqual(self.types(), [])
        self.assertEqual(self.evidence(), before)

    def test_an_interrupted_drop_stops_its_own_run_before_sending_or_striking(self):
        self.interrupt_drop()
        self.assert_drop_refused(self.loop())

    def test_an_interrupted_drop_page_keeps_the_remedy_even_for_a_long_run_name(self):
        # The longest run tag the adapter accepts: one folder name.
        run = "run-U1234567\n" + "x" * 242
        self.assertEqual(len(run.encode("utf-8")), 255)
        with self.assertRaises(DeliveryRecordInvalid) as stopped:
            delivery.refuse_interrupted_drop([{"run": run, "state": delivery.DROPPED}], [{"run": run}], run)
        message = str(stopped.exception)
        page = ("adapter stopped: DeliveryRecordInvalid: " + message)[:300]
        remedy = "Restart the fresh run once, with its streams folder, to finish the strike."
        self.assertIn(remedy, page)
        warning = "Check IBKR for orders a pending input may have released"
        self.assertIn(warning, page)
        self.assertLess(page.index(warning), page.index(remedy))
        self.assertIn(relay._shown_name(run), message)
        self.assertNotIn("U1234567", message)
        self.assertNotIn("\n", message)

    def test_an_interrupted_drop_stops_its_own_run_even_without_streams(self):
        self.interrupt_drop()
        self.assert_drop_refused(self.loop(streams=False))

    def pending_adapter_close(self, loop):
        """Leave an adapter-created session close awaiting its reply (ADR 0027)."""
        loop.start()
        close = session_envelopes([FRIDAY])[-1]
        loop.submit(CLOSED, close["schema_version"], close["payload"], close["event_time"], input_id="session:1")
        with mock.patch.object(self.engine, "decide", side_effect=EngineUnavailable("no reply")):
            with self.assertRaises(EngineUnavailable):
                loop.step()
        waiting = loop.pending.load()
        self.assertEqual(waiting["source"], "ibkr")
        self.assertNotIn("correlation_id", waiting)
        entry, = loop.outbox.load()
        self.assertEqual(entry["id"], waiting["id"])
        self.assertNotIn("run", entry)
        self.assertNotIn("envelope", entry)
        return waiting

    def test_an_untagged_adapter_close_replays_on_restart(self):
        first = self.loop()
        waiting = self.pending_adapter_close(first)
        first.close()
        restarted = self.loop()
        restarted.start()
        self.assertEqual(self.engine.received, [waiting])
        self.assertIsNone(restarted.pending.load())
        self.assertEqual(restarted.outbox.load(), [])

    def test_an_untagged_adapter_close_replays_while_running(self):
        loop = self.loop()
        waiting = self.pending_adapter_close(loop)
        loop.step()
        self.assertEqual(self.engine.received, [waiting])
        self.assertIsNone(loop.pending.load())
        self.assertEqual(loop.outbox.load(), [])

    def test_an_untagged_close_that_states_no_source_stops_on_restart(self):
        first = self.loop()
        waiting = self.pending_adapter_close(first)
        first.close()
        del waiting["source"]
        Path(first.pending.path).write_text(json.dumps(waiting))
        self.assert_drop_refused(self.loop(), page="disagree")

    def test_an_untagged_close_that_states_its_source_twice_stops_while_running(self):
        loop = self.loop()
        self.pending_adapter_close(loop)
        path = Path(loop.pending.path)
        text = path.read_text()
        stated = re.findall(r'"source"\s*:\s*"ibkr"', text)
        self.assertEqual(len(stated), 1)
        path.write_text(text.replace(stated[0], '"source": "marketdata", ' + stated[0]))
        self.assert_running_refused(loop, page="source once")

    def test_a_pending_input_stating_source_more_than_once_stops_whatever_its_outbox_holds(self):
        # A repeated or miscased source is ambiguous saved input: the pending
        # reader keeps one copy, so it stops before any replay (ADR 0015, fail closed).
        for extra in ('"source": "ibkr", ', '"Source": "ibkr", ', '"source": "marketdata", '):
            for outbox in ("copy", "empty"):
                with self.subTest(extra=extra, outbox=outbox):
                    self.setUp()
                    loop = self.loop()
                    self.pending_adapter_close(loop)
                    if outbox == "empty":
                        Path(loop.outbox.path).write_text("[]")
                    path = Path(loop.pending.path)
                    text = path.read_text()
                    stated, = re.findall(r'"source"\s*:\s*"ibkr"', text)
                    path.write_text(text.replace(stated, extra + stated))
                    self.assert_running_refused(loop, page="source once")

    def pending_close_restating_source(self, stated_as, outbox):
        """A pending adapter close whose one lowercase source field is replaced by stated_as."""
        loop = self.loop()
        self.pending_adapter_close(loop)
        if outbox == "empty":
            Path(loop.outbox.path).write_text("[]")
        stated, = re.findall(r'"source"\s*:\s*"ibkr"', Path(loop.pending.path).read_text())
        self.rewrite_pending(loop, lambda text: text.replace(stated, stated_as))
        return loop

    def test_a_pending_input_with_only_a_miscased_source_stops_whatever_its_outbox_holds(self):
        for outbox in ("copy", "empty"):
            with self.subTest(outbox=outbox):
                self.setUp()
                loop = self.pending_close_restating_source('"Source": "ibkr"', outbox)
                self.assert_running_refused(loop, page="source once")

    def test_a_pending_input_with_only_a_miscased_source_stops_on_restart(self):
        for outbox in ("copy", "empty"):
            with self.subTest(outbox=outbox):
                self.setUp()
                self.pending_close_restating_source('"Source": "ibkr"', outbox).close()
                self.assert_drop_refused(self.loop(), page="source once")

    def test_a_pending_input_with_a_repeated_source_stops_on_restart(self):
        # The start check reads the pending file first and refuses a repeated
        # field itself (docs/manual/market-data.md, "What happens to the file").
        for stated_as in ('"source": "ibkr", "source": "ibkr"', '"source": "marketdata", "source": "ibkr"',
                          '"Source": "ibkr", "source": "ibkr"'):
            for outbox in ("copy", "empty"):
                with self.subTest(stated_as=stated_as, outbox=outbox):
                    self.setUp()
                    self.pending_close_restating_source(stated_as, outbox).close()
                    before = self.evidence()
                    calls = len(self.fake.calls)
                    with contextlib.closing(self.loop()) as resumed, \
                            mock.patch.object(resumed, "_exchange") as exchange:
                        with self.assertRaisesRegex(relay.OutboxInvalid, 'states "source" more than once'):
                            resumed.start()
                        exchange.assert_not_called()
                        self.assertEqual(len(self.fake.calls), calls)
                    self.assertEqual(self.engine.received, [])
                    self.assertEqual(self.types(), [])
                    self.assertEqual(self.evidence(), before)

    def test_a_tagged_pending_close_stating_source_twice_stops_even_when_its_run_tags_agree(self):
        self.queue_unsent()
        loop = self.loop()
        loop.start()
        self.conflicting_close(loop)
        close = loop.outbox.load()[-1]
        close["envelope"]["correlation_id"] = RUN
        Path(loop.outbox.path).write_text(json.dumps([close]))
        self.rewrite_pending(loop, lambda text: text.replace('"source"', '"source": "marketdata", "source"', 1))
        self.assert_running_refused(loop, page="source once")

    def conflicting_close(self, loop, *, envelope=True):
        """Leave just the pending close in the outbox, tagged for the fresh run there alone."""
        close = loop.outbox.load()[-1]
        self.assertEqual(close["event_type"], CLOSED)
        self.assertEqual(close["envelope"]["correlation_id"], RUN)
        loop.pending.record_run(close["id"], relay.run_identity(self.engine_log), RUN + ".log")
        loop.pending.save(loop._envelope(close, read_engine_log(self.engine_log)))
        if envelope:
            close["envelope"]["correlation_id"] = "run-b"
        else:
            del close["envelope"]
            close["run"] = "run-b"
        Path(loop.outbox.path).write_text(json.dumps([close]))
        self.assertTrue(all(self.evidence()))

    def test_a_dropped_pending_close_with_another_run_on_its_outbox_copy_stops_before_replay(self):
        for streams, envelope in ((True, True), (False, True), (True, False), (False, False)):
            with self.subTest(streams=streams, envelope=envelope):
                self.setUp()
                self.interrupt_drop()
                resumed = self.loop(streams=streams)
                self.conflicting_close(resumed, envelope=envelope)
                self.assert_drop_refused(resumed, page="correlation_id")

    def test_a_pending_close_with_conflicting_runs_stops_before_reconciliation_delivery_or_replay(self):
        self.queue_unsent()
        loop = self.loop()
        loop.start()
        loop.delivery.dropped(RUN)
        self.conflicting_close(loop)
        loop._reconciliation_due = True
        before = self.evidence()
        calls = len(self.fake.calls)
        for action in (loop.step, loop.delivery.deliver, loop._drain, loop._settle_waiting):
            with self.subTest(action=action.__name__), mock.patch.object(loop, "_exchange") as exchange:
                with self.assertRaisesRegex(DeliveryRecordInvalid, "correlation_id"):
                    action()
                exchange.assert_not_called()
                self.assertEqual(len(self.fake.calls), calls)
                self.assertEqual(self.evidence(), before)

    def running_close(self, *, envelope=True):
        """A started loop whose run's last batch is dropped, its pending close's outbox copy tagged run-b."""
        self.queue_unsent()
        loop = self.loop()
        loop.start()
        loop.delivery.dropped(RUN)
        self.conflicting_close(loop, envelope=envelope)
        loop._reconciliation_due = True
        return loop

    def assert_running_refused(self, loop, page="correlation_id"):
        """Each running entry point stops for a person before any write, exchange or broker call."""
        before = self.evidence()
        calls = len(self.fake.calls)
        for action in (loop.step, loop.delivery.deliver, loop._drain, loop._settle_waiting):
            with self.subTest(action=action.__name__), mock.patch.object(loop, "_exchange") as exchange:
                with self.assertRaisesRegex(DeliveryRecordInvalid, page):
                    action()
                exchange.assert_not_called()
                self.assertEqual(len(self.fake.calls), calls)
                self.assertEqual(self.evidence(), before)

    def rewrite_pending(self, loop, change):
        path = Path(loop.pending.path)
        path.write_text(change(path.read_text()))

    def test_a_pending_close_with_a_missing_or_miscased_correlation_id_stops_before_replay(self):
        def missing(text):
            waiting = json.loads(text)
            del waiting["correlation_id"]
            return json.dumps(waiting)

        def miscased(text):
            return text.replace('"correlation_id"', '"CORRELATION_ID"')
        for envelope in (True, False):
            for change in (missing, miscased):
                with self.subTest(envelope=envelope, change=change.__name__):
                    self.setUp()
                    loop = self.running_close(envelope=envelope)
                    self.rewrite_pending(loop, change)
                    self.assertNotIn('"correlation_id"', Path(loop.pending.path).read_text())
                    self.assert_running_refused(loop)

    def test_a_direct_run_tag_must_be_one_folder_name(self):
        for run in ("run/b", ".."):
            with self.subTest(run=run):
                self.setUp()
                loop = self.running_close(envelope=False)
                entry = loop.outbox.load()[-1]
                entry["run"] = run
                Path(loop.outbox.path).write_text(json.dumps([entry]))
                self.rewrite_pending(loop, lambda text: text.replace(
                    '"correlation_id":' + json.dumps(RUN), '"correlation_id":' + json.dumps(run)).replace(
                    '"correlation_id": ' + json.dumps(RUN), '"correlation_id": ' + json.dumps(run)))
                self.assertIn(json.dumps(run), Path(loop.pending.path).read_text())
                self.assert_running_refused(loop)

    def test_a_malformed_direct_outbox_run_stops_even_with_a_valid_pending_tag(self):
        loop = self.running_close(envelope=False)
        self.assertEqual(loop.pending.load()["correlation_id"], RUN)
        entry, = loop.outbox.load()
        entry["run"] = "run/b"
        Path(loop.outbox.path).write_text(json.dumps([entry]))
        self.assert_running_refused(loop, page="The outbox run tag")

    def test_a_pending_tag_with_no_outbox_copy_must_be_one_folder_name(self):
        loop = self.running_close()
        Path(loop.outbox.path).write_text("[]")
        self.rewrite_pending(loop, lambda text: json.dumps(dict(json.loads(text), correlation_id="run/b")))
        self.assert_running_refused(loop)

    def test_a_pending_close_stating_correlation_id_twice_stops_before_replay(self):
        loop = self.running_close()
        waiting = json.loads(Path(loop.pending.path).read_text())
        self.assertEqual(waiting["correlation_id"], RUN)
        text = json.dumps(waiting)
        key = '"correlation_id": ' + json.dumps(RUN)
        self.assertIn(key, text)
        self.rewrite_pending(loop, lambda _: text.replace(key, key + ', "correlation_id": "run-b"'))
        self.assertEqual(json.loads(Path(loop.pending.path).read_text())["correlation_id"], "run-b")
        self.assert_running_refused(loop)

    def test_a_dropped_close_with_an_unverifiable_run_stops_before_replay(self):
        for streams in (True, False):
            self.setUp()
            self.interrupt_drop()
            close = Outbox(self.pending + ".outbox").load()[-1]
            self.assertEqual(close["event_type"], CLOSED)
            envelope = close["envelope"].copy()
            del envelope["correlation_id"]
            for tag in ({"Correlation_Id": RUN}, {}, {"correlation_id": None},
                        {"correlation_id": ""}, {"correlation_id": 1}, {"correlation_id": [RUN]},
                        {"correlation_id": "\ud800"}, {"CORRELATION_ID": RUN}):
                with self.subTest(streams=streams, tag=tag):
                    resumed = self.loop(streams=streams)
                    if "CORRELATION_ID" in tag:
                        resumed.pending.record_run(close["id"], relay.run_identity(self.engine_log), RUN + ".log")
                        resumed.pending.save(resumed._envelope(close, read_engine_log(self.engine_log)))
                    entry = dict(close, envelope=dict(envelope, **tag))
                    Path(resumed.outbox.path).write_text(json.dumps([entry]))
                    self.assert_drop_refused(resumed, page="correlation_id")

    def test_a_stream_run_must_be_one_folder_name(self):
        self.interrupt_drop()
        close = Outbox(self.pending + ".outbox").load()[-1]
        for run in ("run/b", "run\x00b", ".", "..", "é" * 128):
            with self.subTest(run=run):
                close["envelope"]["correlation_id"] = run
                Path(self.pending + ".outbox").write_text(json.dumps([close]))
                self.assert_drop_refused(self.loop(), page="correlation_id")

    def test_a_dropped_close_with_a_miscased_run_stops_before_reconciliation_or_drain(self):
        for streams in (True, False):
            with self.subTest(streams=streams):
                self.setUp()
                self.queue_unsent()
                loop = self.loop(streams=streams)
                loop.start()
                delivery.DeliveryRecord(self.pending + DELIVERED_SUFFIX).drop_queued(RUN)
                close = loop.outbox.load()[-1]
                envelope = close["envelope"]
                envelope["CORRELATION_ID"] = envelope.pop("correlation_id")
                Path(loop.outbox.path).write_text(json.dumps([close]))
                loop._reconciliation_due = True
                before = self.evidence()
                with mock.patch.object(loop, "_exchange", wraps=loop._exchange) as exchange:
                    for action in (loop.step, loop._drain):
                        with self.assertRaisesRegex(DeliveryRecordInvalid, "correlation_id"):
                            action()
                        exchange.assert_not_called()
                        self.assertEqual(self.evidence(), before)

    def test_an_ordinary_untagged_mark_still_drains_after_a_dropped_batch(self):
        self.interrupt_drop()
        loop = self.loop(streams=False)
        entries = loop.outbox.load()
        mark = next(e for e in entries if e["event_type"] == MARK)
        loop.outbox.strike_all([e["id"] for e in entries])
        loop.submit(MARK, mark["schema_version"], mark["payload"], mark["event_time"], input_id="ordinary-mark")
        loop.start()
        self.settle(loop)
        self.assertEqual(self.ids(), ["ordinary-mark"])
        self.assertNotIn("correlation_id", self.engine.received[0])
        self.assertEqual(loop.outbox.load(), [])

    def test_an_interrupted_drop_of_a_crash_resume_without_streams_stops_it(self):
        # A crash resume runs under a new TI_RUN: with no streams folder to
        # find the first run's name by, whose entries they are is not known.
        self.interrupt_drop()
        log, engine = self.crash_resume()
        self.assert_drop_refused(self.loop(streams=False, engine=engine, engine_log=log), engine)

    def test_an_interrupted_drop_replays_no_pending_input_at_start(self):
        self.interrupt_drop()
        # A stop after the pending write of the batch's first input, before its reply.
        resumed = self.loop()
        entry = resumed.outbox.load()[0]
        PendingInput(self.pending).save(resumed._envelope(entry, read_engine_log(self.engine_log)))
        resumed.close()
        self.assert_drop_refused(self.loop())

    def test_a_drop_interrupted_while_running_records_no_reconciliation_on_the_turn(self):
        self.queue_unsent()
        resumed = self.loop()
        resumed.start()
        resumed.delivery.dropped(RUN)
        resumed._reconciliation_due = True
        before = self.evidence()
        with self.assertRaises(DeliveryRecordInvalid):
            resumed.step()
        self.assertEqual(self.engine.received, [])
        self.assertEqual(self.evidence(), before)

    def test_a_refused_resume_never_drops_the_fresh_runs_batch_queued_behind_the_drop(self):
        with mock.patch.object(delivery, "CHUNK_ENTRIES", len(FIRST)):
            self.queue_unsent(count=len(FIRST))
            log, engine = self.fresh_run()
            with contextlib.closing(self.loop(engine=engine, engine_log=log)) as fresh:
                fresh.start()
                with mock.patch.object(AdapterLoop, "_drain", side_effect=OSError("power loss")), \
                        self.assertRaisesRegex(OSError, "power loss"):
                    fresh.step()
            self.assertEqual(self.records(), [(RUN, "dropped"), ("run-b", "queued")])
            resumed = self.loop()
            before = self.evidence()
            with self.assertRaises(DeliveryRecordInvalid):
                resumed.delivery.deliver()
            self.assertEqual(self.evidence(), before)
            self.assert_drop_refused(self.loop())
            self.assertEqual(self.records(), [(RUN, "dropped"), ("run-b", "queued")])
            with self.assertLogs("ibkr", level="INFO") as journal:
                self.assert_fresh_restart_finishes_drop(log, engine)
            outcomes = [line for line in journal.output if f"ibkr stream batch files=boost-{FRIDAY}.jsonl " in line]
            self.assertEqual(len(outcomes), 1, outcomes)
            self.assertIn("inputs=6 answered=6 struck=0 resumed=1 outcome=delivered", outcomes[0])

    def test_a_delivery_record_stating_a_field_twice_stops_the_start(self):
        self.interrupt_drop()
        path = Path(self.pending + DELIVERED_SUFFIX)
        text = path.read_text()
        self.assertIn('"state":"dropped"', text)
        path.write_text(text.replace('"state":"dropped"', '"state":"dropped","state":"queued"'))
        with self.assertRaisesRegex(DeliveryRecordInvalid, "twice") as stopped:
            delivery.DeliveryRecord(str(path)).load()
        message = str(stopped.exception)
        self.assertNotIn("restore it from the backup", message.lower())
        self.assertIn("Leave the adapter stopped", message)
        self.assertIn("ask the developer", message)
        self.assertIn("Check IBKR for orders a pending input may have released", message)
        self.assert_drop_refused(self.loop(), page="twice")

    def test_an_interrupted_drop_with_parts_still_staged_stops_its_own_run(self):
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
            self.interrupt_drop(count=4)
            resumed = self.loop()
            staged = resumed.delivery.record.load()[-1]["staged"]
            self.assertLess(staged["queued"], staged["entries"])
            self.assert_drop_refused(resumed)

    def test_an_interrupted_drop_with_only_the_head_in_the_outbox_never_restages_the_file(self):
        with mock.patch.object(delivery, "CHUNK_ENTRIES", len(FIRST)):
            self.queue_unsent(count=len(FIRST))
        log, engine = self.fresh_run()
        with contextlib.closing(self.loop(engine=engine, engine_log=log)) as fresh:
            fresh.start()
            drop = fresh.delivery.dropped

            def stop_after_drop(run):
                drop(run)
                raise OSError("power loss")

            with mock.patch.object(fresh.delivery, "dropped", stop_after_drop), self.assertRaisesRegex(
                    OSError, "power loss"):
                fresh.step()
        self.assertEqual(self.records(), [(RUN, "dropped")])
        self.assert_drop_refused(self.loop())

    def assert_day_once(self, engine, number):
        snapshot = "ibkr:account.broker.snapshot:{}".format(number)
        expected = [snapshot + ":account.snapshot", snapshot, snapshot + ":account.reconciliation",
                    "marketdata:bar:SPY:2027-01-14", snapshot + ":market.mark.recorded:SPY",
                    "marketdata:session-closed:2027-01-14"]
        # The fresh engine's first input is its Run approval (ADR 0027).
        start = 0 if engine is self.engine else 1
        self.assertEqual([e["type"] for e in engine.inputs()[start:]], FIRST + DAY)
        self.assertEqual([e["id"] for e in engine.inputs()[start:]], expected)
        self.assertEqual([e["id"] for e in engine.received[start:]], expected)

    def assert_fresh_restart_finishes_drop(self, log, engine):
        with contextlib.closing(self.loop(engine=engine, engine_log=log)) as fresh:
            fresh.start()
            self.settle(fresh)
            self.assertEqual(fresh.outbox.load(), [])
        self.assertEqual(self.records(), [(RUN, "dropped"), ("run-b", "queued")])
        self.assertEqual(self.engine.received, [])
        self.assert_day_once(engine, 2)

    def test_an_interrupted_drop_finishes_when_the_fresh_run_restarts(self):
        log, engine = self.interrupt_drop()
        self.assert_fresh_restart_finishes_drop(log, engine)

    def test_one_fresh_restart_after_an_interrupted_drop_refusal_allows_one_delivery_on_resume(self):
        log, engine = self.interrupt_drop()
        self.assert_drop_refused(self.loop())
        self.assert_fresh_restart_finishes_drop(log, engine)
        resumed = self.loop()
        resumed.start()
        self.settle(resumed)
        self.assert_day_once(self.engine, 3)
        self.assertEqual(resumed.outbox.load(), [])

    def test_a_stop_before_the_drop_write_leaves_the_batch_queued_for_its_own_run_once(self):
        self.queue_unsent()
        log, engine = self.fresh_run()
        with contextlib.closing(self.loop(engine=engine, engine_log=log)) as fresh:
            fresh.start()
            with mock.patch.object(fresh.delivery.record, "_write", side_effect=OSError("power loss")), \
                    self.assertRaisesRegex(OSError, "power loss"):
                fresh.step()
        self.assertEqual(self.records(), [(RUN, "queued")])
        resumed = self.loop()
        resumed.start()
        self.settle(resumed)
        self.assert_day_once(self.engine, 1)

    def test_an_unreadable_delivery_record_stops_the_drain_before_sending_or_striking(self):
        self.queue_unsent()
        resumed = self.loop()
        resumed.start()
        before = resumed.outbox.load()
        Path(self.pending + DELIVERED_SUFFIX).write_text("{")
        with self.assertRaises(DeliveryRecordInvalid):
            resumed._drain()
        self.assertEqual(self.engine.received, [])
        self.assertEqual(resumed.outbox.load(), before)

    # -- a compact stream repeats each retraction its calendar covers --------
    def compact_files(self, reason=None):
        """Two compact momentum files as the data job's encoder writes them, each repeating the 2026-11-25 retraction."""
        adapter_dir = str(tests_dir.parents[1])
        if adapter_dir not in sys.path:
            sys.path.insert(0, adapter_dir)
        from marketdata import encode
        from marketdata.tests.test_compact import FakeRanker, retract
        from marketdata.tests.test_encode import FIRST, LAST, build
        data = tempfile.TemporaryDirectory()
        self.addCleanup(data.cleanup)
        build(data.name)
        retract(data.name, "2026-11-25")
        identity = encode.Identity(CONFIGURATION_HASH, STRATEGY_VERSION, RUN)
        spans = [(FIRST, date(2026, 11, 24)), (date(2026, 11, 27), LAST)]
        out = []
        for first, last in spans:
            envelopes = encode.encode(data.name, first, last, identity, required=["SPY", "IEF"], optional=[],
                                      base=FIRST, first_sequence=1, ranker=FakeRanker())
            if reason is not None and last == LAST:
                for e in envelopes:
                    if e["type"] == "market.session.retracted":
                        e["payload"] = dict(e["payload"], reason=reason)
                        raw = json.dumps(e["payload"], separators=(",", ":"), allow_nan=False)
                        e["payload_hash"] = hashlib.sha256(raw.encode()).hexdigest()
            out.append(write_stream(self.folder, last, envelopes, prefix="momentum"))
        return out

    def test_a_compact_stream_repeating_a_retraction_in_each_file_is_delivered_with_the_retraction_once(self):
        files = self.compact_files()
        retractions = [[e for e in map(json.loads, f.read_text().splitlines())
                        if e["type"] == "market.session.retracted"] for f in files]
        self.assertEqual([[e["id"] for e in r] for r in retractions], [["marketdata:retracted:2026-11-25"]] * 2,
                         "the encoder repeats the retraction in every file its calendar covers")
        # Read on the evening of the stream's last session (2026-11-30),
        # before the next one closes, so the batch is not held for its file.
        self.fake.server_time = int(datetime(2026, 11, 30, 22, 5, tzinfo=timezone.utc).timestamp())
        loop = self.loop()
        loop.start()
        with self.assertLogs("ibkr", level="INFO") as logs:
            self.settle(loop, steps=80)
        self.assertEqual(self.ids().count("marketdata:retracted:2026-11-25"), 1)
        queued = [m for m in logs.output if "ibkr stream queued" in m]
        self.assertEqual(len(queued), 1)
        self.assertTrue(queued[0].endswith(" inputs={}".format(len(self.ids()))),
                        "the log counts the inputs queued, the repeated retraction once: " + queued[0])
        self.assertEqual(self.ids()[-1], "marketdata:session-closed:2026-11-30")
        self.assertEqual(loop.outbox.load(), [])

    def test_a_retraction_repeated_with_other_content_is_refused(self):
        files = self.compact_files(reason="another reason")
        loop = self.loop()
        loop.start()
        with self.assertRaises(StreamRefused) as caught:
            loop.step()
        self.assertIn(str(files[1]), str(caught.exception))
        self.assertEqual(self.types(), [])

    # -- a large batch goes through the outbox a part at a time -------------
    def sessions(self, count):
        """count NYSE sessions ending at FRIDAY, oldest first: a long synthetic warm-up."""
        import delivery
        days, day = [], FRIDAY
        while len(days) < count:
            if delivery.nyse_calendar.is_trading_day(day):
                days.append(day)
            day -= timedelta(days=1)
        return days[::-1]

    def outbox_writes(self):
        """Patch the outbox's writer to count the entries each write of the outbox file holds."""
        real = Outbox._write_text
        sizes = []

        def counting(outbox, text, path):
            if path == outbox.path:
                sizes.append(len(json.loads(text)))
            real(outbox, text, path)
        patcher = mock.patch.object(Outbox, "_write_text", counting)
        patcher.start()
        self.addCleanup(patcher.stop)
        return sizes

    def test_a_large_batch_rewrites_a_bounded_outbox_per_input(self):
        # A long warm-up's batch is put in the outbox a part at a time, the
        # next part once the last has drained, so every outbox write (each
        # strike of a sent input included) holds at most one part: the
        # work per input is bounded by the part, not by the batch.
        import delivery
        write_stream(self.folder, FRIDAY, session_envelopes(self.sessions(300)))
        sizes = self.outbox_writes()
        loop = self.loop()
        loop.start()
        self.settle(loop, steps=20)
        inputs = len(FIRST) + 600 + 1
        self.assertEqual(len(self.ids()), inputs)
        self.assertEqual(len(set(self.ids())), inputs)
        self.assertEqual(loop.outbox.load(), [])
        self.assertLessEqual(max(sizes), delivery.CHUNK_ENTRIES, "no write holds more than one part")
        self.assertLessEqual(sum(sizes), inputs * delivery.CHUNK_ENTRIES)
        self.assertLess(sum(sizes), inputs * inputs // 4, "far less than the whole batch rewritten per input")

    def stopping(self, at, commits):
        """An engine that stops at its at-th input: after committing it when commits is true, else before."""
        engine = self.engine

        class Stops:
            n = 0

            def __call__(self):
                return self

            def decide(self, envelope):
                self.n += 1
                if self.n == at:
                    if commits:
                        engine.decide(envelope)
                    raise EngineUnavailable("synthetic: the engine stopped")
                if self.n > at:
                    raise EngineUnavailable("synthetic: the engine is down")
                return engine.decide(envelope)
        return Stops()

    def assert_each_once_in_order(self, written):
        """Every input reached the engine once, the stream's in file order, and nothing is left to send."""
        self.assertEqual(len(set(self.ids())), len(self.ids()), "no input twice")
        self.assertEqual([e["id"] for e in self.engine.inputs() if e["source"] == "marketdata"],
                         [e["id"] for e in written], "every stream input once, in order, none skipped")
        self.assertLess(self.engine.inputs(BAR)[-1]["sequence"], self.engine.inputs(MARK)[0]["sequence"])
        self.assertLess(self.engine.inputs(MARK)[0]["sequence"], self.engine.inputs(CLOSED)[-1]["sequence"],
                        "the mark between the last bar and the last close")
        self.assertEqual(Outbox(self.pending + ".outbox").load(), [])

    # The crash points where the first snapshot is committed and its paired
    # reconciliation is not (docs/manual/restart.md).
    UNPAIRED_STOPS = {(1, True), (2, False), (2, True), (3, False)}

    def test_a_stop_anywhere_in_a_batch_sent_in_parts_resumes_with_each_input_once(self):
        # Parts of four: the batch's ten inputs (three ahead of the stream,
        # six lines, one mark) go as 4, 4 and 2. A stop at every input, before
        # and after the engine commits it, resumes where it stopped.
        import delivery
        for commits in (False, True):
            for at in range(1, 11):
                with self.subTest(at=at, commits=commits):
                    self.setUp()
                    written = session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY])
                    write_stream(self.folder, FRIDAY, written)
                    with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
                        loop = self.loop(engine=self.stopping(at, commits))
                        loop.start()
                        with self.assertRaises(EngineUnavailable):
                            self.settle(loop)
                        loop.close()
                        self.assertLessEqual(len(loop.outbox.load()), 4)
                        if (at, commits) in self.UNPAIRED_STOPS:
                            # A committed with R still queued.
                            self.assert_unpaired_stop(self.loop())
                            continue
                        restarted = self.loop()
                        restarted.start()
                        self.settle(restarted)
                    self.assert_each_once_in_order(written)
                    self.assertEqual(len(self.brokers()), 1, "one snapshot: the batch goes on")

    # -- a saved bar whose field names the engine folds together stops the restart --
    # The stream reader refuses such a line (docs/manual/market-data.md, "What
    # happens to the file"); one an earlier build already put in the pending
    # input, the outbox or the staged file is refused at the restart before
    # anything is resumed or sent (ADR 0015, fail closed).
    def fold_close(self, item):
        """item, a saved bar (an outbox or staged entry, or a pending envelope), stating raw.CLOSE beside raw.close,
        with its payload hash made again, as a broken earlier build would have written it."""
        envelope = item.get("envelope", item)
        envelope["payload"]["raw"]["CLOSE"] = 1.25
        if "envelope" in item:
            item["payload"] = envelope["payload"]
        raw = json.dumps(envelope["payload"], separators=(",", ":"), allow_nan=False)
        envelope["payload_hash"] = hashlib.sha256(raw.encode()).hexdigest()
        return item

    def folded_bar_left_at(self, where, damage=None, kind=BAR, chunk=4):
        """A crashed run's batch, sent in parts of four, with one of its saved bars damaged where given: in the
        pending input, in the outbox, or in the staged file (its record's digest made again to match).

        damage(item) gives the saved bar's new JSON text; by default it is fold_close's."""
        import delivery
        if damage is None:
            def damage(item):
                return json.dumps(self.fold_close(item), separators=(",", ":"))
        write_stream(self.folder, FRIDAY, session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY]))
        with mock.patch.object(delivery, "CHUNK_ENTRIES", chunk):
            # Pending: the first bar is awaiting its reply. Otherwise the
            # reconciliation committed and the first bar waits in the outbox.
            loop = self.loop(engine=self.stopping(4, commits=False) if where == "pending" else self.stopping(3, True))
            loop.start()
            with self.assertRaises(EngineUnavailable):
                self.settle(loop)
            loop.close()
        if where == "pending":
            path = Path(self.pending)
            waiting = json.loads(path.read_text())
            self.assertEqual(waiting["type"], BAR)
            path.write_text(damage(waiting))
        elif where == "outbox":
            path = Path(self.pending + ".outbox")
            entries = json.loads(path.read_text())
            n = next(n for n, e in enumerate(entries) if e["event_type"] == kind)
            texts = [json.dumps(e, separators=(",", ":")) for e in entries]
            texts[n] = damage(entries[n])
            path.write_text("[" + ",".join(texts) + "]")
        else:
            path = Path(self.pending + DELIVERED_SUFFIX + delivery.STAGED_SUFFIX)
            lines = [json.loads(line) for line in path.read_text().splitlines()]
            record_path = Path(self.pending + DELIVERED_SUFFIX)
            record = json.loads(record_path.read_text())
            staged = record["batches"][-1]["staged"]
            self.assertLess(staged["queued"], staged["entries"], "a part is still to be put in the outbox")
            n = next(n for n, e in enumerate(lines) if n >= staged["queued"] and e["event_type"] == kind)
            texts = [json.dumps(e, separators=(",", ":")) for e in lines]
            texts[n] = damage(lines[n])
            text = "".join(t + "\n" for t in texts)
            path.write_text(text)
            staged["sha256"] = hashlib.sha256(text.encode()).hexdigest()
            record_path.write_text(json.dumps(record, separators=(",", ":")))

    def assert_restart_refused(self, where, pattern, damage=None, refusal=OutboxInvalid, kind=BAR, left=True):
        """A restart after folded_bar_left_at(where, damage, kind) raises OutboxInvalid matching pattern, with the
        Gateway unused, nothing replayed or sent and every file as it was. left False: the files are already left."""
        import delivery
        if left:
            self.folded_bar_left_at(where, damage, kind)
        files = [Path(self.pending), Path(self.pending + ".outbox"), Path(self.pending + DELIVERED_SUFFIX),
                 Path(self.pending + DELIVERED_SUFFIX + delivery.STAGED_SUFFIX)]
        before = [f.read_bytes() if f.exists() else None for f in files]
        received, sequence = len(self.engine.received), read_engine_log(self.engine_log).next_sequence
        calls = len(self.fake.calls)
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
            restarted = self.loop()
            with self.assertRaisesRegex(refusal, pattern) as caught:
                restarted.start()
            restarted.close()
        self.assertEqual([c for c in self.fake.calls[calls:] if c != ("disconnect",)], [], "the Gateway is not used")
        self.assertEqual(len(self.engine.received), received, "nothing replayed or sent")
        self.assertEqual(read_engine_log(self.engine_log).next_sequence, sequence)
        self.assertEqual([f.read_bytes() if f.exists() else None for f in files], before,
                         "no evidence rewritten, nothing enqueued again")
        return caught.exception

    def test_a_saved_bar_whose_field_names_fold_together_stops_the_restart_before_anything_is_resumed(self):
        folded = '{} [^\n]*states "CLOSE" more than once under the engine\'s case-insensitive match'
        for where in ("pending", "outbox", "staged"):
            with self.subTest(where=where):
                self.setUp()
                if where != "outbox":
                    self.assert_restart_refused(where, folded.format(where))
                    continue
                # The damaged outbox bar is a part already queued, so its
                # staged copy still holds it undamaged: copies that disagree
                # stop the margin check first, which runs before the
                # field-name check, and a person decides which copy is right
                # (docs/manual/redelivery.md, "What can go wrong"). The
                # field-name check still reads the outbox copy on its own.
                self.assert_restart_refused(where, 'staged [^\n]*cannot be judged: its copies disagree[^\n]*'
                                                   'also in outbox ')
                self.assertRegex(self.saved_keys_refusal(), folded.format(where))

    @staticmethod
    def repeat_close(name):
        """A damage for folded_bar_left_at: the saved bar's text with name, a JSON spelling of close, stated before
        each raw.close it holds. A plain JSON reader keeps only the last, so the bar's hash still matches."""
        def damage(item):
            text = json.dumps(item, separators=(",", ":"))
            return text.replace('"raw":{', '"raw":{"' + name + '":1.25,')
        return damage

    def test_a_saved_bar_stating_a_field_twice_exactly_stops_the_restart_before_anything_is_resumed(self):
        # The pending input and staged lines are decoded with every pair kept,
        # so a repeat a plain JSON reader would collapse is still refused
        # (docs/manual/market-data.md, "What happens to the file").
        for where in ("pending", "staged"):
            for spelling in ("close", "\\u0063lose"):
                with self.subTest(where=where, spelling=spelling):
                    self.setUp()
                    if where == "staged":
                        # The staged reader is strict itself, so the line is refused as it is read.
                        import delivery
                        self.assert_restart_refused(where, 'line [0-9]+ states the field "close" twice',
                                                    self.repeat_close(spelling), delivery.DeliveryRecordInvalid)
                        continue
                    self.assert_restart_refused(where, '{} [^\n]*states "close" more than once under the engine\'s '
                                                       'case-insensitive match'.format(where),
                                                self.repeat_close(spelling))

    def test_a_saved_bar_whose_type_field_is_spelled_in_another_case_is_still_judged_at_the_restart(self):
        # The engine matches the envelope's type field case-insensitively, so
        # TYPE names the input's type there; and a type field folded beside
        # another is refused before either is read (ADR 0015, fail closed).
        # The margin check runs first and needs an exact text type of every
        # pending input, so a renamed one stops there; the field-name check
        # still reads TYPE as the type when given the same file
        # (docs/manual/ibkr-adapter.md, "The margin ratio").
        def renamed(item):
            return json.dumps(self.fold_close(item), separators=(",", ":")).replace('"type":', '"TYPE":', 1)

        def doubled(item):
            return json.dumps(self.fold_close(item), separators=(",", ":")).replace(
                '"type":"{}"'.format(BAR), '"type":"{}","Type":"{}"'.format(RECONCILIATION_TYPE, BAR), 1)

        for damage, pattern in ((renamed, 'pending [^\n]*cannot be judged: the pending input states no event type'),
                                (doubled, 'pending [^\n]*states "Type" more than once')):
            with self.subTest(damage=damage.__name__):
                self.setUp()
                self.assert_restart_refused("pending", pattern, damage)
                if damage is renamed:
                    self.assertRegex(self.saved_keys_refusal(), 'pending [^\n]*states "CLOSE" more than once')

    def saved_keys_refusal(self, pending=None, outbox=(), refused=True):
        """check_saved_keys' refusal for a pending text (none when None) and outbox entry texts, with no delivery;
        None when refused is False and nothing is refused. Neither file is rewritten either way."""
        import delivery
        if pending is not None:
            Path(self.pending).write_text(pending)
        if outbox:
            Path(self.pending + ".outbox").write_text("[" + ",".join(outbox) + "]")
        files = [Path(self.pending), Path(self.pending + ".outbox")]
        before = [f.read_bytes() if f.exists() else None for f in files]
        check = functools.partial(delivery.check_saved_keys, PendingInput(self.pending),
                                  Outbox(self.pending + ".outbox"), None)
        if not refused:
            check()
            self.assertEqual([f.read_bytes() if f.exists() else None for f in files], before)
            return None
        with self.assertRaises(OutboxInvalid) as caught:
            check()
        self.assertEqual([f.read_bytes() if f.exists() else None for f in files], before, "nothing rewritten")
        message = str(caught.exception)
        self.assertTrue(message.startswith("Saved inputs refused at start: "), message)
        self.assertTrue(message.split("\n")[-1].startswith("Nothing is resumed or sent: "), message)
        return message

    # -- a saved session close is held to the stream reader's close rule at the restart --
    # read_stream takes a close only at its session's NYSE close, with that
    # instant as its event_time and exactly its period_end and instrument_ids
    # (ADR 0021; docs/manual/market-data.md, "What happens to the file"). A
    # close an earlier build saved in the pending input, the outbox or the
    # staged file is held to the same rule before anything is resumed or
    # sent (ADR 0015, fail closed).
    CLOSE_ID = "close-a"

    @staticmethod
    def saved_close(where, end="2027-01-14T21:00:00Z", at=None, payload=None, version=1, plain=False):
        """A saved close's JSON text: a pending envelope, or an outbox entry with its envelope (plain: without)."""
        payload = {"period_end": end, "instrument_ids": ["SPY"]} if payload is None else payload
        envelope = {"id": DeliveryTests.CLOSE_ID, "type": CLOSED, "schema_version": version,
                    "event_time": end if at is None else at, "payload": payload}
        if where == "pending":
            return json.dumps(envelope, separators=(",", ":"))
        entry = {"id": DeliveryTests.CLOSE_ID, "event_type": CLOSED, "schema_version": version,
                 "event_time": envelope["event_time"], "payload": payload}
        if not plain:
            entry["envelope"] = envelope
        return json.dumps(entry, separators=(",", ":"))

    def saved_close_refusal(self, where, **close):
        """check_saved_keys' refusal for one saved close, pending or in the outbox."""
        text = self.saved_close(where, **close)
        return self.saved_keys_refusal(pending=text) if where == "pending" else self.saved_keys_refusal(
            outbox=(text,))

    @staticmethod
    def staged_close(end=None, at=None, payload=None):
        """A damage for folded_bar_left_at: the saved close with its period_end end, event time at or payload
        replaced in its entry and its envelope alike, its payload hash made again."""
        def damage(item):
            envelope = item.get("envelope", item)
            body = dict(envelope["payload"]) if payload is None else payload
            if end is not None:
                body["period_end"] = end
            for target in (item, envelope) if "envelope" in item else (item,):
                target["payload"] = body
                if at is not None or end is not None:
                    target["event_time"] = at if at is not None else end
            raw = json.dumps(body, separators=(",", ":"), allow_nan=False)
            envelope["payload_hash"] = hashlib.sha256(raw.encode()).hexdigest()
            return json.dumps(item, separators=(",", ":"))
        return damage

    def test_a_queued_close_not_at_its_nyse_close_is_refused_at_start_naming_the_outbox_element(self):
        for end, why in (("2027-01-14T20:00:00Z", "closes session 2027-01-14 at 2027-01-14T20:00:00Z, which is not "
                                                  "that session's NYSE close 2027-01-14T21:00:00Z"),
                         ("2027-11-26T21:00:00Z", "closes session 2027-11-26 at 2027-11-26T21:00:00Z, which is not "
                                                  "that session's NYSE close 2027-11-26T18:00:00Z"),
                         ("2027-01-16T21:00:00Z", "closes session 2027-01-16, which is not an NYSE trading day"),
                         ("2031-01-15T21:00:00Z", "closes session 2031-01-15, in a year the NYSE calendar does not "
                                                  "cover")):
            with self.subTest(end=end):
                self.setUp()
                message = self.saved_close_refusal("outbox", end=end)
                self.assertIn('\noutbox {}.outbox element 1: "{}" {}'.format(self.pending, self.CLOSE_ID, why),
                              message)

    def test_a_staged_close_not_at_its_nyse_close_is_refused_at_start_naming_the_staged_line(self):
        self.assert_restart_refused(
            "staged", '\nstaged [^\n]* line 5: "[^"]*" closes session 2027-01-12 at 2027-01-12T20:00:00Z, which is '
                      'not that session\'s NYSE close 2027-01-12T21:00:00Z',
            self.staged_close(end="2027-01-12T20:00:00Z"), kind=CLOSED)

    def test_a_pending_close_not_at_its_nyse_close_is_refused_at_start_before_it_is_asked_again(self):
        message = self.saved_close_refusal("pending", end="2027-01-14T20:00:00Z")
        self.assertIn('\npending {}: "{}" closes session 2027-01-14 at 2027-01-14T20:00:00Z, which is not that '
                      'session\'s NYSE close 2027-01-14T21:00:00Z'.format(self.pending, self.CLOSE_ID), message)
        self.assertIn("a pending input was waiting and may already have released orders", message.split("\n")[-1])

    def test_a_pending_close_with_a_nested_envelope_field_is_judged_on_its_own_type_and_payload(self):
        # A pending input is the envelope itself (PendingInput.load checks no
        # field set), so a nested envelope field, in any spelling, cannot hide
        # its own close from the rule (ADR 0015, fail closed).
        for nested in ({"envelope": {}}, {"Envelope": {"type": "x"}}):
            with self.subTest(nested=nested):
                self.setUp()
                item = json.loads(self.saved_close("pending", end="2027-01-14T20:00:00Z"))
                item.update(nested)
                message = self.saved_keys_refusal(pending=json.dumps(item, separators=(",", ":")))
                self.assertIn('\npending {}: "{}" closes session 2027-01-14 at 2027-01-14T20:00:00Z, which is not '
                              'that session\'s NYSE close 2027-01-14T21:00:00Z'.format(self.pending, self.CLOSE_ID),
                              message)

    EVENT_TIME = ("closes session 2027-01-14 with event time 2027-01-14T13:30:00Z, which is not its period_end "
                  "2027-01-14T21:00:00Z (ADR 0021)")

    def test_a_queued_close_whose_event_time_is_not_its_period_end_is_refused_at_start(self):
        message = self.saved_close_refusal("outbox", at="2027-01-14T13:30:00Z")
        self.assertIn('\noutbox {}.outbox element 1: "{}" {}'.format(self.pending, self.CLOSE_ID, self.EVENT_TIME),
                      message)

    def test_a_staged_close_whose_event_time_is_not_its_period_end_is_refused_at_start(self):
        self.assert_restart_refused(
            "staged", '\nstaged [^\n]* line 5: "[^"]*" {}'.format(re.escape(self.EVENT_TIME.replace("-14", "-12"))),
            self.staged_close(at="2027-01-12T13:30:00Z"), kind=CLOSED)

    def test_a_pending_close_whose_event_time_is_not_its_period_end_is_refused_at_start(self):
        message = self.saved_close_refusal("pending", at="2027-01-14T13:30:00Z")
        self.assertIn('\npending {}: "{}" {}'.format(self.pending, self.CLOSE_ID, self.EVENT_TIME), message)

    def test_a_saved_close_missing_or_adding_a_payload_field_is_refused_at_start_wherever_it_is_saved(self):
        end = "2027-01-14T21:00:00Z"
        fields = "closes a session with a payload that does not carry exactly the fields instrument_ids, period_end"
        version = "is market.session.closed version 2, which the data job does not write"
        cases = (("missing period_end", {"payload": {"instrument_ids": ["SPY"]}}, fields),
                 ("missing instrument_ids", {"payload": {"period_end": end}}, fields),
                 ("extra field", {"payload": {"period_end": end, "instrument_ids": ["SPY"], "note": 1}}, fields),
                 ("Period_End", {"payload": {"Period_End": end, "instrument_ids": ["SPY"]}}, fields),
                 ("version true", {"version": True}, "has no schema version"),
                 ("version 1.0", {"version": 1.0}, "has no schema version"),
                 ("version missing", {"version": None}, "has no schema version"),
                 ("version 2", {"version": 2}, version))
        for where in ("pending", "outbox", "plain outbox"):
            for name, close, why in cases:
                with self.subTest(where=where, case=name):
                    self.setUp()
                    plain = where == "plain outbox"
                    text = self.saved_close(where.split()[-1], plain=plain, **close)
                    if name == "version missing" and where != "pending":
                        # The outbox loader already refuses an entry with no schema_version (check_at_start).
                        continue
                    if name == "version missing":
                        item = json.loads(text)
                        for target in (item, item.get("envelope", {})):
                            target.pop("schema_version", None)
                        text = json.dumps(item, separators=(",", ":"))
                    message = (self.saved_keys_refusal(pending=text) if where == "pending"
                               else self.saved_keys_refusal(outbox=(text,)))
                    self.assertRegex(message, '\n{} [^\n]*: "{}" {}'.format(
                        where.split()[-1], self.CLOSE_ID, re.escape(why)))
        for name, payload in (("missing period_end", {"instrument_ids": ["SPY"]}),
                              ("Period_End", {"Period_End": end, "instrument_ids": ["SPY"]})):
            with self.subTest(where="staged", case=name):
                self.setUp()
                self.assert_restart_refused("staged", '\nstaged [^\n]* line 5: "[^"]*" {}'.format(
                    re.escape(fields)), self.staged_close(payload=payload), kind=CLOSED)

    def test_a_saved_close_that_cannot_be_parsed_is_refused_at_start_wherever_it_is_saved(self):
        end = "2027-01-14T21:00:00Z"
        events = "has an event time that is not an RFC 3339 time with its zone"
        unread = "closes a session with no period_end that can be read"
        cases = (("period_end no zone", {"end": "2027-01-14T21:00:00", "at": end}, unread),
                 ("period_end impossible", {"end": "2027-02-30T21:00:00Z", "at": end}, unread),
                 ("period_end out of range", {"end": "9999-12-31T23:00:00-05:00", "at": end}, unread),
                 ("event_time a number", {"at": 1800000000}, events),
                 ("event_time text", {"at": "yesterday"}, events),
                 ("event_time impossible", {"at": "2027-02-30T21:00:00Z"}, events),
                 ("event_time missing", {"at": None}, events),
                 ("payload not an object", {"payload": ["SPY"]}, "has a payload that is not a JSON object"),
                 ("ids empty", {"payload": {"period_end": end, "instrument_ids": []}},
                  "closes a session whose instrument_ids is not a non-empty list"),
                 ("ids unsorted", {"payload": {"period_end": end, "instrument_ids": ["SPY", "QQQ"]}},
                  'closes a session whose instrument ids are not strictly ascending: "QQQ" follows "SPY"'),
                 ("ids not UTF-8", {"payload": {"period_end": end, "instrument_ids": ["\ud800"]}},
                  "closes a session whose instrument id 1 is not valid UTF-8 text"))
        for where in ("pending", "outbox"):
            for name, close, why in cases:
                with self.subTest(where=where, case=name):
                    self.setUp()
                    if where == "outbox" and name in ("event_time missing", "payload not an object"):
                        # The outbox loader already refuses these entries (check_at_start).
                        continue
                    text = self.saved_close(where, **{k: v for k, v in close.items() if v is not None})
                    if name == "event_time missing":
                        item = json.loads(text)
                        for target in (item, item.get("envelope", {})):
                            target.pop("event_time", None)
                        text = json.dumps(item, separators=(",", ":"))
                    message = (self.saved_keys_refusal(pending=text) if where == "pending"
                               else self.saved_keys_refusal(outbox=(text,)))
                    self.assertRegex(message, '\n{} [^\n]*: "{}" {}'.format(where, self.CLOSE_ID, re.escape(why)))
        for name, damage, why in (
                ("period_end impossible", self.staged_close(end="2027-02-30T21:00:00Z", at="2027-01-12T21:00:00Z"),
                 unread),
                ("ids unsorted", self.staged_close(payload={"period_end": "2027-01-12T21:00:00Z",
                                                           "instrument_ids": ["SPY", "QQQ"]}),
                 "closes a session whose instrument ids are not strictly ascending")):
            with self.subTest(where="staged", case=name):
                self.setUp()
                self.assert_restart_refused("staged", '\nstaged [^\n]* line 5: "[^"]*" {}'.format(
                    re.escape(why)), damage, kind=CLOSED)

    def test_an_upgrade_with_one_bad_close_queued_and_another_staged_stops_before_anything_is_resumed_or_sent(self):
        # An earlier build queued a part holding a close at the wrong hour (its
        # staged copy alike) and staged a rest holding a close whose event time
        # is not its period_end; the valid close between them is not named.
        # Every bad close is named in one refusal, before anything is resumed.
        import delivery
        self.folded_bar_left_at("outbox", self.staged_close(end="2027-01-12T20:00:00Z"), CLOSED, chunk=6)
        staged_path = Path(self.pending + DELIVERED_SUFFIX + delivery.STAGED_SUFFIX)
        record_path = Path(self.pending + DELIVERED_SUFFIX)
        lines = [json.loads(line) for line in staged_path.read_text().splitlines()]
        closes = [n for n, e in enumerate(lines) if e["event_type"] == CLOSED]
        self.assertEqual(len(closes), 3)
        record = json.loads(record_path.read_text())
        queued = record["batches"][-1]["staged"]["queued"]
        self.assertLess(closes[0], queued, "the first close is in the queued part")
        self.assertGreaterEqual(closes[1], queued, "the second and third are still staged")
        texts = [json.dumps(e, separators=(",", ":")) for e in lines]
        texts[closes[0]] = self.staged_close(end="2027-01-12T20:00:00Z")(lines[closes[0]])
        texts[closes[2]] = self.staged_close(at="2027-01-14T13:30:00Z")(lines[closes[2]])
        text = "".join(t + "\n" for t in texts)
        staged_path.write_text(text)
        record["batches"][-1]["staged"]["sha256"] = hashlib.sha256(text.encode()).hexdigest()
        record_path.write_text(json.dumps(record, separators=(",", ":")))
        outbox = json.loads(Path(self.pending + ".outbox").read_text())
        element = next(n for n, e in enumerate(outbox, 1) if e["event_type"] == CLOSED)
        message = str(self.assert_restart_refused(
            "staged", "\noutbox [^\n]* element {}: [^\n]*closes session 2027-01-12 at 2027-01-12T20:00:00Z".format(
                element), left=False))
        self.assertRegex(message, "\nstaged [^\n]* line {}: [^\n]*closes session 2027-01-12 at".format(closes[0] + 1))
        self.assertRegex(message, "\nstaged [^\n]* line {}: [^\n]*{}".format(closes[2] + 1, re.escape(self.EVENT_TIME)))
        self.assertNotIn("2027-01-13", message, "the valid close is not named")
        self.assertEqual(json.loads(record_path.read_text())["batches"][-1]["staged"]["queued"], queued)

    def test_todays_valid_closes_pass_the_start_check_in_every_saved_place(self):
        for end, at in (("2027-01-14T21:00:00Z", None), ("2027-01-14T16:00:00-05:00", "2027-01-14T21:00:00Z"),
                        ("2027-11-26T18:00:00Z", "2027-11-26T13:00:00-05:00"),
                        ("2027-07-15T20:00:00.000Z", "2027-07-15T16:00:00-04:00")):
            for where in ("pending", "outbox", "plain outbox"):
                with self.subTest(end=end, where=where):
                    self.setUp()
                    text = self.saved_close(where.split()[-1], end=end, at=at, plain=where == "plain outbox")
                    if where == "pending":
                        self.assertIsNone(self.saved_keys_refusal(pending=text, refused=False))
                    else:
                        self.assertIsNone(self.saved_keys_refusal(outbox=(text,), refused=False))
        with self.subTest(where="staged"):
            # An early close spelled with its New York offset, left staged,
            # is read through the start scan and the restart goes on.
            self.setUp()
            self.folded_bar_left_at("staged", self.staged_close(end="2027-11-26T13:00:00-05:00"), CLOSED)
            self.assert_restart_passes_the_saved_input_check()

    def assert_restart_passes_the_saved_input_check(self):
        """A restart gets past check_saved_keys: the next start step, the book basis check, is reached."""
        import delivery

        class Reached(Exception):
            pass

        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4), \
                mock.patch.object(AdapterLoop, "_check_book_basis", side_effect=Reached):
            restarted = self.loop()
            with self.assertRaises(Reached):
                restarted.start()
            restarted.close()

    def test_an_earlier_runs_staged_close_is_not_held_to_the_close_rule_at_start(self):
        # Only a batch of the run now running can be resumed; an earlier
        # run's batch is dropped, never sent (Deliverer.scan_staged_at_start;
        # ADR 0027), so its bad close does not stop the start.
        self.folded_bar_left_at("staged", self.staged_close(end="2027-01-12T20:00:00Z"), CLOSED)
        record_path = Path(self.pending + DELIVERED_SUFFIX)
        record = json.loads(record_path.read_text())
        record["batches"][-1]["run"] = "run-earlier"
        record_path.write_text(json.dumps(record, separators=(",", ":")))
        self.assert_restart_passes_the_saved_input_check()

    def test_saved_inputs_that_are_not_closes_are_not_held_to_the_close_rule(self):
        # Only an input typed market.session.closed is a close; a bar, a
        # retraction, the adapter's own snapshot, reconciliation and marks have
        # no period_end rule here.
        for kind in (BAR, "market.session.retracted", ACCOUNT_SNAPSHOT_TYPE, RECONCILIATION_TYPE, MARK,
                     BROKER_SNAPSHOT_TYPE):
            for where in ("pending", "outbox"):
                with self.subTest(kind=kind, where=where):
                    self.setUp()
                    text = self.saved_close(where, payload={"note": 1}, at="yesterday").replace(
                        '"' + CLOSED + '"', '"' + kind + '"')
                    if where == "pending":
                        self.assertIsNone(self.saved_keys_refusal(pending=text, refused=False))
                    else:
                        self.assertIsNone(self.saved_keys_refusal(outbox=(text,), refused=False))

    def test_a_saved_input_refusal_shows_each_field_name_masked_escaped_and_cut(self):
        # A damaged name is shown as the margin stops show an ID (relay's
        # _shown_name; ADR 0028): an account number inside it masked, a line
        # break escaped so the refusal stays on one line, and cut to 64.
        for name in ("xDU1234567", "xDU1234567\nNothing to see", "x" * 200 + "DU1234567"):
            with self.subTest(name=name[:20]):
                raw = '{{{},{}}}'.format(json.dumps(name) + ":1", json.dumps(name.upper()) + ":2")
                bar = '{{"id":"bar-1","type":"{}","payload":{{"raw":{}}}}}'.format(BAR, raw)
                message = self.saved_keys_refusal(pending=bar)
                self.assertNotIn("DU1234567", message)
                self.assertNotIn("1234567", message)
                lines = message.split("\n")
                self.assertEqual(len(lines), 3, "one refusal line between the heading and the stop line")
                self.assertRegex(lines[1], r'^pending [^ ]+: "bar-1" states "[^"]*(\u2026)?"? more than once')
                shown = lines[1].split(" states ", 1)[1].rsplit(" more than once", 1)[0]
                self.assertLessEqual(len(shown), 64)

    def test_a_saved_close_refusal_shows_its_instrument_ids_masked_and_cut(self):
        # The out-of-order instrument IDs a close refusal quotes are shown as
        # the margin stops show an ID (relay's _shown_name; ADR 0028).
        for first, second in (("zDU1234567", "aDU7654321"), ("z" * 200, "y" + "x" * 200)):
            with self.subTest(first=first[:12]):
                self.setUp()
                message = self.saved_close_refusal("pending", payload={"period_end": "2027-01-14T21:00:00Z",
                                                                       "instrument_ids": [first, second]})
                self.assertNotIn("1234567", message)
                self.assertNotIn("7654321", message)
                line = next(x for x in message.split("\n") if "strictly ascending" in x)
                shown = line.split("strictly ascending: ", 1)[1]
                later, earlier = shown.split(" follows ")
                for name in (later, earlier):
                    self.assertTrue(name.startswith('"'), name)
                    self.assertLessEqual(len(name), 64, name)

    def test_a_saved_input_refusal_is_headed_for_saved_inputs_not_only_market_data(self):
        # The own and envelope field names of any saved input are held to the
        # rule (ADR 0015, fail closed), so a pending reconciliation with a
        # folded envelope field stops under a heading that does not call it
        # market data; a bar's heading is the same.
        folded = ('{{"id":"rec-1","type":"{}","envelope":{{"id":"rec-1","source":"a","Source":"b"}}}}'
                  .format(RECONCILIATION_TYPE))
        bar = '{{"id":"bar-1","type":"{}","payload":{{"raw":{{"close":1,"CLOSE":2}}}}}}'.format(BAR)
        for pending in (folded, bar):
            with self.subTest(pending=pending[:20]):
                self.setUp()
                message = self.saved_keys_refusal(pending=pending)
                self.assertTrue(message.startswith("Saved inputs refused at start: "), message)
                self.assertNotIn("Saved market-data", message)
                self.assertRegex(message, 'pending [^\n]*"(rec|bar)-1" states "[^"]*" more than once')
                # Each line gives the rule it breaks; the heading names none.
                self.assertRegex(message, 'more than once[^\n]*, so the engine could read a field other than the '
                                          'adapter marks\n')

    def test_a_saved_input_refusal_with_a_pending_input_waiting_says_to_check_ibkr_before_the_file_list(self):
        # The last line, the one a failed-unit page shows, carries the
        # margin stops' released-orders warning before their do-not-edit list
        # whenever a pending file is there (docs/manual/ibkr-adapter.md,
        # "The margin ratio").
        folded = '{{"id":"bar-1","type":"{}","payload":{{"raw":{{"close":1,"CLOSE":2}}}}}}'.format(BAR)
        clean = '{{"id":"bar-0","type":"{}","payload":{{"raw":{{"close":1}}}}}}'.format(BAR)
        payload = '{"raw":{"close":1,"CLOSE":2}}'
        entry = ('{{"id":"bar-2","event_type":"{0}","schema_version":1,"event_time":"2027-01-15T21:00:00Z",'
                 '"payload":{1},"envelope":{{"id":"bar-2","type":"{0}","schema_version":1,'
                 '"event_time":"2027-01-15T21:00:00Z","payload":{1}}}}}').format(BAR, payload)
        for pending, outbox, warned in ((folded, (), True), (clean, (entry,), True), (None, (entry,), False)):
            with self.subTest(pending=pending is not None, warned=warned):
                self.setUp()
                last = self.saved_keys_refusal(pending, outbox).split("\n")[-1]
                self.assertTrue(last.startswith("Nothing is resumed or sent: "), last)
                check = "a pending input was waiting and may already have released orders: check IBKR's open orders"
                self.assertEqual(check in last, warned, last)
                files = last.index("developer intervention required; do not edit the files: ")
                if warned:
                    self.assertLess(last.index(check), files)
                for path in (self.pending, self.pending + ".outbox", self.pending + ".handover",
                             self.pending + ".handover.decisions", self.pending + ".run-ended"):
                    self.assertIn(path, last[files:])

    def staged_move(self, judge, entry, **changes):
        """One line queued and one still to move (docs/manual/market-data.md, "What happens to the file")."""
        outbox = Outbox(self.pending + ".outbox")
        outbox.extend([])
        move = delivery.Deliverer(str(self.streams), self.pending + DELIVERED_SUFFIX, outbox, self.engine_log,
                                  None, None, judge_moving=judge)
        staged = move.staged.write([json.dumps(_adapter_entry("head")), json.dumps(entry)])
        staged.update(changes)
        move.record.begin(dict(run=RUN, snapshot="head", staged=staged,
                               files=[dict(name="boost-2027-01-14.jsonl", sha256="1" * 64, lines=1)]))
        move.record.mark_queued(1)
        return move, outbox

    def test_a_move_with_no_judge_is_refused(self):
        with self.subTest("omitted"), self.assertRaisesRegex(TypeError, "judge_moving"):
            delivery.Deliverer(str(self.streams), self.pending + DELIVERED_SUFFIX, None, self.engine_log, None, None)
        with self.subTest("explicit None"):
            move, outbox = self.staged_move(None, _adapter_entry("tail"))
            files = [Path(p) for p in (outbox.path, move.record.path, move.staged.path)]
            before = [p.read_bytes() for p in files]
            with (mock.patch.object(outbox, "extend") as extend, mock.patch.object(move.record, "advance") as advance,
                  self.assertRaises(outbox_guard.WhileRunningRefused) as caught):
                move.deliver()
            self.assertEqual(str(caught.exception), "no running judge is wired for the staged move")
            extend.assert_not_called()
            advance.assert_not_called()
            self.assertEqual([p.read_bytes() for p in files], before)

    def test_staged_loading_refusals_come_before_the_judge(self):
        tail = _adapter_entry("tail")
        missing = dict(tail)
        del missing["event_type"]
        invalid = "line 2 is not an outbox entry"
        cases = [
            ("missing event type", missing, {}, invalid),
            ("payload", dict(tail, payload=[]), {}, invalid),
            ("envelope", dict(_stream_entry("tail"), envelope=[]), {}, invalid),
            ("non-finite", _adapter_entry("tail", {"x": float("inf")}), {},
             "line 2 holds a number the adapter never writes"),
            ("digest", tail, dict(sha256="0" * 64), "it is not the file of 2 entries the delivery record names"),
            ("count", tail, dict(entries=3), "it is not the file of 3 entries the delivery record names"),
        ]
        for name, entry, changes, reason in cases:
            with self.subTest(name):
                self.setUp()
                judge = mock.Mock()
                move, outbox = self.staged_move(judge, entry, **changes)
                with self.assertRaises(DeliveryRecordInvalid) as caught:
                    move.deliver()
                self.assertEqual(str(caught.exception),
                                 f"the staged batch {move.staged.path} cannot be read: {reason}. Nothing more of the "
                                 "batch is delivered: never edit it; restore it and the delivery record from the "
                                 'backup as they were (docs/manual/market-data.md, "What happens to the file")')
                judge.assert_not_called()
                self.assertEqual(outbox.load(), [])
                self.assertEqual(move.record.load()[-1]["staged"]["queued"], 1)

    def test_a_stop_between_a_parts_outbox_write_and_its_record_sends_nothing_twice(self):
        import delivery
        for method in ("mark_queued", "advance"):
            with self.subTest(method=method):
                self.setUp()
                written = session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY])
                write_stream(self.folder, FRIDAY, written)
                with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
                    loop = self.loop()
                    loop.start()
                    with mock.patch.object(delivery.DeliveryRecord, method,
                                           side_effect=OSError("synthetic: the machine stopped")):
                        with self.assertRaises(OSError):
                            self.settle(loop)
                    loop.close()
                    self.assertEqual(len(loop.outbox.load()), 4, "the part was written; its record was not")
                    restarted = self.loop()
                    restarted.start()
                    self.settle(restarted)
                self.assert_each_once_in_order(written)
                self.assertEqual(len(self.brokers()), 1)

    @contextlib.contextmanager
    def stop_at_the_second_part(self):
        """The machine stops as the batch's second part is put in the outbox: nothing of that part is written."""
        real, parts = Outbox.extend, []

        def extend(outbox, entries):
            entries = list(entries)
            if any("envelope" in e or "run" in e for e in entries):
                parts.append(entries)
                if len(parts) == 2:
                    raise OSError("synthetic: the machine stopped")
            real(outbox, entries)
        with mock.patch.object(Outbox, "extend", extend):
            yield

    def test_a_stop_between_parts_resumes_with_the_next_part(self):
        import delivery
        written = session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY])
        write_stream(self.folder, FRIDAY, written)
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
            loop = self.loop()
            loop.start()
            with self.stop_at_the_second_part(), self.assertRaises(OSError):
                self.settle(loop)
            loop.close()
            self.assertEqual(len(self.ids()), 4)
            self.assertEqual(loop.outbox.load(), [])
            with self.assertLogs("ibkr", level="INFO") as logs:
                restarted = self.loop()
                restarted.start()
                self.settle(restarted)
        self.assert_each_once_in_order(written)
        outcome = [line for line in logs.output if "outcome=" in line]
        self.assertEqual(len(outcome), 1, outcome)
        self.assertIn("inputs=6 answered=6 struck=0 resumed=1 outcome=delivered", outcome[0])

    def test_one_queued_line_and_one_outcome_line_for_a_batch_sent_in_parts(self):
        # The same-day probe judges a batch by these two lines (probe.py).
        import delivery
        write_stream(self.folder, FRIDAY, session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY]))
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4), self.assertLogs("ibkr", level="INFO") as logs:
            loop = self.loop()
            loop.start()
            self.settle(loop)
        queued = [line for line in logs.output if "ibkr stream queued" in line]
        outcome = [line for line in logs.output if "outcome=" in line]
        self.assertEqual(len(queued), 1, queued)
        self.assertTrue(queued[0].endswith(" inputs=10"), queued[0])
        self.assertEqual(len(outcome), 1, outcome)
        self.assertIn("inputs=10 answered=10 struck=0 outcome=delivered", outcome[0])

    def test_a_fresh_run_between_parts_drops_the_earlier_batch_and_a_resume_gets_it_whole(self):
        import delivery
        written = session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY])
        write_stream(self.folder, FRIDAY, written)
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
            loop = self.loop()
            loop.start()
            with self.stop_at_the_second_part(), self.assertRaises(OSError):
                self.settle(loop)
            loop.close()
            log, engine = self.fresh_run()
            fresh = self.loop(engine=engine, engine_log=log)
            fresh.start()
            self.settle(fresh)
            fresh.close()
            self.assertEqual([e["type"] for e in engine.inputs()[1:]], FIRST + DAY, "the fresh run's own")
            self.assertEqual(self.records(), [(RUN, "dropped"), ("run-b", "queued")])
            resumed = self.loop()
            resumed.start()
            self.settle(resumed)
        self.assert_each_once_in_order(written)
        self.assertEqual(len(self.brokers()), 2, "the resumed run's files again behind a fresh snapshot")

    def make_legacy(self):
        """Turn the delivery record into what the earlier build wrote: the batch whole in the outbox, no parts."""
        import delivery
        path = Path(self.pending + DELIVERED_SUFFIX)
        record = json.loads(path.read_text())
        for batch in record["batches"]:
            batch.pop("staged", None)
        path.write_text(json.dumps(record, separators=(",", ":")))
        staged = Path(self.pending + DELIVERED_SUFFIX + delivery.STAGED_SUFFIX)
        if staged.exists():
            staged.unlink()

    def test_a_batch_an_earlier_build_left_whole_in_the_outbox_goes_on_in_parts_each_input_once(self):
        # The earlier build put the whole batch in the outbox in one write and
        # recorded it queued with no parts; it stopped with an input awaiting
        # its reply. This build takes it up from those files as they are: the
        # rest beyond one part leaves the outbox for the staged file, and
        # every input reaches the engine once, in order.
        import delivery
        written = session_envelopes(self.sessions(12))
        write_stream(self.folder, FRIDAY, written)
        loop = self.loop(engine=self.stopping(3, commits=True))
        loop.start()
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 1000), self.assertRaises(EngineUnavailable):
            self.settle(loop)
        loop.close()
        self.make_legacy()
        self.assertEqual(len(loop.outbox.load()), len(FIRST) + 24 + 1 - 2, "the earlier build's whole batch")
        self.assertIsNotNone(PendingInput(self.pending).load(), "an input awaits its reply")
        sizes = self.outbox_writes()
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
            restarted = self.loop()
            restarted.start()
            self.settle(restarted)
        self.assert_each_once_in_order(written)
        self.assertLessEqual(len([n for n in sizes if n > 5]), 3,
                             "the earlier build's outbox is rewritten whole only until the rest moves out: " + str(sizes))
        batch = restarted.delivery.record.load()[-1]
        self.assertEqual(batch["state"], "queued")
        self.assertEqual(batch["staged"]["queued"], batch["staged"]["entries"])

    def legacy_batch(self, sessions=12, between=None):
        """The earlier build's state: a whole batch in the outbox, recorded queued with no parts, an input awaiting
        its reply; between, when given, a non-batch entry the outbox holds behind the batch's between-th entry."""
        import delivery
        written = session_envelopes(self.sessions(sessions))
        write_stream(self.folder, FRIDAY, written)
        loop = self.loop(engine=self.stopping(3, commits=True))
        loop.start()
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 1000), self.assertRaises(EngineUnavailable):
            self.settle(loop)
        loop.close()
        self.make_legacy()
        if between is not None:
            path = Path(self.pending + ".outbox")
            entries = json.loads(path.read_text())
            entries.insert(between, {"id": "ibkr:test.input:between", "event_type": "test.input",
                                     "schema_version": 1, "event_time": "2027-01-14T22:05:00Z",
                                     "payload": {"input": "between"}})
            path.write_text(json.dumps(entries, separators=(",", ":")))
            return written, entries[between + 1]["id"]
        return written, None

    def test_an_earlier_builds_batch_with_another_input_among_it_goes_on_in_order_each_once(self):
        # A report the earlier build recorded behind part of the batch: the
        # rest moves out around it, and it still goes once, never after the
        # stream entry it was recorded ahead of.
        import delivery
        written, after = self.legacy_batch(between=10)
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
            restarted = self.loop()
            restarted.start()
            self.settle(restarted)
        self.assert_each_once_in_order(written)
        sent = {e["id"]: e["sequence"] for e in self.engine.inputs()}
        self.assertIn("ibkr:test.input:between", sent)
        self.assertLess(sent["ibkr:test.input:between"], sent[after])

    def test_an_earlier_builds_batch_moved_to_parts_says_one_queued_line_and_one_outcome(self):
        import delivery
        written, _ = self.legacy_batch()
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4), self.assertLogs("ibkr", level="INFO") as logs:
            restarted = self.loop()
            restarted.start()
            self.settle(restarted)
        self.assert_each_once_in_order(written)
        queued = [line for line in logs.output if "ibkr stream queued" in line]
        outcome = [line for line in logs.output if "outcome=" in line]
        self.assertEqual(len(queued), 1, queued)
        self.assertIn(" resumed=1", queued[0])
        self.assertEqual(len(outcome), 1, outcome)
        import re
        counts = dict(re.findall(r" (inputs|answered|struck)=(\d+)", outcome[0]))
        self.assertEqual(int(counts["answered"]) + int(counts["struck"]), int(counts["inputs"]), outcome[0])
        self.assertIn("outcome=delivered", outcome[0])
        self.assertTrue(queued[0].endswith(" inputs={} resumed=1".format(counts["inputs"])), queued[0])

    def test_a_stop_while_an_earlier_builds_batch_moves_to_parts_sends_each_input_once(self):
        # Stopped after the staged file is written and before the record
        # names it, or after the record names it and before the moved
        # entries leave the outbox: the next start finishes the move, and
        # nothing is sent twice or skipped.
        import delivery
        for method in ((delivery.DeliveryRecord, "restage"), (Outbox, "strike_all")):
            with self.subTest(method=method[1]):
                self.setUp()
                written, _ = self.legacy_batch()
                real, calls = getattr(*method), []

                def stops_once(*args, **kwargs):
                    calls.append(args)
                    if len(calls) == 1:
                        raise OSError("synthetic: the machine stopped")
                    return real(*args, **kwargs)
                with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
                    first = self.loop()
                    first.start()
                    with mock.patch.object(*method, stops_once), self.assertRaises(OSError):
                        self.settle(first)
                    first.close()
                    sizes = self.outbox_writes()
                    with self.assertLogs("ibkr", level="INFO") as logs:
                        restarted = self.loop()
                        restarted.start()
                        self.settle(restarted)
                self.assert_each_once_in_order(written)
                self.assertLessEqual(len([n for n in sizes if n > 5]), 3,
                                     "the move is finished at once, not sent from the whole outbox: " + str(sizes))
                # The same-day probe's contract (probe.py): one queued line and
                # one outcome line, each counting the inputs still to settle at
                # the stop once: the batch's own, less the two the earlier build
                # answered and the one it left awaiting its reply, which the
                # stopped start asked for again.
                import re
                queued = [line for line in logs.output if "ibkr stream queued" in line]
                outcome = [line for line in logs.output if "outcome=" in line]
                self.assertEqual(len(queued), 1, queued)
                self.assertEqual(len(outcome), 1, outcome)
                counts = {k: int(v) for k, v in re.findall(r" (inputs|answered|struck)=(\d+)", outcome[0])}
                left = len(FIRST) + 24 + 1 - 3
                self.assertEqual(counts["inputs"], left, outcome[0])
                self.assertEqual(counts["answered"] + counts["struck"], counts["inputs"], outcome[0])
                self.assertIn("outcome=delivered", outcome[0])
                self.assertTrue(queued[0].endswith(" inputs={} resumed=1".format(left)), queued[0])

    def test_a_small_batch_an_earlier_build_left_before_its_reconciliation_stops_for_a_person(self):
        written = session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY])
        write_stream(self.folder, FRIDAY, written)
        loop = self.loop(engine=self.stopping(2, commits=False))
        loop.start()
        with self.assertRaises(EngineUnavailable):
            self.settle(loop)
        loop.close()
        self.make_legacy()
        # A committed, its reconciliation still queued.
        self.assert_unpaired_stop(self.loop())

    def test_a_small_batch_an_earlier_build_left_after_its_reconciliation_goes_on_as_it_is(self):
        import delivery
        written = session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY])
        write_stream(self.folder, FRIDAY, written)
        loop = self.loop(engine=self.stopping(3, commits=True))
        loop.start()
        with self.assertRaises(EngineUnavailable):
            self.settle(loop)
        loop.close()
        self.make_legacy()
        restarted = self.loop()
        restarted.start()
        self.settle(restarted)
        self.assert_each_once_in_order(written)
        self.assertNotIn("staged", restarted.delivery.record.load()[-1])
        self.assertFalse(Path(self.pending + DELIVERED_SUFFIX + delivery.STAGED_SUFFIX).exists())

    def test_a_staged_file_changed_after_it_was_recorded_stops_before_anything_more_is_sent(self):
        import delivery
        write_stream(self.folder, FRIDAY, session_envelopes([date(2027, 1, 12), date(2027, 1, 13), FRIDAY]))
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
            loop = self.loop(engine=self.stopping(5, commits=False))
            loop.start()
            with self.assertRaises(EngineUnavailable):
                self.settle(loop)
            loop.close()
            staged = Path(self.pending + DELIVERED_SUFFIX + delivery.STAGED_SUFFIX)
            kept = staged.read_bytes()
        for change in ("a line dropped", "the same length, other content", "missing"):
            with self.subTest(change=change):
                staged.write_bytes(kept)
                lines = kept.decode().splitlines(keepends=True)
                if change == "a line dropped":
                    staged.write_text("".join(lines[:-1]))
                elif change == "missing":
                    staged.unlink()
                else:
                    last = lines[-1].replace('"SPY"', '"SPX"')
                    self.assertNotEqual(last, lines[-1])
                    staged.write_text("".join(lines[:-1] + [last]))
                received = list(self.engine.received)
                with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
                    restarted = self.loop()
                    with contextlib.closing(restarted), self.assertRaises(DeliveryRecordInvalid) as caught:
                        restarted.start()
                self.assertIn(str(staged), str(caught.exception))
                self.assertEqual(self.engine.received, received, "even the queued part must wait")

    def test_a_record_with_parts_not_as_the_adapter_writes_them_is_refused(self):
        file = {"name": "boost-2027-01-14.jsonl", "sha256": "0" * 64, "lines": 2}
        for staged in ({"entries": 4, "queued": 5, "sha256": "0" * 64}, {"entries": 4, "queued": 0},
                       {"entries": 0, "queued": 0, "sha256": "0" * 64}, {"entries": 4, "queued": -1, "sha256": "0" * 64},
                       {"entries": 4, "queued": True, "sha256": "0" * 64}, {"entries": 4, "queued": 1, "sha256": "x"},
                       {"entries": 4, "queued": False, "sha256": "0" * 64},
                       {"entries": 4, "queued": 0.0, "sha256": "0" * 64},
                       {"entries": 4.0, "queued": 0, "sha256": "0" * 64},
                       {"entries": True, "queued": 0, "sha256": "0" * 64}, "parts"):
            with self.subTest(staged=staged):
                Path(self.pending + DELIVERED_SUFFIX).write_text(json.dumps({"batches": [{
                    "run": RUN, "snapshot": "s", "state": "queued", "journal_checked": "close-window",
                    "files": [file], "staged": staged}]}))
                from delivery import DeliveryRecord
                with self.assertRaises(DeliveryRecordInvalid):
                    DeliveryRecord(self.pending + DELIVERED_SUFFIX).load()


    def test_a_record_naming_a_later_batch_behind_one_with_parts_still_staged_is_refused(self):
        file = {"name": "boost-2027-01-13.jsonl", "sha256": "0" * 64, "lines": 2}
        later = dict(file, name="boost-2027-01-14.jsonl")
        from delivery import DeliveryRecord
        for state, refused in (("queued", True), ("dropped", False)):
            with self.subTest(state=state):
                Path(self.pending + DELIVERED_SUFFIX).write_text(json.dumps({"batches": [
                    {"run": RUN, "snapshot": "s1", "state": state, "journal_checked": "close-window",
                     "files": [file], "staged": {"entries": 4, "queued": 2, "sha256": "0" * 64}},
                    {"run": RUN, "snapshot": "s2", "state": "queued", "journal_checked": "close-window",
                     "files": [later], "staged": {"entries": 4, "queued": 4, "sha256": "0" * 64}}]}))
                record = DeliveryRecord(self.pending + DELIVERED_SUFFIX)
                if refused:
                    with self.assertRaises(DeliveryRecordInvalid):
                        record.load()
                else:
                    self.assertEqual(len(record.load()), 2)


class StreamReadTests(unittest.TestCase):
    def test_a_valid_file_is_read_in_order(self):
        with tempfile.TemporaryDirectory() as d:
            written = session_envelopes([FRIDAY])
            path = write_stream(Path(d), FRIDAY, written)
            digest = hashlib.sha256(path.read_bytes()).hexdigest()
            stream = read_stream(str(path), RUN, CONFIGURATION_HASH, STRATEGY_VERSION)
        self.assertEqual(stream.envelopes, written)
        self.assertEqual((stream.name, stream.session, stream.sha256), (path.name, FRIDAY, digest))


    def test_a_close_stamped_with_an_offset_closes_its_new_york_session(self):
        with tempfile.TemporaryDirectory() as d:
            written = session_envelopes([FRIDAY])
            written[1] = _envelope(CLOSED, 1, written[1]["id"], written[1]["event_time"],
                                   {"period_end": "2027-01-14T16:00:00-05:00", "instrument_ids": ["SPY"]}, sequence=2)
            path = write_stream(Path(d), FRIDAY, written)
            stream = read_stream(str(path), RUN, CONFIGURATION_HASH, STRATEGY_VERSION)
        self.assertEqual((stream.first, stream.session), (FRIDAY, FRIDAY))


class MarketOpenTests(unittest.TestCase):
    def test_open_only_from_the_open_to_the_close_of_an_nyse_session(self):
        cases = [
            (datetime(2027, 1, 14, 14, 29, 59, tzinfo=timezone.utc), False),   # 09:29:59 New York
            (datetime(2027, 1, 14, 14, 30, tzinfo=timezone.utc), True),        # the open
            (datetime(2027, 1, 14, 20, 59, 59, tzinfo=timezone.utc), True),
            (datetime(2027, 1, 14, 21, 0, tzinfo=timezone.utc), False),        # the close
            (datetime(2027, 1, 16, 15, 0, tzinfo=timezone.utc), False),        # a Saturday
            (datetime(2026, 11, 26, 15, 0, tzinfo=timezone.utc), False),       # Thanksgiving
            (datetime(2026, 11, 27, 17, 59, tzinfo=timezone.utc), True),       # the early close day, 12:59
            (datetime(2026, 11, 27, 18, 0, tzinfo=timezone.utc), False),       # its 1 p.m. close
            (datetime(2026, 7, 14, 13, 45, tzinfo=timezone.utc), True),        # summer time: 09:45 New York
        ]
        for at, want in cases:
            with self.subTest(at=at):
                self.assertIs(market_open(at), want)


class StreamFolderRuleTests(unittest.TestCase):
    """The adapter and the data job find a run's stream folder by one rule: each case is laid out once, read by both."""

    def setUp(self):
        adapter_dir = str(tests_dir.parents[1])
        if adapter_dir not in sys.path:
            sys.path.insert(0, adapter_dir)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.streams = self.root / "boost"
        self.streams.mkdir()
        repo = tests_dir.parents[2]
        self.cfg = json.loads((repo / "deploy" / "etc" / "engines" / "boost.config").read_text())

    def engine(self, name):
        return LoggedEngine(str(self.root / (name + ".log")), configuration=self.cfg)

    def folder(self, name):
        (self.streams / name).mkdir()

    def found(self, engine):
        """(the adapter's folder name, the data job's), "refused" where one refuses."""
        from delivery import stream_run
        from marketdata import tidata
        log = str(engine.path)
        try:
            adapter = stream_run(str(self.streams), log)
        except StreamRefused:
            adapter = "refused"
        try:
            data = tidata.stream_run(str(self.streams), log, tidata.read_engine_log(log))
        except tidata.Refused:
            data = "refused"
        return adapter, data

    def first_run(self, approved=False):
        first = self.engine("run-a")
        if approved:
            approve(first, str(self.engine("run-0").path))
        commit_bar(first, "input-a")
        self.folder("run-a")
        return first

    def test_a_fresh_run_with_its_own_folder_takes_it(self):
        self.assertEqual(self.found(self.first_run()), ("run-a", "run-a"))

    def test_a_crash_resume_keeps_the_first_runs_folder(self):
        for approved in (False, True):
            with self.subTest(approved=approved):
                self.setUp()
                first = self.first_run(approved)
                resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
                commit(resumed, "input-c")
                self.assertEqual(self.found(resumed), ("run-a", "run-a"))

    def test_a_crash_resume_with_a_folder_of_its_own_name_too_is_refused(self):
        first = self.first_run()
        resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
        self.folder("run-c")
        self.assertEqual(self.found(resumed), ("refused", "refused"))

    def test_an_unapproved_second_start_with_the_same_configuration_and_as_of_is_refused(self):
        self.first_run()
        again = self.engine("run-b")
        commit(again, "input-b")
        self.assertEqual(self.found(again), ("refused", "refused"))

    def test_a_resume_of_a_run_that_committed_only_its_configuration_is_refused(self):
        first = self.engine("run-a")
        self.folder("run-a")
        resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
        self.assertEqual(self.found(resumed), ("refused", "refused"))

    def test_a_copy_still_being_written_is_never_taken_for_the_run(self):
        first = self.first_run()
        resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
        lines = Path(resumed.path).read_bytes().splitlines(keepends=True)
        Path(resumed.path).write_bytes(b"".join(lines[:3]))
        self.assertEqual(self.found(resumed), ("refused", "refused"))

    def test_an_approved_fresh_run_never_takes_an_earlier_runs_folder(self):
        self.first_run()
        fresh = self.engine("run-b")
        approve(fresh, str(self.root / "run-a.log"))
        self.assertEqual(self.found(fresh), ("run-b", "run-b"))

    def test_a_start_repeating_the_runs_input_ids_with_other_records_is_refused(self):
        self.first_run()
        again = self.engine("run-b")
        commit(again, "input-a", payload={"input": "another payload"})
        self.assertEqual(self.found(again), ("refused", "refused"))

    def test_a_resume_of_an_approved_run_that_crashed_after_its_approval_keeps_its_folder(self):
        first = self.engine("run-a")
        approve(first, str(self.engine("run-0").path))
        self.folder("run-a")
        resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
        self.assertEqual(self.found(resumed), ("run-a", "run-a"))

    def test_an_unreadable_log_of_another_runs_folder_is_warned_of_and_stops_the_start(self):
        self.folder("run-old")
        (self.root / "run-old.log").write_text("written by another build\n")
        other = LoggedEngine(str(self.root / "run-older.log"), configuration=self.cfg,
                             started_at="2026-10-15T13:30:00Z")
        commit(other, "input-x")
        with open(other.path, "a", encoding="utf-8") as f:
            f.write("a damaged tail\n")
        self.folder("run-older")
        fresh = self.first_run(approved=True)
        with self.assertLogs("ibkr", level="WARNING") as logs, contextlib.redirect_stderr(io.StringIO()) as err:
            self.assertEqual(self.found(fresh), ("refused", "refused"))
        self.assertEqual(len(logs.output), 1, logs.output)
        self.assertIn(str(self.streams / "run-old"), logs.output[0])
        self.assertIn(str(self.streams / "run-old"), err.getvalue())
        self.assertNotIn("run-older", logs.output[0] + err.getvalue(),
                         "a log whose first records name another run is never read further")

    def test_a_logs_head_names_the_identity_its_whole_log_does(self):
        from marketdata import tidata
        from relay import ResolveRefused, head_identity, run_identity
        plain = self.first_run()
        approved = self.engine("run-b")
        approve(approved, str(plain.path))
        commit(approved, "input-b")
        for engine in (plain, approved):
            with self.subTest(log=engine.path.name):
                log = str(engine.path)
                self.assertEqual(head_identity(log), run_identity(log))
                self.assertEqual(tidata.head_identity(log), tidata.read_engine_log(log).identity)
        def record(kind, ident):
            return ('{"record":{"kind":"%s","envelope":{"id":"%s","type":"t","recorded_at":"2026-10-16T13:30:00Z"}}}'
                    '\n' % (kind, ident))
        # The second group opening with a decision: no group but an input's.
        decision_first = ('{"log_version":1}\n' + record("input", "configuration:x") + '{"commit":{}}\n'
                          + record("decision", "d") + '{"commit":{}}\n')
        for text in ("", '{"log_version":1}', '{"log_version":1}\n', '{"log_version":1}\n{"commit":{}}\n',
                     decision_first):
            with self.subTest(log=text):
                Path(self.root, "bad.log").write_text(text)
                with self.assertRaises(ResolveRefused):
                    head_identity(str(self.root / "bad.log"))
                with self.assertRaises(tidata.Refused):
                    tidata.head_identity(str(self.root / "bad.log"))

    def test_an_unreadable_log_whose_first_records_name_the_run_is_refused(self):
        first = self.first_run()
        resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
        commit(resumed, "input-c")
        with open(first.path, "a", encoding="utf-8") as f:
            f.write("a damaged tail\n")
        self.assertEqual(self.found(resumed), ("refused", "refused"))

    def test_a_log_whose_records_do_not_follow_their_record_hashes_is_never_taken_for_the_run(self):
        # An envelope field changed after the engine wrote it, its stored
        # record hash kept: the stored hashes still match, the chain over the
        # records does not.
        for edited in ("the first run's", "the resume's", "both"):
            with self.subTest(edited=edited):
                self.setUp()
                first = self.first_run()
                commit(first, "input-b")
                resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
                commit(resumed, "input-c")
                logs = {"the first run's": [first.path], "the resume's": [resumed.path],
                        "both": [first.path, resumed.path]}[edited]
                for path in logs:
                    text = Path(path).read_text(encoding="utf-8")
                    self.assertIn('"id":"input-b"', text)
                    Path(path).write_text(text.replace('"id":"input-b"', '"id":"input-z"', 1), encoding="utf-8")
                self.assertEqual(self.found(resumed), ("refused", "refused"))

    def test_a_resume_whose_first_logs_head_cannot_be_read_stops_and_is_never_sent_to_a_warm_up(self):
        from delivery import stream_run
        from marketdata import tidata
        first = self.first_run()
        resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
        commit(resumed, "input-c")
        lines = Path(first.path).read_bytes().splitlines(keepends=True)
        Path(first.path).write_bytes(b"a damaged header\n" + b"".join(lines[1:]))
        log = str(resumed.path)
        with contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(StreamRefused) as adapter:
                stream_run(str(self.streams), log)
            with self.assertRaises(tidata.Refused) as data:
                tidata.stream_run(str(self.streams), log, tidata.read_engine_log(log), warn=lambda text: None)
        for refusal in (str(adapter.exception), str(data.exception)):
            self.assertIn(str(self.streams / "run-a"), refusal)
            self.assertIn("restore", refusal)

    def test_a_resume_whose_first_log_is_damaged_is_still_stopped_when_a_folder_of_its_own_name_exists(self):
        from delivery import stream_run
        from marketdata import tidata
        first = self.first_run()
        resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
        commit(resumed, "input-c")
        lines = Path(first.path).read_bytes().splitlines(keepends=True)
        Path(first.path).write_bytes(b"a damaged header\n" + b"".join(lines[1:]))
        self.folder("run-c")
        log = str(resumed.path)
        with contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(StreamRefused) as adapter:
                stream_run(str(self.streams), log)
            with self.assertRaises(tidata.Refused) as data:
                tidata.stream_run(str(self.streams), log, tidata.read_engine_log(log), warn=lambda text: None)
        for refusal in (str(adapter.exception), str(data.exception)):
            self.assertIn(str(self.streams / "run-a"), refusal)
            self.assertIn("cannot be matched to any run", refusal)

    def test_a_resume_whose_first_log_is_missing_is_told_it_is_a_resume_never_to_run_a_warm_up(self):
        from delivery import Deliverer, stream_run
        from marketdata import tidata
        first = self.first_run(approved=True)
        resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
        commit(resumed, "input-c")
        os.remove(first.path)
        log = str(resumed.path)
        with self.assertRaises(StreamRefused) as adapter:
            stream_run(str(self.streams), log)
        with self.assertRaises(tidata.Refused) as data:
            tidata.stream_run(str(self.streams), log, tidata.read_engine_log(log))
        # The adapter's own refusal still names the restore; the data job's
        # stops for the owner instead (market-data.md, "A crash resume").
        self.assertIn("restore that run's log beside it", str(adapter.exception))
        self.assertNotIn("restore that run's log beside it", str(data.exception))
        self.assertIn("puts that run's own log back beside it as the engine wrote it", str(data.exception))
        for refusal in (str(adapter.exception), str(data.exception)):
            self.assertIn("crash resume of an earlier run", refusal)
            self.assertIn("committed delivered inputs beyond its configuration", refusal)
            self.assertIn(str(self.streams / "run-a"), refusal)
            self.assertIn("do not run a warm-up under this name", refusal)
            self.assertNotIn("Run it once", refusal)
        check = Deliverer(str(self.streams), str(self.root / "record.json"), None, log, None, None,
                          judge_moving=None)
        with self.assertRaises(StreamRefused) as checked:
            check.check()
        self.assertNotIn("Run it once", str(checked.exception))

    def test_a_resume_with_no_folder_of_any_run_and_no_first_log_still_gets_the_resume_message(self):
        from delivery import stream_run
        from marketdata import tidata
        first = self.engine("run-a")
        commit_bar(first, "input-a")
        resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
        os.remove(first.path)
        log = str(resumed.path)
        with self.assertRaises(StreamRefused) as adapter:
            stream_run(str(self.streams), log)
        with self.assertRaises(tidata.Refused) as data:
            tidata.stream_run(str(self.streams), log, tidata.read_engine_log(log))
        for refusal in (str(adapter.exception), str(data.exception)):
            self.assertIn("crash resume of an earlier run", refusal)
            self.assertNotIn("Run it once", refusal)

    def test_a_fresh_run_whose_log_holds_an_operator_input_is_told_to_run_the_warm_up_not_refused_as_a_resume(self):
        from delivery import Deliverer, stream_run
        from marketdata import tidata
        fresh = self.engine("run-b")
        commit(fresh, "operator-kill-switch:1", kind="operator.kill_switch.set")
        log = str(fresh.path)
        self.assertEqual(stream_run(str(self.streams), log), "run-b")
        self.assertEqual(tidata.stream_run(str(self.streams), log, tidata.read_engine_log(log)), "run-b")
        check = Deliverer(str(self.streams), str(self.root / "record.json"), None, log, None, None,
                          judge_moving=None)
        with self.assertRaises(StreamRefused) as checked:
            check.check()
        self.assertIn("Run it once", str(checked.exception))

    def test_a_resume_holding_copied_bars_gets_the_resume_message_counting_delivered_inputs_only(self):
        from delivery import stream_run
        from marketdata import tidata
        first = self.engine("run-a")
        commit_bar(first, "input-a")
        commit(first, "operator-kill-switch:1", kind="operator.kill_switch.set")
        resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
        os.remove(first.path)
        log = str(resumed.path)
        with self.assertRaises(StreamRefused) as adapter:
            stream_run(str(self.streams), log)
        with self.assertRaises(tidata.Refused) as data:
            tidata.stream_run(str(self.streams), log, tidata.read_engine_log(log))
        for refusal in (str(adapter.exception), str(data.exception)):
            self.assertIn("already holds 1 committed delivered inputs beyond its configuration", refusal)

    def test_a_resume_that_crashed_after_the_broker_snapshot_and_before_the_first_bar_is_told_it_is_a_resume(self):
        import snapshot
        from delivery import stream_run
        from marketdata import tidata
        first = self.engine("run-a")
        commit(first, "broker-snapshot-1", kind=snapshot.BROKER_SNAPSHOT_TYPE,
               version=snapshot.BROKER_SNAPSHOT_VERSION, payload={"as_of": "2027-01-14T22:05:00Z"})
        resumed = LoggedEngine.resumed(str(first.path), str(self.root / "run-c.log"))
        os.remove(first.path)
        log = str(resumed.path)
        with self.assertRaises(StreamRefused) as adapter:
            stream_run(str(self.streams), log)
        with self.assertRaises(tidata.Refused) as data:
            tidata.stream_run(str(self.streams), log, tidata.read_engine_log(log))
        for refusal in (str(adapter.exception), str(data.exception)):
            self.assertIn("already holds 1 committed delivered inputs beyond its configuration", refusal)
            self.assertIn("crash resume of an earlier run", refusal)
            self.assertNotIn("Run it once", refusal)

    def test_a_fresh_run_with_only_configuration_approval_and_a_kill_switch_is_told_to_run_the_warm_up(self):
        from delivery import Deliverer
        self.first_run()
        fresh = self.engine("run-b")
        approve(fresh, str(self.root / "run-a.log"))
        commit(fresh, "operator-kill-switch:1", kind="operator.kill_switch.set")
        self.assertEqual(self.found(fresh), ("run-b", "run-b"))
        check = Deliverer(str(self.streams), str(self.root / "record.json"), None, str(fresh.path), None, None,
                          judge_moving=None)
        with self.assertRaises(StreamRefused) as checked:
            check.check()
        self.assertIn("Run it once", str(checked.exception))

    def test_the_delivered_kinds_are_one_table_for_both_readers(self):
        import snapshot
        from delivery import DELIVERED_KINDS, kinds
        # The adapter's own inputs in a batch: the account snapshot (Boost's
        # version 3 or an IRA's 4, 6 or 7), the broker snapshot (at either version a
        # log may hold), the mark (Boost's 2 or an IRA's 3, with its contract),
        # and an unresolved name's missing-mark evidence (ADR 0026, amended 2026-10-29).
        self.assertEqual(set(DELIVERED_KINDS), set(kinds.KINDS) | {
            (snapshot.BROKER_SNAPSHOT_TYPE, 1), (snapshot.BROKER_SNAPSHOT_TYPE, snapshot.BROKER_SNAPSHOT_VERSION),
            (snapshot.ACCOUNT_SNAPSHOT_TYPE, snapshot.ACCOUNT_SNAPSHOT_VERSION),
            (snapshot.ACCOUNT_SNAPSHOT_TYPE, snapshot.ACCOUNT_SNAPSHOT_CASH_VERSION),
            (snapshot.ACCOUNT_SNAPSHOT_TYPE, 6), (snapshot.ACCOUNT_SNAPSHOT_TYPE, 7), (snapshot.BROKER_SNAPSHOT_TYPE, 3),
            (snapshot.MARK_TYPE, snapshot.MARK_VERSION), (snapshot.MARK_TYPE, snapshot.MARK_CONTRACT_VERSION),
            ("market.mark.unavailable", 1)})
        self.assertIs(kinds.DELIVERED_KINDS, DELIVERED_KINDS)

    def test_a_true_fresh_run_with_no_folder_is_still_told_to_run_the_warm_up(self):
        from delivery import Deliverer
        self.first_run()
        fresh = self.engine("run-b")
        approve(fresh, str(self.root / "run-a.log"))
        self.assertEqual(self.found(fresh), ("run-b", "run-b"))
        check = Deliverer(str(self.streams), str(self.root / "record.json"), None, str(fresh.path), None, None,
                          judge_moving=None)
        with self.assertRaises(StreamRefused) as checked:
            check.check()
        self.assertIn("Run it once", str(checked.exception))

    def test_a_skipped_logs_remedy_names_the_engines_log_folder_not_the_streams(self):
        from delivery import stream_run
        from marketdata import tidata
        self.folder("run-old")
        (self.root / "run-old.log").write_text("written by another build\n")
        fresh = self.first_run(approved=True)
        log = str(fresh.path)
        warnings = []
        with self.assertLogs("ibkr", level="WARNING") as logs:
            with self.assertRaises(StreamRefused) as adapter:
                stream_run(str(self.streams), log)
        with self.assertRaises(tidata.Refused) as data:
            tidata.stream_run(str(self.streams), log, tidata.read_engine_log(log), warn=warnings.append)
        for text in (logs.output[0], warnings[0], str(adapter.exception), str(data.exception)):
            self.assertIn("cannot be matched to any run", text)
            self.assertIn("the engine's log folder {}".format(self.root), text)
        for refusal in (str(adapter.exception), str(data.exception)):
            self.assertTrue(refusal.startswith("nothing is "), refusal)
        # Both readers stop for the owner and never name a backup restore
        # (docs/manual/market-data.md, "A crash resume").
        for text in (logs.output[0], warnings[0], str(adapter.exception), str(data.exception)):
            self.assertIn("keep the logs and folders as they are and bring it to the owner, who decides what is "
                          "done with them", text)
            self.assertIn("only if a log is an old run's and its run has ended does the owner move the folder "
                          "out of", text)
            self.assertIn("never restore a server snapshot for it", text)
            self.assertNotIn("from the backup", text)
            self.assertNotIn("Once its run has ended", text)


class LogChainTests(unittest.TestCase):
    """Both readers recompute a durable log's record hash chain as internal/journal does (LOG_CHAIN_ALGORITHM)."""

    def setUp(self):
        adapter_dir = str(tests_dir.parents[1])
        if adapter_dir not in sys.path:
            sys.path.insert(0, adapter_dir)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)

    def breaks(self, path):
        """(the adapter's chain_break, the data job's) for the log at path."""
        from marketdata import tidata
        from relay import _committed_groups
        return _committed_groups(str(path)).chain_break, tidata.engine_log.read(str(path)).chain_break

    def canonical_cases(self):
        """The envelopes (and payloads) the canonical bytes are held to: Go's string escapes (<, >, &, U+2028,
        U+2029, control bytes), a time stated at an offset, the largest sequence."""
        base = {"id": "a", "type": "t", "envelope_version": 1, "schema_version": 2,
                "event_time": "2026-10-16T09:30:00.120000000-04:00",
                "recorded_at": "2026-10-16T09:30:00Z", "sequence": 3, "causation_id": "c",
                "source": "s", "strategy_version": "v", "configuration_hash": "h", "payload_hash": "p"}
        payloads = ['{"x":"<&>\\u2028"}', '{"k":"\u2028\u2029 \u00e9 \\u0001"}', '{}']
        return base, [
            (dict(base, id="a<b>&c\u2028d\u2029\u00e9\x01\x08\x0c\t\n\r\x1f\x7f\"\\/"), payloads[0]),
            (dict(base, sequence=18446744073709551615, correlation_id="run<1>"), payloads[1]),
            (dict(base, event_time="2026-10-16T23:45:10.5+05:30", recorded_at="2026-10-17T00:10:00.100200-23:59"),
             payloads[2]),
            (dict(base, event_time="2026-10-16T09:30:00.000000001Z", recorded_at="2026-12-31T23:59:59+00:00"),
             payloads[2]),
        ]

    def test_both_readers_are_one_module(self):
        # The data job and the adapter read the durable log with one reader
        # (adapter/marketdata/engine_log.py): the adapter loads it by its
        # path, the data job from its package.
        import relay
        from marketdata import tidata
        self.assertEqual(os.path.realpath(relay.engine_log.__file__), os.path.realpath(tidata.engine_log.__file__))
        self.assertIs(relay.log_chain_next, relay.engine_log.chain_next)
        self.assertIs(relay.CommittedLog, relay.engine_log.CommittedLog)

    def assert_canonical_bytes(self, cases, wants):
        """Both Python readers (one module, loaded by each) hash and render each case as wants (dicts of canonical
        text and sha256) say."""
        import relay
        from marketdata import tidata
        previous = bytes(32)
        self.assertEqual(len(wants), len(cases))
        for (envelope, payload), want in zip(cases, wants):
            with self.subTest(envelope["id"]):
                digest = hashlib.sha256(previous + b"input" + want["canonical"].encode("utf-8")).digest()
                self.assertEqual(relay.log_chain_next(previous, "input", envelope, payload.encode("utf-8")), digest)
                self.assertEqual(tidata.engine_log.chain_next(previous, "input", envelope, payload.encode("utf-8")),
                                 digest)
                fields = {k: envelope.get(k, "") for k in (relay.ENVELOPE_FIELDS | relay.ENVELOPE_OPTIONAL) - {"payload"}}
                fields.update(event_time=relay._utc(envelope["event_time"]), recorded_at=relay._utc(envelope["recorded_at"]),
                              payload=payload)
                self.assertEqual(relay._canonical_bytes(fields).decode("utf-8"), want["canonical"])
                self.assertEqual(tidata.engine_log.canonical_bytes(fields).decode("utf-8"), want["canonical"])
                self.assertEqual(hashlib.sha256(relay._canonical_bytes(fields)).hexdigest(), want["sha256"])

    def test_the_canonical_envelope_bytes_are_the_engines_own_output(self):
        # Go's own output, run here: the authoritative check. Without a Go
        # toolchain it fails, as the data job's Go-driven tests do.
        import relay
        from marketdata import tidata
        base, cases = self.canonical_cases()
        sent = "".join(json.dumps(envelope, ensure_ascii=False)[:-1] + ',"payload":' + payload + "}\n"
                       for envelope, payload in cases)
        try:
            run = subprocess.run(["go", "run", "./adapter/ibkr/tests/testdata/canonical_vector.go"],
                                 cwd=str(tests_dir.parents[2]), input=sent, text=True, capture_output=True,
                                 timeout=GO_TIMEOUT, env=dict(os.environ, GOTOOLCHAIN="local"))
        except FileNotFoundError:
            self.fail("no Go toolchain on PATH: the canonical bytes are checked against Go's own output")
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assert_canonical_bytes(cases, [json.loads(line) for line in run.stdout.splitlines()])
        previous = bytes(32)
        for unchained in ({}, dict(base, event_time="2026-13-16T09:30:00Z")):
            self.assertIsNone(relay.log_chain_next(previous, "input", unchained, b"{}"))
        with self.assertRaises(TypeError):
            relay._canonical_bytes({"x": 1.5})
        with self.assertRaises(TypeError):
            tidata.engine_log.canonical_bytes({"x": True})

    def test_the_canonical_envelope_bytes_match_a_vector_frozen_from_the_engine(self):
        # Printed once by adapter/ibkr/tests/testdata/canonical_vector.go (internal/event
        # CanonicalEnvelopeBytes, as of the engine at commit 40b2851, hash chain algorithm
        # LOG_CHAIN_ALGORITHM) for canonical_cases(); checked with no Go toolchain.
        _, cases = self.canonical_cases()
        self.assert_canonical_bytes(cases, [
            {"canonical": '{"causation_id":"c","configuration_hash":"h","correlation_id":"","envelope_version":1,"event_time":"2026-10-16T13:30:00.12Z","id":"a\\u003cb\\u003e\\u0026c\\u2028d\\u2029\u00e9\\u0001\\b\\f\\t\\n\\r\\u001f\x7f\\"\\\\/","payload":"{\\"x\\":\\"\\u003c\\u0026\\u003e\\\\u2028\\"}","payload_hash":"p","recorded_at":"2026-10-16T09:30:00Z","schema_version":2,"sequence":3,"source":"s","strategy_version":"v","type":"t"}',
             "sha256": "23a3e9e571eb30718c9fd7193d3de7c3ddb67d820eb7c3760379bab08ebf4a7a"},
            {"canonical": '{"causation_id":"c","configuration_hash":"h","correlation_id":"run\\u003c1\\u003e","envelope_version":1,"event_time":"2026-10-16T13:30:00.12Z","id":"a","payload":"{\\"k\\":\\"\\u2028\\u2029 \u00e9 \\\\u0001\\"}","payload_hash":"p","recorded_at":"2026-10-16T09:30:00Z","schema_version":2,"sequence":18446744073709551615,"source":"s","strategy_version":"v","type":"t"}',
             "sha256": "99a78a4ada7a7eea39d2ba100c97c4c650152603b5cb14cc963253fa96ebbc17"},
            {"canonical": '{"causation_id":"c","configuration_hash":"h","correlation_id":"","envelope_version":1,"event_time":"2026-10-16T18:15:10.5Z","id":"a","payload":"{}","payload_hash":"p","recorded_at":"2026-10-18T00:09:00.1002Z","schema_version":2,"sequence":3,"source":"s","strategy_version":"v","type":"t"}',
             "sha256": "95e35539c413516cd4014f52b81d0c330426dad98afc12f50c4b4103d74ae2ff"},
            {"canonical": '{"causation_id":"c","configuration_hash":"h","correlation_id":"","envelope_version":1,"event_time":"2026-10-16T09:30:00.000000001Z","id":"a","payload":"{}","payload_hash":"p","recorded_at":"2026-12-31T23:59:59Z","schema_version":2,"sequence":3,"source":"s","strategy_version":"v","type":"t"}',
             "sha256": "b7e76cefed5b008baef8afa9c5c1af09c809c2d67b874d9830e903692cae1d45"},
        ])

    def test_a_time_with_an_impossible_offset_follows_no_chain(self):
        import relay
        from marketdata import tidata
        base = {"id": "a", "type": "t", "envelope_version": 1, "schema_version": 2,
                "event_time": "2026-10-16T13:30:00Z", "recorded_at": "2026-10-16T13:30:00Z", "sequence": 3,
                "causation_id": "c", "source": "s", "strategy_version": "v", "configuration_hash": "h",
                "payload_hash": "p"}
        previous = bytes(32)
        self.assertIsNotNone(relay.log_chain_next(previous, "input", base, b"{}"))
        for bad in ("2026-10-17T16:30:00+27:00", "2026-10-16T13:30:00-24:00", "2026-10-16T13:30:00+05:60",
                    "2026-10-16T13:30:00.5-00:99"):
            with self.subTest(bad):
                envelope = dict(base, event_time=bad)
                self.assertIsNone(relay.log_chain_next(previous, "input", envelope, b"{}"))
                self.assertIsNone(tidata.engine_log.chain_next(previous, "input", envelope, b"{}"))
                self.assertFalse(relay._is_time(bad, relay.TIME))
        self.assertTrue(relay._is_time("2026-10-16T13:30:00+23:59", relay.TIME))

    def test_an_engine_log_and_the_doubles_follow_the_chain(self):
        engine = LoggedEngine(str(self.root / "run-a.log"), configuration=json.loads(
            (tests_dir.parents[2] / "deploy" / "etc" / "engines" / "boost.config").read_text()))
        commit(engine, "input-a")
        self.assertEqual(self.breaks(engine.path), (None, None))
        self.assertEqual(self.breaks(tests_dir.parents[1] / "marketdata" / "tests" / "testdata" / "boost-fixture.log"),
                         (None, None))

    def test_a_record_that_does_not_follow_the_chain_is_named_and_a_torn_tail_is_not(self):
        from marketdata import tidata
        engine = LoggedEngine(str(self.root / "run-a.log"), configuration=json.loads(
            (tests_dir.parents[2] / "deploy" / "etc" / "engines" / "boost.config").read_text()))
        commit(engine, "input-a")
        commit(engine, "input-b")
        good = Path(engine.path).read_text(encoding="utf-8")
        for name, text, want in (
                ("an edited id", good.replace('"id":"input-a"', '"id":"input-z"'), 2),
                ("an edited record in the uncommitted tail", good + good.splitlines(keepends=True)[-2].replace(
                    '"sequence":3', '"sequence":4', 1), None)):
            with self.subTest(name):
                Path(engine.path).write_text(text, encoding="utf-8")
                self.assertEqual(self.breaks(engine.path), (want, want))
                if want is None:
                    self.assertIsNone(tidata.read_engine_log(str(engine.path)).chain_break)
                else:
                    with self.assertRaisesRegex(tidata.Refused, "record hash chain at record {}".format(want)):
                        tidata.read_engine_log(str(engine.path))
        # A time no engine writes, which both readers (one module) refuse
        # outright: its envelope is not one the engine writes.
        from relay import ResolveRefused
        Path(engine.path).write_text(good.replace('"event_time":"2027-01-14T22:05:00Z"',
                                                  '"event_time":"2027-13-14T22:05:00Z"', 1), encoding="utf-8")
        with self.assertRaises(tidata.Refused) as data:
            tidata.read_engine_log(str(engine.path))
        with self.assertRaises(ResolveRefused) as adapter:
            read_engine_log(str(engine.path))
        for refusal in (str(data.exception), str(adapter.exception)):
            self.assertIn("its envelope is not an event envelope as the engine writes one", refusal)

    def test_both_readers_refuse_a_record_whose_payload_is_not_last(self):
        from marketdata import tidata
        from relay import ResolveRefused
        engine = LoggedEngine(str(self.root / "run-a.log"), configuration=json.loads(
            (tests_dir.parents[2] / "deploy" / "etc" / "engines" / "boost.config").read_text()))
        lines = Path(engine.path).read_text(encoding="utf-8").splitlines()
        record = json.loads(lines[1])
        record["record"]["envelope"] = dict(reversed(list(record["record"]["envelope"].items())))
        lines[1] = json.dumps(record, separators=(",", ":"))
        Path(engine.path).write_text("\n".join(lines) + "\n", encoding="utf-8")
        with self.assertRaises(tidata.Refused) as data:
            tidata.read_engine_log(str(engine.path))
        with self.assertRaises(ResolveRefused) as adapter:
            read_engine_log(str(engine.path))
        for refusal in (str(data.exception), str(adapter.exception)):
            self.assertIn("its payload does not match its payload hash", refusal)


class RealEngineResumeTests(unittest.TestCase):
    """The record hash chain rule rests on what cmd/engine -resume writes: the real engine, built here, crashed and resumed."""

    def test_a_real_resume_keeps_every_copied_record_hash_and_both_chains_verify(self):
        import signal
        import time
        from delivery import stream_run
        from relay import _committed_groups
        adapter_dir = str(tests_dir.parents[1])
        if adapter_dir not in sys.path:
            sys.path.insert(0, adapter_dir)
        from marketdata import tidata
        repo = tests_dir.parents[2]
        config = str(repo / "deploy" / "etc" / "engines" / "boost.config")
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        root = Path(work.name)
        sockets = tempfile.mkdtemp(dir=os.environ.get("TI_TEST_SOCKET_DIR", "/tmp"))
        self.addCleanup(lambda: shutil.rmtree(sockets, True))
        env = dict(os.environ, GOTOOLCHAIN="local")

        def run(command, **kwargs):
            """command to completion within GO_TIMEOUT, else killed and the test fails with what it printed."""
            try:
                return subprocess.run(command, timeout=GO_TIMEOUT, capture_output=True, text=True, check=True, **kwargs)
            except subprocess.TimeoutExpired as err:
                self.fail("{} did not finish within {} s (TI_TEST_GO_TIMEOUT): {}".format(
                    command[0], GO_TIMEOUT, (err.stdout or b"") + (err.stderr or b"")))
            except FileNotFoundError:
                self.fail("{} is not on PATH: the real engine is built here, so a Go toolchain is required".format(command[0]))
            except subprocess.CalledProcessError as err:
                self.fail("{} failed: {}{}".format(command[0], err.stdout, err.stderr))

        engine_bin, demo_bin = str(root / "engine"), str(root / "boost-demo")
        run(["go", "build", "-ldflags",
             "-X github.com/richard-whittemore/TrendInvesting/internal/buildinfo.Version=resume-test",
             "-o", engine_bin, "./cmd/engine"], cwd=str(repo), env=env)
        run(["go", "build", "-o", demo_bin, "./cmd/boost-demo"], cwd=str(repo), env=env)
        logs = root / "engines"
        logs.mkdir()
        streams = root / "streams" / "boost"
        (streams / "run-a").mkdir(parents=True)
        socket = os.path.join(sockets, "s.sock")

        def stop(engine, sig):
            if engine.poll() is None:
                engine.send_signal(sig)
            try:
                engine.wait(timeout=ENGINE_TIMEOUT)
            except subprocess.TimeoutExpired:
                engine.kill()
                engine.wait()
                self.fail("the engine did not stop within {} s (TI_TEST_ENGINE_TIMEOUT)".format(ENGINE_TIMEOUT))

        def start(name, *extra):
            out = root / (name + ".out")
            with open(out, "w") as sink:
                engine = subprocess.Popen([engine_bin, "-mode", "dry-run", "-config", config,
                                           "-as-of", "2025-01-02T21:00:00Z", "-socket", socket,
                                           "-log", str(logs / (name + ".log")), "-out", str(root / (name + ".journal")),
                                           *extra], stdout=sink, stderr=subprocess.STDOUT)
            self.addCleanup(lambda: engine.poll() is None and (engine.kill(), engine.wait()))
            deadline = time.monotonic() + ENGINE_TIMEOUT
            while time.monotonic() < deadline:
                if "listening on" in out.read_text():
                    return engine
                self.assertIsNone(engine.poll(), out.read_text())
                time.sleep(0.05)
            self.fail("the engine did not listen within {} s (TI_TEST_ENGINE_TIMEOUT): {}".format(
                ENGINE_TIMEOUT, out.read_text()))

        crashed = start("run-a")
        run([demo_bin, "-socket", socket, "-log", str(logs / "run-a.log"), "-config", config, "-sessions", "40"])
        stop(crashed, signal.SIGKILL)
        resumed = start("run-c", "-resume", str(logs / "run-a.log"))
        first, copy = str(logs / "run-a.log"), str(logs / "run-c.log")
        a, c = _committed_groups(first), _committed_groups(copy)
        self.assertGreater(len(a.groups), 2)
        self.assertEqual(c.record_hashes[:len(a.record_hashes)], a.record_hashes)
        self.assertEqual((a.chain_break, c.chain_break), (None, None))
        self.assertEqual((tidata.read_engine_log(first).chain_break, tidata.read_engine_log(copy).chain_break),
                         (None, None))
        self.assertEqual(stream_run(str(streams), copy), "run-a")
        self.assertEqual(tidata.stream_run(str(streams), copy, tidata.read_engine_log(copy)), "run-a")
        stop(resumed, signal.SIGTERM)


if __name__ == "__main__":
    unittest.main()


class OutboxExtendTests(unittest.TestCase):
    def test_an_extend_that_would_name_an_input_twice_writes_nothing(self):
        with tempfile.TemporaryDirectory() as d:
            outbox = Outbox(str(Path(d) / "outbox"))
            entry = {"id": "a", "event_type": "t", "schema_version": 1, "event_time": "2027-01-14T21:00:00Z",
                     "payload": {}}
            outbox.append(entry)
            with self.assertRaises(OutboxInvalid):
                outbox.extend([dict(entry, payload={"x": 1})])
            with self.assertRaises(OutboxInvalid):
                outbox.extend([{"id": "b"}])
            self.assertEqual(outbox.load(), [entry])


def _adapter_entry(ident, payload=None, run=RUN):
    """A whole adapter entry of run, as the delivery writer records it."""
    return {"id": ident, "event_type": "test.input", "schema_version": 1, "event_time": "2027-01-14T21:00:00Z",
            "payload": {"x": 1} if payload is None else payload, "run": run}


def _stream_entry(ident, payload=None, run=RUN):
    """A whole stream entry of run: the envelope repeats the entry's five fields."""
    payload = {"close": "1.5", "market_open": True} if payload is None else payload
    outer = {"id": ident, "event_type": "market.bar", "schema_version": 1, "event_time": "2027-01-14T21:00:00Z",
             "payload": payload}
    envelope = {"id": ident, "type": "market.bar", "schema_version": 1, "event_time": "2027-01-14T21:00:00Z",
                "payload": json.loads(json.dumps(payload)), "correlation_id": run, "sequence": 1}
    return dict(outer, envelope=envelope)


class StagedCopyTests(unittest.TestCase):
    """A staged line is struck against or queued only when it is whole, of its batch, strictly encodable,
    unrepeated and equal to its outbox copy (docs/manual/ibkr-adapter.md, the stop table's staged-batch row)."""

    def _deliverer(self, d, outbox_entries, staged_texts, queued=0):
        outbox = Outbox(str(Path(d) / "outbox"))
        # Written directly, so a fixture the writer refuses still reaches the reader.
        Path(outbox.path).write_text(json.dumps(outbox_entries), encoding="utf-8")
        staged = delivery.StagedBatch(str(Path(d) / "staged"))
        record = staged.write(staged_texts)
        record["queued"] = queued
        batch = {"run": RUN, "snapshot": "snap", "staged": record, "files": [{"name": "boost-2027-01-14.jsonl"}],
                 "state": delivery.QUEUED}
        fake = mock.Mock(spec=["staged", "_outbox", "run", "record", "_tracking", "resume", "_finish_move",
                               "_judge_moving"])
        fake.staged, fake._outbox, fake.run, fake._tracking = staged, outbox, RUN, None
        fake._judge_moving = lambda part, queued: None   # a running judge that takes every part
        return fake, batch, outbox

    def _assert_no_strike(self, d, outbox_entries, staged_texts, reason):
        fake, batch, outbox = self._deliverer(d, outbox_entries, staged_texts)
        before = Path(outbox.path).read_bytes()
        with mock.patch.object(Outbox, "strike_all") as strike_all:
            with self.assertRaises(DeliveryRecordInvalid) as caught:
                delivery.Deliverer._finish_move(fake, batch)
        strike_all.assert_not_called()
        self.assertIn(reason, str(caught.exception))
        self.assertEqual(Path(outbox.path).read_bytes(), before)
        return str(caught.exception)

    def test_finish_move_never_strikes_for_an_incomplete_staged_line(self):
        a, b = _adapter_entry("a"), _adapter_entry("b")
        whole = _stream_entry("tail")
        no_version = dict(whole)
        del no_version["schema_version"]
        other_type = _stream_entry("tail")
        other_type["envelope"]["schema_version"] = 1.0
        no_correlation = _stream_entry("tail")
        del no_correlation["envelope"]["correlation_id"]
        no_batch = dict(_adapter_entry("tail"))
        del no_batch["run"]
        cases = {
            "ID only": ({"id": "tail"}, "line 3 is not an outbox entry"),
            "envelope of the ID only": ({"id": "tail", "envelope": {"id": "tail"}}, "line 3 is not an outbox entry"),
            "no schema_version": (no_version, "line 3 is not an outbox entry"),
            "an extra field": (dict(whole, note="x"), "line 3 is not an outbox entry"),
            "neither run nor envelope": (no_batch, "line 3 is not an outbox entry"),
            "another run": (_adapter_entry("tail", run="other"), "line 3 is not an outbox entry"),
            "another run's envelope": (_stream_entry("tail", run="other"), "line 3 is not an outbox entry"),
            "no correlation_id": (no_correlation, "line 3 is not an outbox entry"),
            "copies differing by type": (other_type, "line 3 is not an outbox entry"),
            "an ID an earlier line names": (_adapter_entry("b"), "line 3 names an input an earlier line names"),
            "an ID an earlier line names, other content": (_adapter_entry("b", {"x": 2}),
                                                           "line 3 names an input an earlier line names"),
        }
        for name, (bad, reason) in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as d:
                self._assert_no_strike(d, [a, b], [delivery._text(a), delivery._text(b), json.dumps(bad)], reason)

    def test_finish_move_never_strikes_for_a_non_finite_staged_line(self):
        a, b = _adapter_entry("a"), _adapter_entry("b")
        for token in ("NaN", "Infinity", "-Infinity", "1e400"):
            bad = '{"event_time":"2027-01-14T21:00:00Z","event_type":"test.input","id":"tail","payload":' \
                  '{"unread":' + token + '},"run":"' + RUN + '","schema_version":1}'
            with self.subTest(token), tempfile.TemporaryDirectory() as d:
                self._assert_no_strike(d, [a, b], [delivery._text(a), delivery._text(b), bad],
                                       "line 3 holds a number the adapter never writes")

    def test_finish_move_never_strikes_when_copies_disagree(self):
        a = _adapter_entry("a")
        held = _adapter_entry("U1234567", {"excess_liquidity": False})
        staged = _adapter_entry("U1234567", {"excess_liquidity": 0})
        with tempfile.TemporaryDirectory() as d:
            text = self._assert_no_strike(d, [a, held], [delivery._text(a), delivery._text(staged)],
                                          "line 2 disagrees with the outbox copy of ")
        self.assertNotIn("U1234567", text)
        self.assertIn(relay._shown_name("U1234567"), text)
        self.assertIn(str(Path(d) / "outbox"), text)

    def test_finish_move_strikes_identical_copies_whatever_their_key_order(self):
        a, b = _adapter_entry("a"), _adapter_entry("b", {"x": 1, "y": 2})
        reordered = json.dumps(dict(reversed(list(dict(b, payload={"y": 2, "x": 1}).items()))))
        with tempfile.TemporaryDirectory() as d:
            fake, batch, outbox = self._deliverer(d, [a, b], [delivery._text(a), reordered])
            delivery.Deliverer._finish_move(fake, batch)
            self.assertEqual(outbox.load(), [])

    def test_next_part_never_queues_a_staged_line_of_no_batch(self):
        a, b = _adapter_entry("a"), _adapter_entry("b")
        no_batch = dict(_adapter_entry("tail"))
        del no_batch["run"]
        no_correlation = _stream_entry("tail")
        del no_correlation["envelope"]["correlation_id"]
        cases = {
            "neither run nor envelope": (json.dumps(no_batch), "line 3 is not an outbox entry"),
            "another run": (json.dumps(_adapter_entry("tail", run="other")), "line 3 is not an outbox entry"),
            "another run's envelope": (json.dumps(_stream_entry("tail", run="other")),
                                       "line 3 is not an outbox entry"),
            "no correlation_id": (json.dumps(no_correlation), "line 3 is not an outbox entry"),
            # Which stop fires: the staged read's, before the outbox writer's own refusal.
            "a non-finite number": (json.dumps(_adapter_entry("tail", {"unread": float("nan")})),
                                    "line 3 holds a number the adapter never writes"),
        }
        for name, (bad, reason) in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as d:
                fake, batch, outbox = self._deliverer(d, [], [delivery._text(a), delivery._text(b), bad], queued=2)
                with self.assertRaises(DeliveryRecordInvalid) as caught:
                    delivery.Deliverer._next_part(fake, batch)
                self.assertIn(reason, str(caught.exception))
                self.assertEqual(outbox.load(), [])
                fake.record.advance.assert_not_called()


class OutboxCopiesTests(unittest.TestCase):
    """A stream entry's two copies agree exactly, as JSON (docs/manual/ibkr-adapter.md, "The margin ratio")."""

    def test_outbox_copies_differing_by_type_are_not_an_entry(self):
        def differing(path, value):
            entry = _stream_entry("m", {"excess_liquidity": False, "nested": {"v": 1}})
            target = entry["envelope"]
            for key in path[:-1]:
                target = target[key]
            target[path[-1]] = value
            return entry

        omitted = _stream_entry("m")
        omitted["event_time"] = None
        del omitted["envelope"]["event_time"]
        cases = {
            "false and 0": differing(("payload", "excess_liquidity"), 0),
            "true and 1": dict(differing(("payload", "excess_liquidity"), 1), payload={"excess_liquidity": True,
                                                                                    "nested": {"v": 1}}),
            "1 and 1.0": differing(("schema_version",), 1.0),
            "nested 1 and 1.0": differing(("payload", "nested", "v"), 1.0),
            "envelope omits event_time": omitted,
        }
        for name, entry in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as d:
                self.assertFalse(relay._is_outbox_entry(entry))
                outbox = Outbox(str(Path(d) / "outbox"))
                Path(outbox.path).write_text(json.dumps([entry]), encoding="utf-8")
                with self.assertRaisesRegex(OutboxInvalid, "not a list of inputs as the adapter records them"):
                    outbox.load()

    def test_agreeing_copies_are_an_entry(self):
        self.assertTrue(relay._is_outbox_entry(_stream_entry("m")))
        with self.subTest("NaN in both copies is not a disagreement"):
            entry = json.loads(json.dumps(_stream_entry("m", {"v": float("nan")})))
            entry["envelope"]["payload"] = entry["payload"]
            self.assertTrue(relay._is_outbox_entry(json.loads(json.dumps(entry))))
