#!/usr/bin/env python3
"""Restart networking when the primary interface has failed (docs/manual/server.md, "The network watchdog").

Each run takes one reading. The interface is down when systemd-networkd calls
it failed or it has no global IPv4 address. Two down readings in a row restart
systemd-networkd, never the machine, and repeats back off to one an hour. A
reading that cannot be made is logged and changes nothing on the host.

Exit 1 is the page, through OnFailure= (ADR 0019, "Alerting"): the network is
back after a restart, or a restart did not clear the failure while a route
still carries a page, or no reading has worked for UNKNOWN_READINGS runs in a
row. Offline with no route, a run exits 0: no page could leave.
"""
import argparse
import json
import math
import os
from pathlib import Path
import subprocess
import sys
import time

# The network is given this long to come up after a boot before any reading.
BOOT_GRACE_SECONDS = 180
DOWN_READINGS = 2
# So many unknown readings in a row mean that the network is not being watched.
UNKNOWN_READINGS = 30
BACKOFF_SECONDS = (300, 600, 1200, 2400, 3600)
SETTLED_SECONDS = 3600
BACK_WAIT_SECONDS = 60
BACK_POLL_SECONDS = 5
# A page sent as the network settles can be lost. The failed-unit record pages
# each channel once per episode, so repeats only fill in a missed channel.
PAGE_RUNS = 3
FRESH = dict(interface=None, down=0, since=None, restarted=0, backoff=0, last_restart=None, page_runs=0, message="",
             unknown=0, up_since=None)


class Unknown(Exception):
    """A reading that could not be made: never taken as up or as down."""


def run_command(*args, timeout=20):
    return subprocess.run(args, check=True, capture_output=True, text=True, timeout=timeout,
                          env=dict(os.environ, LC_ALL="C", SYSTEMD_COLORS="0")).stdout


def boot_seconds():
    # Time since boot, suspend included: a corrected wall clock cannot shorten
    # or stretch the backoff.
    return time.clock_gettime(time.CLOCK_BOOTTIME)


def ask(run, *args):
    try:
        return run(*args)
    except (OSError, subprocess.SubprocessError) as err:
        raise Unknown(f"{' '.join(args)}: {type(err).__name__}") from None


def ask_json(run, *args):
    try:
        answer = json.loads(ask(run, *args))
    except ValueError:
        raise Unknown(f"{' '.join(args)}: not JSON") from None
    if not isinstance(answer, list) or not all(isinstance(item, dict) for item in answer):
        raise Unknown(f"{' '.join(args)}: unexpected answer")
    return answer


def links(run):
    """Each link's type and setup state, from networkctl's fixed columns."""
    found = {}
    for line in ask(run, "networkctl", "list", "--no-legend", "--no-pager").splitlines():
        fields = line.split()
        if not fields:
            continue
        if len(fields) != 5 or not fields[0].isdecimal():
            raise Unknown("networkctl list: unexpected line")
        found[fields[1]] = (fields[2], fields[4])
    if not found:
        raise Unknown("networkctl list: no links")
    return found


def primary(run, remembered, known):
    """The interface of the lowest-metric default route, and whether it has one.

    With no default route it is the remembered interface, else the only
    Ethernet link that networkd manages; more than one is unknown.
    """
    routes = [(route.get("metric", 0), route["dev"])
              for route in ask_json(run, "ip", "-j", "-4", "route", "show", "default") if route.get("dev")]
    if routes:
        best = {dev for metric, dev in routes if metric == min(routes)[0]}
        if len(best) == 1:
            return best.pop(), True
        raise Unknown("default routes tie between interfaces")
    if remembered and (known is None or remembered in known):
        return remembered, False
    managed = [name for name, (kind, setup) in (known or {}).items() if kind == "ether" and setup != "unmanaged"]
    if len(managed) == 1:
        return managed[0], False
    raise Unknown(f"no default route and {len(managed)} managed Ethernet interfaces")


def read(run, remembered):
    """One reading: (interface, is it up, has it the default route)."""
    try:
        known, why = links(run), ""
    except Unknown as err:
        known, why = None, str(err)
    name, routed = primary(run, remembered, known)
    setup = known[name][1] if known and name in known else None
    if setup == "unmanaged":
        raise Unknown(f"{name} is not managed by systemd-networkd")
    addressed = any(address.get("family") == "inet" for link in
                    ask_json(run, "ip", "-j", "-4", "addr", "show", "dev", name, "scope", "global")
                    for address in link.get("addr_info", []))
    if addressed and setup is None:
        raise Unknown(why or f"networkctl does not list {name}")
    return name, addressed and setup != "failed", routed


def well_formed(state):
    """Whether a saved state has FRESH's keys, each with a value a run can use."""
    def count(value):
        return type(value) is int and value >= 0

    def moment(value):
        return type(value) in (int, float) and math.isfinite(value) and value >= 0
    return (isinstance(state, dict) and set(state) == set(FRESH)
            and (state["interface"] is None or isinstance(state["interface"], str))
            and isinstance(state["message"], str)
            and all(count(state[key]) for key in ("down", "restarted", "backoff", "page_runs", "unknown"))
            and all(state[key] is None or moment(state[key]) for key in ("since", "last_restart"))
            and (state["last_restart"] is not None or not state["backoff"])
            and (state["since"] is not None or not (state["down"] or state["restarted"]))
            and (state["up_since"] is None or moment(state["up_since"])
                 and not state["down"] and state["up_since"] >= (state["last_restart"] or 0)))


