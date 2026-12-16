"""The adapter's start command: `python3 -m adapter.ibkr run ...` (docs/manual/paper-trading.md).

Everything is read and checked before anything connects: the configuration
(config.AdapterConfig, strict), the account number from exactly one place
(the configuration file, or one named KEY=VALUE line of the account's own
file, read bare and never echoed: the repository is public), the time
zone used to read IBKR's times (require_zones), the installed ibapi against the
pin (ibapi_pin), and the engine's durable log (read at start by the loop).
Then the loop runs (loop.AdapterLoop) until SIGTERM or SIGINT, or until it
stops for a person. Exit status: 0 for a requested stop, 1 for a refusal or
a stop for a person (the reason is written to standard error), 2 for a
usage error, 3 for scheduled maintenance that ended without restoration (Gateway restart needed).
"""
import argparse
import json
import logging
import os
import re
import signal
import threading
import sys
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

# How long one exchange with the engine may take (seconds): the engine
# flushes the input's decisions to its durable log before it replies.
ENGINE_TIMEOUT = 30.0
# How long one step of the loop waits for IB Gateway's next callback (seconds).
POLL = 1.0

DESCRIPTION = """\
Run one engine's IBKR adapter: connect to IB Gateway with the configured
client ID, read and match IBKR's account, open orders and executions, then
pass IBKR's reports to the engine and hand each released order marked send
to IB Gateway once. Start the engine first: its durable log (--engine-log)
must exist. With --streams, it also delivers the run's market-data stream
(the data job's files in <streams>/<run>/) to the engine, each batch behind
a broker snapshot; the run's folder must exist (the data job's warm-up).

An order is sent only when the configuration is mode "paper", names a paper
account (DU...) that the IBKR login manages, and sets
"paper_sending_enabled": true. Left out, the switch is off and nothing is
sent. Gateway's Read-Only API must also be off for IBKR to accept an order.
"""


class Refused(Exception):
    """The command's inputs are unusable; nothing was started."""


# Require New York's zone before anything connects: execution and connection
# times under every New York name or Eastern label are read on this clock
# (ADR 0019, note of 2026-10-28). A missing zone must refuse startup rather
# than stop the adapter at the first execution report mid-session.
IBKR_ZONES = ("America/New_York",)


def require_zones(lookup=ZoneInfo):
    """Refused unless every zone in IBKR_ZONES resolves through lookup (zoneinfo.ZoneInfo by default)."""
    for name in IBKR_ZONES:
        try:
            lookup(name)
        except ZoneInfoNotFoundError:
            raise Refused("the time zone {} used to read IBKR's execution and connection times is not installed; install the "
                          "tzdata package with `sudo deploy/provision.sh base` and start the adapter "
                          "again".format(name)) from None
        except ValueError:
            # zoneinfo raises ValueError for a zone file that exists but whose content it cannot parse.
            raise Refused("the time zone {} used to read IBKR's execution and connection times is present but corrupt (its "
                          "content cannot be parsed); reinstall the package that provides it with `sudo "
                          "apt-get install --reinstall tzdata` (or restore the zone database "
                          "from a good copy) and start the adapter again".format(name)) from None
        except OSError as err:
            # OSError covers PermissionError and other read errors; each is refused as an unreadable zone.
            # A directory in the zone's place never gets here: zoneinfo skips non-regular files, so it is refused above as not installed.
            raise Refused("the time zone {} used to read IBKR's execution and connection times cannot be read ({}); restore the "
                          "zone database's permissions or reinstall it with `sudo apt-get install --reinstall "
                          "tzdata` and start the adapter again".format(
                              name, err.strerror or type(err).__name__)) from None


# Adapter modules construct New York clocks at import time. Check the zone
# first so startup reports the same actionable refusal before those imports.
try:
    require_zones()
except Refused as refusal:
    print("refused: {}".format(refusal), file=sys.stderr)
    sys.exit(1)

from maintenance import DEFAULT_PATH, MaintenanceSchedule  # noqa: E402
from connection import MaintenanceExpired  # noqa: E402
from config import AdapterConfig, ConfigError  # noqa: E402
from ibapi_pin import IbapiNotPinned, check_installed  # noqa: E402
from loop import AdapterLoop  # noqa: E402
from masking import mask_accounts  # noqa: E402


