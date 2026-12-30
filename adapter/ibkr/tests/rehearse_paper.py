"""The paper rehearsal: synthetic paper days, end to end, with the real engine, against the fake gateway.

Run by deploy/rehearse-paper.sh before the first real paper order
(docs/runbooks/first-paper-order.md, B3; docs/manual/paper-trading.md, "A
paper day"). It runs the data job (adapter/marketdata/tidata.py) on
synthetic Massive answers, the real engine (cmd/engine, Boost, in paper
mode, built here or taken from TI_REHEARSAL_ENGINE) on a Unix-domain socket,
and `python3 -m adapter.ibkr run` (cli.main) exactly as the server's unit
does, with --streams, on a paper configuration with sending switched on and
a paper-shaped account read from a secrets file. Only Massive and IB
Gateway are replaced: Massive by a synthetic client, IB Gateway by
tests/fake_tws.py. Nothing reaches Massive or IBKR.

It proves, in order, and stops at the first that fails, exiting 1:

1. the data job writes the run's warm-up, stamped with the run's identity
   from the engine's own durable log, and the adapter, started the evening
   before the first paper day, delivers it behind one account reading as of
   that evening's close, with the start-of-run reconciliation, which the
   engine matches;
2. the day's stream reaches the engine as the owner decided on 2026-10-18:
   the account snapshot and the broker snapshot as of the day's close, read
   the next morning before the open with the Flex reader's executions proof
   (ADR 0019, amended 2026-10-27), so its order goes out within that
   session's regular hours (ADR 0026, amended 2026-12-05) (nothing working
   at IBKR, no execution since), then the bar,
   the mark from the bar's official close (IBKR's last price beside it),
   then the close; the engine decides, and its durable log shows the
   release of one order;
3. that order goes out once, only after the release, as released: a
   whole-share SPY DAY limit order for the account, tagged with its client
   order ID. As the fake gateway takes any order, the engine's log already
   holds its release, committed in the log as another process reads it
   (ADR 0027 section 4; the flush itself is not checked here), and the
   adapter's record already marks it as being handed over
   (docs/manual/redelivery.md, "What it does"); every later check of what
   was sent expects that one order: the release's client order ID,
   quantity and limit, a buy, under the fake gateway's first order ID.
   The hand-over crashes: as the gateway takes it, IBKR's acknowledgement
   held back (fake_tws.FakeTWS.accept_unacknowledged), the engine is killed
   by its own pid and the adapter stopped inside its send, so the input
   still awaits its reply and the order is still marked as being handed
   over;
4. a crash resume with that order mid-hand-over: the engine resumed under
   a new run name (engine -resume), the adapter started on the new log on
   the same morning clock, when a release is sent, not retired (ADR 0026,
   amended 2026-12-05); the adapter asks again for the input's reply, gets
   the same release, once and unchanged (ADR 0027 §4 and §6, amendment of
   2026-10-17, re-delivery on request), finds the order among IBKR's open
   orders by its tag, marks it sent (read back from its record) and settles
   the input; the fake gateway's placement list is unchanged,
   so the order was not sent again; IBKR's acceptance then arrives live and
   reaches the resumed engine as one lifecycle input; phases 5 and 6 run on
   this log;
5. a dropped link is reconnected and reconciled again, and a restart of
   the adapter on the same files reconciles and sends nothing again; the
   engine matches both reconciliations;
6. the next day the order fills after the close: the adapter journals both
   fills, then finds an execution since the close, so it stamps that day's
   reading at its true read time and says why; the engine withholds the
   session as stale-account-snapshot, ordering nothing;
7. a second crash of the engine, resumed under a new run name (a new
   TI_RUN, engine -resume: the new log holds the crashed run's records, so
   the run's identity carries over, ADR 0027): the data job writes the next
   day's stream into the run's own folder, the adapter, started on the new
   log, reconciles and delivers it, once, as of its close, and the resumed
   engine decides it; no further order reaches the fake gateway, then or at
   the adapter's next start on the resumed run (both on an evening clock,
   the one order filled: phase 4 is the resume with an order in flight);
   phase 8 runs on this log;
8. a holding that changed with no order to explain it (a trade by hand) is
   found at the next start's reconciliation, and the engine leaves Normal
   (ADR 0019: Degraded on the instrument) and journals why.

ibapi is not installed here, so the imported ibapi's version is given as
the pinned one; everything else the start command checks is checked. The
days are the latest NYSE sessions on or before today (New York) and the two
after, and the adapter is told each one's date as it runs.

The account is synthetic (DU0000001) unless TI_REHEARSAL_ACCOUNT holds one
beginning DU (deploy/rehearse-paper.sh asks for it at a hidden prompt); it
is never printed.
"""
import atexit
import contextlib
import datetime as dt
import io
import json
import os
import platform
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import traceback
from datetime import datetime, timezone
from decimal import ROUND_HALF_UP, Decimal
from pathlib import Path
from typing import NamedTuple
from zoneinfo import ZoneInfo

tests_dir = Path(__file__).resolve().parent
adapter_dir = tests_dir.parent
repo = adapter_dir.parents[1]
for p in (str(tests_dir), str(adapter_dir), str(adapter_dir.parent)):
    if p not in sys.path:
        sys.path.insert(0, p)

from cli import main as adapter_main  # noqa: E402
from config import is_paper_account  # noqa: E402
from connection import StopRequested  # noqa: E402
from engine_client import connector  # noqa: E402
from fake_tws import FakeTWS, contract as fake_contract  # noqa: E402
import flex  # noqa: E402
from masking import mask_accounts  # noqa: E402
from ibapi_pin import _archive_pin, read_pin  # noqa: E402
from marketdata import engine_log, nyse_calendar, tidata  # noqa: E402
from relay import HANDING_OVER, OUTBOX_SUFFIX, RELEASED, SENT, Outbox, PendingInput  # noqa: E402
from reports import FILL_TYPE, LIFECYCLE_TYPE  # noqa: E402
from snapshot import ACCOUNT_SNAPSHOT_TYPE, BROKER_SNAPSHOT_TYPE, MARK_TYPE, RECONCILIATION_TYPE  # noqa: E402

