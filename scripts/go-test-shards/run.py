#!/usr/bin/env python3
"""Run the Go tests with one slow package split into shards run at once
(docs/development.md, "Sharded Go tests").

Every other package runs in one `go test` invocation; the sharded package's
top-level tests, as `go test -list` reports them, are split into at most N
groups (round-robin, or by measured time with --times; never an empty one),
each run by its own `go test -run '^(...)$'` in its own process, so no test
shares a process (or a package-level variable) with a test of another shard.
Every listed test falls in exactly one shard, or the run fails before any
test starts. The coverage profiles of all invocations are merged into one,
the counters of a block summed, so the profile reads as one run's.

Interrupted by a TERM, HUP or INT, it ends only the go test processes it
started and still holds, through their own Popen handles (TERM, then KILL
after GRACE seconds), prints what each had written, and exits non-zero
(docs/development.md, "Ending processes").

CI can run just the other packages (--select rest) or one shard (--select K).
Both architectures require matching shard partitions. The amd64 coverage job
also requires every runner's atomic profile (docs/development.md, "What CI runs").

Usage: run.py --shards N [--select all|rest|K] --shard-package ./cmd/engine [--times FILE] --profile coverage.out -- <go test flags>
       run.py --shards N --merge DIR --attempt A --profile coverage.out
       run.py --shards N --check-manifests DIR --attempt A
"""
import argparse
from decimal import Decimal, InvalidOperation
import json
from math import ceil
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import tempfile
import time

NAME = re.compile(r"^(Test|Example|Fuzz)\w*$")
# The other lines `go test -list .` prints: benchmark names, and the package's
# summary line ("ok  <package> <time>", or "?  <package> [no test files]").
OTHER = re.compile(r"^(Benchmark\w*|ok\s+\S+(\s.*)?|\?\s+\S+\s+\[no test files\])$")
SIGNALS = (signal.SIGTERM, signal.SIGHUP, signal.SIGINT)
# Seconds from the ending's TERM to the KILL of any go test still running.
GRACE = 10.0
# Wall time for a single selected engine shard, excluding the listing: above the first a
# warning, above the second a failure (docs/development.md, "Sharded Go tests").
ENGINE_WARN_MINUTES = 10
ENGINE_FAIL_MINUTES = 12
# The first interrupting signal, recorded by the handler and acted on by the run's own checks.
INTERRUPTED = []

# The go test and build flags that take a value: written without `=`, each
# consumes the next argument, so this set must match go test's own parsing
# (Go's cmd/go/internal/test/flagdefs.go and work/build.go) and is re-checked
# when the Go version moves. Only flags forwarded to the test binary also
# accept the `test.` prefix (docs/development.md, "Sharded Go tests").
TEST_VALUE_FLAGS = {
    "bench", "benchtime", "blockprofile", "blockprofilerate", "count", "coverprofile", "cpu",
    "cpuprofile", "fuzz", "fuzzminimizetime", "fuzztime", "list", "memprofile", "memprofilerate",
    "mutexprofile", "mutexprofilefraction", "outputdir", "parallel", "run", "shuffle", "skip",
    "timeout", "trace",
}
VALUE_FLAGS = TEST_VALUE_FLAGS | {"test." + name for name in TEST_VALUE_FLAGS} | {
    "asmflags", "buildmode", "compiler", "covermode", "coverpkg", "debug-actiongraph",
    "debug-runtime-trace", "debug-trace", "exec", "gccgoflags", "gcflags", "installsuffix",
    "ldflags", "mod", "modfile", "o", "overlay", "p", "pgo", "pkgdir", "tags", "toolexec", "vet",
}
# An unknown flag makes cmd/go pass later packages to the test binary.
# Keep these in sync with cmd/go/internal/test/testflag.go and work/build.go.
TEST_BOOL_FLAGS = {"artifacts", "benchmem", "failfast", "fullpath", "short", "v"}
BOOL_FLAGS = TEST_BOOL_FLAGS | {"test." + name for name in TEST_BOOL_FLAGS} | {
    "a", "asan", "buildvcs", "c", "cover", "json", "linkshared", "modcacherw", "msan",
    "n", "race", "trimpath", "work", "x",
}
# Go's strconv.ParseBool accepts only these spellings.
TRUE_VALUES = {"1", "t", "T", "TRUE", "true", "True"}
FALSE_VALUES = {"0", "f", "F", "FALSE", "false", "False"}
# The bytes cmd/internal/quoted.Split separates GOFLAGS words on.
GO_SPACES = " \t\n\r"