def _parser():
    parser = argparse.ArgumentParser(prog="python3 -m adapter.ibkr", description=DESCRIPTION,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    run = commands.add_parser("run", help="run the adapter until stopped", description=DESCRIPTION,
                              formatter_class=argparse.RawDescriptionHelpFormatter)
    run.add_argument("--config", required=True, metavar="FILE",
                     help="the adapter's configuration, a JSON object (config.py): host, port, client_id, mode, "
                          "the timing values, con_ids, and paper_sending_enabled (true to send in paper; "
                          "left out means false)")
    run.add_argument("--maintenance", default=DEFAULT_PATH, metavar="FILE",
                     help="IBKR maintenance schedule; missing means no scheduled windows")
    run.add_argument("--client-id", type=int, metavar="N",
                     help="the client ID the instance's settings give (TI_ADAPTER_CLIENT_ID in "
                          "/etc/trend-investing/engines/<instance>.env); the adapter refuses to start unless its "
                          "configuration's client_id is the same. Left out, not checked")
    run.add_argument("--pending", required=True, metavar="FILE",
                     help="the adapter's pending-input file; its other files sit beside it with suffixes "
                          "(.handover, .refused, .outbox, .held, ...). On the server: "
                          "/var/lib/trend-investing/adapters/<account>/pending.json")
    run.add_argument("--engine-log", required=True, metavar="FILE",
                     help="the engine's durable log, the file given to the engine as -log")
    run.add_argument("--engine-config", required=True, metavar="FILE",
                     help="the engine's configuration, the file given to the engine as -config; the adapter checks "
                          "every order against its hard limits before sending (ADR 0026 point 3). Checked at start "
                          "against the run's journalled configuration hash: a file that cannot be read, or whose "
                          "hash differs, stops the start. On the server: "
                          "/etc/trend-investing/engines/<instance>.config")
    run.add_argument("--socket", required=True, metavar="PATH", help="the engine's socket, as given to it as -socket")
    run.add_argument("--streams", metavar="DIR",
                     help="the folder holding the engine's stream folders, one per run, as the data job writes "
                          "them: the run's own is DIR/<run>, <run> being --engine-log's name without .log. On the "
                          "server: /var/lib/trend-investing/data/streams/boost. Left out, no stream is delivered")
    run.add_argument("--cash-ledger", metavar="FILE",
                     help="the instance's Flex ledger of deposits and withdrawals (flex.py), whose journalled "
                          "transfers the post-close cash check subtracts before its 1%% bound; it must be in a "
                          "folder named for the instance, as --engine-log's is. On the server: "
                          "/var/lib/trend-investing/flex/<instance>/cash-movements.jsonl. Left out, none is "
                          "subtracted")
    run.add_argument("--secrets", metavar="FILE",
                     help="a KEY=VALUE file holding the account number (with --account-key), when the "
                          "configuration does not name account_id. On the server: the adapter's own account file, "
                          "/etc/trend-investing/accounts/boost.env")
    run.add_argument("--account-key", metavar="NAME", help="the line of --secrets naming the account, e.g. "
                                                           "IBKR_ACCOUNT_BOOST")
    run.add_argument("--ibapi-record", required=True, metavar="FILE",
                     help="the install record provision.sh twsapi writes (/opt/trend-investing/twsapi/INSTALLED)")
    run.add_argument("--versions", required=True, metavar="FILE",
                     help="the pin file installed with the adapter's code (deploy/versions.env)")
    reader = commands.add_parser(
        "flex", help="read IBKR's Cash Transactions once and record each new deposit or withdrawal",
        description="Read the owner's Flex query from IBKR's Flex Web Service once (flex.py; "
                    "docs/manual/reconciliation.md, \"Deposits and withdrawals, read from IBKR\") and add each "
                    "deposit or withdrawal not yet in the ledger to it. Exit status 0 for a reading, 1 when the "
                    "reader is set aside (why on standard error and in the ledger's status file). With --resolve, "
                    "only --ledger is needed: the owner's decision is recorded beside the ledger and nothing is read.")
    reader.add_argument("--secrets", metavar="FILE",
                        help="a KEY=VALUE file holding TI_IBKR_FLEX_TOKEN and TI_IBKR_FLEX_QUERY_ID (on the server: "
                             "/etc/trend-investing/secrets.env, handed over as a credential)")
    reader.add_argument("--account-secrets", metavar="FILE",
                        help="the KEY=VALUE file naming the instance's IBKR account (on the server: "
                             "/etc/trend-investing/accounts/<instance>.env)")
    reader.add_argument("--instance", choices=("boost", "trad-ira", "roth-ira"),
                        help="the account the reading is for; its line in --account-secrets is IBKR_ACCOUNT_ and the "
                             "instance in capitals, a dash as an underscore (IBKR_ACCOUNT_TRAD_IRA)")
    reader.add_argument("--engine-log", metavar="FILE",
                        help="the engine's durable log, read only, for the net liquidation before each transfer")
    reader.add_argument("--ledger", required=True, metavar="FILE",
                        help="the instance's cash-movement ledger, one record a line; its status file is beside it "
                             "(on the server: /var/lib/trend-investing/flex/<instance>/cash-movements.jsonl)")
    reader.add_argument("--dividends", action="store_true",
                        help="also record each dividend and withholding-tax row in the dividends file beside the "
                             "ledger (dividends.jsonl). Off by default, and kept off until an engine that reads the "
                             "file is installed (docs/manual/reconciliation.md; ADR 0019, amended 2026-12-12)")
    reader.add_argument("--resolve", action="append", metavar="TRANSACTION_ID=DECISION",
                        help="record the owner's decision on a transfer IBKR dates by day alone on the day of a "
                             "first-run approval given after that session's close: in-first-book (the starting book "
                             "holds it) or after-approval; a recorded decision is never changed, and nothing is read "
                             "(docs/manual/reconciliation.md)")
    probe = commands.add_parser(
        "probe", help="the same-day probe: check one adapter start's journal and the engine's log, read only",
        description="Read the adapter's journal lines for one start (journalctl _SYSTEMD_INVOCATION_ID=<its "
                    "invocation> -o cat) and the engine's durable log, and print one line per check, then \"probe: "
                    "passed\" (exit 0) or \"probe: FAILED, n check(s)\" (exit 1). Connects to nothing "
                    "(probe.py; docs/manual/ibkr-adapter.md, \"The same-day probe\").")
    probe.add_argument("--journal", required=True, metavar="FILE", help="the adapter's journal lines for one start")
    probe.add_argument("--engine-log", required=True, metavar="FILE", help="the engine's durable log")
    probe.add_argument("--client-id", required=True, type=int, metavar="N",
                       help="the instance's client ID (TI_ADAPTER_CLIENT_ID): 12 for trad-ira")
    probe.add_argument("--snapshot-version", type=int, choices=(3, 4, 6), default=4,
                       help="the account snapshot version: 6 for D7-F IRA, 4 for whole-share IRA (default), 3 for Boost")
    probe.add_argument("--mode", choices=("dry-run", "paper", "live"), default="dry-run",
                       help="the mode the adapter must have started in (default dry-run)")
    probe.add_argument("--expect-batch", action="store_true",
                       help="fail unless this start queued a batch of the run's stream; left out, a start that "
                            "finds every file delivered passes as \"no new batch since start\"")
    keys = commands.add_parser(
        "account-keys", help="list Gateway's account-value keys, read-only",
        description="A read-only account-value download: prints keys and currencies, no amounts or account numbers. "
                    "Never places, modifies or cancels orders; never requests open orders or positions; "
                    "sends nothing to the engine. Uses an unused client ID chosen by the operator, "
                    "never the adapter's own (docs/manual/ibkr-adapter.md, Listing the account's balance keys).")
    keys.add_argument("--config", required=True, metavar="FILE", help="the adapter's JSON configuration")
    keys.add_argument("--client-id", required=True, type=int, metavar="N",
                      help="an unused positive client ID, different from the adapter's own")
    keys.add_argument("--timeout", type=float, default=60, metavar="SECONDS",
                      help="maximum wait for the account download to end (default 60 seconds)")
    keys.add_argument("--secrets", metavar="FILE", help="the account's KEY=VALUE file, if absent from config")
    keys.add_argument("--account-key", metavar="NAME", help="the account's line in --secrets")
    keys.add_argument("--ibapi-record", default="/opt/trend-investing/twsapi/INSTALLED", metavar="FILE",
                      help="the install record provision.sh twsapi writes (default %(default)s)")
    keys.add_argument("--versions", default="/opt/trend-investing/adapter/versions.env", metavar="FILE",
                      help="the pin file installed with the adapter's code (default %(default)s)")
    ended = commands.add_parser(
        "resolve-ended", help="record that an order IBKR acknowledged and no longer lists was cancelled or expired",
        description="For an order the adapter sent and IBKR acknowledged whose end was never recorded, with the "
                    "adapter stopped: records the end a person read in IBKR's own record as the terminal report the "
                    "engine is sent at the next start. Reads IBKR's open orders, the day's trades and the positions "
                    "first and refuses while IBKR shows the order, when the position is not what the recorded fills "
                    "come to, or when they cannot be read in full. Never places, changes or cancels an order, and "
                    "never records a fill (docs/manual/ibkr-adapter.md, \"An order that "
                    "ended at IBKR with no report\").")
    ended.add_argument("client_order_id", metavar="CLIENT_ORDER_ID", help="the order the adapter's stop names")
    ended.add_argument("--config", required=True, metavar="FILE", help="the adapter's JSON configuration")
    ended.add_argument("--pending", required=True, metavar="FILE", help="the adapter's pending-input file")
    ended.add_argument("--engine-log", required=True, metavar="FILE",
                       help="the durable log of the engine now running, which released the order")
    ended.add_argument("--state", required=True, choices=("cancelled", "expired", "filled"),
                       help="the order's final state in IBKR's record; filled is always refused, saying what to do")
    ended.add_argument("--filled", required=True, metavar="SHARES",
                       help="the shares IBKR's record says were filled, 0 for none; refused unless the recorded "
                            "fills come to the same")
    ended.add_argument("--ibkr-id", required=True, metavar="ID",
                       help="IBKR's own ID in that record: the order's, or its last execution's")
    ended.add_argument("--source", required=True, choices=("tws", "client-portal", "flex"),
                       help="where IBKR's record was read")
    ended.add_argument("--by", required=True, help="your name; journalled with the order's end")
    ended.add_argument("--reason", required=True, help="what IBKR's record shows; journalled with the order's end")
    ended.add_argument("--secrets", metavar="FILE", help="the account's KEY=VALUE file, if absent from config")
    ended.add_argument("--account-key", metavar="NAME", help="the account's line in --secrets")
    ended.add_argument("--ibapi-record", default="/opt/trend-investing/twsapi/INSTALLED", metavar="FILE",
                       help="the install record provision.sh twsapi writes (default %(default)s)")
    ended.add_argument("--versions", default="/opt/trend-investing/adapter/versions.env", metavar="FILE",
                       help="the pin file installed with the adapter's code (default %(default)s)")
    return parser


def check_cash_ledger(ledger, engine_log):
    """Refused unless ledger, when given, is in a folder named for the instance engine_log's folder is.

    The Flex reader's records carry no account (flex.py): each instance's
    ledger is in its own folder, flex/<instance>/, as the engine's state
    folder is engines/<instance>/, so a ledger in another instance's folder
    is another account's (ADR 0019, amended 2026-10-21)."""
    if ledger is None:
        return
    instance = os.path.basename(os.path.dirname(os.path.abspath(ledger)))
    state = os.path.basename(os.path.dirname(os.path.abspath(engine_log)))
    if instance != state:
        raise Refused("the Flex ledger {} is instance {}'s, but the engine's log is in {}'s folder: a ledger is read "
                      "only by its own instance".format(ledger, instance, state))


def _read_config(path):
    try:
        with open(path, encoding="utf-8") as f:
            values = json.load(f)
    except OSError as err:
        raise Refused("cannot read the configuration {}: {}".format(path, err.strerror or err)) from None
    except ValueError:
        raise Refused("the configuration {} is not JSON".format(path)) from None
    if not isinstance(values, dict):
        raise Refused("the configuration {} is not a JSON object".format(path))
    return values


# What may not appear in an account number read from a KEY=VALUE line: a
# quote or a space would make an account IBKR's login does not name, and
# the refusal could not show the value to explain it.
_NOT_BARE = re.compile(r"[\s\"']")


def _read_secret(path, key):
    """The value of key's line in a KEY=VALUE file, read bare, never echoed in an error.

    Whitespace around the value (a trailing space, a CRLF line end) is
    dropped; a value with a quote or a space inside it is refused.
    """
    try:
        with open(path, encoding="utf-8") as f:
            lines = f.read().splitlines()
    except OSError as err:
        raise Refused("cannot read the secrets file {}: {}".format(path, err.strerror or err)) from None
    found = [line.split("=", 1)[1] for line in lines if line.split("=", 1)[0] == key and "=" in line]
    value = found[0].strip() if len(found) == 1 else ""
    if not value:
        raise Refused("the secrets file {} does not hold exactly one filled-in {} line".format(path, key))
    if _NOT_BARE.search(value):
        raise Refused("the {} line of {} is not KEY=VALUE with a bare value: write the account number with no "
                      "quotes and no spaces".format(key, path))
    return value


def load_config(args):
    """The AdapterConfig the arguments name, with the account from exactly one place; Refused otherwise."""
    values = _read_config(args.config)
    # One adapter per account, each with its own client ID (ADR 0026 point 8).
    # Refuse a different valid ID before other configuration checks so the
    # instance mismatch remains the first diagnosis. Invalid IDs still go
    # through AdapterConfig's strict validation and are never echoed here.
    client_id = values.get("client_id")
    if (type(client_id) is int and client_id > 0
            and getattr(args, "client_id", None) is not None and args.client_id != client_id):
        raise Refused("the configuration {} names client_id {}, but the instance's settings give {} "
                      "(TI_ADAPTER_CLIENT_ID): each account's adapter has its own client ID".format(
                          args.config, client_id, args.client_id))
    from_secrets = args.secrets is not None or args.account_key is not None
    if from_secrets:
        if args.secrets is None or args.account_key is None:
            raise Refused("--secrets and --account-key go together")
        if "account_id" in values:
            raise Refused("the account is named in one place only: the configuration's account_id or the secrets "
                          "file, not both")
        values["account_id"] = _read_secret(args.secrets, args.account_key)
    elif "account_id" not in values:
        raise Refused("no account: name account_id in the configuration or give --secrets and --account-key")
    try:
        cfg = AdapterConfig.from_mapping(values)
    except ConfigError as err:
        message = str(err)
        # A refusal may quote the account; it is masked (mask_accounts).
        account = values.get("account_id")
        message = mask_accounts(message, account if isinstance(account, str) else "")
        raise Refused("the configuration {} is refused: {}".format(args.config, message)) from None
    return cfg


def _real_api(cfg):
    from real_client import IbapiClient
    return IbapiClient(config=cfg)


def _engine_connect(path, timeout):
    from engine_client import connector
    return connector(path, timeout)


def main(argv=None, api_factory=None, engine_connect=None, should_stop=None, err=None, poll=POLL,
         ibapi_version=None, protobuf_version=None, today=None, now=None, zone_lookup=None, flex_get=None,
         flex_sleep=None, out=None):
    """Run the command; returns the process exit status.

    api_factory, engine_connect, should_stop, ibapi_version and protobuf_version replace the
    real IBKR client, the engine's socket, the signal handlers and the
    imported ibapi's version (for the tests and the rehearsal, which run
    without ibapi); today replaces the session's date (the rehearsal's
    synthetic session) and now the adapter's clock (the rehearsal's, kept
    with its synthetic IBKR clock); zone_lookup replaces zoneinfo.ZoneInfo
    in the check that IBKR's time zones are installed; poll is how long one
    step waits for a callback; flex_get and flex_sleep replace the Flex
    reader's HTTP GET and its wait (`flex`; the tests, which use no network).
    """
    err = err or sys.stderr
    args = _parser().parse_args(argv)
    if args.command == "account-keys":
        import account_keys
        if api_factory is None:
            try:
                check_installed(args.ibapi_record, args.versions,
                                **({"installed_version": ibapi_version} if ibapi_version else {}),
                                **({"installed_protobuf": protobuf_version} if protobuf_version else {}))
            except IbapiNotPinned as refusal:
                print("refused: {}".format(refusal), file=err)
                return 1
        return account_keys.command(args, api_factory or _real_api, out or sys.stdout, err)
    if args.command == "resolve-ended":
        import ended_order
        try:
            cfg = load_config(args)
            if api_factory is None:
                check_installed(args.ibapi_record, args.versions,
                                **({"installed_version": ibapi_version} if ibapi_version else {}),
                                **({"installed_protobuf": protobuf_version} if protobuf_version else {}))
        except (Refused, IbapiNotPinned) as refusal:
            print("refused: {}".format(refusal), file=err)
            return 1
        return ended_order.command(args, cfg, api_factory or _real_api, out or sys.stdout, err, now)
    if args.command == "probe":
        import probe
        lines, status = probe.run(args.journal, args.engine_log, args.client_id, args.snapshot_version, args.mode,
                                  expect_batch=args.expect_batch)
        print("\n".join(lines), file=out or sys.stdout)
        return status
    if args.command == "flex":
        import flex
        return flex.command(args, err, **({"get": flex_get} if flex_get else {}),
                            **({"sleep": flex_sleep} if flex_sleep else {}), **({"now": now} if now else {}))
    try:
        cfg = load_config(args)
        maintenance = MaintenanceSchedule.load(args.maintenance)
        check_cash_ledger(args.cash_ledger, args.engine_log)
        require_zones(zone_lookup or ZoneInfo)
        version = check_installed(args.ibapi_record, args.versions,
                                  **({"installed_version": ibapi_version} if ibapi_version else {}),
                                  **({"installed_protobuf": protobuf_version} if protobuf_version else {}))
    except (Refused, ConfigError, IbapiNotPinned) as refusal:
        print("refused: {}".format(refusal), file=err)
        return 1
    handler = logging.StreamHandler(err)
    handler.setFormatter(logging.Formatter("%(asctime)s %(message)s"))
    logger = logging.getLogger("ibkr")
    logger.addHandler(handler)
    logger.setLevel(logging.INFO)
    stop = threading.Event()
    if should_stop is None:
        def request_stop(signum, frame):
            stop.set()
        signal.signal(signal.SIGTERM, request_stop)
        signal.signal(signal.SIGINT, request_stop)
        should_stop = stop.is_set
    try:
        logger.info("ibkr adapter starting mode=%s client_id=%d sending=%s ibapi=%s", cfg.mode, cfg.client_id,
                    "on" if cfg.paper_sending_enabled else "off", version)
        if maintenance.file_exists:
            windows = ["{} {}–{} {}".format(
                ",".join(("Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun")[d] for d in sorted(days)),
                start.strftime("%H:%M"), "24:00" if end.hour == 0 and end.minute == 0 else end.strftime("%H:%M"), zone.key)
                for days, start, end, zone in maintenance.windows]
            logger.info("ibkr maintenance schedule %s: %d windows loaded: %s", args.maintenance,
                        len(windows), "; ".join(windows) if windows else "no windows apply")
        else:
            logger.info("ibkr maintenance schedule %s: no schedule file exists; no windows apply", args.maintenance)
        loop = AdapterLoop(cfg, (api_factory or _real_api)(cfg),
                           (engine_connect or _engine_connect)(args.socket, ENGINE_TIMEOUT), args.pending,
                           args.engine_log, poll=poll, streams=args.streams, cash_ledger=args.cash_ledger,
                           engine_config=args.engine_config,
                           maintenance=maintenance, stop_event=stop,
                           **({"today": today} if today is not None else {}),
                           **({"now": now} if now is not None else {}))
        loop.run(should_stop)
        logger.info("ibkr adapter stopped on request")
    except MaintenanceExpired as stopped:
        print("adapter stopped: MaintenanceExpired: {}".format(stopped), file=err)
        return 3
    except Exception as stopped:  # every stop is reported, never swallowed
        print("adapter stopped: {}: {}".format(type(stopped).__name__, mask_accounts(str(stopped), cfg.account_id)),
              file=err)
        return 1
    finally:
        logger.removeHandler(handler)
    return 0
