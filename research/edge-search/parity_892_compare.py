"""The local steps of the D7-F IRA parity runs
(docs/research/parity-892-runbook.md): the owner runs the four backtests by
hand in QuantConnect's web IDE; this renders what he pastes and compares
what he saves.

    python3 research/edge-search/parity_892_compare.py render [OUT_DIR]
        writes OUT_DIR/<RUN>/main.py (the rendered template) and
        OUT_DIR/<RUN>/parity_export.py (its helper, copied whole) for each
        of the four runs. OUT_DIR and every file written must resolve
        outside the repository; an existing symlink there is refused.

    python3 research/edge-search/parity_892_compare.py compare [--pair is|oos|both]
            [--dir DIR] [--calendar FILE]
        reads DIR/<RUN>_results.json (the IDE's "Download Results" file) for
        each run of the pair, writes its orders, each with its events, as
        the list cmd/parity reads (in a temporary folder), and runs
        cmd/parity -ira on the run's planned months
        (build_variants.PARITY_MONTHS_IS or _OOS) under the comparator's own
        thresholds, which this script never sets.

compare prints PASS or FAIL for every check of every run and exits 0 only
when every run passes: cmd/parity exits 0, its report holds each of its
checks exactly once and passing and one verdict, **Overall: PASS**; the
run's IraParity statistic says lost=0; and the two runs of each pair report
the same Fundamentals reading (the runbook's same-day pairs). It exits 1
when a check fails or is missing, a run lost an export, or a pair's
Fundamentals readings differ; 2 when an input is missing, unreadable or of
the wrong shape (an order without events, a duplicate key or id, no
Fundamentals or IraParity reading), or the comparator cannot be built, run
or read (fail closed, AGENTS.md rule 6). An unfinished D7-F month that fails
ira-plan is a FAIL like any other.

Run it from anywhere; cmd/parity is built at the repository root with
GOMAXPROCS=3 and GOFLAGS=-p=2, the shared machine's limits.
"""
import argparse
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile

import build_variants

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.realpath(os.path.join(HERE, "..", ".."))
DATA = os.path.expanduser("~/Desktop/Trend_Investing/data")
DEFAULT_DIR = os.path.join(DATA, "parity-892")
DEFAULT_PASTE = os.path.join(DEFAULT_DIR, "paste")
DEFAULT_CALENDAR = os.path.join(DATA, "parity", "sessions_qc_history.json")

#: The same-day pairs: whole shares and D7-F, in-sample, then held out.
PAIRS = {"is": ["IRA_PARITY", "IRA_D7F_PARITY"], "oos": ["OOS_IRA_PARITY", "OOS_IRA_D7F_PARITY"]}
MONTHS = {"is": build_variants.PARITY_MONTHS_IS, "oos": build_variants.PARITY_MONTHS_OOS}
#: Every check cmd/parity -ira reports (internal/parity/ira.go CompareIRA),
#: each required exactly once and passing: ADR 0026, "Amendment
#: (2026-10-18, owner decision): the remaining parity scope", sets a
#: threshold for each, and docs/manual/parity.md, "The one rule: no
#: mismatch is ever excused", lets none be left out. Only differences may
#: compare nothing (internal/parity/parity.go Check.Pass).
REQUIRED = ("ira-months", "ira-export", "ira-plan", "ira-scale", "ira-orders", "ira-sequence", "differences")
MAY_BE_EMPTY = ("differences",)
HELPER = os.path.join(HERE, "momentum", "parity_export.py")
BUILD_TIMEOUT, RUN_TIMEOUT = 900, 600
MAX_ID = 2 ** 63 - 1

_HEADER = "| Run | Check | Threshold | Compared | Failures | Max difference | Result |"
_RULE = "| --- | --- | --- | --- | --- | --- | --- |"
_VERDICT = re.compile(r"^\*\*Overall: (PASS|FAIL)\*\*$")
_LOST = re.compile(r"(?:^| )lost=(\S*)")


class InputError(Exception):
    """An input that is missing, unreadable or of the wrong shape, or a
    comparator that cannot be built, run or read: exit 2."""


def _inside_repo(path):
    path, root = os.path.realpath(path), os.path.realpath(ROOT)
    return path == root or path.startswith(root + os.sep)


def _safe_target(path):
    # The rendered files are data: never inside the repository, and never
    # through an existing symlink that could lead a write there.
    if os.path.islink(path) or _inside_repo(path):
        raise SystemExit("refusing to write {}: a symlink, or inside the repository".format(path))


