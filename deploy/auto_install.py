#!/usr/bin/env python3
"""Decide whether, and which, release programs may be installed without the owner (docs/manual/server.md, "Automatic installs").

The runner and its confirmation program ask it. It fetches, installs and pages nothing.

Inputs: --now, an ISO 8601 time with its UTC offset; --newest, the newest
release tag; --programs, a file holding what `ti-release --programs` prints;
--installed, a file of "program tag" lines, one for each auto and weekend
program. The installed tag is per program because a weekend program held on a
weekday is behind the auto programs until the weekend. An engine-class program
needs no line, and the tag on one is not judged.

Exit codes: 0 nothing to do, 10 may install (standard output names the
programs, one a line), 11 held (the kill switch, the time or the day), 1
refused. A caller must install on 10 only: any other code is a refusal. The
reason goes to standard error.

The answer holds for --now only. A caller must allow for how long its install
takes, or ask again just before it replaces a program.
"""
import argparse
import datetime as dt
import importlib.util
import os
from pathlib import Path
import re
import sys

NOTHING_TO_DO, REFUSED, MAY_INSTALL, HELD = 0, 1, 10, 11
CLASSES = ("auto", "weekend", "engine")
TAG = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")
PROGRAM = re.compile(r"[a-z][a-z0-9-]*")

# Both ends, and the whole of the last minute, are inside (UTC, every day).
DAILY_WINDOWS = ((dt.time(4, 40), dt.time(6, 0)), (dt.time(10, 30), dt.time(14, 30)))
CLOSE_UTC = dt.time(20, 55)
# CLOSE_UTC is this long before the winter close, so the same moment of any
# session is its calendar close less this.
BEFORE_CLOSE = dt.timedelta(minutes=5)
CLOSE_MARGIN = dt.timedelta(minutes=20)


class Refused(Exception):
    """An input that cannot be trusted, so no answer but a refusal."""


def version(tag, what):
    match = TAG.fullmatch(tag)
    if not match:
        raise Refused(f"{what} {tag!r} is not a vX.Y.Z tag")
    return tuple(int(part) for part in match.groups())


def pairs(text, what):
    """The "program word" lines of text, in order; any other line refuses them all."""
    found = {}
    for line in text.removesuffix("\n").split("\n"):
        fields = line.split()
        if len(fields) != 2 or not PROGRAM.fullmatch(fields[0]):
            raise Refused(f"the {what} list has an unreadable line: {line!r}")
        if fields[0] in found:
            raise Refused(f"the {what} list names {fields[0]} twice")
        found[fields[0]] = fields[1]
    return found


def kill_switch_present(path):
    """Whether anything, a dangling link included, is at the kill-switch path."""
    path = Path(path)
    if not path.is_absolute():
        raise Refused(f"the kill switch path {str(path)!r} is not absolute")
    try:
        os.lstat(path)
        return True
    except FileNotFoundError:
        # A missing folder is a wrong path, not an absent switch.
        if path.parent.is_dir():
            return False
        raise Refused(f"the kill switch's folder {path.parent} is missing") from None
    except OSError as err:
        raise Refused(f"the kill switch {path} cannot be read: {err}") from None


def session_close(path, day):
    """The UTC close of day's NYSE session, or None when there is none.

    The calendar is the repository's one, adapter/marketdata/nyse_calendar.py.
    """
    try:
        spec = importlib.util.spec_from_file_location("nyse_calendar", path)
        calendar = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(calendar)
        trading = calendar.is_trading_day(day)
        if type(trading) is not bool:
            raise ValueError("is_trading_day did not answer yes or no")
        if not trading:
            return None
        close = calendar.session_close(day)
        if close.utcoffset() is None:
            raise ValueError("the close has no UTC offset")
        close = close.astimezone(dt.timezone.utc)
        if close.date() != day:
            raise ValueError("the close is on another day")
        return close
    except (Exception, SystemExit) as err:
        raise Refused(f"the NYSE calendar gives no answer for {day}: {type(err).__name__}: {err}") from None


def forbidden(now, close):
    """The forbidden window that the UTC time now is in, or None."""
    minute = now.replace(second=0, microsecond=0)

    def at(clock):
        return dt.datetime.combine(minute.date(), clock, dt.timezone.utc)

    windows = [(at(first), at(last)) for first, last in DAILY_WINDOWS]
    if close is not None:
        windows.append((at(CLOSE_UTC) - CLOSE_MARGIN, at(CLOSE_UTC) + CLOSE_MARGIN))
        windows.append((close - BEFORE_CLOSE - CLOSE_MARGIN, close + CLOSE_MARGIN))
    for first, last in windows:
        if first <= minute <= last:
            return f"{first:%H:%M}-{last:%H:%M}Z"
    return None


def decide(now, newest, installed, programs, calendar, kill_switch):
    """(exit code, programs that may be installed, reason); raises Refused."""
    if kill_switch_present(kill_switch):
        return HELD, [], f"the kill switch {kill_switch} is present"
    if now.utcoffset() is None:
        raise Refused("the time has no UTC offset")
    now = now.astimezone(dt.timezone.utc)
    target = version(newest, "the newest release")
    classes = pairs(programs, "program")
    for name, kind in classes.items():
        if kind not in CLASSES:
            raise Refused(f"{name} has the install class {kind!r}, not one of {', '.join(CLASSES)}")
    tags = pairs(installed, "installed")
    for name in tags:
        if name not in classes:
            raise Refused(f"{name} is installed but not in the program list")
    close = session_close(calendar, now.date())

    due = []
    for name, kind in classes.items():
        if kind == "engine":
            continue
        if name not in tags:
            raise Refused(f"{name} has no installed tag")
        if version(tags[name], f"{name}'s installed tag") < target:
            due.append(name)
    if not due:
        return NOTHING_TO_DO, [], f"no auto or weekend program is older than {newest}"
    window = forbidden(now, close)
    if window:
        return HELD, [], f"{now:%Y-%m-%d %H:%M}Z is inside the forbidden window {window}"
    weekend = now.weekday() >= 5
    allowed = [name for name in due if classes[name] == "auto" or (classes[name] == "weekend" and weekend)]
    waiting = [name for name in due if name not in allowed]
    waits = f"waiting for Saturday or Sunday UTC: {', '.join(waiting)}" if waiting else ""
    if not allowed:
        return HELD, [], waits
    return MAY_INSTALL, allowed, "; ".join(filter(None, (f"{newest} may be installed for: {', '.join(allowed)}", waits)))


def main(argv=None):
    parser = argparse.ArgumentParser(description="Decide which release programs may be installed now; installs nothing.")
    for flag in ("--now", "--newest", "--installed", "--programs", "--calendar", "--kill-switch"):
        parser.add_argument(flag, required=True)
    args = parser.parse_args(argv)
    # Started with a stream closed, Python has None there and prints the reason
    # among the permitted names, so nothing is decided.
    if sys.stdout is None or sys.stderr is None:
        return REFUSED
    try:
        code, names, reason = decide(
            dt.datetime.fromisoformat(args.now), args.newest, Path(args.installed).read_text(encoding="utf-8"),
            Path(args.programs).read_text(encoding="utf-8"), args.calendar, args.kill_switch)
        # Written out before the code is returned: a lost answer is no permission.
        for name in names:
            print(name)
        sys.stdout.flush()
    except Exception as err:
        print(f"auto-install: refused: {err or type(err).__name__}", file=sys.stderr)
        return REFUSED
    print(f"auto-install: {reason}", file=sys.stderr)
    return code


if __name__ == "__main__":
    sys.exit(main())
