#!/usr/bin/env python3
"""Record top-level go test -json durations (docs/development.md, "Sharded Go tests")."""
import argparse
import json
import sys


def record(lines):
    """One package's top-level durations. A log of two packages, or of a test
    that finished twice, is refused: either would silently overwrite a time."""
    times, packages = {}, set()
    for line in lines:
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            continue
        if not isinstance(event, dict) or event.get("Action") not in ("pass", "fail", "skip"):
            continue
        name = event.get("Test")
        if name and "/" not in name:
            packages.add(event.get("Package"))
            if len(packages) > 1:
                sys.exit("record_times: events from more than one package")
            if name in times:
                sys.exit(f"record_times: {name} finished more than once")
            times[name] = event["Elapsed"]
    if not times:
        sys.exit("record_times: no top-level tests finished")
    entries = [f"  {json.dumps(name)}: {times[name]:.2f}" for name in sorted(times)]
    print("{\n" + ",\n".join(entries) + "\n}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("path", nargs="?", help="go test -json output (default: stdin)")
    args = parser.parse_args()
    if args.path:
        with open(args.path, encoding="utf-8") as events:
            record(events)
    else:
        record(sys.stdin)