class ShardError(Exception):
    pass


def count_at_least_one(value):
    """Whether -count is a positive Go int (strconv.ParseInt, base 0, 64 bits
    on both supported architectures, docs/development.md, "Sharded Go tests")."""
    if not value.isascii() or value != value.strip():
        return False
    try:
        # A leading 0 means octal in Go's base 0, which Python spells 0o.
        if re.fullmatch(r"[+-]?0[0-7_]+", value):
            value = value.replace("0", "0o", 1)
        return 1 <= int(value, 0) <= 2**63 - 1
    except ValueError:
        return False


def validate_flags(flags, output_flags=None, *, ci=False):
    """Check caller flags before go list and return the flags for test discovery
    (docs/development.md, "Sharded Go tests"). A separate value belongs to its
    flag even when it looks like another flag or the separator. Reject package
    arguments, malformed or unknown flags, missing values, invalid booleans,
    -args, -C, a second separator, enabled -c or -n, -exec, -toolexec, -run, -list and
    counts outside the positive Go int range. In CI, refuse -skip, -overlay,
    -tags, -compiler and enabled -short, -asan or -msan. Keep -race because
    CI requires it. Drop -json and -v from discovery, so
    neither is allowed in GOFLAGS. When supplied, output_flags records
    the last effective value of -json, -v and -bench under each name
    without the test. prefix."""
    listing = []
    tokens = iter(flags)
    for token in tokens:
        if token == "--":
            raise ShardError("a second -- would send the runner's flags to the test binary")
        if not token.startswith("-"):
            raise ShardError(f"{token}: the runner chooses the packages; pass only flags")
        flag = token[2:] if token.startswith("--") else token[1:]
        name, equals, value = flag.partition("=")
        if not name or name.startswith("-"):
            raise ShardError(f"{token}: not a flag go test would parse; pass only flags")
        if name == "args":
            raise ShardError(f"{token} would send the runner's flags to the test binary")
        if name == "C":
            raise ShardError(f"{token} would run go test in another directory than the one listed")
        if name in ("exec", "toolexec"):
            raise ShardError(f"{token} could bypass test execution")
        if name in ("run", "test.run", "list", "test.list"):
            raise ShardError(f"{token} would replace the shard's own test selection")
        if ci and name in ("skip", "test.skip"):
            raise ShardError(f"{token} could skip assigned tests in CI")
        if name in BOOL_FLAGS:
            if equals and value not in TRUE_VALUES and value not in FALSE_VALUES:
                raise ShardError(f"{token}: invalid Go boolean value")
            if name == "c" and value not in FALSE_VALUES:
                raise ShardError(f"{token} would compile the tests without running them")
            if name == "n" and value not in FALSE_VALUES:
                raise ShardError(f"{token} would print commands without running the tests")
            if ci and name in ("short", "test.short") and value not in FALSE_VALUES:
                raise ShardError(f"{token} would skip assigned testing.Short() tests in CI")
        elif name not in VALUE_FLAGS:
            raise ShardError(f"{token}: unknown go test flag would send packages to the test binary")
        if ci and (name in ("overlay", "tags", "compiler")
                   or (name in ("asan", "msan") and value not in FALSE_VALUES)):
            raise ShardError(f"{token} could drop checked-in test files in CI")
        if not equals and name in VALUE_FLAGS:
            value = next(tokens, None)
            if value is None:
                raise ShardError(f"{token} requires a value")
            token = [token, value]
        else:
            token = [token]
        if name in ("count", "test.count") and not count_at_least_one(value):
            raise ShardError(f"-{name} value {value!r} must be a Go integer from 1 to {2**63 - 1}")
        if name in ("json", "v", "test.v"):
            if output_flags is not None:
                output_flags[name.removeprefix("test.")] = not equals or value in TRUE_VALUES
            continue  # These wrap or bury the listed names.
        if name in ("bench", "test.bench") and output_flags is not None:
            output_flags["bench"] = value
        listing.extend(token)
    return listing


