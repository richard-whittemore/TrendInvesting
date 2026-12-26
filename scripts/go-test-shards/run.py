#!/usr/bin/env python3
"""Run the Go tests with one slow package split into shards run at once
(docs/development.md, "Sharded Go tests").

Every other package runs in one `go test` invocation; the sharded package's
top-level tests, as `go test -list` reports them, are split into N groups,
each run by its own `go test -run '^(...)$'` in its own process, so no test
shares a process (or a package-level variable) with a test of another shard.
Every listed test falls in exactly one shard, or the run fails before any
test starts. The coverage profiles of all invocations are merged into one,
the counters of a block summed, so the profile reads as one run's.

Usage: run.py --shards N --shard-package ./cmd/engine --profile coverage.out -- <go test flags>
"""
import argparse
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import threading

NAME = re.compile(r"^(Test|Example|Fuzz)\w*$")


class ShardError(Exception):
    pass


def parse_list(output):
    """The test, example and fuzz names `go test -list .` printed, sorted."""
    names = sorted({line.strip() for line in output.splitlines() if NAME.match(line.strip())})
    if not names:
        raise ShardError("go test -list reported no tests for the sharded package")
    return names


def partition(names, shards):
    """names split round-robin, in sorted order, into at most shards groups."""
    groups = [[] for _ in range(min(shards, len(names)))]
    for i, name in enumerate(sorted(names)):
        groups[i % len(groups)].append(name)
    return groups


def check_partition(names, shards):
    """Fail unless every name is in exactly one shard and no shard is empty
    or names a test the listing does not hold."""
    seen = {}
    for i, shard in enumerate(shards):
        if not shard:
            raise ShardError(f"shard {i} holds no test")
        for name in shard:
            seen.setdefault(name, []).append(i)
    listed = set(names)
    problems = [f"{n} is in no shard" for n in names if n not in seen]
    problems += [f"{n} is in shards {s}" for n, s in seen.items() if len(s) > 1]
    problems += [f"{n} is in a shard but not in the listing" for n in seen if n not in listed]
    if problems:
        raise ShardError("the shards do not run every test exactly once: " + "; ".join(sorted(problems)))


def run_pattern(shard):
    return "^(" + "|".join(shard) + ")$"


def merge_profiles(paths, out):
    """Merge coverage profiles of one mode, summing each block's counter."""
    mode, blocks = None, {}
    for path in paths:
        lines = Path(path).read_text().splitlines() if Path(path).exists() else []
        if not lines or not lines[0].startswith("mode: "):
            raise ShardError(f"coverage profile {path} is missing, empty or has no mode line")
        if mode is not None and lines[0] != mode:
            raise ShardError(f"coverage profile {path} is {lines[0]!r}, not {mode!r}")
        mode = lines[0]
        for line in lines[1:]:
            if not line.strip():
                continue
            block, count = line.rsplit(" ", 1)
            blocks[block] = blocks.get(block, 0) + int(count)
    Path(out).write_text(mode + "\n" + "".join(f"{b} {c}\n" for b, c in blocks.items()))


def go(args, **kw):
    return subprocess.run(["go", *args], text=True, capture_output=True, **kw)


def main(argv):
    p = argparse.ArgumentParser()
    p.add_argument("--shards", type=int, required=True)
    p.add_argument("--shard-package", required=True)
    p.add_argument("--profile", required=True)
    p.add_argument("flags", nargs=argparse.REMAINDER)
    a = p.parse_args(argv)
    flags = [f for f in a.flags if f != "--"]
    if a.shards < 1:
        raise ShardError("--shards must be at least 1")

    listing = go(["list", "./..."], check=True).stdout.split()
    sharded = go(["list", a.shard_package], check=True).stdout.strip()
    if sharded not in listing:
        raise ShardError(f"{sharded} is not among ./...")
    rest = [pkg for pkg in listing if pkg != sharded]

    with tempfile.TemporaryDirectory(prefix="go-test-shards.") as tmp:
        # -list builds the test binary with the same flags, so the shards
        # reuse its compiled packages.
        # -json and -v would wrap or bury the listed names.
        list_flags = [f for f in flags if f not in ("-json", "-v")]
        listed = go(["test", *list_flags, "-coverprofile=" + os.path.join(tmp, "list.out"), "-list", ".", a.shard_package])
        if listed.returncode != 0:
            sys.stdout.write(listed.stdout + listed.stderr)
            raise ShardError(f"go test -list {a.shard_package} failed")
        names = parse_list(listed.stdout)
        shards = partition(names, a.shards)
        check_partition(names, shards)

        jobs = [("the other packages", os.path.join(tmp, "rest.out"), rest)]
        for i, shard in enumerate(shards):
            jobs.append((f"{a.shard_package} shard {i + 1}/{len(shards)} ({len(shard)} tests)",
                         os.path.join(tmp, f"shard{i}.out"), ["-run", run_pattern(shard), a.shard_package]))
        results = [None] * len(jobs)
        lock = threading.Lock()

        def work(i, label, profile, args):
            r = go(["test", *flags, "-coverprofile=" + profile, *args])
            results[i] = r
            with lock:
                print(f"=== {label}", flush=True)
                sys.stdout.write(r.stdout + r.stderr)
                sys.stdout.flush()

        threads = [threading.Thread(target=work, args=(i, *job)) for i, job in enumerate(jobs)]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        failed = [jobs[i][0] for i, r in enumerate(results) if r.returncode != 0]
        if failed:
            print("FAIL: " + "; ".join(failed), file=sys.stderr)
            return 1
        merge_profiles([job[1] for job in jobs], a.profile)
    print(f"{a.shard_package}: {len(names)} tests in {len(shards)} shards, each run once", flush=True)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except ShardError as e:
        print(f"go-test-shards: {e}", file=sys.stderr)
        sys.exit(1)