NEW_YORK = ZoneInfo("America/New_York")
SYNTHETIC_ACCOUNT = "DU0000001"
SPY_CON_ID = 756733
# The most loop steps one phase may take before the rehearsal calls it stuck.
MAX_STEPS = 600
BAR = "market.bar.completed"
CLOSED = "market.session.closed"
DECIDED = "strategy.targets.decided"
RESULT = "risk.reconciliation.result"
STATE = "strategy.engine.state"
RUN = "run-rehearsal"
# The warm-up's sessions: the shortest history the configuration below
# accepts (its longest indicator window, five sessions) and one more.
WARM_SESSIONS = 6
# The paper account's synthetic holding before the first day, its net
# liquidation, and IBKR's synthetic last price for SPY (the price band's comparison).
HELD = 10
# The inputs the engine records before the adapter's first: its
# configuration, then a first run's approval.
HEAD = 2
CONFIGURATION_TYPE = "strategy.target-weight.configuration"
RUN_APPROVED_TYPE = "operator.run.approved"
NET_LIQUIDATION = "1000000.00"
IBKR_LAST = 401.17
# A synthetic stand-in for the Massive key: not a credential.
SYNTHETIC_KEY = "synthetic-rehearsal-key"
# How long the engine may take to build, listen and stop, in seconds.
ENGINE_TIMEOUT = float(os.environ.get("TI_TEST_ENGINE_TIMEOUT", "120"))
GO_TIMEOUT = float(os.environ.get("TI_TEST_GO_TIMEOUT", "300"))
# Set by the rehearsal's own test: the day's stream is altered after the data
# job wrote it, which the adapter must refuse.
STREAM_TAMPER = False
# Set by the suite (test_rehearsal): the first run's approval states fewer
# shares than the account holds, a change the owner did not check, so the
# first reading is never taken as the book and the real engine halts.
BOOK_MISMATCH = False


class SyntheticMassive:
    """Massive's three endpoints the data job uses, answered with invented SPY bars and no corporate actions."""

    def grouped(self, day):
        close = 400.0 + day.toordinal() % 7
        ms = int(datetime.combine(day, dt.time(), NEW_YORK).timestamp()) * 1000
        return {"status": "OK", "adjusted": False, "resultsCount": 1,
                "results": [{"T": "SPY", "o": close, "h": close + 1, "l": close - 1, "c": close, "v": 1000, "t": ms}]}

    def splits(self, first, last):
        return [{"status": "OK", "results": []}]

    def all_dividends(self, first, last):
        return [{"status": "OK", "results": []}]


def official_close(day):
    """The day's synthetic official close, as SyntheticMassive answers it."""
    return 400.0 + day.toordinal() % 7


def boost_configuration(warm_up_start, account):
    """The shipped Boost configuration in paper for account, with indicators short enough for a few sessions' warm-up."""
    cfg = json.loads((repo / "deploy" / "etc" / "engines" / "boost.config").read_text())
    cfg["mode"] = "paper"
    cfg["account_id"] = account
    cfg["boost"].update(warm_up_start=warm_up_start.isoformat(), trend_days=5, exit_sma=5)
    return cfg


def data_job(work, config, engine_log, now, *extra):
    """Run ti-data once at now; the stream's path, or RehearsalFailed with its refusal."""
    out, err = io.StringIO(), io.StringIO()
    argv = ["--data", str(work / "data"), "--streams", str(work / "data" / "streams"), "--config", str(config),
            "--engine-log", str(engine_log), "--secrets-file", str(work / "secrets.env")] + list(extra)
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        status = tidata.main(argv, now=lambda: now, client_factory=lambda key: SyntheticMassive())
    if status != 0:
        raise RehearsalFailed("the data job refused: {}".format(err.getvalue().strip().splitlines()[-1:]))
    return Path(out.getvalue().strip())


def settled(day):
    """A time after day's close plus the data job's settle minutes."""
    return nyse_calendar.session_close(day).astimezone(timezone.utc) + dt.timedelta(minutes=65)


def stamp(at):
    return at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


class RehearsalFailed(Exception):
    """One of the rehearsal's checks failed."""


def check(ok, what):
    if not ok:
        raise RehearsalFailed(what)
    print("PASS: " + what)


class Execution(NamedTuple):
    """One synthetic buy callback for the paper order (docs/manual/paper-trading.md, "The rehearsal")."""

    fill_id: str
    quantity: int
    price: float
    commission: str
    at: datetime


def synthetic_executions(quantity, fill_price, late_at):
    """Split the released buy into the two late callbacks (ADR 0019, amended 2026-12-02)."""
    # Three shares half a cent below the whole-dollar close end in .985.
    # Half-away rounds that value and the order's 1.345 commission up. Half-even rounds both down.
    second = 3
    return (
        Execution("0001f4e8.rehearsal.01.01", quantity - second, fill_price, "1.002", late_at + dt.timedelta(seconds=1)),
        Execution("0001f4e8.rehearsal.02.01", second, fill_price - 0.005, "0.343",
                  late_at + dt.timedelta(seconds=4)),
    )


def buy_cost(executions):
    """The whole buy order's cost from callback inputs alone (ADR 0019, amended 2026-12-02)."""
    def cents(amount):
        return amount.quantize(Decimal("0.01"), rounding=ROUND_HALF_UP)

    values = sum(cents(e.quantity * Decimal(str(e.price))) for e in executions)
    return values + cents(sum(Decimal(e.commission) for e in executions))


def fills_match(fills, expected, release):
    """Check the released order's journalled fills against its callbacks (ADR 0019 and ADR 0027)."""
    order = release["payload"]
    released_at = max(datetime.fromisoformat(release[key]) for key in ("event_time", "recorded_at"))
    if len(fills) != len(expected):
        return False
    for fill, execution in zip(fills, expected):
        p = fill["payload"]
        if (execution.at < released_at or p.get("filled_at") != stamp(execution.at)
                or any(order.get(key) is None or p.get(key) != order.get(key)
                       for key in ("client_order_id", "account_id", "instrument_id", "side"))
                or p.get("fill_id") != execution.fill_id
                or p.get("quantity") != execution.quantity or p.get("price") != execution.price
                or p.get("commission") != float(execution.commission)):
            return False
    return sum(f["payload"]["quantity"] for f in fills) == order["quantity"]