def check_goflags(value, output_flags, *, ci=False):
    """Check a GOFLAGS value word by word (docs/development.md, "Sharded Go
    tests"). cmd/go splits it with cmd/internal/quoted.Split, whose only
    separators are space, tab, newline and carriage return; any other
    whitespace or control character is refused rather than split on, and
    a quoted word fails as a non-flag. Discovery inherits the environment,
    so it cannot drop output flags there."""
    for char in value:
        if char not in GO_SPACES and (char.isspace() or not char.isprintable()):
            raise ShardError(f"GOFLAGS: {value!r} holds {char!r}, which cmd/go does not split on")
    for token in re.split(f"[{GO_SPACES}]+", value):
        if not token:
            continue
        try:
            if not validate_flags([token], output_flags, ci=ci):
                raise ShardError(f"{token} would change the test listing")
        except ShardError as e:
            raise ShardError(f"GOFLAGS: {e}") from e


def parse_list(output):
    """The test, example and fuzz names `go test -list .` printed, sorted. Any
    other line but a benchmark name or the package's summary fails the run, so
    a name run into other output is never silently left out of every shard."""
    names, unknown = set(), []
    for line in (raw.strip() for raw in output.splitlines()):
        if NAME.match(line):
            names.add(line)
        elif line and not OTHER.match(line):
            unknown.append(line)
    if unknown:
        raise ShardError("go test -list printed lines that are not test names: " + "; ".join(map(repr, unknown)))
    names = sorted(names)
    if not names:
        raise ShardError("go test -list reported no tests for the sharded package")
    return names


def load_times(path):
    """Validate the whole timing file before starting Go (docs/development.md, "Sharded Go tests")."""
    try:
        times = json.loads(path.read_text(encoding="utf-8"), parse_float=Decimal, parse_int=Decimal)
    except (OSError, ValueError, InvalidOperation) as e:
        raise ShardError(f"cannot read timings from {path}: {e}") from e
    if not isinstance(times, dict):
        raise ShardError(f"{path}: expected a JSON object of test durations")
    for name, seconds in times.items():
        if not isinstance(seconds, Decimal) or not seconds.is_finite() or seconds < 0:
            raise ShardError(f"{path}: expected finite non-negative seconds for {name!r}")
    return times


def partition(names, shards, times=None):
    """Split names round-robin by name or, with timings, longest-first into
    the lightest group (docs/development.md, "Sharded Go tests"). Unmeasured
    tests use the nearest-rank 90th percentile of listed measurements, or
    one second if absent or zero. Zero weights can leave fewer non-empty
    groups than requested."""
    groups = [[] for _ in range(min(shards, len(names)))]
    if times is None:
        for i, name in enumerate(sorted(names)):
            groups[i % len(groups)].append(name)
        return groups

    # Keep equal sums of decimal seconds tied for the lowest-index rule.
    weights = {n: Decimal(str(times[n])) for n in names if n in times}
    measured = sorted(weights.values())
    rank = ceil(Decimal("0.9") * len(measured))
    default = (measured[rank - 1] if measured else None) or Decimal(1)
    for name in names:
        weights.setdefault(name, default)
    loads = [0] * len(groups)
    for name in sorted(names, key=lambda n: (-weights[n], n)):
        i = min(range(len(groups)), key=loads.__getitem__)
        groups[i].append(name)
        loads[i] += weights[name]
    # Zero-second tests can keep picking the same empty-load shard.
    return [group for group in groups if group]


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


def merge_profiles(paths, out, *, required_mode=None):
    """Merge coverage profiles of one mode, summing each block's counter."""
    mode, blocks = required_mode, {}
    for path in paths:
        lines = Path(path).read_text().splitlines() if Path(path).exists() else []
        if not lines or not lines[0].startswith("mode: "):
            raise ShardError(f"coverage profile {path} is missing, empty or has no mode line")
        if mode is not None and lines[0] != mode:
            raise ShardError(f"coverage profile {path} is {lines[0]!r}, not {mode!r}")
        mode = lines[0]
        has_blocks = False
        for line in lines[1:]:
            if not line.strip():
                continue
            try:
                block, count = line.rsplit(" ", 1)
                blocks[block] = blocks.get(block, 0) + int(count)
            except ValueError as e:
                raise ShardError(f"invalid coverage line in {path}: {line!r}") from e
            has_blocks = True
        if required_mode and not has_blocks:
            raise ShardError(f"coverage profile {path} has no counters")
    Path(out).write_text(mode + "\n" + "".join(f"{b} {c}\n" for b, c in blocks.items()))


