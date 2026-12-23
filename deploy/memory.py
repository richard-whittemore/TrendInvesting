#!/usr/bin/env python3
"""Append memory evidence and report a UTC week (docs/live-trading/lessons-2026-10.md L1; ADR 0026).

No account identifiers or credentials are read. Server use is MemTotal minus
MemAvailable, never a sum of unit peaks. MemoryPeak is the cgroup's lifetime
high-water mark; sampled_peak_bytes bounds what this week actually observed.
The steal mode watches CPU steal in any week (docs/manual/server.md, "CPU steal").
"""
import argparse
from collections import Counter
from datetime import datetime, timedelta, timezone
import fcntl
import json
import math
import os
from pathlib import Path
import statistics
import subprocess
import sys

ACCOUNTS = ("boost", "trad-ira", "roth-ira")
SERVICES = {"ti-gateway.service", "ti-dashboard.service", "ti-data.service", "ti-adapter-boost.service"}
SERVICES |= {f"ti-{kind}@{account}.service" for account in ACCOUNTS
             for kind in ("engine", "flex", "reporter")}
SERVICES |= {f"ti-{kind}@{account}.service" for account in ACCOUNTS[1:] for kind in ("adapter", "data")}
TIMERS = {"ti-data.timer", "ti-memory.timer"}
TIMERS |= {f"ti-{kind}@{account}.timer" for account in ACCOUNTS for kind in ("flex", "reporter")}
TIMERS |= {f"ti-data@{account}.timer" for account in ACCOUNTS[1:]}


# docs/manual/server.md, "CPU steal": above 30% for 15 minutes. The slack is
# the timer's jitter across three five-minute readings.
STEAL_PERCENT = 30
STEAL_SECONDS = 15 * 60 - 30
# A manual start just after the timer's is too short to be a reading.
STEAL_SHORTEST_SECONDS = 60


def week_bounds(week_start):
    start = datetime.strptime(week_start, "%Y-%m-%d").replace(tzinfo=timezone.utc)
    if start.strftime("%Y-%m-%d") != week_start:
        raise ValueError("week-start must be YYYY-MM-DD")
    return start, start + timedelta(days=7)


def run_systemctl(*args):
    return subprocess.run(["systemctl", *args], check=True, capture_output=True,
                          text=True, timeout=20).stdout


def counter(value):
    # systemd reports unavailable counters as [not set] or UINT64_MAX.
    return int(value) if value.isdecimal() and int(value) < 2**64 - 1 else None


def cpu_ticks(proc=Path("/proc")):
    """Total and steal ticks since boot; ValueError when they cannot be read.

    The first eight fields add up to all CPU time; the guest fields after them
    are already counted in user and nice (proc(5)).
    """
    lines = (Path(proc) / "stat").read_text().splitlines()
    fields = lines[0].split() if lines else []
    if len(fields) < 9 or fields[0] != "cpu" or not all(field.isdecimal() for field in fields[1:9]):
        raise ValueError("/proc/stat: CPU counters unavailable")
    ticks = [int(field) for field in fields[1:9]]
    if any(tick > 2**64 - 1 for tick in ticks):
        raise ValueError("/proc/stat: a CPU counter beyond 64 bits")
    return dict(total_ticks=sum(ticks), steal_ticks=ticks[7])


def steal_state(text):
    """The saved steal record's four values; ValueError when it is malformed.

    Malformed includes every form steal() never writes, so each takes the
    corrupt-record path rather than a crash or a silently trusted value
    (docs/manual/server.md, "CPU steal": a corrupt saved record is taken as
    an open episode):
    - an integer too large for a float (math.isfinite raises OverflowError),
      JSON nested too deep to decode (RecursionError), or a repeated key;
    - no last reading (every written record holds one), a blank boot
      identity or one with surrounding space (the live one is stripped), or tick counts cpu_ticks() cannot produce (see valid_ticks);
    - totals no run leaves: high and low both running, a run shorter than
      one STEAL_SHORTEST_SECONDS reading, an open episode whose low run
      already reached STEAL_SECONDS, or a closed one whose high run did.
    """
    def number(value):
        try:
            return type(value) in (int, float) and math.isfinite(value) and value >= 0
        except OverflowError:
            return False

    state = strict_json(text)
    if not isinstance(state, dict):
        raise ValueError("not an object")
    last, high, low, episode = (state.get(key) for key in ("last", "high_seconds", "low_seconds", "episode"))
    if not (number(high) and number(low) and type(episode) is bool):
        raise ValueError("malformed totals")
    if ((high > 0 and low > 0) or 0 < high < STEAL_SHORTEST_SECONDS or 0 < low < STEAL_SHORTEST_SECONDS
            or (episode and low >= STEAL_SECONDS) or (not episode and high >= STEAL_SECONDS)):
        raise ValueError("inconsistent totals")
    if not (isinstance(last, dict) and isinstance(last.get("boot"), str)
            and last["boot"] and last["boot"] == last["boot"].strip()
            and number(last.get("uptime"))
            and valid_ticks(last.get("total_ticks"), last.get("steal_ticks"))):
        raise ValueError("malformed last reading")
    return last, high, low, episode


