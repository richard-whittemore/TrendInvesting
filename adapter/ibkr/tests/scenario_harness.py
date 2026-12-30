"""The whole-day scenario harness: one fake clock drives the real chain (docs/manual/scenario-tests.md).

A scenario is a trading day, or a few, told as docs/manual/paper-trading.md's
"A paper day" table tells it: the Flex reader's executions proof at 5:30, the
data job's file at 6:05, the adapter's reading and delivery within seconds,
the engine's decision at the close's input, and the order at IB Gateway as a
DAY limit order. Every component reads the same Clock:

- the data job (adapter/marketdata/tidata.py, run in process) as its now;
- the adapter's start command (cli.main, exactly as the server's unit runs
  it, with --streams and --cash-ledger) as its now and its today (the New
  York date of that now; the adapter gets no "today" of its own);
- the fake IB Gateway (fake_tws.FakeTWS, IBKR's callback shapes) as its
  server time and the connection time it gives at each handshake;
- the real engine binary (cmd/engine, built once per test process) as its
  -as-of when it starts, and through the times on every input it is sent;
- the executions proof (flex.py's file, written as the Flex reader writes it)
  as its fetch time.

Only IBKR (the Gateway and its Flex statement) and Massive are stood in for;
every price, account and contract ID here is synthetic. The harness starts
one engine process per scenario at a time and stops only that exact
process, waiting for it (never a broad or group signal): close() stops it
with SIGTERM, and crash_and_resume_engine kills it with SIGKILL and starts a
second, resumed from its log.
"""
import contextlib
import hashlib
import io
import json
import os
import platform
import shutil
import subprocess
import sys
import tempfile
import time
from datetime import datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path
from unittest import mock

tests_dir = Path(__file__).resolve().parent
adapter_dir = tests_dir.parent
repo = adapter_dir.parents[1]
for p in (str(tests_dir), str(adapter_dir), str(adapter_dir.parent)):
    if p not in sys.path:
        sys.path.insert(0, p)

import connection  # noqa: E402
import flex  # noqa: E402
import relay  # noqa: E402
import snapshot  # noqa: E402
from cli import main as adapter_main  # noqa: E402
from engine_client import connector  # noqa: E402
from fake_tws import FakeTWS, contract as fake_contract, contract_details  # noqa: E402
from ibapi_pin import _archive_pin, read_pin  # noqa: E402
from marketdata import nyse_calendar, tidata  # noqa: E402
from real_client import HandoverNotConfirmed  # noqa: E402
from rehearse_paper import ENGINE_TIMEOUT, engine_binary, log_groups  # noqa: E402

NEW_YORK = nyse_calendar.NEW_YORK
ACCOUNT = "DU0000001"  # synthetic paper account
SPY_CON_ID = 756733  # SPY's IBKR contract number, as the other adapter tests use it
HELD = 10  # the starting book's synthetic SPY holding
CASH = Decimal("1000000.00")  # the starting book's synthetic cash
IBKR_LAST = Decimal("650.00")  # IBKR's synthetic last price for SPY
SYNTHETIC_KEY = "synthetic-scenario-key"  # a stand-in for the Massive key: not a credential
# The shortest warm-up the scenario configuration accepts (its five-session
# windows) and one more.
WARM_SESSIONS = 6
# The most adapter steps one run may take before the scenario calls it stuck.
MAX_STEPS = 800

DECIDED = "strategy.targets.decided"
RESULT = "risk.reconciliation.result"
RELEASED = relay.RELEASED
LIFECYCLE = relay.LIFECYCLE_TYPE
RETIRED = relay.RETIRED_TYPE
FILL = relay.FILL_TYPE
RECONCILIATION = snapshot.RECONCILIATION_TYPE
BROKER_SNAPSHOT = snapshot.BROKER_SNAPSHOT_TYPE


def ny(day, hour, minute=0):
    """day at hour:minute on New York's clock."""
    return datetime(day.year, day.month, day.day, hour, minute, tzinfo=NEW_YORK)


def stamp(at):
    return at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def official_close(day):
    """The day's synthetic official close: a steady rise, so Boost holds its invested fraction (docs/manual/boost.md)."""
    return round(400.0 + 0.25 * (day.toordinal() % 1000), 2)