def render_all(out_dir):
    """Render the four runs' main.py from their templates (build_variants)
    and copy the helper beside each. The IRA template carries no T-bill
    table, so none is read; a template that did would be refused."""
    _safe_target(out_dir)
    for run in PAIRS["is"] + PAIRS["oos"]:
        template, params = build_variants.VARIANTS[run]
        build_variants.check_variant(template, params)
        with open(os.path.join(HERE, template)) as f:
            text = f.read()
        if build_variants.PLACEHOLDER in text:
            raise SystemExit("{} needs a rate table; this script renders none".format(template))
        src = build_variants.render(text, params, {})
        folder = os.path.join(out_dir, run)
        _safe_target(folder)
        os.makedirs(folder, exist_ok=True)
        for name in ("main.py", "parity_export.py"):
            _safe_target(os.path.join(folder, name))
        with open(os.path.join(folder, "main.py"), "w") as f:
            f.write(src)
        shutil.copyfile(HELPER, os.path.join(folder, "parity_export.py"))


def _no_duplicates(pairs):
    # Last-value-wins decoding would drop the earlier evidence unseen.
    out = {}
    for k, v in pairs:
        if k in out:
            raise ValueError("duplicate key {!r}".format(k))
        out[k] = v
    return out


def _load(path):
    try:
        with open(path) as f:
            return json.load(f, object_pairs_hook=_no_duplicates)
    except FileNotFoundError:
        raise InputError("missing: {}".format(path))
    except (OSError, ValueError) as e:
        raise InputError("cannot read {}: {}".format(path, e))


def _one(body, names, where):
    present = [n for n in names if n in body]
    if len(present) > 1:
        raise InputError("{}: both {} and {}".format(where, *present))
    return body[present[0]] if present else None


def orders_of(body, where):
    """The run's orders, in ID order, each with its events: cmd/parity's
    DecodeOrders (internal/parity/ira.go) reads fills and cancel times only
    from an order's events, so an order without them is refused rather than
    compared as unfilled. Events listed apart (orderEvents, LEAN's order
    events, the shape of the orders listing's own events) are attached to
    the order their orderId names, in orderEventId order."""
    if not isinstance(body, dict):
        raise InputError("{}: not a results file".format(where))
    orders = _one(body, ("orders", "Orders"), where)
    if isinstance(orders, dict):
        for key, o in orders.items():
            if not isinstance(o, dict) or key != str(o.get("id")):
                raise InputError("{}: order key {} does not match its id".format(where, key))
        orders = list(orders.values())
    if not isinstance(orders, list) or not orders:
        raise InputError("no orders in {}".format(where))
    by_id = {}
    for o in orders:
        oid = o.get("id") if isinstance(o, dict) else None
        if type(oid) is not int or not 0 < oid <= MAX_ID or not isinstance(o.get("tag"), str):
            raise InputError("{}: an order without a positive integer id and a text tag: {}".format(
                where, str(o)[:80]))
        if oid in by_id:
            raise InputError("{}: order {} twice".format(where, oid))
        by_id[oid] = o
    listed = _one(body, ("orderEvents", "OrderEvents"), where)
    if listed is not None:
        if not isinstance(listed, list):
            raise InputError("{}: orderEvents is not a list".format(where))
        attached = {}
        for e in listed:
            oid = e.get("orderId") if isinstance(e, dict) else None
            if type(oid) is not int or type(e.get("orderEventId")) is not int:
                raise InputError("{}: an order event without an integer orderId and orderEventId".format(where))
            if oid not in by_id:
                raise InputError("{}: an event for order {}, which is not listed".format(where, oid))
            if "events" in by_id[oid]:
                raise InputError("{}: order {} has events of its own and listed apart".format(where, oid))
            attached.setdefault(oid, []).append(e)
        for oid, events in attached.items():
            if len({e["orderEventId"] for e in events}) != len(events):
                raise InputError("{}: order {} has an event twice".format(where, oid))
            by_id[oid] = dict(by_id[oid], events=sorted(events, key=lambda e: e["orderEventId"]))
    for oid, o in by_id.items():
        events = o.get("events")
        if not isinstance(events, list) or not events or not all(isinstance(e, dict) for e in events):
            raise InputError("{}: order {} has no events (cmd/parity reads its fills from them)".format(where, oid))
        for e in events:
            # cmd/parity reads an event without a numeric fillQuantity as
            # fills unknown: a bad download, refused here as an input error.
            q = e.get("fillQuantity")
            if isinstance(q, bool) or not isinstance(q, (int, float)):
                raise InputError("{}: order {} has an event without a numeric fillQuantity".format(where, oid))
    return [by_id[k] for k in sorted(by_id)]