def steal(record, *, proc=Path("/proc"), say=print):
    """Take one steal reading; True while an episode of high steal is open.

    An episode opens after STEAL_SECONDS of readings above STEAL_PERCENT and
    ends after as long at or below it. A reset counter (a reboot) starts a new
    baseline and counts toward neither. An unreadable one changes nothing: it
    raises, or keeps an open episode open. A corrupt record opens an episode,
    because it may have held one (docs/live-trading/lessons-2026-10.md
    L8: a failed reading is visible, never a zero).
    """
    record, proc = Path(record), Path(proc)
    corrupt = ""
    try:
        last, high, low, episode = steal_state(record.read_text())
    except FileNotFoundError:
        last, high, low, episode = None, 0, 0, False
    except ValueError:
        corrupt = "the saved readings were corrupt, so an episode is taken as open; "
        last, high, low, episode = None, 0, 0, True
    try:
        reading = dict(cpu_ticks(proc), uptime=float((proc / "uptime").read_text().split()[0]),
                       boot=(proc / "sys/kernel/random/boot_id").read_text().strip())
        if not (math.isfinite(reading["uptime"]) and reading["uptime"] >= 0):
            raise ValueError("uptime unavailable")
        if not reading["boot"]:
            # A blank identity can't tell a reboot; saving it would make the
            # next run's record corrupt.
            raise ValueError("boot id unavailable")
    except (OSError, ValueError, IndexError) as err:
        if not episode:
            raise ValueError(f"CPU steal could not be read: {err}") from None
        say(f"cpu-steal: {corrupt}unknown reading while an episode is open: {err}")
        return True
    known = last is not None and last["boot"] == reading["boot"] and all(
        reading[key] >= last[key] for key in ("uptime", "total_ticks", "steal_ticks"))
    if known:
        seconds = reading["uptime"] - last["uptime"]
        total = reading["total_ticks"] - last["total_ticks"]
        if seconds < STEAL_SHORTEST_SECONDS or total <= 0:
            say("cpu-steal: too soon after the last reading")
            return episode
        percent = 100 * (reading["steal_ticks"] - last["steal_ticks"]) / total
        if percent > STEAL_PERCENT:
            high, low = high + seconds, 0
        else:
            high, low = 0, low + seconds
        if high >= STEAL_SECONDS:
            episode = True
        elif low >= STEAL_SECONDS:
            episode = False
        said = f"cpu-steal: {percent:.1f}% over {seconds:.0f} s"
    else:
        said = f"cpu-steal: {corrupt}unknown reading, no earlier counters from this boot to compare"
    part = record.with_name(record.name + ".new")
    part.write_text(json.dumps(dict(last=reading, high_seconds=high, low_seconds=low, episode=episode), sort_keys=True))
    os.replace(part, record)
    say(said + (f"; failing until steal has been at or below {STEAL_PERCENT}% for 15 minutes" if episode else ""))
    return episode