class Clock:
    """The one clock of a scenario: an aware UTC time every component reads, moved only by the scenario.

    It only moves forwards: set and advance refuse an earlier time (AssertionError) and leave the clock where it
    was, so a scenario's steps run in time order (docs/manual/scenario-tests.md)."""

    def __init__(self, at):
        self.at = at.astimezone(timezone.utc)

    def now(self):
        return self.at

    def today(self):
        """The New York date of now: the adapter's session date (docs/manual/paper-trading.md, "A paper day")."""
        return self.at.astimezone(NEW_YORK).date()

    def set(self, at):
        at = at.astimezone(timezone.utc)
        if at < self.at:
            raise AssertionError(f"scenario clock cannot move backwards from {self.at.isoformat()} to {at.isoformat()}")
        self.at = at

    def advance(self, seconds):
        self.set(self.at + timedelta(seconds=seconds))


class ClockedGateway(FakeTWS):
    """The fake IB Gateway on the scenario's clock: its server time is the clock's, and an answer to reqCurrentTime
    moves the clock on by the second the fake's own clock would move. close_before_place closes the socket as the
    next order is to be placed, and the order is refused as the real client refuses it (HandoverNotConfirmed,
    "before"): nothing was handed to IB Gateway (docs/manual/paper-trading.md, "IB Gateway closed the connection as
    an order went out")."""

    def __init__(self, clock):
        self._clock = None  # FakeTWS's own starting server time is not the scenario's: it moves no clock
        super().__init__()
        self._clock = clock
        self.close_before_place = False
        # The clock's New York time at each order placed, beside placed.
        self.placed_at = []

    @property
    def server_time(self):
        return int(self._clock.now().timestamp())

    @server_time.setter
    def server_time(self, value):
        if self._clock is None:
            return
        ahead = value - int(self._clock.now().timestamp())
        if ahead > 0:
            self._clock.advance(ahead)

    def place_order(self, order_id, contract_, order_):
        if self.close_before_place:
            self.close_before_place = False
            self.calls.append(("place_order", order_id))
            self.connected = False
            raise HandoverNotConfirmed(getattr(order_, "orderRef", None), "before")
        super().place_order(order_id, contract_, order_)
        self.placed_at.append(self._clock.now().astimezone(NEW_YORK))


class SyntheticMassive:
    """Massive's endpoints the data job uses, answered with official_close for SPY and no corporate actions."""

    def grouped(self, day):
        close = official_close(day)
        ms = int(ny(day, 0).timestamp()) * 1000
        return {"status": "OK", "adjusted": False, "resultsCount": 1,
                "results": [{"T": "SPY", "o": close, "h": close + 1, "l": close - 1, "c": close, "v": 1000, "t": ms}]}

    def splits(self, first, last):
        return [{"status": "OK", "results": []}]

    def all_dividends(self, first, last):
        return [{"status": "OK", "results": []}]


class AdapterCrashed(Exception):
    """The adapter process died at a synthetic point of one exchange with the engine (Scenario.adapter's
    crash_after_reading and drop_reply_to)."""