def resumed_release_problem(committed, replies):
    """Why the resumed engine's replies to the re-asked input are not the committed release, once; "" when they are.

    committed is the release's payload in the crashed run's log; replies are
    the decision envelopes the resumed engine returned for that input. The
    release is served again unchanged, under the same client order ID (ADR
    0027, amendment of 2026-10-17, re-delivery on request); the relay matches
    a release by its client order ID alone, so a second or changed one under
    that ID would pass the placement checks unseen.
    """
    if not replies:
        return "the resumed engine was not asked again for the input"
    cid = committed.get("client_order_id")
    released = [d.get("payload") for r in replies for d in r["payload"]["decisions"] if d.get("type") == RELEASED]
    if len(released) != 1:
        return "{} releases came back, not the one committed under {}".format(len(released), cid)
    # Compared as JSON, so a figure changed only in type (5 to 5.0, true to 1)
    # differs too; only the committed fields that differ are named, never
    # their values, and a field the resumed release has but the committed one
    # lacks is only counted, so the account number is never printed
    # (docs/manual/paper-trading.md).
    def same(a, b):
        return json.dumps(a, sort_keys=True) == json.dumps(b, sort_keys=True)
    resumed = released[0]
    if not same(resumed, committed):
        if not isinstance(resumed, dict):
            return "the resumed release is not a payload object"
        fields = sorted(k for k in committed if k not in resumed or not same(resumed[k], committed[k]))
        extra = sum(1 for k in resumed if k not in committed)
        if extra:
            fields.append("an extra field" if extra == 1 else "{} extra fields".format(extra))
        return "the resumed release differs from the committed one in: {}".format(", ".join(fields))
    return ""


def observing(mark, marked):
    """PendingInput.mark, writing first, then recording in marked the mark the record then holds for the order.

    The mark recorded is the one read back from the write-ahead record, not
    the one asked for, so a write that was skipped shows as the earlier mark
    (docs/manual/redelivery.md, "What it does").
    """
    def recording_mark(self, client_order_id, state):
        result = mark(self, client_order_id, state)
        marked.append((client_order_id, self.handovers().get(client_order_id)))
        return result
    return recording_mark


def recording_connect(exchanges):
    """cli.main's engine_connect: the real socket connector (engine_client.connector), each exchange recorded in
    exchanges as (input envelope, decision envelope)."""
    def engine_connect(path, timeout):
        connect = connector(path, timeout)

        def opened():
            client = connect()
            decide = client.decide

            def recorded(envelope):
                reply = decide(envelope)
                exchanges.append((envelope, reply))
                return reply
            client.decide = recorded
            return client
        return opened
    return engine_connect


_BUILT = {}


def engine_binary():
    """The engine to rehearse with: TI_REHEARSAL_ENGINE (deploy/rehearse-paper.sh builds it with make engine), else
    built here once per process, stamped "rehearsal" (paper mode refuses an unstamped build)."""
    given = os.environ.get("TI_REHEARSAL_ENGINE")
    if given:
        return given
    if "path" in _BUILT:
        return _BUILT["path"]
    folder = tempfile.mkdtemp(prefix="ti-rehearse-engine-")
    atexit.register(shutil.rmtree, folder, True)
    binary = os.path.join(folder, "ti-engine")
    try:
        subprocess.run(["go", "build", "-ldflags",
                        "-X github.com/richard-whittemore/TrendInvesting/internal/buildinfo.Version=rehearsal",
                        "-o", binary, "./cmd/engine"], cwd=str(repo), env=dict(os.environ, GOTOOLCHAIN="local"),
                       timeout=GO_TIMEOUT, capture_output=True, text=True, check=True)
    except FileNotFoundError:
        raise RehearsalFailed("go is not on PATH: the rehearsal builds the real engine, or set "
                              "TI_REHEARSAL_ENGINE to a built one") from None
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as err:
        raise RehearsalFailed("the engine did not build: {}".format(getattr(err, "stderr", err))) from None
    _BUILT["path"] = binary
    return binary


class Engine:
    """The real engine (cmd/engine) in paper mode on a Unix-domain socket, one process per run."""

    def __init__(self, binary, work, config, as_of, socket_path):
        self.binary, self.work, self.config, self.as_of, self.socket = binary, work, config, as_of, socket_path
        self.process = None

    def start(self, name, *extra):
        out = self.work / (name + ".out")
        with open(out, "w") as sink:
            self.process = subprocess.Popen(
                [self.binary, "-mode", "paper", "-config", str(self.config), "-as-of", self.as_of,
                 "-socket", self.socket, "-log", str(self.work / "engines" / (name + ".log")),
                 "-out", str(self.work / (name + ".journal"))] + list(extra),
                stdout=sink, stderr=subprocess.STDOUT)
        deadline = time.monotonic() + ENGINE_TIMEOUT
        while time.monotonic() < deadline:
            if "listening on" in out.read_text():
                return self.work / "engines" / (name + ".log")
            if self.process.poll() is not None:
                raise RehearsalFailed("the engine stopped at its start: {}".format(out.read_text().strip()))
            time.sleep(0.05)
        raise RehearsalFailed("the engine did not listen within {} s".format(ENGINE_TIMEOUT))

    def stop(self, sig=signal.SIGTERM):
        """Signal the engine's own process (never a group) and reap it; its wait status, or None if none ran."""
        if self.process is None:
            return None
        if self.process.poll() is None:
            self.process.send_signal(sig)
        try:
            status = self.process.wait(timeout=ENGINE_TIMEOUT)
        except subprocess.TimeoutExpired:
            self.process.kill()
            try:
                status = self.process.wait(timeout=ENGINE_TIMEOUT)
            except subprocess.TimeoutExpired:
                raise RehearsalFailed("the engine (pid {}) could not be reaped within {} s of SIGKILL".format(
                    self.process.pid, ENGINE_TIMEOUT)) from None
        self.process = None
        return status

    def crash(self):
        """SIGKILL the running engine by its own pid; RehearsalFailed unless it was running and that signal ended it."""
        if self.process is None or self.process.poll() is not None:
            raise RehearsalFailed("the engine was not running just before the rehearsal's kill")
        status = self.stop(signal.SIGKILL)
        if status != -signal.SIGKILL:
            raise RehearsalFailed("the engine ended with status {}, not by the rehearsal's SIGKILL".format(status))


def log_groups(path):
    """The engine's durable log at path as its committed groups: [(input envelope, [decision envelopes])].

    Read by the adapter's own strict reader (engine_log.read): a group counts
    only with a commit line naming its last record (ADR 0027).
    """
    return [(group[0][2], [envelope for _, _, envelope in group[1:]]) for group in engine_log.read(path).groups]


def unbacked(log_path, pending, order):
    """Why order, as IB Gateway takes it, has no record behind it; "" when it has both.

    Its release, sent and as ordered, is committed in the engine's log at
    log_path as another process reads it (ADR 0027 section 4); and the
    adapter's record beside pending marks it as being handed over
    (docs/manual/redelivery.md, "What it does"). Neither read shows the bytes
    were flushed to disk.
    """
    releases = [d["payload"] for _, ds in log_groups(log_path) for d in ds if d["type"] == RELEASED]
    if not any(r["send"] is True and (r["client_order_id"], r["side"].upper(), str(r["quantity"]), r["limit_price"],
                                      r["account_id"]) == (order.orderRef, order.action, str(order.totalQuantity),
                                                           order.lmtPrice, order.account) for r in releases):
        return "no committed release in {} matches it".format(Path(log_path).name)
    mark = PendingInput(str(pending)).handovers().get(order.orderRef)
    if mark != HANDING_OVER:
        return "the adapter's write-ahead record marks it {!r}, not {!r}".format(mark, HANDING_OVER)
    return ""