def require_entries(directory, expected):
    if directory.is_symlink() or not directory.is_dir():
        raise ShardError(f"missing artifact directory {directory}")
    actual = {path.name for path in directory.iterdir()}
    if actual != expected:
        raise ShardError(f"{directory}: missing {sorted(expected - actual)}, unexpected {sorted(actual - expected)}")


def unique_keys(pairs):
    """A manifest object whose keys repeat is refused: json keeps only the last."""
    keys = [key for key, _ in pairs]
    if len(set(keys)) != len(keys):
        raise ValueError(f"repeated key in {keys}")
    return dict(pairs)


def read_partition(path, shards, selected):
    """The full partition used by the runner assigned to this artifact."""
    try:
        data = json.loads(path.read_text(encoding="utf-8"), object_pairs_hook=unique_keys)
    except (OSError, ValueError) as e:
        raise ShardError(f"cannot read {path}: {e}") from e
    if (not isinstance(data, dict)
            or type(data.get("shards")) is not int or data["shards"] != shards
            or type(data.get("selected")) is not int or data["selected"] != selected):
        raise ShardError(f"{path}: invalid manifest for shard {selected}/{shards}")
    groups = data.get("partition")
    if not isinstance(groups, list) or len(groups) != shards:
        raise ShardError(f"{path}: expected {shards} groups")
    for group in groups:
        if (not isinstance(group, list) or not group
                or not all(isinstance(name, str) and NAME.fullmatch(name) for name in group)):
            raise ShardError(f"{path}: expected a non-empty list of test names per shard")
    # A partition that runs a test twice would count its coverage twice.
    check_partition(sorted({name for group in groups for name in group}), groups)
    return groups


def check_artifacts(directory, shards, attempt, *, with_profiles):
    """Require one separate artifact per runner from this attempt (docs/development.md, "What CI runs")."""
    names = [f"engine-{i}" for i in range(1, shards + 1)]
    if with_profiles:
        names.insert(0, "rest")
    prefix = f"go-profile-{attempt}-" if with_profiles else f"go-arm64-manifest-{attempt}-"
    require_entries(directory, {prefix + name for name in names})
    profiles = []
    partition = None
    for k, name in enumerate(names, start=0 if with_profiles else 1):
        folder = directory / (prefix + name)
        manifest = folder / f"{name}.json"
        files = [manifest] if k else []
        if with_profiles:
            profile = folder / f"{name}.out"
            files.append(profile)
            profiles.append(profile)
        require_entries(folder, {path.name for path in files})
        for path in files:
            if path.is_symlink() or not path.is_file():
                raise ShardError(f"expected a regular file at {path}")
        if k:
            groups = read_partition(manifest, shards, k)
            if partition is not None and groups != partition:
                raise ShardError(f"{manifest}: partition differs from shard 1")
            partition = groups
    return profiles


def rest_parallelism(cpus, shards):
    """The other-packages run's -p, which bounds its build actions and its
    test binaries alike: the processors the shards leave, so the race-built
    test binaries running at once stay near one per processor, but at least
    two, so its packages never compile and test one at a time."""
    return max(2, (cpus or 1) - shards)


def valid_seconds(value):
    """Accept finite non-negative JSON numbers (docs/development.md, "Sharded Go tests")."""
    return type(value) in (int, float) and 0 <= value <= sys.float_info.max


def completed_test(event):
    """Return the top-level name on a Go completion event (docs/development.md, "Sharded Go tests")."""
    name = event.get("Test")
    if (event.get("Action") in ("pass", "fail", "skip")
            and isinstance(name, str) and name and "/" not in name):
        return name
    return None


def shard_output(output, flags, failed):
    """Keep shard output in event order and collect unambiguous measurements
    (docs/development.md, "Sharded Go tests"). Only the process status decides success."""
    lines, times, seen = [], {}, set()
    full = failed or flags.get("v") or flags.get("bench")
    for line in output.splitlines(keepends=True):
        try:
            event = json.loads(line)
        except (ValueError, RecursionError):
            event = None
        if not isinstance(event, dict) or "Action" not in event:
            lines.append(line)  # Plain stderr shares the log.
            continue
        name = completed_test(event)
        if name:
            if name in seen:
                times.pop(name, None)
            elif valid_seconds(event.get("Elapsed")):
                times[name] = event["Elapsed"]
            seen.add(name)

        text = event.get("Output")
        if not isinstance(text, str):
            continue
        summary = not event.get("Test") and text.startswith(("ok  \t", "?   \t"))
        if full or event["Action"] == "build-output" or summary:
            lines.append(text)
    return (output if flags.get("json") else "".join(lines)), times