def _statistic(body, name, where):
    stats = body.get("runtimeStatistics")
    value = stats.get(name) if isinstance(stats, dict) else None
    if not isinstance(value, str) or not value.strip():
        raise InputError("{}: no {} reading".format(where, name))
    return value


def _lost(reading, where):
    """The IRA records the run never sent (momentum/parity_export.py
    stat): exactly one lost= count, a whole number."""
    found = _LOST.findall(reading)
    if len(found) != 1 or not found[0].isdigit():
        raise InputError("{}: IraParity {!r} has no single lost= count".format(where, reading))
    return int(found[0])


def go_build_command(binary):
    env = dict(os.environ, GOMAXPROCS="3", GOFLAGS="-p=2")
    return ["go", "build", "-o", binary, "./cmd/parity"], env


def _go_build(binary):
    cmd, env = go_build_command(binary)
    p = subprocess.run(cmd, cwd=ROOT, env=env, capture_output=True, text=True, timeout=BUILD_TIMEOUT)
    return p.returncode, p.stdout + p.stderr


class GoRunner:
    """Runs cmd/parity, built once into a temporary folder that close()
    removes. Built rather than "go run", which reports the tool's exit 2
    (cannot compare) as its own exit 1, a FAIL. A build or run that fails,
    stalls or cannot start answers exit 2 with why."""

    def __init__(self, build=_go_build, run_timeout=RUN_TIMEOUT):
        self.build, self.run_timeout = build, run_timeout
        self.folder, self.binary, self.broken = None, None, None

    def __call__(self, args):
        if self.broken is not None:
            return 2, self.broken
        if self.binary is None:
            try:
                self.folder = self.folder or tempfile.TemporaryDirectory(prefix="parity-892-")
                binary = os.path.join(self.folder.name, "parity")
                status, output = self.build(binary)
            except subprocess.TimeoutExpired:
                status, output = 2, "timed out after {} s".format(BUILD_TIMEOUT)
            except (OSError, subprocess.SubprocessError) as e:
                status, output = 2, str(e)
            if status != 0:
                self.broken = "go build ./cmd/parity failed:\n" + output
                return 2, self.broken
            self.binary = binary
        try:
            p = subprocess.run([self.binary] + list(args), cwd=ROOT, capture_output=True, text=True,
                               timeout=self.run_timeout)
        except subprocess.TimeoutExpired:
            return 2, "cmd/parity timed out after {} s".format(self.run_timeout)
        except (OSError, subprocess.SubprocessError) as e:
            return 2, "cmd/parity could not be started: {}".format(e)
        return p.returncode, p.stdout + p.stderr

    def close(self):
        if self.folder is not None:
            self.folder.cleanup()
            self.folder = None


def checks_of(run, report):
    """The run's checks and verdict, read strictly: one checks table, each
    row of this run with seven cells, whole-number counts and a result that
    agrees with them (internal/parity/parity.go Check.Pass), no check twice
    or unknown, and exactly one verdict line, agreeing with the rows.
    Anything else is a report this script cannot trust: InputError."""
    lines = report.splitlines()
    if lines.count(_HEADER) != 1:
        raise InputError("{}: not exactly one checks table in the report".format(run))
    at = lines.index(_HEADER) + 1
    if at >= len(lines) or lines[at] != _RULE:
        raise InputError("{}: the checks table has no rule line".format(run))
    found = {}
    for line in lines[at + 1:]:
        if not line.startswith("|"):
            break
        cells = line.split("|")
        if len(cells) != 9 or cells[-1]:
            raise InputError("{}: a malformed row: {}".format(run, line))
        row_run, name, _, compared, failures, _, result = [x.strip() for x in cells[1:-1]]
        if row_run != run or name not in REQUIRED or name in found or result not in ("PASS", "FAIL") \
                or not compared.isdigit() or not failures.isdigit():
            raise InputError("{}: an unexpected, repeated or malformed row: {}".format(run, line))
        passes = int(failures) == 0 and (int(compared) > 0 or name in MAY_BE_EMPTY)
        if (result == "PASS") != passes:
            raise InputError("{}: a row whose result contradicts its counts: {}".format(run, line))
        found[name] = result
    verdicts = [line for line in lines if "Overall:" in line]
    if len(verdicts) != 1 or not _VERDICT.match(verdicts[0]):
        raise InputError("{}: not exactly one verdict line in the report".format(run))
    verdict = _VERDICT.match(verdicts[0]).group(1)
    if (verdict == "PASS") != all(r == "PASS" for r in found.values()):
        raise InputError("{}: the verdict {} contradicts the checks".format(run, verdict))
    return found, verdict


