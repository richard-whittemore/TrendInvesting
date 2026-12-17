#!/usr/bin/python3 -I
"""Answer ti-release (docs/manual/server.md, "Asking again before the swap")."""
import argparse
import datetime as dt
import json
import os
from pathlib import Path
import sys

# Isolated Python, with only the installed runner's own folder added.
sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
import auto_install_run as runner


def confirm(argv):
    args = argparse.Namespace(**json.loads(os.environ[runner.CONTEXT]))
    runner.check_clock(args)
    if args.engine is not False or len(argv) < 2 or argv[0] != args.tag:
        return 1
    names = set(argv[1:])
    if len(names) != len(argv) - 1 or "ti-engine" in names or not names - {"operator"}:
        return 1
    decision = runner.load_decision(args)
    if decision.kill_switch_present(args.kill_switch):
        return decision.HELD
    calendar = runner.trusted(args.calendar, "NYSE calendar")
    programs, installed, classes, tags, now = runner.snapshot(args, decision)
    # Only match_operator can replace operator on this non-engine run. Its
    # source is the installed engine's own build, never a same-tag exception.
    if "operator" in names and classes.get("operator") != "engine":
        return 1
    for instant in (now, now + dt.timedelta(minutes=2)):
        code, allowed, _ = decision.decide(instant, args.tag, installed, programs, calendar, args.kill_switch)
        if code == decision.HELD:
            return code
        if code != decision.MAY_INSTALL:
            return 1
        for name in names - {"operator"}:
            if classes.get(name) not in ("auto", "weekend") or (name not in allowed and tags[name] != args.tag):
                return 1
    return 0


if __name__ == "__main__":
    try:
        answer = runner.bounded(lambda: confirm(sys.argv[1:]), 16, "confirmation failed")
    except (Exception, SystemExit):
        answer = 1
    sys.exit(answer)