class Job:
    """One go test process: its command, its output file, and its result. A
    listing keeps its stderr apart, so output holds only the names go printed,
    and is printed only if it fails."""

    def __init__(self, label, profile, command, listing=False, engine_shard=None, output_flags=None):
        self.label, self.profile, self.command, self.listing = label, profile, command, listing
        self.engine_shard = engine_shard
        self.output_flags = output_flags or {}
        self.times = {}
        self.elapsed = 0.0
        self.process, self.problem, self.output, self.errors, self.path = None, None, "", "", None

    def start(self, folder, index):
        self.path = Path(folder) / f"job{index}.log"
        try:
            with open(self.path, "wb") as out, open(self.path.with_suffix(".err"), "wb") as err:
                if self.engine_shard is not None:
                    self.started = time.monotonic()
                self.process = subprocess.Popen(self.command, stdin=subprocess.DEVNULL, stdout=out,
                                                stderr=err if self.listing else subprocess.STDOUT)
        except Exception as e:  # recorded as this job's failure; the other jobs still run
            self.problem = f"could not start: {e}"

    def read(self):
        try:
            self.output = self.path.read_text(errors="replace")
            self.errors = self.path.with_suffix(".err").read_text(errors="replace")
        except Exception as e:
            self.problem = self.problem or f"its output could not be read: {e}"
        if self.engine_shard is not None:
            self.output, self.times = shard_output(self.output, self.output_flags, self.process.returncode != 0)

    def finish(self):
        if self.engine_shard is not None:
            self.elapsed = time.monotonic() - self.started
        self.read()
        status = self.process.returncode
        if status != 0 and self.problem is None:
            self.problem = f"exit status {status}"

    def show(self, heading):
        if self.listing and not self.problem and not heading:
            return
        sys.stdout.write(f"=== {heading}{self.label}\n{self.output}{self.errors}")
        if self.problem:
            sys.stdout.write(f"--- {self.label}: {self.problem}\n")
        sys.stdout.flush()


def check_interrupted():
    if INTERRUPTED:
        raise SystemExit(128 + INTERRUPTED[0])


def interrupted(signum, frame):
    """Record the first signal only: the run ends its processes at its next check."""
    if not INTERRUPTED:
        INTERRUPTED.append(signum)


def run_jobs(jobs, folder):
    """Start every job at once, print each one's output, labelled, as it ends,
    and on an interrupt end the ones still running before exiting non-zero."""
    running = []
    try:
        for i, job in enumerate(jobs):
            check_interrupted()
            job.start(folder, i)
            if job.process is None:
                job.show("")
            else:
                running.append(job)
        while running:
            check_interrupted()
            ended = [job for job in running if job.process.poll() is not None]
            for job in ended:
                running.remove(job)
                job.finish()
                job.show("")
            if not ended:
                time.sleep(0.05)
        check_interrupted()  # a signal recorded after the last sweep's check
    finally:
        if running:  # interrupted: end each go test still held, by its own handle only
            for number in SIGNALS:
                signal.signal(number, signal.SIG_IGN)
            for job in running:
                job.process.terminate()
            until = time.monotonic() + GRACE
            for job in running:
                try:
                    job.process.wait(max(0, until - time.monotonic()))
                except subprocess.TimeoutExpired:
                    job.process.kill()
                    job.process.wait()
            for job in running:
                job.read()
                job.show("interrupted: ending ")


def go(args):
    """go's stdout from a short go command; a failure shows go's own output."""
    try:
        return subprocess.run(["go", *args], text=True, capture_output=True, check=True).stdout
    except subprocess.CalledProcessError as e:
        sys.stdout.write(e.stdout or "")
        sys.stdout.flush()
        sys.stderr.write(e.stderr or "")
        raise ShardError(f"go {' '.join(args)} failed (exit status {e.returncode})")