def sample(record, week_start, *, now=None, systemctl=run_systemctl, meminfo=Path("/proc/meminfo"),
           proc=Path("/proc")):
    """Append one locked observation; outside the week append nothing.

    lessons-2026-10.md L1 and ADR 0026 require measured server evidence.
    Injected now must be timezone-aware; active units require both counters.
    Each appended schema-version-1 row includes the units and timer text.
    """
    now = now or datetime.now(timezone.utc)
    start, end = week_bounds(week_start)
    if not start <= now < end:
        return False
    units = set(SERVICES)
    units.update(line.split()[0] for line in systemctl("list-units", "--all", "--plain", "--no-legend",
                                                     "--type=service", "ti-*").splitlines() if line.strip())
    readings = {}
    for unit in sorted(units):
        props = dict(line.split("=", 1) for line in
                     systemctl("show", unit, "--property=LoadState,ActiveState,MemoryCurrent,MemoryPeak").splitlines()
                     if "=" in line)
        state = props.get("ActiveState", "unknown")
        current, peak = counter(props.get("MemoryCurrent", "")), counter(props.get("MemoryPeak", ""))
        if state in ("active", "activating", "reloading") and (current is None or peak is None):
            raise ValueError(f"{unit}: memory counters unavailable; enable MemoryAccounting and check systemd")
        readings[unit] = dict(current_bytes=current, peak_bytes=peak, active_state=state,
                              load_state=props.get("LoadState", "unknown"))
    timers = set(TIMERS)
    timers.update(line.split()[0] for line in systemctl("list-unit-files", "--no-legend", "--type=timer",
                                                      "ti-*").splitlines()
                  if line.strip() and "@.timer" not in line.split()[0])
    # systemctl cat includes the installed instance drop-ins, including the
    # empty OnCalendar reset. The record preserves every schedule change.
    schedule = {unit: systemctl("cat", unit) for unit in sorted(timers)}
    info = {}
    for line in Path(meminfo).read_text().splitlines():
        parts = line.split()
        if parts and parts[0] in ("MemTotal:", "MemAvailable:"):
            if len(parts) != 3 or parts[2] != "kB":
                raise ValueError("/proc/meminfo: expected kB")
            info[parts[0][:-1]] = int(parts[1]) * 1024
    total, available = info["MemTotal"], info["MemAvailable"]
    if not 0 <= available <= total or total <= 0 or not valid_bytes(total):
        raise ValueError("/proc/meminfo: invalid total or available memory")
    try:
        cpu = cpu_ticks(proc)
    except (OSError, ValueError):
        # ti-cpu-steal.service fails on this; the memory evidence is still good.
        cpu = None
    row = dict(schema_version=1, week_start=week_start, at=now.isoformat(), schedule=schedule,
               units=readings, cpu=cpu, server=dict(total_bytes=total, available_bytes=available, used_bytes=total-available))
    # Append only, never truncate an earlier experiment's evidence (AGENTS.md).
    with Path(record).open("a", encoding="utf-8") as stream:
        fcntl.flock(stream, fcntl.LOCK_EX)
        stream.write(json.dumps(row, sort_keys=True, allow_nan=False) + "\n")
        stream.flush()
        os.fsync(stream.fileno())
    return True


def valid_bytes(value):
    """A measured memory counter: an int in [0, 2**64 - 1).

    systemd's memory counters are unsigned 64-bit and it reports an
    unavailable one as UINT64_MAX, which counter() records as null: an
    unavailable counter is null, never a measurement (docs/manual/server.md,
    "Measuring the server").
    """
    return type(value) is int and 0 <= value < 2**64 - 1


def valid_ticks(total, steal):
    """A saved total and steal tick pair that cpu_ticks() can produce.

    Steal is one unsigned 64-bit /proc/stat counter and the total adds it to
    seven more (proc(5)), so steal fits 64 bits and the rest of the total fits
    seven such counters.
    """
    largest = 2**64 - 1
    return (type(total) is int and type(steal) is int and 0 <= steal <= largest
            and 0 <= total - steal <= 7 * largest)


def strict_json(text):
    """json.loads, refusing a repeated key or nesting too deep with ValueError.

    json.loads keeps a repeated key's last value and raises RecursionError on
    deep nesting; both would let a corrupt saved record or weekly row pass or
    escape its handler, which must refuse it (docs/manual/server.md, "CPU
    steal" and "Measuring the server").
    """
    def unique(pairs):
        keys = [key for key, _ in pairs]
        if len(keys) != len(set(keys)):
            raise ValueError("repeated key")
        return dict(pairs)

    try:
        return json.loads(text, object_pairs_hook=unique)
    except RecursionError:
        raise ValueError("nested too deep") from None


def stats(values):
    return dict(peak_bytes=max(values) if values else None,
                median_bytes=statistics.median(values) if values else None, samples=len(values))