class PlacementGuard:
    """IB Gateway's on_place: takes each order with accept, noting any with no record behind it (unbacked).

    log_path is the engine's log the adapter is running on; set it before each
    run, and call judge after it.
    """

    def __init__(self, pending, accept):
        self.pending, self.accept = pending, accept
        self.log_path, self.early, self.judged = None, [], 0

    def on_place(self, order_id, contract_, order_):
        try:
            why = unbacked(self.log_path, self.pending, order_)
        except Exception as err:  # the adapter must not take this for a hand-over's own failure
            why = "its record could not be read: {!r}".format(err)
        self.judged += 1
        if why:
            self.early.append("order {} ({}): {}".format(order_id, order_.orderRef, why))
        self.accept(order_id, contract_, order_)

    def judge(self):
        """RehearsalFailed, naming each, if any order taken so far had no record behind it."""
        if self.early:
            raise RehearsalFailed("an order reached IB Gateway before its record: " + "; ".join(self.early))


class Phase:
    """should_stop for one run of the adapter: acts on the fake gateway as each condition is met, then stops."""

    def __init__(self, actions):
        self.actions = list(actions)
        self.steps = 0

    def __call__(self):
        self.steps += 1
        if self.steps > MAX_STEPS:
            raise RehearsalFailed("the adapter made no progress within {} steps (waiting for: {})".format(
                MAX_STEPS, self.actions[0][2] if self.actions else "nothing"))
        while self.actions and self.actions[0][0]():
            _, act, _ = self.actions.pop(0)
            if act is None:
                return True
            act()
        return False


# The New York date the rehearsal's days are counted back from; None is
# today. A test pins it to put an early close (nyse_calendar) in the window.
TODAY = None


