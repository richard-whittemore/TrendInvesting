#!/usr/bin/env python3
"""Restart networking when the primary interface has failed (docs/manual/server.md, "The network watchdog").

Each run takes one reading. The interface is down when systemd-networkd calls
it failed or it has no global IPv4 address. Two down readings in a row restart
systemd-networkd, never the machine, and repeats back off to one an hour. A
reading that cannot be made is logged and changes nothing on the host: it
neither counts as down nor clears the down count, which only a good reading
does. A change of primary interface starts the down count again; the backoff
and the incident are kept. A restart command that fails or does not confirm
in time is a restart attempt, not a confirmed restart (systemd may still carry
out a restart it queued): it backs off and pages as an attempt.

Exit 1 is the page, through OnFailure= (ADR 0019, "Alerting"): the network is
back after a restart, or a restart did not clear the failure while a route
still carries a page, or no reading has worked for UNKNOWN_READINGS runs in a
row. Offline with no route, a run exits 0: no page could leave.
"""
import argparse
import json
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
# `attempts` counts restart commands run in the incident, `restarted` those that
# systemctl confirmed; the backoff and the pages go by attempts.
# `failed_interface` is the interface the incident started on, which the page names.
FRESH = dict(interface=None, down=0, since=None, attempts=0, restarted=0, backoff=0, last_restart=None, page_runs=0,
             message="", unknown=0, up_since=None, failed_interface=None)
# Keys a state saved by an earlier build may lack, with how each is filled in.
ADDED = dict(attempts=lambda state: state["restarted"], failed_interface=lambda state: state["interface"])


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


def well_formed(state, now):
    """Whether a saved state has FRESH's keys, each with a value a run can use at `now`.

    No saved time is later than the boot-time clock: a wait counted from such a
    time would never end.
    """
    def count(value):
        return type(value) is int and value >= 0

    def moment(value):
        return type(value) in (int, float) and 0 <= value <= now
    return (isinstance(state, dict) and set(state) == set(FRESH)
            and all(state[key] is None or isinstance(state[key], str) for key in ("interface", "failed_interface"))
            and isinstance(state["message"], str)
            and all(count(state[key]) for key in ("down", "attempts", "restarted", "backoff", "page_runs", "unknown"))
            and state["restarted"] <= state["attempts"]
            and all(state[key] is None or moment(state[key]) for key in ("since", "last_restart"))
            and (state["last_restart"] is not None or not state["backoff"])
            and (state["since"] is not None or not (state["down"] or state["attempts"]))
            and (state["up_since"] is None or moment(state["up_since"])
                 and not state["down"] and state["up_since"] >= (state["last_restart"] or 0)))


def load(path, now):
    try:
        state = json.loads(path.read_text())
        if isinstance(state, dict) and set(state) <= set(FRESH) and set(FRESH) - set(state) <= set(ADDED):
            # Saved by an earlier build: its restart count was the count of
            # attempts and its interface the incident's, so the backoff and a
            # pending page keep them. A key it cannot be filled from is malformed.
            for key in sorted(set(FRESH) - set(state)):
                try:
                    state[key] = ADDED[key](state)
                except KeyError:
                    raise ValueError from None
        if isinstance(state, dict) and not well_formed(state, now):
            # With no usable up time the settled hour starts again; the backoff is kept.
            state["up_since"] = None
        if not well_formed(state, now):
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
    if state["interface"] is not None and name != state["interface"]:
        say(f"network-watchdog: the primary interface is now {name}, was {state['interface']}; "
            "the count of down readings starts again")
        interrupt(state)
    state.update(interface=name, unknown=0)
    if up:
        return healthy(path, state, routed, now(), say)

    state.update(down=state["down"] + 1, up_since=None)
    if state["since"] is None:
        state.update(since=now(), failed_interface=name)
    wait = 0
    if state["backoff"]:
        delay = BACKOFF_SECONDS[min(state["backoff"], len(BACKOFF_SECONDS)) - 1]
        wait = max(0, state["last_restart"] + delay - now())
    if state["down"] < DOWN_READINGS or wait:
        save(path, state)
        say(f"network-watchdog: {name} has failed or has no address, reading {state['down']}; "
            f"no restart for now ({wait:.0f} s of backoff left)")
        return still_down(state, name, routed, say)

    # The attempt is saved before the command runs, so a restart that cannot be
    # recorded is never made and every attempt counts toward the backoff.
    state.update(attempts=state["attempts"] + 1, backoff=state["backoff"] + 1, last_restart=now(), page_runs=0)
    save(path, state)
    say(f"network-watchdog: {name} has failed or has no address; restarting systemd-networkd")
    try:
        run("systemctl", "restart", "systemd-networkd.service", timeout=60)
    except (OSError, subprocess.SubprocessError) as err:
        # A timeout leaves the restart job that systemd queued free to run.
        say(f"network-watchdog: the restart command failed or did not confirm in time ({type(err).__name__}); "
            "the restart may or may not have happened")
    else:
        state["restarted"] += 1
        save(path, state)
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


def interrupt(state):
    """Start the count of down readings again after a change of primary interface.

    The backoff and the incident (its attempts, restarts, interface and pending
    page) are kept, so the change can neither hasten a restart nor drop a page.
    An unknown reading never calls this: it neither counts nor clears.
    """
    state["down"] = 0
    if not state["attempts"]:
        state.update(since=None, failed_interface=None)


def still_down(state, name, routed, say):
    if not (routed and state["attempts"]):
        return 0
    # Only the default route was seen, not traffic: say so, not that the network works.
    say(f"network-watchdog: {name} is still failed after {state['attempts']} restart attempt(s) of systemd-networkd, "
        f"{state['restarted']} of them confirmed, though {name} still has the default route")
    return 1


def healthy(path, state, routed, now, say):
    if state["attempts"] and routed:
        failed = state["attempts"] - state["restarted"]
        state.update(page_runs=PAGE_RUNS, attempts=0, restarted=0, message=(
            f"network-watchdog: {state['failed_interface'] or state['interface']} had failed or had no address "
            f"for {now - state['since']:.0f} s; "
            f"systemd-networkd was restarted {state['restarted']} time(s)"
            + (f" ({failed} of {state['attempts']} restart command(s) failed or did not confirm in time)"
               if failed else "")
            + " and the network is back"))
    if not state["attempts"]:
        state.update(since=None, failed_interface=None)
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