def load(path, now):
    try:
        state = json.loads(path.read_text())
        up = state.get("up_since") if isinstance(state, dict) else None
        if isinstance(state, dict) and (not well_formed(state)
                                        or type(up) in (int, float) and up > now):
            # With no usable up time (none, malformed, or later than the boot-time
            # clock) the settled hour starts again; the backoff is kept.
            state["up_since"] = None
        if not well_formed(state):
            raise ValueError
        return state
    except FileNotFoundError:
        return dict(FRESH)
    except ValueError:
        # The last restart is not known, so one is taken to have just happened.
        return dict(FRESH, backoff=1, last_restart=now)


def save(path, state):
    """Replace the state; a failure raises, so an unrecorded restart is never made."""
    part = path.with_name(path.name + ".new")
    part.write_text(json.dumps(state, sort_keys=True))
    os.replace(part, path)


def watch(path, *, run=run_command, now=boot_seconds, sleep=time.sleep, say=print):
    """Take one reading, act on it at most once, and return the exit status."""
    path = Path(path)
    if now() < BOOT_GRACE_SECONDS:
        say(f"network-watchdog: less than {BOOT_GRACE_SECONDS // 60} minutes after boot, nothing done")
        return 0
    state = load(path, now())
    try:
        name, up, routed = read(run, state["interface"])
    except Unknown as err:
        say(f"network-watchdog: unknown reading, nothing done: {err}")
        state["unknown"] += 1
        save(path, state)
        if state["unknown"] >= UNKNOWN_READINGS:
            say(f"network-watchdog: no reading has worked for {state['unknown']} runs in a row, "
                f"so the network is not being watched: {err}")
            return 1
        if state["page_runs"]:
            # A success here would end the page's episode before its repeats.
            say(state["message"])
            return 1
        return 0
    if state["unknown"]:
        # The network was not seen to be up through an unknown reading.
        state["up_since"] = None
    state.update(interface=name, unknown=0)
    if up:
        return healthy(path, state, routed, now(), say)

    state.update(down=state["down"] + 1, up_since=None)
    if state["since"] is None:
        state["since"] = now()
    wait = 0
    if state["backoff"]:
        delay = BACKOFF_SECONDS[min(state["backoff"], len(BACKOFF_SECONDS)) - 1]
        wait = max(0, state["last_restart"] + delay - now())
    if state["down"] < DOWN_READINGS or wait:
        save(path, state)
        say(f"network-watchdog: {name} has failed or has no address, reading {state['down']}; "
            f"no restart for now ({wait:.0f} s of backoff left)")
        return still_down(state, name, routed, say)

    state.update(restarted=state["restarted"] + 1, backoff=state["backoff"] + 1, last_restart=now(), page_runs=0)
    save(path, state)
    say(f"network-watchdog: {name} has failed or has no address; restarting systemd-networkd")
    try:
        run("systemctl", "restart", "systemd-networkd.service", timeout=60)
    except (OSError, subprocess.SubprocessError) as err:
        say(f"network-watchdog: the restart failed: {type(err).__name__}")
    deadline = now() + BACK_WAIT_SECONDS
    while True:
        try:
            _, up, routed = read(run, name)
        except Unknown:
            up, routed = False, False
        if up and routed:
            return healthy(path, state, routed, now(), say)
        if now() >= deadline:
            say(f"network-watchdog: {name} is not back {BACK_WAIT_SECONDS} s after the restart")
            return still_down(state, name, routed, say)
        sleep(BACK_POLL_SECONDS)


def still_down(state, name, routed, say):
    if not (routed and state["restarted"]):
        return 0
    say(f"network-watchdog: {name} is still failed after {state['restarted']} restart(s) of systemd-networkd, "
        "though the network works for now")
    return 1


def healthy(path, state, routed, now, say):
    if state["restarted"] and routed:
        state.update(page_runs=PAGE_RUNS, restarted=0, message=(
            f"network-watchdog: {state['interface']} had failed or had no address for {now - state['since']:.0f} s; "
            f"systemd-networkd was restarted {state['restarted']} time(s) and the network is back"))
    if not state["restarted"]:
        state["since"] = None
    state["down"] = 0
    if not routed:
        state["up_since"] = None
    elif state["up_since"] is None:
        state["up_since"] = now
    if state["backoff"] and state["up_since"] is not None and now - state["up_since"] >= SETTLED_SECONDS:
        state.update(backoff=0, last_restart=None)
    paging = state["page_runs"] > 0
    if paging:
        state["page_runs"] -= 1
    save(path, state)
    if paging:
        say(state["message"])
        return 1
    say(f"network-watchdog: {state['interface']} is up" + ("" if routed else ", with no default route"))
    return 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--state", type=Path, required=True, help="a file that is cleared at boot")
    return watch(parser.parse_args().state)


if __name__ == "__main__":
    sys.exit(main())