def rehearse(work, account):
    today = TODAY or datetime.now(NEW_YORK).date()
    session = today
    while not nyse_calendar.is_trading_day(session):
        session -= dt.timedelta(days=1)
    before = nyse_calendar.sessions(session - dt.timedelta(days=30), session)[-(WARM_SESSIONS + 1):-1]
    warm_up_start, eve = before[0], before[-1]
    second, third = nyse_calendar.sessions_after(session, 2)
    day_close = "marketdata:session-closed:{}".format(session)
    close_at = nyse_calendar.session_close(session)

    cfg = boost_configuration(warm_up_start, account)
    config = work / "boost.config"
    config.write_text(json.dumps(cfg))
    (work / "secrets.env").write_text("MASSIVE_API_KEY={}\n".format(SYNTHETIC_KEY))
    (work / "engines").mkdir()
    sock_path = str(work / "engine.sock")
    # The first paper day is the first session decided: the warm-up's
    # sessions only feed the indicators (the engine's -as-of).
    engine = Engine(engine_binary(), work, config, stamp(close_at), sock_path)
    streams = work / "data" / "streams" / "boost"
    pending = work / "adapter" / "pending.json"
    pending.parent.mkdir()
    secrets = work / "boost.env"
    secrets.write_text("IBKR_ACCOUNT_BOOST={}\n".format(account))
    os.chmod(str(secrets), 0o600)
    adapter_config = work / "boost.json"
    adapter_config.write_text(json.dumps({
        "host": "127.0.0.1", "port": 4002, "client_id": 11, "mode": "paper", "paper_sending_enabled": True,
        "connect_timeout": 2.0, "request_timeout": 0.2, "mark_timeout": 0.2, "heartbeat_interval": 30.0,
        "heartbeat_timeout": 10.0, "restore_timeout": 60.0, "backoff_initial": 0.01, "backoff_max": 0.05,
        "max_connect_attempts": 3, "commission_wait": 30.0, "con_ids": {"SPY": SPY_CON_ID}}, indent=2))
    versions = repo / "deploy" / "versions.env"
    version, sha, protobuf, protobuf_sha = read_pin(str(versions))
    record = work / "INSTALLED"
    # This rehearsal runs on the owner's machine: the record names the pinned file that machine installs from.
    arm64 = platform.machine().lower() in ("arm64", "aarch64")
    archive_sha = _archive_pin(str(versions)) if arm64 else None
    record.write_text("TWSAPI_VERSION={}\nTWSAPI_SHA256={}\nTWSAPI_ARTEFACT={}\nPROTOBUF_VERSION={}\nPROTOBUF_SHA256={}\n".format(
        version, archive_sha or sha, "archive" if arm64 else "installer", protobuf, protobuf_sha))

    gateway = FakeTWS()
    first_order_id = gateway.next_order_id
    gateway.managed_accounts = (account,)
    gateway.summary = [(account, "NetLiquidation", NET_LIQUIDATION, "USD"),
                       (account, "TotalCashValue", NET_LIQUIDATION, "USD"),
                       (account, "ExcessLiquidity", NET_LIQUIDATION, "USD")]
    gateway.positions = [(account, fake_contract(), Decimal(HELD), 395.0)]
    gateway.marks = {SPY_CON_ID: IBKR_LAST}
    # While crashing, IBKR takes an order but its acknowledgement never
    # reaches the adapter's session (a later read of IBKR's open orders shows
    # it, still pending submission). The engine process is killed by its own
    # pid inside the hand-over, and the adapter, which runs in this process,
    # is stopped by a requested stop raised out of its send, before it can
    # mark the order sent or clear the input awaiting its reply (ADR 0027
    # §4 and §6, amendment of 2026-10-17, re-delivery on request;
    # docs/manual/redelivery.md, "What it does").
    crashing = {"on": False}

    def take(order_id, contract_, order_):
        if not crashing["on"]:
            gateway.accept(order_id, contract_, order_)
            return
        crashing["on"] = False
        gateway.accept_unacknowledged(order_id, contract_, order_, status="PendingSubmit")
        engine.crash()
        raise StopRequested()

    guard = PlacementGuard(pending, take)
    gateway.on_place = guard.on_place
    calendar = {"day": eve}

    def evening(day):
        """IBKR's clock and the adapter's session date: the evening of day, after the data job has run."""
        calendar["day"] = day
        gateway.server_time = int(settled(day).timestamp()) + 600

    # The Flex reader's ledger, in the folder named for the engine's
    # instance (cli.check_cash_ledger), beside which it writes its proof.
    ledger = work / "flex" / "engines" / "cash-movements.jsonl"
    ledger.parent.mkdir(parents=True)

    def morning(day):
        """IBKR's clock and the adapter's session date: 8:05 New York on day, before its open, with the Flex
        reader's executions proof of 5:30 listing no execution in the week to that midnight
        (docs/manual/paper-trading.md, "A paper day"). An order released then goes out within its session's
        regular hours; one released after a close is retired, never sent (ADR 0026, amended 2026-12-05)."""
        calendar["day"] = day
        gateway.server_time = int(datetime.combine(day, dt.time(8, 5), NEW_YORK).timestamp())
        fetched = datetime.combine(day, dt.time(5, 30), NEW_YORK).astimezone(timezone.utc)
        to_date = day.strftime("%Y%m%d")
        proof = {"state": "read", "account_id": account, "checked_at": stamp(fetched), "fetched_at": stamp(fetched),
                 "query": "trades", "section": "TradeConfirms",
                 "from_date": (day - dt.timedelta(days=7)).strftime("%Y%m%d"), "to_date": to_date,
                 "covered_until": stamp(flex.covered_until(to_date, fetched)), "executions": []}
        Path(flex.executions_path(str(ledger))).write_text(json.dumps(proof, sort_keys=True) + "\n")

    def argv(engine_log):
        return ["run", "--config", str(adapter_config), "--pending", str(pending), "--engine-log", str(engine_log),
                "--engine-config", str(config), "--socket", sock_path, "--streams", str(streams), "--secrets", str(secrets),
                "--account-key", "IBKR_ACCOUNT_BOOST", "--ibapi-record", str(record), "--versions", str(versions),
                "--cash-ledger", str(ledger)]
    log = (work / "adapter.log").open("w")

    def run(phase, engine_log, engine_connect=None):
        guard.log_path = engine_log
        status = adapter_main(argv(engine_log), api_factory=lambda cfg: gateway, engine_connect=engine_connect,
                              should_stop=phase, err=log, poll=0.01,
                              ibapi_version=lambda: tuple(int(p) for p in version.split(".")), protobuf_version=lambda: protobuf,
                              today=lambda: calendar["day"],
                              now=lambda: datetime.fromtimestamp(gateway.server_time, timezone.utc))
        log.flush()
        # Judged here, after every run of the adapter, so that no path through
        # the rehearsal can pass over it.
        guard.judge()
        if status != 0:
            raise RehearsalFailed("the adapter stopped (exit {}): {}".format(
                status, (work / "adapter.log").read_text().strip().splitlines()[-1:]))

    def inputs(path):
        return [i for i, _ in log_groups(path)]

    def types(path):
        return [i["type"] for i in inputs(path)]

    def decisions(path, input_id):
        return [d for i, ds in log_groups(path) if i["id"] == input_id for d in ds]

    def of(path, event_type):
        return [i for i in inputs(path) if i["type"] == event_type]

    def placed():
        """Every order the gateway has taken: (order ID, client order ID, side, quantity, limit)."""
        return [(i, o.orderRef, o.action, str(o.totalQuantity), o.lmtPrice) for i, _, o in gateway.placed]

    try:
        # -- 1. the warm-up, the evening before the first paper day ----------
        # The account's first run, approved with the book the owner checked
        # in IBKR: the fake gateway's holding and cash, which the first
        # reading after a close is compared with (ADR 0019 and ADR 0027,
        # amended 2026-10-18). The owner approves right after reading the
        # book, the evening before, ahead of the warm-up's reading
        # (docs/runbooks/first-paper-order.md): the approval's time is the
        # book's cutoff, so every fill after it is counted against the book.
        approval = work / "first-run-approval.json"
        approved_at = settled(eve)
        approval.write_text(json.dumps({
            "account_id": account, "previous_log": "", "previous_log_final_hash": "", "incident_id": "",
            "approved_by": "rehearsal", "approved_at": stamp(approved_at), "boost": {"latched": False},
            "incident_in_force": None,
            "starting_book": {"positions": [{"instrument_id": "SPY", "quantity": HELD - 3 if BOOK_MISMATCH else HELD}],
                              "total_cash": float(NET_LIQUIDATION), "currency": "USD"}}))
        run_log = engine.start(RUN, "-approval", str(approval))
        evening(eve)
        warm = data_job(work, config, run_log, settled(eve), "--backfill-from", warm_up_start.isoformat())
        warm_types = [ACCOUNT_SNAPSHOT_TYPE, BROKER_SNAPSHOT_TYPE, RECONCILIATION_TYPE] + [BAR, CLOSED] * (
            WARM_SESSIONS - 1) + [BAR, MARK_TYPE, CLOSED]
        if BOOK_MISMATCH:
            # A reading never checked sends its reconciliation alone, its
            # snapshots withheld (delivery._entries).
            warm_types = [RECONCILIATION_TYPE] + warm_types[3:]
        run(Phase([(lambda: len(types(run_log)) >= HEAD + len(warm_types), None, "the warm-up to reach the engine")]),
            run_log)
        check(warm == streams / RUN / "boost-{}.jsonl".format(eve),
              "the data job wrote the run's warm-up, stamped with the engine's own identity")
        if BOOK_MISMATCH:
            sent = inputs(run_log)[HEAD:]
            first = sent[0]
            outcome = decisions(run_log, first["id"])
            result = [d["payload"] for d in outcome if d["type"] == RESULT]
            state = [d["payload"] for d in outcome if d["type"] == STATE]
            check([i["type"] for i in sent] == warm_types
                  and not [i for i in sent if i["type"] in (ACCOUNT_SNAPSHOT_TYPE, BROKER_SNAPSHOT_TYPE)]
                  and result and result[0]["classification"] == "unverifiable" and result[0]["action"] == "halt"
                  and state and state[0]["state"] == "halted" and placed() == [],
                  "a first reading that is not the owner's starting book was never taken as the book: only its "
                  "reconciliation went, no snapshot of it was committed, and the engine, holding no book, halted")
            return
        check(types(run_log)[:HEAD] == [CONFIGURATION_TYPE, RUN_APPROVED_TYPE]
              and inputs(run_log)[1]["payload"]["starting_book"]["positions"] == [
                  {"instrument_id": "SPY", "quantity": HELD}],
              "the account's first run began with the owner's approval stating its starting book")
        sent = inputs(run_log)[HEAD:]
        eve_close = stamp(nyse_calendar.session_close(eve))
        result = [d for i in sent if i["type"] == RECONCILIATION_TYPE for d in decisions(run_log, i["id"])]
        check([i["type"] for i in sent] == warm_types
              and [i["id"] for i in sent if i["source"] == "marketdata"] == [
                  json.loads(line)["id"] for line in warm.read_text().splitlines()]
              and sent[0]["payload"]["as_of"] == eve_close and sent[1]["payload"]["as_of_close"] is True
              and [d["type"] for d in result] == [RESULT] and result[0]["payload"]["action"] == "continue",
              "the warm-up reached the engine behind one reading as of that evening's close, in file order, and "
              "the engine matched the start-of-run reconciliation")

        # -- 2. and 3. the first paper day -----------------------------------
        written = {}

        def the_day():
            morning(second)
            written["day"] = data_job(work, config, run_log, settled(session))
            if STREAM_TAMPER:
                lines = written["day"].read_text().splitlines()
                lines[0] = lines[0].replace('"SPY"', '"SPX"', 1)
                os.chmod(str(written["day"]), 0o644)
                written["day"].write_text("\n".join(lines) + "\n")
            written["placed_before"] = placed()

        # The day's close is decided the next morning, before the open, so its
        # order goes out within that session's regular hours. Start on its
        # natural handshake; clock expiry never reconnects. As IB Gateway
        # takes the order (take, above) the engine is killed and the adapter
        # is stopped out of its send: the release is committed, the order is
        # at IBKR, and the adapter's record still marks it as being handed
        # over. Only that stop ends this run; the phase itself never stops it.
        morning(second)
        crashing["on"] = True
        run(Phase([
            (lambda: True, the_day, "the day's stream"),
            (lambda: False, None, "the order to reach IB Gateway"),
        ]), run_log)
        # The start's reconciliation goes ahead of the day's own inputs, as
        # the adapter records them.
        day = [i for i in inputs(run_log)[HEAD + len(warm_types):]
               if i["type"] not in (LIFECYCLE_TYPE, RECONCILIATION_TYPE)][:5]
        account_in, broker_in = (day + [{}, {}])[:2]
        broker = broker_in.get("payload", {})
        mark = day[3]["payload"] if len(day) > 3 else {}
        check([i["type"] for i in day] == [ACCOUNT_SNAPSHOT_TYPE, BROKER_SNAPSHOT_TYPE, BAR, MARK_TYPE, CLOSED]
              and account_in["payload"]["as_of"] == stamp(close_at)
              and account_in["payload"]["positions"] == [{"instrument_id": "SPY", "quantity": HELD}]
              and (broker["as_of"], broker["as_of_close"], broker["not_as_of_close"]) == (stamp(close_at), True, "")
              and broker["read_at"] > stamp(close_at)
              and (broker["cash_drift"], broker["unexplained_cash"]) == (0, 0)
              and broker["positions"] == [{"instrument_id": "SPY", "quantity": HELD,
                                           "mark": official_close(session), "mark_set": True}]
              and (mark["price"], mark["broker_last"], mark["source"]) == (official_close(session), IBKR_LAST,
                                                                           "marketdata")
              and day[4]["id"] == day_close,
              "the day's stream reached the engine as its account and broker snapshots as of the close (read after "
              "it, its cash that of the starting book: no drift, none unexplained), its bar, its mark from the "
              "bar's official close, then its close")
        decided = decisions(run_log, day_close)
        releases = [d for d in decided if d["type"] == RELEASED]
        targets = [d["payload"] for d in decided if d["type"] == DECIDED]
        released = releases[0]["payload"] if releases else {}
        check(targets and targets[0]["outcome"] == "decided" and len(releases) == 1 and released["send"] is True
              and released["side"] == "buy" and released["account_id"] == account and released["mode"] == "paper",
              "the engine decided the day and its durable log shows one buy released to be sent")
        order_id, contract, order = gateway.placed[0] if gateway.placed else (None, None, None)
        # The one order this rehearsal ever places: the fake gateway's first
        # order ID, and the release as released.
        sent_once = [(first_order_id, released.get("client_order_id"), "BUY", str(released.get("quantity")),
                      released.get("limit_price"))]
        check(written["placed_before"] == [] and placed() == sent_once and guard.judged == 1,
              "the order went out once, only after the day's close released it, as released, the release committed in "
              "the engine's log and the hand-over marked when the gateway took it")
        check((contract.conId, contract.secType, contract.currency, contract.exchange) == (SPY_CON_ID, "STK", "USD",
                                                                                           "SMART")
              and (order.orderType, order.tif, order.transmit) == ("LMT", "DAY", True)
              and order.account == account,
              "it was a whole-share SPY DAY limit order for the account, tagged with its client order ID")
        waiting = PendingInput(str(pending)).load()
        check(not of(run_log, LIFECYCLE_TYPE) and engine.process is None and not crashing["on"]
              and waiting is not None and waiting["id"] == day_close
              and PendingInput(str(pending)).handovers() == {released["client_order_id"]: HANDING_OVER},
              "the engine was killed and the adapter stopped mid-hand-over: the order taken by IB Gateway, its "
              "acceptance not yet heard, the day's close still awaiting its reply and the order still marked as "
              "being handed over")

        # -- 4. a crash resume with the order in flight -----------------------
        # Resumed on the same morning clock, when a release is sent, not
        # retired (ADR 0026, amended 2026-12-05). The adapter's start asks the
        # resumed engine again for the day's close's reply, gets the same
        # release back, and finds the order among IBKR's open orders by its
        # tag: an adapter that took the hand-over mark alone for "not sent"
        # would send it again now. IBKR's acceptance then arrives live, on
        # the resumed adapter's session.
        crashed_log = run_log
        run_log = engine.start(RUN + "-in-flight", "-resume", str(crashed_log))
        matched = {}
        # Every mark the resumed adapter writes, in order, as read back from
        # its record once written: the resumed log copies the crashed run's
        # records, so only the adapter's own SENT mark, written when the
        # re-reply releases the order and IBKR shows it, proves the hand-over
        # was settled against the release. Every exchange with the resumed
        # engine is recorded too: its reply to the day's close must be the
        # committed release, once, unchanged (ADR 0027 §4 and §6, amendment
        # of 2026-10-17, re-delivery on request).
        marked = []
        exchanges = []
        mark = PendingInput.mark
        recording_mark = observing(mark, marked)

        def acknowledge():
            # Before IBKR's live acceptance: what the resumed start settled,
            # and any lifecycle report already logged or queued for the engine.
            matched["marked"] = list(marked)
            matched["early"] = of(run_log, LIFECYCLE_TYPE) + [
                e for e in Outbox(str(pending) + OUTBOX_SUFFIX).load() if e.get("event_type") == LIFECYCLE_TYPE]
            gateway.accept(order_id, contract, order)

        def drop():
            matched["reconciliations"] = len(of(run_log, RECONCILIATION_TYPE))
            matched["connects"] = len(gateway.called("connect"))
            gateway.drop()

        PendingInput.mark = recording_mark
        try:
            run(Phase([
                (lambda: True, acknowledge, "the resumed adapter's start"),
                (lambda: LIFECYCLE_TYPE in types(run_log), drop, "the order's acceptance to reach the resumed engine"),
                (lambda: len(gateway.called("connect")) == matched["connects"] + 1
                 and len(of(run_log, RECONCILIATION_TYPE)) > matched["reconciliations"], None,
                 "the reconnect to be reconciled again"),
            ]), run_log, engine_connect=recording_connect(exchanges))
        finally:
            PendingInput.mark = mark
        why = resumed_release_problem(released, [reply for sent, reply in exchanges if sent["id"] == day_close])
        check(not why, "the resumed engine served the day's close's committed release again, once and unchanged, "
              "under its client order ID" + (": " + why if why else ""))
        check(placed() == sent_once and guard.judged == 1 and PendingInput(str(pending)).load() is None
              and PendingInput(str(pending)).handovers() == {}
              and matched.get("marked") == [(released["client_order_id"], SENT)],
              "after a crash resume on a morning clock with the order mid-hand-over, the day's close was asked for "
              "again and settled, the order found at IBKR: the placement list was unchanged, so it was not sent "
              "again")
        lifecycle = of(run_log, LIFECYCLE_TYPE)
        check(matched.get("early") == [] and len(lifecycle) == 1 and lifecycle[0]["payload"]["status"] == "submitted"
              and lifecycle[0]["payload"]["client_order_id"] == released["client_order_id"],
              "IBKR's live acceptance reached the resumed engine as one lifecycle input (submitted)")

        # -- 5. a reconnect and a restart -------------------------------------
        before_restart = [i["id"] for i in inputs(run_log)]
        connects = len(gateway.called("connect"))
        restart = Phase([])
        restart.actions = [(lambda: restart.steps > 20, None, "the restarted adapter to run")]
        run(restart, run_log)
        after = inputs(run_log)
        added = [i["type"] for i in after if i["id"] not in before_restart]
        # Six so far: the warm-up's start-of-run reconciliation, the day
        # adapter's start, the day's own batch (every later batch reconciles
        # the reading against the book before its snapshot replaces it), the
        # resumed run's start, the reconnect and the restart.
        results = [d["payload"]["action"] for i in of(run_log, RECONCILIATION_TYPE)
                   for d in decisions(run_log, i["id"]) if d["type"] == RESULT]
        check(len(gateway.called("connect")) == connects + 1 and placed() == sent_once and added == [RECONCILIATION_TYPE]
              and results == ["continue"] * 6 and len({i["id"] for i in after}) == len(after),
              "the reconnect and a restart reconciled the account again, the engine matched every reconciliation "
              "(each batch's too), and nothing was sent twice")

        # -- 6. the next day: a fill after the close ------------------------
        quantity = released["quantity"]
        fill_price = official_close(session)
        second_close = "marketdata:session-closed:{}".format(second)

        calendar["day"] = second
        # The late fills arrive half an hour after the second session's own
        # close: 4 p.m. New York, 1 p.m. on an early close (ADR 0026, amended
        # 2026-12-05; nyse_calendar). So IBKR's clock never runs back past the
        # evening reading taken after it.
        late_at = nyse_calendar.session_close(second).astimezone(NEW_YORK) + dt.timedelta(minutes=30)
        gateway.server_time = int((late_at + dt.timedelta(seconds=4)).timestamp())

        executions = synthetic_executions(quantity, fill_price, late_at)

        def late_fills():
            cumulative = 0
            for execution in executions:
                cumulative += execution.quantity
                gateway.fill(order_id, shares=str(execution.quantity), price=execution.price, exec_id=execution.fill_id,
                             cum_qty=str(cumulative), commission=execution.commission,
                             time=execution.at.strftime("%Y%m%d %H:%M:%S US/Eastern"))
            gateway.positions = [(account, fake_contract(), Decimal(HELD + quantity), 395.0)]
            evening(second)
            written["second"] = data_job(work, config, run_log, settled(second))

        run(Phase([
            (lambda: True, late_fills, "the next day"),
            (lambda: second_close in [i["id"] for i in inputs(run_log)], None, "the next day's close"),
        ]), run_log)
        fills = of(run_log, FILL_TYPE)
        check(fills_match(fills, executions, releases[0]),
              "both fills followed the release and reached the engine with their execution IDs, times, quantities, "
              "prices and commissions, on the released order's account, instrument and side, the whole order in all")
        late = of(run_log, BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        late_account = of(run_log, ACCOUNT_SNAPSHOT_TYPE)[-1]["payload"]
        withheld = [d["payload"] for d in decisions(run_log, second_close) if d["type"] == DECIDED]
        ids = [i["id"] for i in inputs(run_log)]
        check(late["as_of_close"] is False and late["as_of"] == late["read_at"] == late_account["as_of"]
              and executions[0].fill_id in late["not_as_of_close"]
              and "execution(s) in the account since the close" in late["not_as_of_close"]
              and max(ids.index(f["id"]) for f in fills) < ids.index(second_close)
              and withheld and withheld[0]["outcome"] == "withheld"
              and withheld[0]["withheld_reason"] == "stale-account-snapshot"
              and not [d for d in decisions(run_log, second_close) if d["type"] == RELEASED]
              and placed() == sent_once,
              "with an execution since the close, the reading was stamped at its read time with the reason, and "
              "the engine withheld the session as stale-account-snapshot, ordering nothing")

        # -- 7. a crash resume under a new run name --------------------------
        engine.crash()
        resumed_log = engine.start(RUN + "-resumed", "-resume", str(run_log))
        third_close = "marketdata:session-closed:{}".format(third)
        evening(third)
        gateway.executions = []  # Only executions since the new day's midnight are replayed.
        nxt = data_job(work, config, resumed_log, settled(third))
        copied = len(inputs(resumed_log))
        run(Phase([(lambda: third_close in [i["id"] for i in inputs(resumed_log)], None,
                    "the next day's stream to reach the resumed run")]), resumed_log)
        new = inputs(resumed_log)[copied:]
        # The fake gateway's cash never moves, so the full buy cost is unexplained (ADR 0019).
        cost = buy_cost(executions)
        resumed_broker = new[3]["payload"] if len(new) > 3 else {}
        resumed_decided = [d["payload"] for d in decisions(resumed_log, third_close) if d["type"] == DECIDED]
        check(nxt == streams / RUN / "boost-{}.jsonl".format(third) and sorted(os.listdir(streams)) == [RUN]
              and [i["type"] for i in new] == [RECONCILIATION_TYPE, RECONCILIATION_TYPE, ACCOUNT_SNAPSHOT_TYPE,
                                               BROKER_SNAPSHOT_TYPE, BAR, MARK_TYPE, CLOSED]
              and new[2]["payload"]["as_of"] == stamp(nyse_calendar.session_close(third))
              and (resumed_broker.get("cash_drift"), resumed_broker.get("unexplained_cash")) == (0, float(cost))
              and resumed_decided and resumed_decided[0]["outcome"] == "decided"
              and len({i["id"] for i in inputs(resumed_log)}) == len(inputs(resumed_log))
              and placed() == sent_once,
              "after a crash resume under a new run name, the next day's stream went from the run's own folder "
              "to the resumed run, once, as of its close, with the order's fills since the approval counted as "
              "cash unexplained, and the resumed engine decided it; nothing earlier was sent again")

        # -- 8. a holding no order explains --------------------------------
        gateway.positions = [(account, fake_contract(), Decimal(HELD + quantity + 5), 395.0)]
        reconciled = len(of(resumed_log, RECONCILIATION_TYPE))
        # Twenty steps past the reconciliation, so that an order sent after
        # it would be seen.
        next_start, seen = Phase([]), []

        def run_on():
            if not seen and len(of(resumed_log, RECONCILIATION_TYPE)) > reconciled:
                seen.append(next_start.steps)
            return bool(seen) and next_start.steps > seen[0] + 20

        next_start.actions = [(run_on, None, "the start's reconciliation, and the adapter to run on past it")]
        run(next_start, resumed_log)
        last = of(resumed_log, RECONCILIATION_TYPE)[-1]
        outcome = decisions(resumed_log, last["id"])
        result = [d["payload"] for d in outcome if d["type"] == RESULT]
        state = [d["payload"] for d in outcome if d["type"] == STATE]
        check(placed() == sent_once, "no further order reached the fake gateway at the resumed run's next start")
        check(result and result[0]["classification"] == "unexplained" and result[0]["action"] == "degrade"
              and state and state[0]["state"] == "degraded" and "SPY" in state[0]["scope_instrument_ids"],
              "a holding no journalled order explains was found at the next start's reconciliation, and the "
              "engine left Normal: Degraded on SPY (ADR 0019)")
    finally:
        engine.stop()
        log.close()


class _MaskedWriter:
    """Stream masked lines, retaining a partial line so writes cannot split an account token (ADR 0028)."""

    def __init__(self, stream, account):
        self.stream = stream
        self.account = account
        self.pending = ""

    def write(self, text):
        lines, newline, self.pending = (self.pending + text).rpartition("\n")
        if newline:
            self.stream.write(mask_accounts(lines, self.account) + newline)
            self.flush()
        return len(text)

    def flush(self):
        self.stream.flush()

    def finish(self):
        if self.pending:
            self.stream.write(mask_accounts(self.pending, self.account))
            self.pending = ""
            self.flush()


def _excerpt(text, account):
    """Mask whole account tokens before clipping a diagnostic to 4096 characters (ADR 0028)."""
    masked = mask_accounts(text, account)
    limit, marker = 4096, "\n...\n"
    if len(masked) <= limit:
        return masked
    half = (limit - len(marker)) // 2
    return masked[:half] + marker + masked[-half:]


def _print_failure(work, account, text):
    """Print a failed rehearsal's text, the adapter's log and every captured engine .out file, each masked.

    The failure's text and the captured logs can name account numbers (the
    engine's approval mismatch names both), and so can an unexpected error's
    text: each is masked before it is printed (ADR 0028;
    docs/manual/paper-trading.md, "your account number is never printed").
    A log byte that is not UTF-8 is replaced, not raised on, so a damaged
    log cannot turn the report into a crash.
    """
    def show(path, label):
        try:
            contents = path.read_text(errors="replace")
        except OSError as error:
            contents = "cannot read log: {}".format(error)
        print("{}:\n{}".format(_excerpt(label, account), _excerpt(contents, account)))

    print("FAIL: {}".format(_excerpt(text, account)))
    adapter_log = work / "adapter.log"
    if adapter_log.exists():
        show(adapter_log, "adapter log")
    else:
        print("adapter.log does not exist yet")
    for out in sorted(work.glob("*.out")):
        show(out, out.name)


def main(argv=None):
    account = os.environ.get("TI_REHEARSAL_ACCOUNT") or SYNTHETIC_ACCOUNT
    if not is_paper_account(account):
        print("FAIL: TI_REHEARSAL_ACCOUNT does not begin DU, so it is not an IBKR paper account")
        return 1
    # A short directory: a Unix-domain socket path is limited to about 100 bytes.
    base = os.environ.get("TI_TEST_SOCKET_DIR") or ("/tmp" if os.path.isdir("/tmp") and os.access("/tmp", os.W_OK) else None)
    with tempfile.TemporaryDirectory(prefix="ti-rehearse-", dir=base) as work:
        # The failure's text is taken inside the except clauses and printed
        # outside them, so an error while printing cannot chain the original
        # failure, whose unmasked text the default handler would then print
        # (ADR 0028).
        # An interrupt (Ctrl-C, or a stop the rehearsal raises) is caught too:
        # Python's own handler would print its chained context, which can be
        # a failure naming the account, unmasked. It still fails, with 130
        # for Ctrl-C.
        failure, status = None, 1
        out, err = _MaskedWriter(sys.stdout, account), _MaskedWriter(sys.stderr, account)
        try:
            with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                rehearse(Path(work), account)
        except RehearsalFailed as failed:
            failure = str(failed)
        except Exception as error:  # noqa: BLE001 - any other error is a failure, shown masked
            failure = "unexpected {}: {}\n{}".format(
                type(error).__name__, error, "".join(traceback.format_exception(error)).rstrip("\n"))
        except BaseException as error:  # noqa: BLE001 - an interrupt is a failure, shown masked
            failure = "interrupted ({})\n{}".format(
                type(error).__name__, "".join(traceback.format_exception(error)).rstrip("\n"))
            status = 130 if isinstance(error, KeyboardInterrupt) else 1
        out.finish()
        err.finish()
        if failure is not None:
            _print_failure(Path(work), account, failure)
            return status
    print("rehearsal passed: nothing was sent to IBKR")
    return 0


if __name__ == "__main__":
    sys.exit(main())
