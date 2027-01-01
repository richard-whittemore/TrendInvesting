"""Check Boost's switch from dry-run to paper against the fake Gateway (first-paper-order.md B4, ADR 0027)."""
import json
import sys
from datetime import date
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "adapter"))
from marketdata import engine_log, nyse_calendar


def require(ok, message):
    if not ok:
        sys.exit("paper start: " + message)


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
    require(prior.groups[0][0][2]["payload"]["mode"] == "dry-run" and
            approved["previous_log_final_hash"] == prior.final_hash, "the approval must cover the final dry-run hash")
    require(approved["account_id"] == "DUX1234567" and approved["approved_by"] == "owner" and
            approved["starting_book"] == {"positions": [], "total_cash": 100000, "currency": "USD"},
            "the approved book differs from the fake Gateway's holdings or cash")

    log = engine_log.read(paper)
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
    results = [d["payload"] for _, _, d in batch[2][1:] if d["type"] == "risk.reconciliation.result"]
    require([(r["classification"], r["action"]) for r in results] == [("matched", "continue")]
            and broker["as_of_close"] is True and broker["as_of"] == "2026-10-26T20:00:00Z",
            "the first reading did not reconcile as of the close")

    warm = [json.loads(line) for line in stream.read_text().splitlines()]
    # The stand-in serves SPY for every NYSE session. Boost writes its bar
    # then its close (docs/manual/market-data.md, "The one-time warm-up").
    sessions = nyse_calendar.sessions(date(2025, 1, 2), date(2026, 10, 26))
    expected = [f"marketdata:{kind}:{day}" for day in sessions for kind in ("bar:SPY", "session-closed")]
    require([i["id"] for i in warm] == expected, "the warm-up must have every SPY bar and session close in order")
    require(all(i["correlation_id"] == paper.stem and i["configuration_hash"] == log.header["configuration_hash"]
                and i["strategy_version"] == log.header["strategy_version"] for i in warm),
            "the warm-up must cover the last settled session under the paper run's identity")
    delivered = [i for i in inputs if i["source"] == "marketdata"]
    require([(i["id"], i["payload_hash"]) for i in delivered] == [(i["id"], i["payload_hash"]) for i in warm],
            "the engine did not commit the entire warm-up in order")
    require(not any(d["type"] == "strategy.targets.decided" or d["payload"].get("state") == "halted"
                    for group in log.groups for _, _, d in group[1:]), "the engine decided or halted during warm-up")


if __name__ == "__main__":
    check(*map(Path, sys.argv[1:]))