def list_shards(a, list_flags, times, tmp):
    # -list builds the test binary with the same flags, so the shards
    # reuse its compiled packages.
    lister = Job(f"go test -list {a.shard_package}", None,
                 ["go", "test", *list_flags, "-coverprofile=" + os.path.join(tmp, "list.out"), "-list", ".",
                  a.shard_package], listing=True)
    run_jobs([lister], tmp)
    if lister.problem:
        raise ShardError(f"go test -list {a.shard_package} failed")
    names = parse_list(lister.output)
    if times is not None:
        missing = [name for name in names if name not in times]
        if missing:
            print("go-test-shards: warning: missing timings for " + ", ".join(missing), file=sys.stderr)
    shards = partition(names, a.shards, times)
    check_partition(names, shards)
    return names, shards


def report_budget(message, *, failed, env):
    """Keep the log line and surface it on the run page (docs/development.md, "Sharded Go tests")."""
    line = f"{'FAIL' if failed else 'warning'}: {message}"
    print(line, file=sys.stderr)
    if env.get("GITHUB_ACTIONS") == "true":
        escaped = message.replace("%", "%25").replace("\r", "%0D").replace("\n", "%0A")
        print(f"::{'error' if failed else 'warning'}::{escaped}")
    summary = env.get("GITHUB_STEP_SUMMARY")
    if summary:
        try:
            with open(summary, "a", encoding="utf-8") as out:
                print(f"- {line}", file=out)
        except OSError as e:
            print(f"go-test-shards: cannot append to GITHUB_STEP_SUMMARY: {e}", file=sys.stderr)