class Scenario:
    """One Boost paper account, its engine run, data job, adapter and fake Gateway, all on one Clock.

    Close the scenario (close()) to stop the engine it started; the work folder is removed with it."""

    INSTANCE = "boost"
    ACCOUNT_KEY = "IBKR_ACCOUNT_BOOST"
    ADAPTER = {"client_id": 11, "con_ids": {"SPY": SPY_CON_ID}}
    START_CASH, START_HELD = CASH, HELD

    def __init__(self, start):
        self.clock = Clock(start)
        base = os.environ.get("TI_TEST_SOCKET_DIR") or ("/tmp" if os.access("/tmp", os.W_OK) else None)
        # A short folder: a Unix-domain socket's path is limited to about 100 bytes.
        self.work = Path(tempfile.mkdtemp(prefix="ti-scn-", dir=base))
        self.engine_process = None
        self.run = "run-scenario"
        self.engines = self.work / "engines" / self.INSTANCE
        self.engines.mkdir(parents=True)
        self.flex_dir = self.work / "flex" / self.INSTANCE
        self.flex_dir.mkdir(parents=True)
        self.ledger = self.flex_dir / "cash-movements.jsonl"
        self.engine_log = self.engines / (self.run + ".log")
        self.socket = str(self.work / "e.sock")
        self.streams = self.work / "data" / "streams"
        self.pending = self.work / "adapter" / "pending.json"
        self.pending.parent.mkdir()
        self.adapter_log = self.work / "adapter.log"
        self.gateway = ClockedGateway(self.clock)
        self.gateway.managed_accounts = (ACCOUNT,)
        self.gateway.on_place = self.gateway.accept
        self.cash = self.START_CASH
        self.held = self.START_HELD
        self.book()
        self._write_files()

    # -- the account at IBKR ------------------------------------------------
    def book(self):
        """IBKR's account as the fake Gateway answers it: the scenario's holding and cash (synthetic)."""
        cash = str(self.cash)
        # IBKR's own net liquidation at the read, the holding at a synthetic last price.
        value = str(self.cash + self.held * IBKR_LAST)
        self.gateway.summary = [(ACCOUNT, "NetLiquidation", value, "USD"), (ACCOUNT, "TotalCashValue", cash, "USD"),
                                (ACCOUNT, "ExcessLiquidity", value, "USD")]
        self.gateway.positions = [(ACCOUNT, fake_contract(), Decimal(self.held), 395.0)]

    def _write_files(self):
        (self.work / "secrets.env").write_text("MASSIVE_API_KEY={}\n".format(SYNTHETIC_KEY))
        secrets = self.work / "account.env"
        secrets.write_text("{}={}\n".format(self.ACCOUNT_KEY, ACCOUNT))
        os.chmod(str(secrets), 0o600)
        self.secrets = secrets
        self.adapter_config = self.work / "adapter.json"
        self.adapter_config.write_text(json.dumps(dict({
            "host": "127.0.0.1", "port": 4002, "mode": "paper", "paper_sending_enabled": True,
            "connect_timeout": 2.0, "request_timeout": 0.2, "mark_timeout": 0.2, "heartbeat_interval": 30.0,
            "heartbeat_timeout": 10.0, "restore_timeout": 60.0, "backoff_initial": 0.01, "backoff_max": 0.05,
            "max_connect_attempts": 3, "commission_wait": 30.0}, **self.ADAPTER), indent=2))
        self.versions = repo / "deploy" / "versions.env"
        version, sha, protobuf, protobuf_sha = read_pin(str(self.versions))
        self.ibapi = (tuple(int(p) for p in version.split(".")), protobuf)
        self.record = self.work / "INSTALLED"
        # The record names the pinned file this machine installs from, as provision.sh twsapi writes it.
        arm64 = platform.machine().lower() in ("arm64", "aarch64")
        self.record.write_text("TWSAPI_VERSION={}\nTWSAPI_SHA256={}\nTWSAPI_ARTEFACT={}\nPROTOBUF_VERSION={}\n"
                               "PROTOBUF_SHA256={}\n".format(version, _archive_pin(str(self.versions)) if arm64 else sha,
                                                             "archive" if arm64 else "installer", protobuf, protobuf_sha))

    # -- the clock ------------------------------------------------------------
    def at(self, day, hour, minute=0):
        """Move the scenario's one clock to day at hour:minute, New York."""
        self.clock.set(ny(day, hour, minute))

    # -- the engine -----------------------------------------------------------
    def start_engine(self, first_decided):
        """The owner's first-run approval stating the starting book, then the real engine in paper mode, both at the
        clock's now: -as-of is now, so every session closing before it only warms the indicators and the first
        decided is the first to close after it (cmd/engine, -as-of). first_decided sets the warm-up's first day."""
        self.config = self.work / (self.INSTANCE + ".config")
        self.config.write_text(json.dumps(self.engine_config(first_decided)))
        approval = self.work / "first-run-approval.json"
        approval.write_text(json.dumps(dict({
            "account_id": ACCOUNT, "previous_log": "", "previous_log_final_hash": "", "incident_id": "",
            "approved_by": "scenario", "approved_at": stamp(self.clock.now()), "incident_in_force": None},
            **self.approval_state())))
        out = self.work / "engine.out"
        with open(out, "w") as sink:
            self.engine_as_of = stamp(self.clock.now())
            self.engine_process = subprocess.Popen(
                [engine_binary(), "-mode", "paper", "-config", str(self.config), "-as-of", self.engine_as_of,
                 "-socket", self.socket, "-log", str(self.engine_log), "-out", str(self.work / "engine.journal"),
                 "-approval", str(approval)], stdout=sink, stderr=subprocess.STDOUT)
        self.wait_listening(out)

    def wait_listening(self, out):
        """Wait until the engine started last writes "listening on" to out; fail if it stops or is slow."""
        deadline = time.monotonic() + ENGINE_TIMEOUT
        while "listening on" not in out.read_text():
            if self.engine_process.poll() is not None:
                raise AssertionError("the engine stopped at its start: " + out.read_text())
            if time.monotonic() > deadline:
                raise AssertionError("the engine did not listen within {} s".format(ENGINE_TIMEOUT))
            time.sleep(0.02)

    def engine_config(self, first_decided):
        """The shipped Boost configuration in paper on the synthetic account, its indicators short enough for a
        warm-up of WARM_SESSIONS sessions ending the session before first_decided."""
        cfg = json.loads((repo / "deploy" / "etc" / "engines" / "boost.config").read_text())
        warm = nyse_calendar.sessions(first_decided - timedelta(days=30), first_decided)[-(WARM_SESSIONS + 1):-1]
        cfg.update(mode="paper", account_id=ACCOUNT)
        cfg["boost"].update(warm_up_start=warm[0].isoformat(), trend_days=5, exit_sma=5)
        self.warm_up_start = warm[0]
        return cfg

    def approval_state(self):
        """The first-run approval's strategy state and the starting book the owner checked in IBKR."""
        return {"boost": {"latched": False},
                "starting_book": {"positions": [{"instrument_id": "SPY", "quantity": self.held}],
                                  "total_cash": float(self.cash), "currency": "USD"}}

    def close(self):
        """Stop the engine this scenario started (that one process, SIGTERM, then wait) and remove the work folder."""
        process, self.engine_process = self.engine_process, None
        if process is not None:
            if process.poll() is None:
                process.terminate()
            try:
                process.wait(timeout=ENGINE_TIMEOUT)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
        shutil.rmtree(self.work, True)

    # -- the data job and the Flex reader ----------------------------------------
    def data_job(self, warm_up=False):
        """ti-data once at the clock's now (6:05 in the table); the stream file it wrote."""
        out, err = io.StringIO(), io.StringIO()
        argv = ["--data", str(self.work / "data"), "--streams", str(self.streams), "--config", str(self.config),
                "--engine-log", str(self.engine_log), "--secrets-file", str(self.work / "secrets.env")]
        if warm_up:
            argv += ["--backfill-from", self.warm_up_start.isoformat()]
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            status = tidata.main(argv, now=self.clock.now, client_factory=lambda key: SyntheticMassive())
        written = out.getvalue().strip()
        if status != 0 or not written:
            raise AssertionError("the data job wrote nothing: " + err.getvalue())
        return Path(written)

    def executions_proof(self, executions=(), first_day=None):
        """The Flex reader's executions proof as it writes it at 5:30 on the clock's day: its statement from
        first_day (a week back by default) to today, listing every execution, each (execution ID, aware time)
        (docs/manual/reconciliation.md, "The executions proof"). IBKR's Flex service is the stand-in here."""
        today = self.clock.today()
        fetched = ny(today, 5, 30)
        first_day = first_day or today - timedelta(days=7)
        proof = {"state": "read", "account_id": ACCOUNT, "checked_at": stamp(fetched), "fetched_at": stamp(fetched),
                 "query": "trades", "section": "TradeConfirms", "from_date": first_day.strftime("%Y%m%d"),
                 "to_date": today.strftime("%Y%m%d"),
                 "covered_until": stamp(flex.covered_until(today.strftime("%Y%m%d"), fetched.astimezone(timezone.utc))),
                 "executions": [{"id": i, "at": stamp(at)} for i, at in executions]}
        Path(flex.executions_path(str(self.ledger))).write_text(json.dumps(proof, sort_keys=True) + "\n")

    # -- the adapter ------------------------------------------------------------------
    def adapter(self, until, steps=MAX_STEPS, crash_after_reading=None, drop_reply_to=None):
        """The adapter's start command, run until until() holds (then it is stopped as on request) or it stops by
        itself; its exit status. Reaching the step limit with until() still false is a stalled scenario and fails
        it, never a stop as on request.

        Two synthetic crashes, each named by an input ID. crash_after_reading makes the adapter die just after it
        has read and checked the engine's reply to that input, before acting on it. drop_reply_to is a genuine
        reply loss: the adapter sends that input, waits until the engine's durable log holds it committed, then
        closes the socket without reading a byte of the reply and dies (journal-before-send: "durable means
        possibly sent", ADR 0027 section 4; docs/manual/redelivery.md, "What it does")."""
        argv = ["run", "--config", str(self.adapter_config), "--pending", str(self.pending), "--engine-log",
                str(self.engine_log), "--engine-config", str(self.config), "--socket", self.socket, "--streams", str(self.streams / self.INSTANCE), "--cash-ledger",
                str(self.ledger), "--secrets", str(self.secrets), "--account-key", self.ACCOUNT_KEY,
                "--ibapi-record", str(self.record), "--versions", str(self.versions),
                # No maintenance windows: the host's own schedule is never read.
                "--maintenance", str(self.work / "no-maintenance.json")]
        counted = {"steps": 0, "stalled": False}

        def should_stop():
            counted["steps"] += 1
            if until():
                return True
            if counted["steps"] > steps:
                counted["stalled"] = True
                return True
            return False

        def engine_connect(path, timeout):
            connect = connector(path, timeout)
            if crash_after_reading is None and drop_reply_to is None:
                return connect

            def crashing():
                client = connect()
                decide = client.decide

                def decide_or_crash(envelope):
                    if envelope.get("id") == drop_reply_to:
                        self.send_and_drop_reply(client, envelope)
                    reply = decide(envelope)
                    if envelope.get("id") == crash_after_reading:
                        raise AdapterCrashed("synthetic: the adapter died after reading the reply to "
                                             + crash_after_reading + ", before acting on it")
                    return reply
                client.decide = decide_or_crash
                return client
            return crashing
        # IBKR's account values are taken as ended after ACCOUNT_VALUES_QUIET
        # seconds of quiet on the adapter's monotonic clock, an elapsed-time
        # wait, not a date: shortened here, as the fake sends nothing late.
        with open(self.adapter_log, "a") as log, mock.patch.object(connection, "ACCOUNT_VALUES_QUIET", 0.05):
            status = adapter_main(argv, api_factory=lambda cfg: self.gateway, engine_connect=engine_connect,
                                  should_stop=should_stop, err=log, poll=0.01, ibapi_version=lambda: self.ibapi[0],
                                  protobuf_version=lambda: self.ibapi[1], today=self.clock.today, now=self.clock.now)
        self.gateway.connected = False
        if counted["stalled"]:
            raise AssertionError("the scenario stalled: {} adapter steps passed and its condition never held\n{}".format(
                steps, self.log_tail()))
        return status

    def send_and_drop_reply(self, client, envelope):
        """Send envelope to the engine on client's socket as engine_client frames it (one line of compact JSON),
        wait until the engine's durable log holds it committed, then close the socket with the reply unread and
        raise AdapterCrashed. The engine has written its reply, or is writing it; the adapter never receives it."""
        frame = json.dumps(envelope, separators=(",", ":"), allow_nan=False).encode("utf-8") + b"\n"
        client._sock.sendall(frame)
        deadline = time.monotonic() + ENGINE_TIMEOUT
        while not self.committed(envelope["id"]):
            if time.monotonic() > deadline:
                client.close()
                raise AssertionError("the engine did not commit {} within {} s".format(envelope["id"], ENGINE_TIMEOUT))
            time.sleep(0.01)
        client.close()
        raise AdapterCrashed("synthetic: the adapter lost the reply to {}: the socket closed after the engine "
                             "committed it and before the reply was read".format(envelope["id"]))

    def crash_and_resume_engine(self, name):
        """Kill this scenario's engine process (SIGKILL, that one process only) and resume its run from its durable
        log as the owner would after a crash: a new run name, engine -resume naming the crashed log (docs/manual/
        restart.md). The scenario's engine log becomes the resumed run's; the adapter reads it from then on."""
        process, self.engine_process = self.engine_process, None
        if process is not None:
            if process.poll() is None:
                process.kill()
            process.wait(timeout=ENGINE_TIMEOUT)
        crashed = self.engine_log
        self.run = name
        self.engine_log = self.engines / (name + ".log")
        if os.path.exists(self.socket):
            os.unlink(self.socket)
        out = self.work / (name + ".out")
        with open(out, "w") as sink:
            self.engine_process = subprocess.Popen(
                [engine_binary(), "-mode", "paper", "-config", str(self.config), "-as-of", self.engine_as_of,
                 "-socket", self.socket, "-log", str(self.engine_log), "-out", str(self.work / (name + ".journal")),
                 "-resume", str(crashed)], stdout=sink, stderr=subprocess.STDOUT)
        self.wait_listening(out)

    def resolve(self, client_order_id, decision, reason):
        """The owner's relay.py resolve, on the clock's day; its exit status."""
        err = io.StringIO()
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(err):
            status = relay.main(["resolve", str(self.pending), client_order_id, "--" + decision, "--reason", reason],
                                today=self.clock.today())
        self.resolve_error = err.getvalue()
        return status

    # -- what the engine holds -------------------------------------------------------------
    def inputs(self):
        if not self.engine_log.exists():
            return []
        return [i for i, _ in log_groups(self.engine_log)]

    def of(self, event_type):
        return [i for i in self.inputs() if i["type"] == event_type]

    def committed(self, input_id):
        return input_id in [i["id"] for i in self.inputs()]

    def decisions(self, input_id):
        return [d for i, ds in log_groups(self.engine_log) if i["id"] == input_id for d in ds]

    def released(self, input_id):
        return [d["payload"] for d in self.decisions(input_id) if d["type"] == RELEASED]

    def releases(self):
        """Every order release in the engine's log, each with the input whose reply released it, in log order."""
        if not self.engine_log.exists():
            return []
        return [(i, d["payload"]) for i, ds in log_groups(self.engine_log) for d in ds if d["type"] == RELEASED]

    def outbox_empty(self):
        return not relay.Outbox(str(self.pending) + relay.OUTBOX_SUFFIX).load()

    def log_tail(self, lines=15):
        text = self.adapter_log.read_text() if self.adapter_log.exists() else ""
        return "\n".join(text.splitlines()[-lines:])