def _compare_run(run, listing, months, calendar, runner, out):
    """One run's comparison: 0 pass, 1 fail; InputError when it cannot be
    compared or its report cannot be trusted."""
    status, report = runner(["-ira", run + "=" + listing, "-ira-months", run + "=" + months,
                             "-ira-calendar", calendar])
    print(report, file=out)
    if status not in (0, 1):
        raise InputError("{} could not compare (exit {})".format(run, status))
    checks, verdict = checks_of(run, report)
    if (status == 0) != (verdict == "PASS"):
        raise InputError("{}: cmd/parity exited {} with Overall: {}".format(run, status, verdict))
    failed = status != 0
    for name in REQUIRED:
        result = checks.get(name, "MISSING")
        failed = failed or result != "PASS"
        print("{} {} {}".format(run, name, result), file=out)
    return 1 if failed else 0


def _read_all(directory, pairs):
    """Each run's results file, read once: (pair, run, orders, Fundamentals,
    IraParity), so the readings printed are of the orders compared."""
    planned = []
    for p in pairs:
        for run in PAIRS[p]:
            path = os.path.join(directory, run + "_results.json")
            body = _load(path)
            orders = orders_of(body, path)
            fundamentals, ira = _statistic(body, "Fundamentals", path), _statistic(body, "IraParity", path)
            _lost(ira, path)
            planned.append((p, run, orders, fundamentals, ira))
    return planned


def compare(directory, pair, calendar, runner, out):
    """Compare the pair's runs; returns the exit code (see the module
    docstring) and writes the per-check results to out."""
    # Absolute at once: cmd/parity runs at the repository root.
    directory, calendar = os.path.abspath(directory), os.path.abspath(calendar)
    pairs = ["is", "oos"] if pair == "both" else [pair]
    try:
        if not os.path.isfile(calendar):
            raise InputError("missing calendar: {}".format(calendar))
        planned = _read_all(directory, pairs)
    except InputError as e:
        print("INPUT ERROR: {}".format(e), file=out)
        print("Overall: FAIL (input)", file=out)
        return 2
    code = 0
    for p in pairs:
        readings = [(run, f) for q, run, _, f, _ in planned if q == p]
        if len({f for _, f in readings}) != 1:
            # Same-day pairs (runbook, "Ground rules"): differing readings
            # mean the two runs saw different states of QuantConnect's data.
            print("pair {}: FAIL: the two runs have different Fundamentals readings: {}".format(
                p, "; ".join("{} {}".format(r, f) for r, f in readings)), file=out)
            code = 1
    try:
        with tempfile.TemporaryDirectory(prefix="parity-892-work-") as work:
            for p, run, orders, fundamentals, ira in planned:
                code = max(code, _one_run(p, run, orders, fundamentals, ira, work, calendar, runner, out))
    except OSError as e:
        print("INPUT ERROR: {}".format(e), file=out)
        code = 2
    print("Overall: {}".format("PASS" if code == 0 else "FAIL"), file=out)
    return code


def _one_run(p, run, orders, fundamentals, ira, work, calendar, runner, out):
    print("{} Fundamentals {}".format(run, fundamentals), file=out)
    print("{} IraParity {}".format(run, ira), file=out)
    result = 0
    if _lost(ira, run) != 0:
        print("{} lost IRA exports: FAIL".format(run), file=out)
        result = 1
    try:
        listing = os.path.join(work, run + "_orders.json")
        with open(listing, "w") as f:
            json.dump(orders, f)
        months = ",".join("%04d-%02d" % m for m in MONTHS[p])
        result = max(result, _compare_run(run, listing, months, calendar, runner, out))
    except (InputError, OSError) as e:
        print("{}: INPUT ERROR: {}".format(run, e), file=out)
        result = 2
    print("{}: {}".format(run, "PASS" if result == 0 else "FAIL"), file=out)
    return result


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)
    r = sub.add_parser("render")
    r.add_argument("out", nargs="?", default=DEFAULT_PASTE)
    cp = sub.add_parser("compare")
    cp.add_argument("--pair", choices=("is", "oos", "both"), default="both")
    cp.add_argument("--dir", default=DEFAULT_DIR)
    cp.add_argument("--calendar", default=DEFAULT_CALENDAR)
    a = parser.parse_args(argv)
    if a.command == "render":
        render_all(a.out)
        print("wrote {}".format(a.out))
        return 0
    runner = GoRunner()
    try:
        return compare(a.dir, a.pair, a.calendar, runner, sys.stdout)
    finally:
        runner.close()


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
