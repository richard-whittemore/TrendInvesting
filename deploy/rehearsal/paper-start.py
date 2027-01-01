"""Check Boost's switch from dry-run to paper against the fake Gateway (first-paper-order.md B4, ADR 0027)."""
import hashlib
import json
import sys
from datetime import date, timezone
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "adapter"))
from marketdata import engine_log, nyse_calendar


def close(day):
    """The UTC close of NYSE session day, as the data job stamps a bar and a session close."""
    return nyse_calendar.session_close(day).astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def require(ok, message):
    if not ok:
        sys.exit("paper start: " + message)


class Twice(Exception):
    """A JSON object of a log line states a key twice, or two keys that differ only in case."""


def once(pairs):
    """The object of pairs, or Twice. Go's JSON decoding matches field names regardless of case, so keys
    equal under casefold are the same key (docs/runbooks/durable-log.md)."""
    seen = set()
    for key, _ in pairs:
        if key.casefold() in seen:
            raise Twice(key)
        seen.add(key.casefold())
    return dict(pairs)


def unambiguous(path):
    """Whether no line of the log at path states a key twice at any depth, payloads included."""
    for line in path.read_bytes().splitlines():
        try:
            json.loads(line, object_pairs_hook=once)
        except Twice:
            return False
        except ValueError:
            pass  # engine_log.read judges a line that is not JSON.
    return True


def check(dry, approval, paper, stream):
    approved = json.loads(approval.read_text())
    require(approved["previous_log"] == dry.name, "the approval must name the latest dry run " + dry.name)
    prior = engine_log.read(dry)
    # ADR 0027, "The marker". read() omits pending records. The only complete
    # line after the last committed record must be its commit.
    raw = dry.read_bytes()
    last = {"sequence": len(prior.record_hashes), "record_hash": prior.final_hash}
    mark = json.dumps({"stopped": last}, separators=(",", ":")).encode()
    require(prior.chain_break is None and prior.groups and raw.count(b"\n") == prior.groups[-1][-1][0] + 1
            and raw.endswith(b"\n" + mark),
            "the dry run did not stop cleanly at its last commit")
    require(unambiguous(dry), "a line of the dry run states a key twice")
    require(prior.groups[0][0][2]["payload"]["mode"] == "dry-run" and
            approved["previous_log_final_hash"] == prior.final_hash, "the approval must cover the final dry-run hash")
    require(approved["account_id"] == "DUX1234567" and approved["approved_by"] == "owner" and
            approved["starting_book"] == {"positions": [], "total_cash": 100000, "currency": "USD"},
            "the approved book differs from the fake Gateway's holdings or cash")

    log = engine_log.read(paper)
    require(unambiguous(paper), "a line of the paper run states a key twice")
    inputs = [group[0][2] for group in log.groups]
    require(log.chain_break is None and [i["type"] for i in inputs[:2]] == [
        "strategy.target-weight.configuration", "operator.run.approved"], "missing committed paper start")
    require(engine_log.identity(log.groups) != engine_log.identity(prior.groups), "the dry-run identity was reused")
    require(inputs[0]["payload"]["mode"] == "paper" and inputs[0]["event_time"] == "2026-10-28T20:00:00Z"
            and inputs[1]["payload"] == approved, "the paper engine did not start with the new date and approval")

    # The engine can journal the Flex reader's status before an adapter input
    # (docs/manual/reconciliation.md). The first batch still leads with one reading.
    batch = [group for group in log.groups[2:] if group[0][2]["type"] != "account.flex-status"]
    require([group[0][2]["type"] for group in batch[:3]] == [
        "account.snapshot", "account.broker.snapshot", "account.reconciliation"], "missing first reading")
    broker = batch[1][0][2]["payload"]
    reading = batch[2][0][2]["payload"]
    require(reading["account_id"] == approved["account_id"] and not reading["unreadable"]
            and all(reading[key] == value for key, value in approved["starting_book"].items()),
            "the first Gateway reading differs from the approved book")
    require(broker["as_of_close"] is True and broker["as_of"] == "2026-10-26T20:00:00Z",
            "the first reading was not as of the close")
    # Every committed reconciliation must match, not only the first: a
    # reconnect during the warm-up reconciles again (ADR 0025 point 5), and
    # any engine-state record is Degraded or Halted (ADR 0019).
    readings = [group for group in log.groups if group[0][2]["type"] == "account.reconciliation"]
    require(readings and all([(d["payload"]["classification"], d["payload"]["action"]) for _, _, d in group[1:]
                              if d["type"] == "risk.reconciliation.result"] == [("matched", "continue")]
                             for group in readings), "a committed reconciliation did not match")

    warm = [json.loads(line) for line in stream.read_text().splitlines()]
    # The stand-in serves SPY for every NYSE session. Boost writes its bar
    # then its close, both stamped at that session's close
    # (docs/manual/market-data.md, "The one-time warm-up"). An ID alone does
    # not say what an event holds, so each is checked for its type, its
    # session and SPY, and its payload against its hash.
    sessions = nyse_calendar.sessions(date(2025, 1, 2), date(2026, 10, 26))
    expected = [(f"marketdata:{prefix}:{day}", kind, close(day))
                for day in sessions for prefix, kind in (("bar:SPY", "market.bar.completed"),
                                                         ("session-closed", "market.session.closed"))]
    require([(i["id"], i["type"], i["event_time"]) for i in warm] == expected and all(
        i["payload"]["period_end"] == i["event_time"] and hashlib.sha256(json.dumps(
            i["payload"], separators=(",", ":"), allow_nan=False).encode()).hexdigest() == i["payload_hash"]
        and (i["payload"]["instrument_id"] == "SPY" if i["type"] == "market.bar.completed"
             else i["payload"]["instrument_ids"] == ["SPY"]) for i in warm),
            "the warm-up must have every SPY bar and session close in order")
    require(all(i["correlation_id"] == paper.stem and i["configuration_hash"] == log.header["configuration_hash"]
                and i["strategy_version"] == log.header["strategy_version"] for i in warm),
            "the warm-up must cover the last settled session under the paper run's identity")
    delivered = [i for i in inputs if i["source"] == "marketdata"]
    fields = ("id", "type", "event_time", "payload_hash")
    require([tuple(i[f] for f in fields) for i in delivered] == [tuple(i[f] for f in fields) for i in warm],
            "the engine did not commit the entire warm-up in order")
    require(not any(d["type"] in ("strategy.targets.decided", "strategy.engine.state")
                    or d["payload"].get("state") in ("degraded", "halted")
                    for group in log.groups for _, _, d in group[1:]),
            "the engine decided, degraded or halted during warm-up")


if __name__ == "__main__":
    check(*map(Path, sys.argv[1:]))