class IraScenario(Scenario):
    """The Traditional IRA's paper account (momentum) on one Clock: its engine run on a small synthetic universe,
    the adapter with the IRA's settings (client ID 12, account snapshot version 6, contracts resolved at IBKR) and
    the fake Gateway. The compact stream is written as the data job writes it for an IRA (docs/manual/
    market-data.md, "A job for the IRAs"), from test_ira_engine's synthetic month: Massive's universe and the
    ranker are not run here."""

    INSTANCE = "trad-ira"
    ACCOUNT_KEY = "IBKR_ACCOUNT_TRAD_IRA"
    ADAPTER = {"client_id": 12, "con_ids": {}, "account_snapshot_version": 6, "resolve_contracts": True}
    START_CASH, START_HELD = Decimal("10000.00"), 0

    def __init__(self, start):
        super().__init__(start)
        from test_ira_engine import CON_IDS
        # The real mapper's D7-F units for an account at snapshot version 6 (quantities.quantity_scale).
        self.gateway.quantity_scale = 10000
        self.gateway.contract_details = {s: [contract_details(s, c)] for s, c in CON_IDS.items()}

    def book(self):
        cash = str(self.cash)
        self.gateway.summary = [(ACCOUNT, tag, cash, "USD") for tag in (
            "NetLiquidation", "TotalCashValue", "ExcessLiquidity", "SettledCash")]
        self.gateway.positions = []

    def engine_config(self, first_decided):
        """cmd/engine's small momentum configuration in paper on the synthetic account, on the compact stream, with
        the Traditional IRA's template execution settings (deploy/etc/engines/trad-ira.config) with the one-share
        D7-F increment the server's copy holds (ADR 0026, amendment of 2026-11-29)."""
        cfg = json.loads((repo / "cmd" / "engine" / "testdata" / "momentum-dry-run.json").read_text())
        shipped = json.loads((repo / "deploy" / "etc" / "engines" / "trad-ira.config").read_text())
        cfg.update(mode="paper", account_id=ACCOUNT, execution=dict(shipped["execution"], fractional_increment="1"))
        cfg["momentum"]["universe_input"] = "compact"
        return cfg

    def approval_state(self):
        return {"boost": None, "momentum": {"rebalance_in_progress": None},
                "starting_book": {"positions": [], "total_cash": float(self.cash), "currency": "USD"}}

    def write_stream(self, after_id, last_id, last_day):
        """The synthetic month's envelopes after input after_id (from the first when None) to input last_id, as one
        stream file for last_day, its sequence 1..N, as the data job writes each file (delivery.py); its path."""
        from test_delivery import write_stream
        envelopes = self.month()
        ids = [e["id"] for e in envelopes]
        part = envelopes[(ids.index(after_id) + 1 if after_id else 0):ids.index(last_id) + 1]
        for n, e in enumerate(part, 1):
            e["sequence"] = n
        return write_stream(self.streams / self.INSTANCE / self.run, last_day, part, prefix=self.INSTANCE)

    def month(self):
        """test_ira_engine's synthetic month for this run, as the engine's log header names it."""
        from test_ira_engine import month
        header = json.loads(self.engine_log.read_text().splitlines()[0])
        return month(self.run, header["configuration_hash"], header["strategy_version"])