def main(argv):
    p = argparse.ArgumentParser()
    p.add_argument("--shards", type=int, required=True)
    mode = p.add_mutually_exclusive_group()
    mode.add_argument("--select", default="all", metavar="all|rest|K")
    mode.add_argument("--merge", type=Path, metavar="DIR")
    mode.add_argument("--check-manifests", type=Path, metavar="DIR")
    p.add_argument("--attempt", type=int)
    p.add_argument("--shard-package")
    p.add_argument("--profile")
    p.add_argument("--times", type=Path, metavar="FILE")
    p.add_argument("flags", nargs=argparse.REMAINDER)
    a = p.parse_args(argv)
    flags = a.flags[1:] if a.flags[:1] == ["--"] else a.flags
    if a.shards < 1:
        raise ShardError("--shards must be at least 1")
    if a.check_manifests is not None:
        if a.attempt is None or a.attempt < 1:
            raise ShardError("--check-manifests requires a positive --attempt")
        if flags or a.shard_package or a.times or a.profile is not None:
            p.error("--check-manifests takes only --shards and --attempt")
        check_artifacts(a.check_manifests, a.shards, a.attempt, with_profiles=False)
        return 0
    if a.profile is None:
        p.error("--profile is required for tests and --merge")
    if a.merge is not None:
        if a.attempt is None or a.attempt < 1:
            raise ShardError("--merge requires a positive --attempt")
        if flags or a.shard_package or a.times:
            p.error("--merge takes only --profile, --shards and --attempt")
        profiles = check_artifacts(a.merge, a.shards, a.attempt, with_profiles=True)
        merge_profiles(profiles, a.profile, required_mode="mode: atomic")
        return 0
    if a.attempt is not None:
        p.error("--attempt requires --merge or --check-manifests")
    if not a.shard_package:
        p.error("--shard-package is required for tests")
    selected = None
    if a.select not in ("all", "rest"):
        if not a.select.isdecimal() or not 1 <= int(a.select) <= a.shards:
            raise ShardError(f"--select must be all, rest or a shard in 1..{a.shards}")
        selected = int(a.select)
    # Fail before any go command on what is already known; the effective
    # GOFLAGS, then the command line, set the output flags below.
    ci = a.select != "all"
    check_goflags(os.environ.get("GOFLAGS", ""), {}, ci=ci)
    validate_flags(flags, ci=ci)
    times = load_times(a.times) if a.times is not None else None
    # An ended go test stays a zombie, its pid not reusable, until its Popen
    # handle reaps it, only while SIGCHLD has its default action
    # (docs/development.md, "Ending processes").
    signal.signal(signal.SIGCHLD, signal.SIG_DFL)
    for number in SIGNALS:
        signal.signal(number, interrupted)

    # cmd/go also reads GOFLAGS from the go env file `go env -w` writes; go env
    # prints the effective value (docs/development.md, "Sharded Go tests").
    # cmd/go applies GOFLAGS to go env itself, and command-line flags override
    # GOFLAGS, so go env's own flags are set off here and the lookup only reads.
    output_flags = {}
    lookup = ["env", "-u=false", "-w=false", "-json=false", "-changed=false", "GOFLAGS"]
    goflags = go(lookup).removesuffix("\n")
    check_goflags(goflags, output_flags, ci=ci)
    list_flags = validate_flags(flags, output_flags, ci=ci)
    # Pin the checked flags for every child. An empty GOFLAGS would let
    # cmd/go read a changed go env file (docs/development.md, "Sharded Go tests").
    os.environ["GOFLAGS"] = goflags or " "
    listing = go(["list", "./..."]).split()
    sharded = go(["list", a.shard_package]).strip()
    if sharded not in listing:
        raise ShardError(f"{sharded} is not among ./...")
    rest = [pkg for pkg in listing if pkg != sharded]
    check_interrupted()

    with tempfile.TemporaryDirectory(prefix="go-test-shards.") as tmp:
        jobs = []
        shards = []
        if a.select != "rest":
            names, shards = list_shards(a, list_flags, times, tmp)
            if selected is not None and len(shards) != a.shards:
                raise ShardError(f"expected {a.shards} shards, got {len(shards)}")

        # A CI run always runs its tests: a result from a restored build cache would pass
        # the job, and a shard's budget, unrun (docs/development.md, "Sharded Go tests").
        first = ["-count=1"] if ci else []
        if selected is None:
            # Reserve processors only for shards running here (docs/development.md, "Sharded Go tests").
            profile = os.path.join(tmp, "rest.out")
            jobs.append(Job("the other packages", profile,
                            ["go", "test", *first, *flags, "-coverprofile=" + profile,
                             "-p", str(rest_parallelism(os.cpu_count(), len(shards))), *rest]))
        engine_shard = selected if sharded.endswith("/cmd/engine") else None
        if engine_shard is not None and not output_flags.get("json"):
            flags = [*list_flags, "-json"]
        for i, shard in enumerate(shards):
            if selected is not None and selected != i + 1:
                continue
            profile = os.path.join(tmp, f"shard{i}.out")
            jobs.append(Job(f"{a.shard_package} shard {i + 1}/{len(shards)} ({len(shard)} tests)", profile,
                            ["go", "test", *first, *flags, "-coverprofile=" + profile, "-run", run_pattern(shard),
                             a.shard_package], engine_shard=engine_shard, output_flags=output_flags))
        run_jobs(jobs, tmp)
        failed = [job.label for job in jobs if job.problem]
        if failed:
            print("FAIL: " + "; ".join(failed), file=sys.stderr)
        slow = [job for job in jobs if not job.problem and job.elapsed > ENGINE_WARN_MINUTES * 60]
        over = [job for job in slow if job.elapsed > ENGINE_FAIL_MINUTES * 60]
        for job in slow:
            # Tenths of a minute rounded up, so an overrun never reads as within budget (docs/development.md, "Sharded Go tests").
            message = (f"shard {job.engine_shard} took {ceil(job.elapsed / 6) / 10:.1f}m "
                       f"(warn above {ENGINE_WARN_MINUTES}m, fail above {ENGINE_FAIL_MINUTES}m): "
                       "rebalance engine-times.json or split the slow test")
            report_budget(message, failed=job in over, env=os.environ)
        if failed or over:
            return 1
        merge_profiles([job.profile for job in jobs], a.profile)
        if selected is not None:
            manifest = {"shards": a.shards, "selected": selected, "partition": shards}
            if engine_shard is not None:
                observed = jobs[0].times
                manifest["times"] = {name: observed[name] for name in shards[selected - 1] if name in observed}
            path = Path(a.profile).with_name(f"engine-{selected}.json")
            path.write_text(json.dumps(manifest) + "\n", encoding="utf-8")
    if a.select == "all":
        print(f"{a.shard_package}: {len(names)} tests in {len(shards)} shards, each run once", flush=True)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except ShardError as e:
        print(f"go-test-shards: {e}", file=sys.stderr)
        sys.exit(1)
