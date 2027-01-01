#!/usr/bin/env python3
"""Record top-level durations from go test -json or CI manifests (docs/development.md, "Sharded Go tests")."""
import argparse
import json
from pathlib import Path
import sys

from run import NAME, completed_test, unique_keys, valid_seconds


def print_times(times):
    """Write engine weights in name order (docs/development.md, "Sharded Go tests")."""
    if not times:
        sys.exit("record_times: no top-level tests finished")
    entries = [f"  {json.dumps(name)}: {times[name]:.2f}" for name in sorted(times)]
    print("{\n" + ",\n".join(entries) + "\n}")


def merge_manifests(paths):
    """Take each test's largest CI time, rejecting malformed evidence before printing
    (docs/development.md, "Sharded Go tests")."""
    times = {}
    for path in paths:
        try:
            data = json.loads(path.read_text(encoding="utf-8"), object_pairs_hook=unique_keys)
        except (OSError, ValueError, RecursionError) as e:
            sys.exit(f"record_times: cannot read {path}: {e}")
        if not isinstance(data, dict) or not isinstance(data.get("times"), dict):
            sys.exit(f"record_times: {path}: expected a times object")
        for name, seconds in data["times"].items():
            if not NAME.fullmatch(name) or not valid_seconds(seconds):
                sys.exit(f"record_times: {path}: invalid timing for {name!r}")
            times[name] = max(times.get(name, 0), seconds)
    print_times(times)


def record(lines):
    """One package's top-level durations. A log of two packages, or of a test
    that finished twice, is refused: either would silently overwrite a time."""
    times, packages = {}, set()
    for line in lines:
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            continue
        name = completed_test(event) if isinstance(event, dict) else None
        if name:
            packages.add(event.get("Package"))
            if len(packages) > 1:
                sys.exit("record_times: events from more than one package")
            if name in times:
                sys.exit(f"record_times: {name} finished more than once")
            times[name] = event["Elapsed"]
    print_times(times)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    source = parser.add_mutually_exclusive_group()
    source.add_argument("path", nargs="?", help="go test -json output (default: stdin)")
    source.add_argument("--manifests", nargs="+", type=Path, metavar="FILE",
                        help="merge engine shard manifests using the largest time per test")
    args = parser.parse_args()
    if args.manifests:
        merge_manifests(args.manifests)
    elif args.path:
        with open(args.path, encoding="utf-8") as events:
            record(events)
    else:
        record(sys.stdin)