class HeldIraScenario(IraScenario):
    """The IRA's paper account (IraScenario) starting with a holding of HELD_SYMBOL, a stock the synthetic month
    does not pick, so its rebalance sells it whole before any buy (docs/manual/momentum.md, "Held, with no target"
    and "Sells first"). The holding, its contract and its cost are synthetic."""

    HELD_SYMBOL = "DDD"
    START_CASH, START_HELD = Decimal("10000.00"), 100

    def __init__(self, start):
        # IBKR's settled cash: the starting cash only, as a cash IRA's same-day sale proceeds are not yet settled.
        self.settled = self.START_CASH
        super().__init__(start)

    def held_price(self):
        """HELD_SYMBOL's last close of the synthetic month (test_ira_engine.month), IBKR's synthetic valuation."""
        from test_ira_engine import LAST, NAMES, price, sessions
        base, growth = [(n[4], n[5]) for n in NAMES if n[0] == self.HELD_SYMBOL][0]
        return Decimal(str(price(base, growth, sessions()[:-1].index(LAST))))

    def book(self):
        """IBKR's account with the holding: net liquidation is the cash plus the holding at its last close; total
        cash includes any sale proceeds; settled cash does not (synthetic)."""
        from test_ira_engine import CON_IDS
        value = str(self.cash + self.held * self.held_price())
        self.gateway.summary = [(ACCOUNT, "NetLiquidation", value, "USD"),
                                (ACCOUNT, "TotalCashValue", str(self.cash), "USD"),
                                (ACCOUNT, "ExcessLiquidity", str(self.cash), "USD"),
                                (ACCOUNT, "SettledCash", str(self.settled), "USD")]
        self.gateway.positions = []
        if self.held:
            self.gateway.positions = [(ACCOUNT, fake_contract(CON_IDS[self.HELD_SYMBOL], self.HELD_SYMBOL),
                                       Decimal(self.held), 20.0)]

    def month(self):
        """The synthetic month with HELD_SYMBOL's daily bars beside the funds', and named in each session's close, as
        the data job names a holding in an IRA's compact stream (docs/manual/market-data.md: the named instruments'
        bars are SPY, IEF, SHY and the holdings). Its closes are the month's own for that stock."""
        from test_ira_engine import NAMES, price
        base, growth = [(n[4], n[5]) for n in NAMES if n[0] == self.HELD_SYMBOL][0]
        out, i = [], 0
        for e in super().month():
            if e["type"] == "market.session.closed":
                e = dict(e, payload=dict(e["payload"], instrument_ids=sorted(
                    e["payload"]["instrument_ids"] + [self.HELD_SYMBOL])))
                i += 1
            elif e["type"] == "market.bar.completed" and e["payload"]["instrument_id"] == "SPY":
                p = price(base, growth, i)
                held = dict(e["payload"], instrument_id=self.HELD_SYMBOL)
                for view in ("split_adjusted", "raw", "adjusted"):
                    held[view] = dict(held[view], open=p, high=p, low=p, close=p)
                out.append(rehashed(dict(e, id=e["id"].replace(":SPY:", ":" + self.HELD_SYMBOL + ":"), payload=held)))
            out.append(rehashed(e))
        return out

    def approval_state(self):
        state = super().approval_state()
        state["starting_book"]["positions"] = [{"instrument_id": self.HELD_SYMBOL, "quantity": self.held}]
        return state


def rehashed(envelope):
    """envelope with its payload_hash made again from its payload, as the data job computes it (test_delivery)."""
    raw = json.dumps(envelope["payload"], separators=(",", ":"), allow_nan=False)
    return dict(envelope, payload_hash=hashlib.sha256(raw.encode()).hexdigest())


def close_id(day):
    """The input ID of day's session close, as the data job writes it."""
    return "marketdata:session-closed:{}".format(day)