def report(record, week_start):
    """Report a UTC week, refusing a missing day, corrupt row or duplicate time.

    lessons-2026-10.md L1 and ADR 0026 require measured server evidence.
    The caller supplies the sampler's schema-version-1 JSONL for this week
    and disables the timer before reporting, retaining the original evidence.
    """
    start, end = week_bounds(week_start)
    rows, days, schedules, seen = [], Counter(), [], set()
    with Path(record).open(encoding="utf-8") as stream:
        fcntl.flock(stream, fcntl.LOCK_SH)
        for number, line in enumerate(stream, 1):
            try:
                row = strict_json(line)
                if type(row["schema_version"]) is not int or row["schema_version"] != 1 or row["week_start"] != week_start:
                    raise ValueError("schema or week differs")
                at = datetime.fromisoformat(row["at"])
                if at.tzinfo is None or not start <= at < end:
                    raise ValueError("timestamp outside the UTC week")
                at = at.astimezone(timezone.utc)
                if at in seen:
                    raise ValueError("duplicate observation timestamp")
                seen.add(at)
                server = row["server"]
                if (not all(valid_bytes(server[k]) for k in ("total_bytes", "available_bytes", "used_bytes"))
                        or server["total_bytes"] <= 0
                        or server["used_bytes"] != server["total_bytes"] - server["available_bytes"]):
                    raise ValueError("invalid server counters")
                if not row["units"] or not isinstance(row["schedule"], dict) or not row["schedule"]:
                    raise ValueError("units or schedule missing")
                if not all(isinstance(text, str) for text in row["schedule"].values()):
                    raise ValueError("invalid timer schedule")
                # cpu is null when the sampler could not read /proc/stat.
                cpu = row.get("cpu")
                if cpu is not None and not (isinstance(cpu, dict)
                                            and valid_ticks(cpu.get("total_ticks"), cpu.get("steal_ticks"))):
                    raise ValueError("invalid CPU counters")
                for unit in row["units"].values():
                    for key in ("current_bytes", "peak_bytes"):
                        if unit[key] is not None and not valid_bytes(unit[key]):
                            raise ValueError("invalid unit counter")
                    if not isinstance(unit["active_state"], str) or not isinstance(unit.get("load_state", ""), str):
                        raise ValueError("invalid unit state")
                    # The sampler refuses an active unit without both counters.
                    if (unit["active_state"] in ("active", "activating", "reloading")
                            and (unit["current_bytes"] is None or unit["peak_bytes"] is None)):
                        raise ValueError("active unit without memory counters")
                rows.append((at, row))
                days[at.date().isoformat()] += 1
            except (ValueError, KeyError, TypeError, AttributeError) as err:
                raise ValueError(f"invalid record line {number}: {err}") from None
    missing = [(start + timedelta(days=i)).date().isoformat() for i in range(7)
               if not days[(start + timedelta(days=i)).date().isoformat()]]
    if missing:
        raise ValueError("; ".join(f"missing samples for {day}" for day in missing))
    rows.sort(key=lambda item: item[0])
    for at, row in rows:
        if not schedules or row["schedule"] != schedules[-1]["schedule"]:
            schedules.append(dict(since=at.isoformat(), schedule=row["schedule"], samples=0))
        schedules[-1]["samples"] += 1
    units = {}
    for name in sorted({name for _, row in rows for name in row["units"]}):
        observations = [row["units"][name] for _, row in rows if name in row["units"]]
        current = [u["current_bytes"] for u in observations if u["current_bytes"] is not None]
        peaks = [u["peak_bytes"] for u in observations if u["peak_bytes"] is not None]
        units[name] = stats(current)
        units[name]["sampled_peak_bytes"] = units[name]["peak_bytes"]
        units[name]["peak_bytes"] = max(current + peaks) if current or peaks else None
        units[name]["states"] = dict(Counter(u["active_state"] for u in observations))
    gaps = [(b[0] - a[0]).total_seconds() for a, b in zip(rows, rows[1:])]
    return dict(schema_version=1, week_start=week_start, week_end_exclusive=end.date().isoformat(),
                timezone="UTC", samples_per_day=dict(sorted(days.items())), expected_samples_per_day=288,
                first_sample=rows[0][0].isoformat(), last_sample=rows[-1][0].isoformat(),
                max_gap_seconds=max(gaps, default=0), schedules=schedules, units=units,
                server=stats([row["server"]["used_bytes"] for _, row in rows]),
                capacity_bytes=sorted({row["server"]["total_bytes"] for _, row in rows}),
                peak_note="Unit peak_bytes includes cgroup lifetime MemoryPeak, possibly before this week; "
                          "sampled_peak_bytes and server peak_bytes are five-minute observations. "
                          "Inactive/unavailable counters are null, never invented zeros.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("sample", "report", "steal"))
    parser.add_argument("--record", type=Path, required=True)
    parser.add_argument("--week-start", help="first of seven UTC dates, YYYY-MM-DD (sample and report)")
    args = parser.parse_args()
    if args.mode != "steal" and not args.week_start:
        parser.error("--week-start is required")
    try:
        if args.mode == "steal":
            return 1 if steal(args.record) else 0
        if args.mode == "sample":
            sample(args.record, args.week_start)
        else:
            print(json.dumps(report(args.record, args.week_start), indent=2, sort_keys=True, allow_nan=False))
    except (OSError, ValueError, KeyError, subprocess.SubprocessError) as err:
        print(f"memory: FAIL: {err}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
