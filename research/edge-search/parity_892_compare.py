"""The local steps of the D7-F IRA parity runs
(docs/research/parity-892-runbook.md): the owner runs the four backtests by
hand in QuantConnect's web IDE; this renders what he pastes and compares
what he saves.

    python3 research/edge-search/parity_892_compare.py render [TB3MS.csv [OUT_DIR]]
        writes OUT_DIR/<RUN>/main.py (the rendered template) and
        OUT_DIR/<RUN>/parity_export.py (its helper, copied whole) for each
        of the four runs. OUT_DIR must be outside the repository.

    python3 research/edge-search/parity_892_compare.py compare [--pair is|oos|both]
            [--dir DIR] [--calendar FILE]
        reads DIR/<RUN>_results.json (the IDE's "Download Results" file) for
        each run of the pair, writes its orders as the list cmd/parity
        reads, and runs cmd/parity -ira on the run's planned months
        (build_variants.PARITY_MONTHS_IS or _OOS) under the comparator's
        own thresholds, which this script never sets.

compare prints PASS or FAIL for every check of every run and exits 0 only
when every run passes with ira-plan, ira-scale and ira-sequence present; 1
when any check fails or is missing; 2 when an input is missing, cannot be
read, or the comparator cannot compare it (fail closed). An unfinished D7-F
month that fails ira-plan is a FAIL like any other.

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
ROOT = os.path.normpath(os.path.join(HERE, "..", ".."))
DATA = os.path.expanduser("~/Desktop/Trend_Investing/data")
DEFAULT_DIR = os.path.join(DATA, "parity-892")
DEFAULT_PASTE = os.path.join(DEFAULT_DIR, "paste")
DEFAULT_RATES = os.path.join(DATA, "rates", "TB3MS.csv")
DEFAULT_CALENDAR = os.path.join(DATA, "parity", "sessions_qc_history.json")

#: The same-day pairs: whole shares and D7-F, in-sample, then held out.
PAIRS = {"is": ["IRA_PARITY", "IRA_D7F_PARITY"], "oos": ["OOS_IRA_PARITY", "OOS_IRA_D7F_PARITY"]}
MONTHS = {"is": build_variants.PARITY_MONTHS_IS, "oos": build_variants.PARITY_MONTHS_OOS}
#: The checks a run's report must contain to pass.
REQUIRED = ("ira-plan", "ira-scale", "ira-sequence")
HELPER = os.path.join(HERE, "momentum", "parity_export.py")

_ROW = re.compile(r"^\|\s*([^|]+?)\s*\|\s*([^|]+?)\s*\|.*\|\s*(PASS|FAIL)\s*\|\s*$")


class InputError(Exception):
    """An input that is missing, unreadable or of the wrong shape."""


def _inside_repo(path):
    path = os.path.realpath(path)
    return path == ROOT or path.startswith(ROOT + os.sep)


def render_all(rates_path, out_dir):
    """Render the four runs' main.py from their templates (build_variants)
    and copy the helper beside each."""
    if _inside_repo(out_dir):
        raise SystemExit("refusing to write {} inside the repository: the rendered rates are data".format(out_dir))
    rates = build_variants.prior_month_rates(rates_path)
    for run in PAIRS["is"] + PAIRS["oos"]:
        template, params = build_variants.VARIANTS[run]
        build_variants.check_variant(template, params)
        with open(os.path.join(HERE, template)) as f:
            src = build_variants.render(f.read(), params, rates)
        os.makedirs(os.path.join(out_dir, run), exist_ok=True)
        with open(os.path.join(out_dir, run, "main.py"), "w") as f:
            f.write(src)
        shutil.copyfile(HELPER, os.path.join(out_dir, run, "parity_export.py"))


def _load(path):
    try:
        with open(path) as f:
            return json.load(f)
    except FileNotFoundError:
        raise InputError("missing: {}".format(path))
    except (OSError, ValueError) as e:
        raise InputError("cannot read {}: {}".format(path, e))


def orders_of(path):
    """The run's orders as a list in ID order: a list as saved, or the
    "orders" of a downloaded results file (a map from ID to order)."""
    body = _load(path)
    orders = body
    if isinstance(body, dict):
        orders = body.get("orders", body.get("Orders"))
    if isinstance(orders, dict):
        orders = list(orders.values())
    if not isinstance(orders, list) or not orders:
        raise InputError("no orders in {}".format(path))
    for o in orders:
        if not isinstance(o, dict) or type(o.get("id")) is not int or not isinstance(o.get("tag", ""), str):
            raise InputError("{}: an order without an integer id and a text tag: {}".format(path, str(o)[:80]))
    return sorted(orders, key=lambda o: o["id"])


def _statistic(path, name):
    body = _load(path)
    stats = body.get("runtimeStatistics") if isinstance(body, dict) else None
    return stats.get(name, "not recorded") if isinstance(stats, dict) else "not recorded"


def go_build_command(binary):
    env = dict(os.environ, GOMAXPROCS="3", GOFLAGS="-p=2")
    return ["go", "build", "-o", binary, "./cmd/parity"], env


def _go_build(binary):
    cmd, env = go_build_command(binary)
    p = subprocess.run(cmd, cwd=ROOT, env=env, capture_output=True, text=True)
    return p.returncode, p.stdout + p.stderr


class GoRunner:
    """Runs cmd/parity, built once into a temporary folder. Built rather
    than "go run", which reports the tool's exit 2 (cannot compare) as its
    own exit 1, a FAIL. A failed build answers exit 2 with its output."""

    def __init__(self, build=_go_build):
        self.build, self.binary, self.broken = build, None, None

    def __call__(self, args):
        if self.broken is not None:
            return 2, self.broken
        if self.binary is None:
            binary = os.path.join(tempfile.mkdtemp(prefix="parity-892-"), "parity")
            status, output = self.build(binary)
            if status != 0:
                self.broken = "go build ./cmd/parity failed:\n" + output
                return 2, self.broken
            self.binary = binary
        p = subprocess.run([self.binary] + list(args), cwd=ROOT, capture_output=True, text=True)
        return p.returncode, p.stdout + p.stderr


def _checks(run, report):
    found = {}
    for line in report.splitlines():
        m = _ROW.match(line)
        if m and m.group(1) == run:
            found.setdefault(m.group(2), []).append(m.group(3))
    return found


def compare(directory, pair, calendar, runner, out):
    """Compare the pair's runs; returns the exit code (see the module
    docstring) and writes the per-check results to out."""
    pairs = ["is", "oos"] if pair == "both" else [pair]
    work = os.path.join(directory, "work")
    try:
        if not os.path.isfile(calendar):
            raise InputError("missing calendar: {}".format(calendar))
        planned = []
        for p in pairs:
            for run in PAIRS[p]:
                path = os.path.join(directory, run + "_results.json")
                planned.append((p, run, path, orders_of(path)))
    except InputError as e:
        print("INPUT ERROR: {}".format(e), file=out)
        print("Overall: FAIL (input)", file=out)
        return 2
    os.makedirs(work, exist_ok=True)
    code = 0
    for p, run, path, orders in planned:
        print("{} Fundamentals {}".format(run, _statistic(path, "Fundamentals")), file=out)
        print("{} IraParity {}".format(run, _statistic(path, "IraParity")), file=out)
        listing = os.path.join(work, run + "_orders.json")
        with open(listing, "w") as f:
            json.dump(orders, f)
        months = ",".join("%04d-%02d" % m for m in MONTHS[p])
        status, report = runner(["-ira", run + "=" + listing, "-ira-months", run + "=" + months,
                                 "-ira-calendar", calendar])
        print(report, file=out)
        if status not in (0, 1):
            print("{} could not compare (exit {})".format(run, status), file=out)
            code = 2
            continue
        checks = _checks(run, report)
        failed = status == 1
        for name in sorted(checks):
            result = "FAIL" if "FAIL" in checks[name] else "PASS"
            failed = failed or result == "FAIL"
            print("{} {} {}".format(run, name, result), file=out)
        for name in REQUIRED:
            if name not in checks:
                print("{} {} MISSING".format(run, name), file=out)
                failed = True
        print("{}: {}".format(run, "FAIL" if failed else "PASS"), file=out)
        if failed and code == 0:
            code = 1
    print("Overall: {}".format("PASS" if code == 0 else "FAIL"), file=out)
    return code


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)
    r = sub.add_parser("render")
    r.add_argument("rates", nargs="?", default=DEFAULT_RATES)
    r.add_argument("out", nargs="?", default=DEFAULT_PASTE)
    cp = sub.add_parser("compare")
    cp.add_argument("--pair", choices=("is", "oos", "both"), default="both")
    cp.add_argument("--dir", default=DEFAULT_DIR)
    cp.add_argument("--calendar", default=DEFAULT_CALENDAR)
    a = parser.parse_args(argv)
    if a.command == "render":
        render_all(a.rates, a.out)
        print("wrote {}".format(a.out))
        return 0
    return compare(a.dir, a.pair, a.calendar, GoRunner(), sys.stdout)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
