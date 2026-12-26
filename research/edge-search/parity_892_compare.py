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

compare prints cmd/parity's report and PASS or FAIL for every run, and
exits 0 only when every run passes. The verdict is cmd/parity's own: a run
passes only when cmd/parity exits 0, its report has exactly one line
**Overall: PASS** and no line naming Overall otherwise, and the word FAIL
appears nowhere in it; the run's IraParity statistic says lost=0 and a
logged count equal to the IRAPARITY1 carriers in the download; every
exported month's execution settings (delay, rebalance band, price band,
fee allowance, and for D7-F its sizing) and the IraParity delay are the
variant's (build_variants.VARIANTS over the template's defaults); and the
two runs of each pair report the same Fundamentals reading and the same
date in DIR/runs.txt, the two pairs on different dates (the runbook's
same-day pairs). It exits 1 when any
of these does not hold; 2 when an input is missing, unreadable or of the
wrong shape (DIR/runs.txt missing, a line not in its form, a run missing,
listed twice or not Completed, a backtest ID twice in any case, a results
file without its backtestId or naming another backtest, an IRA record that is not one JSON object, an order without
events, an event not of its order or twice, a duplicate key in any case or
a non-ASCII key at any level, a
Fundamentals or IraParity reading not in the exact form the template
writes, a NaN or Infinity constant), the checkout has any local change
(untracked files, ignored Go sources, assume-unchanged or skip-worktree
entries included) before or after the build, or HEAD moves during it (the
report records the commit compared), the caller sets GOFLAGS or
GOEXPERIMENT or go env -json reports GOFLAGS, GOEXPERIMENT, GOTOOLCHAIN,
CGO_ENABLED, GOAMD64, GOARM64, GOARCH, GOOS, GOROOT or GOFIPS140 other
than its default (GOROOT: other than the go binary's own root), or the Go toolchain
line (version, GOROOT, GOOS, GOARCH) differs after the build from before
it, or the comparator
cannot be built, run or read, or exits other than 0 or 1 (fail closed,
AGENTS.md rule 5's fail-closed states). render exits 2 rather than write
through a symlink, inside the repository (in any letter case of its
name on a case-insensitive volume) or over a file already rendered,
and then writes no file at all. An unfinished D7-F month that
fails ira-plan is a FAIL like any other.

Every row of cmd/parity's checks table is read (checks_table): the table
must be there once, in its exact form, with the run's IRA checks each once
and in cmd/parity's order, each row's result following from its counts, and
every row a PASS; anything else is exit 2 (a row that fails, exit 1). Each
order's fills are reconciled with its quantity and final status
(check_fills): a Filled order's fills are its whole quantity, no order fills
more than its quantity or against its direction, any other order's fills
fall short of it, and only a status that can follow a part fill
(PartiallyFilled, Canceled, CancelPending, UpdateSubmitted) has any; anything
else is exit 2, naming the order.

A PASS here is provisional (the runbook, Step 5): it is cmd/parity's PASS
plus these format checks.

Run it from anywhere; cmd/parity is built at the repository root with
GOMAXPROCS=3 and GOFLAGS=-p=2, the shared machine's limits, and GOWORK=off.
"""
import argparse
import ast
import datetime
import functools
import io
import json
import math
import os
import re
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
HELPER = os.path.join(HERE, "momentum", "parity_export.py")
BUILD_TIMEOUT, RUN_TIMEOUT = 900, 600
MAX_ID = 2 ** 63 - 1

#: The verdict line cmd/parity writes for a pass (internal/parity/parity.go
#: Markdown), matched whole.
_PASS_LINE = "**Overall: PASS**"
#: The runtime statistics exactly as the IRA template writes them
#: (momentum/ira_parity_log.py, its end of algorithm; momentum/parity_export.py
#: stat): ASCII decimal counts without leading zeros, single spaces, nothing
#: before or after. Anything else is refused, never parsed loosely.
_COUNT = r"(0|[1-9][0-9]{0,17})"
_FUNDAMENTALS = re.compile(r"reads={0} hits={0}".format(_COUNT))
_IRA_PARITY = re.compile(r"delay={0} logged={0} bytes={0} dummies={0} lost={0}".format(_COUNT))
#: The prefix of an IRA export's order tag (momentum/parity_export.py).
_IRA_PREFIX = "IRAPARITY1 "
#: A line of the day's record of the runs (runbook, Step 4): the date, the
#: run, its backtest ID and its status, single spaces, nothing else.
_RUN_LINE = re.compile(r"([0-9]{4}-[0-9]{2}-[0-9]{2}) ([A-Z0-9_]+) ([0-9A-Za-z]{8,64}) ([A-Za-z]+)")
RUNS_FILE = "runs.txt"
#: The only status a compared run may have (runbook, Step 3).
_COMPLETED = "Completed"
#: The pass line, naming what it does not yet cover (runbook, Step 5).
PASS_LINE = "Overall: PASS (provisional: cmd/parity PASS plus format checks; see the runbook, Step 5)"


class InputError(Exception):
    """An input that is missing, unreadable or of the wrong shape, or a
    comparator that cannot be built, run or read: exit 2."""


def _inside_repo(path):
    path, root = os.path.realpath(path), os.path.realpath(ROOT)
    if path == root or path.startswith(root + os.sep):
        return True
    # A case-insensitive volume (the Mac's) names the checkout in any
    # letter case: an existing folder on the path that is the checkout
    # itself (os.path.samefile) puts the path inside it.
    while True:
        try:
            if os.path.samefile(path, root):
                return True
        except OSError:
            pass
        parent = os.path.dirname(path)
        if parent == path:
            return False
        path = parent


def _refuse(why):
    print(why, file=sys.stderr)
    raise SystemExit(2)


def _safe_target(path):
    # The rendered files are data: never inside the repository, and never
    # through an existing symlink that could lead a write there.
    if os.path.islink(path) or _inside_repo(path):
        _refuse("refusing to write {}: a symlink, or inside the repository".format(path))


def render_all(out_dir):
    """Render the four runs' main.py from their templates (build_variants)
    and copy the helper beside each. The IRA template carries no T-bill
    table, so none is read; a template that did would be refused. Every
    run is rendered and every target checked before any file is written,
    and any error while writing (a file that appeared after the check, a
    full disk, an encoding error, an interrupt) removes the files this
    render wrote, naming any it could not remove, and refuses with exit 2
    (an interrupt propagates after the cleanup): an earlier file is never
    replaced, and no mixture of new and earlier files is
    left (runbook, "Ground rules": never overwrite)."""
    _safe_target(out_dir)
    with open(HELPER) as g:
        helper = g.read()
    planned = []
    for run in PAIRS["is"] + PAIRS["oos"]:
        template, params = build_variants.VARIANTS[run]
        build_variants.check_variant(template, params)
        with open(os.path.join(HERE, template)) as f:
            text = f.read()
        if build_variants.PLACEHOLDER in text:
            _refuse("{} needs a rate table; this script renders none".format(template))
        folder = os.path.join(out_dir, run)
        _safe_target(folder)
        for name, body in (("main.py", build_variants.render(text, params, {})), ("parity_export.py", helper)):
            path = os.path.join(folder, name)
            _safe_target(path)
            # A file already rendered may be the one pasted into a run: never
            # replace it unseen.
            if os.path.lexists(path):
                _refuse("refusing to overwrite {}: render into a new folder".format(path))
            planned.append((folder, path, body))
    written = []
    try:
        for folder, path, body in planned:
            os.makedirs(folder, exist_ok=True)
            with open(path, "x", encoding="utf-8") as f:
                written.append(path)
                f.write(body)
    except BaseException as e:
        stuck = []
        for done in written:
            try:
                os.remove(done)
            except OSError:
                stuck.append(done)
        kept = "nothing from this render was kept" if not stuck else "kept: {}".format(", ".join(stuck))
        if not isinstance(e, Exception):
            if stuck:
                print(kept, file=sys.stderr)
            raise
        if isinstance(e, FileExistsError) and e.filename == path:
            _refuse("refusing to overwrite {}: it appeared while rendering; render into a new folder ({})".format(path, kept))
        _refuse("could not render ({}); {}".format(e, kept))


def _no_duplicates(pairs):
    # Last-value-wins decoding would drop the earlier evidence unseen, and
    # Go's encoding/json matches field names regardless of case, so keys
    # are compared case-folded, in every object at every level. Any
    # non-ASCII key is refused outright: Go's and Python's case folding are
    # defined differently (Python's full casefold maps U+00DF to "ss", Go's
    # simple folding does not) and can diverge between Unicode versions, so
    # such a key's duplicate status cannot be judged the same way on both
    # sides (fail closed, AGENTS.md rule 5). The key is shown escaped (!a)
    # so an ASCII-only output stream can print it.
    out, seen = {}, set()
    for k, v in pairs:
        if not k.isascii():
            raise ValueError("non-ASCII key {!a} (only ASCII field names are read)".format(k))
        if k.casefold() in seen:
            raise ValueError("duplicate key {!r}".format(k))
        seen.add(k.casefold())
        out[k] = v
    return out


def _no_constant(name):
    # Python reads NaN and Infinity, which are not JSON and which Go's
    # encoding/json refuses: refused here too, never compared.
    raise ValueError("{} is not a JSON number".format(name))


def _load(path):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f, object_pairs_hook=_no_duplicates, parse_constant=_no_constant)
    except FileNotFoundError:
        raise InputError("missing: {}".format(path))
    except (OSError, ValueError) as e:
        raise InputError("cannot read {}: {}".format(path, e))


#: What _one answers for a field that is absent, unlike one present as null.
ABSENT = object()


def _one(body, name, where, absent=None):
    # Any ASCII letter case, as Go's encoding/json matches field names. A
    # non-ASCII name that only Unicode folding makes this one (a ligature,
    # the Kelvin or long s sign) is refused, never read nor ignored; the
    # refusal happens at load, in _no_duplicates, and this check is kept
    # as a second guard. Go's
    # encoding/json would read the Kelvin and long s spellings as this
    # field; refusing them is deliberately stricter than Go (fail closed,
    # AGENTS.md rule 5).
    lookalike = [k for k in body if not k.isascii() and k.casefold() == name.casefold()]
    if lookalike:
        raise InputError("{}: field {!a} is not an ASCII spelling of {}".format(where, lookalike[0], name))
    present = [k for k in body if k.isascii() and k.lower() == name.lower()]
    if len(present) > 1:
        raise InputError("{}: both {} and {}".format(where, *present[:2]))
    return body[present[0]] if present else absent


def _events(oid, events, where):
    """One order's events, checked and put in orderEventId order; the same
    for events nested in the order and events listed apart. Each names this
    order in orderId, has an integer orderEventId of its own and a numeric
    fillQuantity: cmd/parity reads an event without one as fills unknown, a
    bad download, refused here as an input error."""
    if not isinstance(events, list) or not events or not all(isinstance(e, dict) for e in events):
        raise InputError("{}: order {} has no events (cmd/parity reads its fills from them)".format(where, oid))
    for e in events:
        if e.get("orderId") != oid or type(e.get("orderId")) is not int:
            raise InputError("{}: order {} has an event whose orderId is not {}".format(where, oid, oid))
        if type(e.get("orderEventId")) is not int:
            raise InputError("{}: order {} has an event without an integer orderEventId".format(where, oid))
        q = e.get("fillQuantity")
        if isinstance(q, bool) or not isinstance(q, (int, float)):
            raise InputError("{}: order {} has an event without a numeric fillQuantity".format(where, oid))
    if len({e["orderEventId"] for e in events}) != len(events):
        raise InputError("{}: order {} has an event twice".format(where, oid))
    return sorted(events, key=lambda e: e["orderEventId"])


#: QuantConnect's OrderStatus values (LEAN's Orders/OrderTypes.cs; the
#: Filled, Canceled, Invalid and CancelPending values cmd/parity names,
#: internal/parity/ira.go): any other number is refused.
_FILLED = 3
_STATUSES = {0: "New", 1: "Submitted", 2: "PartiallyFilled", _FILLED: "Filled", 5: "Canceled", 6: "None",
             7: "Invalid", 8: "CancelPending", 9: "UpdateSubmitted"}
#: The statuses an order that has filled part of its quantity can end in:
#: partly filled, or cancelled (or its cancel or an update pending) after a
#: part filled. New, Submitted, None and Invalid orders have filled nothing.
_PART_FILLED = {2, 5, 8, 9}


def _finite(x):
    """True when x reads as a finite float. A JSON integer too large for a
    float (OverflowError), NaN or an infinity is not a share quantity, and is
    refused as an input error rather than left to crash the run."""
    try:
        return math.isfinite(float(x))
    except (OverflowError, TypeError, ValueError):
        return False


def check_fills(orders, where):
    """Reconcile each order's fills with its quantity and final status, as
    cmd/parity reads them (internal/parity/ira.go DecodeOrders: quantity and
    status from the order, the shares filled the sum of its events'
    fillQuantity): the quantity a nonzero number; the status one of
    QuantConnect's (_STATUSES); every fill in the quantity's direction or
    zero; the shares filled no more than the quantity; a Filled order's
    fills its whole quantity; any other order's fills short of it, and none
    at all unless its status can follow a part fill (_PART_FILLED). Equal
    within 1e-9 of a share per share ordered, so fractional fills that sum
    in floating point are read as they add up. Any other order is an
    InputError naming it: a download whose fills contradict its orders is
    not evidence (fail closed, AGENTS.md rule 5)."""
    for o in orders:
        oid = o["id"]
        q, status = _one(o, "quantity", where, ABSENT), _one(o, "status", where, ABSENT)
        if isinstance(q, bool) or not isinstance(q, (int, float)) or not _finite(q) or q == 0:
            raise InputError("{}: order {} has no nonzero numeric quantity".format(where, oid))
        q = float(q)
        if type(status) is not int or status not in _STATUSES:
            raise InputError("{}: order {} has status {!a}, not one of QuantConnect's".format(where, oid, status))
        fills = [e["fillQuantity"] for e in o["events"]]
        if not all(_finite(f) for f in fills):
            raise InputError("{}: order {} has a fill quantity that is not a finite number".format(where, oid))
        fills = [float(f) for f in fills]
        if any(f * q < 0 for f in fills):
            raise InputError("{}: order {} has a fill against its quantity {}'s direction".format(where, oid, q))
        filled, want, tol = sum(abs(f) for f in fills), abs(q), 1e-9 * max(1.0, abs(q))
        name = _STATUSES[status]
        if filled > want + tol:
            raise InputError("{}: order {} filled {} shares, more than its quantity {}".format(where, oid, filled, q))
        if status == _FILLED and filled < want - tol:
            raise InputError("{}: order {} is Filled but its fills total {} of its quantity {}".format(
                where, oid, filled, q))
        if status != _FILLED and filled >= want - tol:
            raise InputError("{}: order {} filled its quantity {} but its status is {}, not Filled".format(
                where, oid, q, name))
        if status not in _PART_FILLED and status != _FILLED and filled != 0:
            raise InputError("{}: order {} filled {} shares but its status is {}".format(where, oid, filled, name))


def orders_of(body, where):
    """The run's orders, in ID order, each with its events: cmd/parity's
    DecodeOrders (internal/parity/ira.go) reads fills and cancel times only
    from an order's events, so an order without them is refused rather than
    compared as unfilled. Events come either nested in every order or listed
    apart for every order (orderEvents, LEAN's order events), never both in
    one file; either way each order's are checked alike (_events)."""
    if not isinstance(body, dict):
        raise InputError("{}: not a results file".format(where))
    orders = _one(body, "orders", where)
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
                where, ascii(o)[:80]))
        if oid in by_id:
            raise InputError("{}: order {} twice".format(where, oid))
        by_id[oid] = o
    # Present as null is present: refused below, never read as absent.
    listed = _one(body, "orderEvents", where, ABSENT)
    if listed is not ABSENT:
        if not isinstance(listed, list) or not all(isinstance(e, dict) for e in listed):
            raise InputError("{}: orderEvents is not a list of events".format(where))
        # Case-folded, as Go's encoding/json matches field names.
        if any(k.casefold() == "events" for o in by_id.values() for k in o):
            raise InputError("{}: events both nested in orders and listed apart".format(where))
        attached = {}
        for e in listed:
            oid = e.get("orderId")
            if type(oid) is not int or oid not in by_id:
                raise InputError("{}: an event for order {!a}, which is not listed".format(where, oid))
            attached.setdefault(oid, []).append(e)
        by_id = {oid: dict(o, events=attached.get(oid)) for oid, o in by_id.items()}
    return [dict(by_id[oid], events=_events(oid, by_id[oid].get("events"), where)) for oid in sorted(by_id)]


def _statistic(body, name, form, where):
    """The runtime statistic name, matched whole against form, with its
    counts; anything else is an InputError."""
    stats = body.get("runtimeStatistics")
    value = stats.get(name) if isinstance(stats, dict) else None
    if not isinstance(value, str):
        raise InputError("{}: no {} reading".format(where, name))
    m = form.fullmatch(value)
    if m is None:
        raise InputError("{}: {} {!a} is not in the form the template writes".format(where, name, value))
    return value, [int(x) for x in m.groups()]


def ira_records(orders, where):
    """The IRA export records the orders carry (one per IRAPARITY1 tag), each
    decoded as _load decodes a file: a record that is not one JSON object,
    or has a key twice in any case, is an InputError."""
    records = []
    for o in orders:
        if o["tag"].startswith(_IRA_PREFIX):
            try:
                record = json.loads(o["tag"][len(_IRA_PREFIX):], object_pairs_hook=_no_duplicates,
                                    parse_constant=_no_constant)
            except ValueError as e:
                raise InputError("{}: order {}'s IRA record cannot be read: {}".format(where, o["id"], e))
            if not isinstance(record, dict):
                raise InputError("{}: order {}'s IRA record is not an object".format(where, o["id"]))
            # The template writes ASCII field names only. _no_duplicates
            # already refused any other name when the record was decoded
            # above; this check is kept as a second guard.
            odd = [k for k in record if not k.isascii()]
            if odd:
                raise InputError("{}: order {}'s IRA record has a non-ASCII field {!a}".format(where, o["id"], odd[0]))
            records.append(record)
    return records


#: The D7-F sizing fields of a record (momentum/parity_export.py,
#: _d7f_fields) and the variant settings they record.
_D7F_FIELDS = {"share_quantity": "SHARE_QUANTITY", "fractional_increment": "FRACTIONAL_INCREMENT",
               "cash_buffer_fraction": "CASH_BUFFER_FRACTION", "rounding_slack": "ROUNDING_SLACK"}
_EXEC_FIELDS = {"delay": "EXEC_DELAY", "band": "REBALANCE_BAND", "price_band": "PRICE_BAND",
                "max_fees": "MAX_FEES"}


def expected_settings(run):
    """The execution settings every IRA record of run must carry: the
    variant's parameters (build_variants.VARIANTS) over the template's own
    class defaults, the rebalance band included; the D7-F fields only for a
    D7-F run."""
    template, params = build_variants.VARIANTS[run]
    try:
        with open(os.path.join(HERE, template)) as f:
            text = f.read()
    except (OSError, ValueError) as e:
        raise InputError("cannot read {}: {}".format(template, e))
    defaults = {}
    for name in sorted(set(_EXEC_FIELDS.values()) | set(_D7F_FIELDS.values())):
        m = re.search(r"^    {} = ([^#\n]+)".format(name), text, re.M)
        if m is None:
            raise InputError("{}: no default for {}".format(template, name))
        try:
            defaults[name] = ast.literal_eval(m.group(1).strip())
        except (ValueError, SyntaxError, TypeError, MemoryError, RecursionError) as e:
            raise InputError("{}: the default of {} is not a literal: {}".format(template, name, e))
    value = lambda name: params.get(name, defaults[name])
    want = {k: value(v) for k, v in _EXEC_FIELDS.items()}
    if value("SHARE_QUANTITY") == "fractional":
        want.update({k: value(v) for k, v in _D7F_FIELDS.items()})
    return want


def settings_differ(records, want):
    """Why a record's execution settings are not want (a field missing, of
    another type or another value; a D7-F field on a whole-share run), or
    None when every record matches. A record names the settings its month
    was planned under, and the comparison is of the variant named only
    (the parity chapter, "The one rule: no mismatch is ever excused"; ADR
    0026, D7-F and its amendment of 2026-10-31 for the D7-F fields).
    Field names are matched in any ASCII letter case, as Go's encoding/json
    reads them (keys are unique case-folded, and a non-ASCII name is refused
    at load, both in _no_duplicates; ira_records re-checks as a second
    guard)."""
    for record in records:
        record = {k.lower(): v for k, v in record.items()}
        for k, v in want.items():
            got = record.get(k)
            if type(got) is bool or got is None or type(got) is not type(v) and not (
                    isinstance(v, float) and type(got) is int) or got != v:
                return "month {!a} has {}={!a}, the variant {!r}".format(record.get("month"), k, got, v)
        extra = sorted(k for k in _D7F_FIELDS if k in record and k not in want)
        if extra:
            return "month {!a} has D7-F fields {} on a whole-share run".format(record.get("month"), ", ".join(extra))
    return None


def read_runs(directory, runs):
    """The day's record of the runs (RUNS_FILE; runbook, Step 4): {run:
    (date, backtest ID, status)} for runs. An InputError when the file is
    missing or unreadable, a line is not in its exact form, names an
    unknown run or one twice, a date is not a real date, two runs share a
    backtest ID, one of runs is missing, or one did not complete."""
    path = os.path.join(directory, RUNS_FILE)
    try:
        with open(path, encoding="utf-8") as f:
            text = f.read()
    except FileNotFoundError:
        raise InputError("missing: {} (the runs' backtest IDs, status and date)".format(path))
    except (OSError, ValueError) as e:
        raise InputError("cannot read {}: {}".format(path, e))
    known, found, ids = set(PAIRS["is"] + PAIRS["oos"]), {}, set()
    for line in text.splitlines():
        if not line.strip():
            continue
        m = _RUN_LINE.fullmatch(line)
        if m is None:
            raise InputError("{}: not in the form 'DATE RUN BACKTEST_ID STATUS': {!a}".format(path, line))
        date, run, backtest, status = m.groups()
        try:
            datetime.date.fromisoformat(date)
        except ValueError:
            raise InputError("{}: {} is not a date".format(path, date))
        if run not in known or run in found:
            raise InputError("{}: run {} unknown or listed twice".format(path, run))
        if backtest.casefold() in ids:
            raise InputError("{}: backtest {} listed twice (in any letter case)".format(path, backtest))
        found[run] = (date, backtest, status)
        ids.add(backtest.casefold())
    for run in runs:
        if run not in found:
            raise InputError("{}: no line for {}".format(path, run))
        if found[run][2] != _COMPLETED:
            raise InputError("{}: {} has status {}, not {}".format(path, run, found[run][2], _COMPLETED))
    return {run: found[run] for run in runs}


def go_build_command(binary):
    # GOWORK=off: no go.work that the environment or a parent folder
    # selects is read, so the build is of the checked-out module alone.
    env = dict(os.environ, GOMAXPROCS="3", GOFLAGS="-p=2", GOWORK="off")
    return ["go", "build", "-o", binary, "./cmd/parity"], env


def _go_build(binary):
    cmd, env = go_build_command(binary)
    p = subprocess.run(cmd, cwd=ROOT, env=env, capture_output=True, text=True,
                       encoding="utf-8", errors="backslashreplace", timeout=BUILD_TIMEOUT)
    return p.returncode, p.stdout + p.stderr


class GoRunner:
    """Runs cmd/parity, built once into a temporary folder that close()
    removes. Built rather than "go run", which reports the tool's exit 2
    (cannot compare) as its own exit 1, a FAIL. A build or run that fails,
    stalls or cannot start answers exit 2 with why. after_build, when given,
    runs once the build succeeds and raises InputError when the source
    built is not the source recorded (exit 2 likewise)."""

    def __init__(self, build=_go_build, run_timeout=RUN_TIMEOUT, after_build=None):
        self.build, self.run_timeout, self.after_build = build, run_timeout, after_build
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
            if self.after_build is not None:
                try:
                    self.after_build()
                except InputError as e:
                    self.broken = "the source built is not the source recorded: {}".format(e)
                    return 2, self.broken
            self.binary = binary
        try:
            p = subprocess.run([self.binary] + list(args), cwd=ROOT, capture_output=True, text=True,
                               encoding="utf-8", errors="backslashreplace", timeout=self.run_timeout)
        except subprocess.TimeoutExpired:
            return 2, "cmd/parity timed out after {} s".format(self.run_timeout)
        except (OSError, subprocess.SubprocessError) as e:
            return 2, "cmd/parity could not be started: {}".format(e)
        return p.returncode, p.stdout + p.stderr

    def close(self):
        if self.folder is not None:
            self.folder.cleanup()
            self.folder = None


#: The checks table cmd/parity writes (internal/parity/parity.go Markdown):
#: its header and rule lines, matched whole, and the checks of one IRA run
#: in the order CompareIRA writes them (internal/parity/ira.go), the
#: differences check last.
_TABLE_HEADER = "| Run | Check | Threshold | Compared | Failures | Max difference | Result |"
_TABLE_RULE = "| --- | --- | --- | --- | --- | --- | --- |"
_IRA_CHECKS = ("ira-months", "ira-export", "ira-plan", "ira-scale", "ira-orders", "ira-sequence", "differences")
#: Only the differences check may compare nothing and pass (parity.go,
#: differencesCheck: MayBeEmpty; Check.Pass).
_MAY_BE_EMPTY = {"differences"}
#: A row: run and check, the threshold (any text), the counts as Go's %d
#: writes them, the largest difference, and PASS or FAIL.
_TABLE_ROW = re.compile(r"\| ([A-Z0-9_]+) \| ([a-z-]+) \| (.+) \| (0|[1-9][0-9]*) \| (0|[1-9][0-9]*) \| "
                        r"([^|]+) \| (PASS|FAIL) \|")


def checks_table(run, report):
    """The rows of the checks table in run's report, as (check, compared,
    failures, result): an InputError when the table is missing or written
    twice, a row is not in cmd/parity's form or its result does not follow
    from its counts (Check.Pass: no failures, and something compared unless
    the check may be empty), or the rows are not run's IRA checks, each once
    and in order. The rows end at the first blank line."""
    lines = report.splitlines()
    starts = [i for i, line in enumerate(lines) if line == _TABLE_HEADER]
    if len(starts) != 1:
        raise InputError("{}: the report has {} checks tables, not one".format(run, len(starts)))
    i = starts[0] + 1
    if i >= len(lines) or lines[i] != _TABLE_RULE:
        raise InputError("{}: the checks table has no rule line under its header".format(run))
    rows = []
    for line in lines[i + 1:]:
        if line == "":
            break
        m = _TABLE_ROW.fullmatch(line)
        if m is None:
            raise InputError("{}: a checks table row is not in cmd/parity's form: {!a}".format(run, line[:120]))
        row_run, check, _, compared, failures, _, result = m.groups()
        if row_run != run:
            raise InputError("{}: the checks table has a row of run {}".format(run, row_run))
        compared, failures = int(compared), int(failures)
        if (result == "PASS") != (failures == 0 and (compared > 0 or check in _MAY_BE_EMPTY)):
            raise InputError("{}: checks table row {} says {} with {} compared and {} failures".format(
                run, check, result, compared, failures))
        rows.append((check, compared, failures, result))
    else:
        raise InputError("{}: the checks table is not ended by a blank line".format(run))
    if tuple(r[0] for r in rows) != _IRA_CHECKS:
        raise InputError("{}: the checks table has checks {}, not cmd/parity's {}".format(
            run, ", ".join(r[0] for r in rows) or "none", ", ".join(_IRA_CHECKS)))
    return rows


def passed(status, report, rows):
    """cmd/parity's own verdict, read strictly: a pass only when it exited
    0, its report has exactly one line naming Overall and that line is
    **Overall: PASS**, FAIL appears nowhere in the report, and every row
    of its checks table (checks_table) is a PASS."""
    verdicts = [line for line in report.splitlines() if "Overall" in line]
    return (status == 0 and verdicts == [_PASS_LINE] and "FAIL" not in report
            and all(r[3] == "PASS" for r in rows))


def _compare_run(run, listing, months, calendar, runner, out):
    """One run's comparison: 0 pass, 1 fail; InputError when cmd/parity
    could not compare (any exit but 0 or 1)."""
    status, report = runner(["-ira", run + "=" + listing, "-ira-months", run + "=" + months,
                             "-ira-calendar", calendar])
    # The report echoes values read from the download (order tags, months);
    # escaped so an ASCII-only stream cannot turn exit 2 into a traceback.
    print(report.encode("ascii", "backslashreplace").decode("ascii"), file=out)
    if status not in (0, 1):
        raise InputError("{} could not compare (exit {})".format(run, status))
    rows = checks_table(run, report)
    return 0 if passed(status, report, rows) else 1


def _read_all(directory, pairs):
    """Each run's results file, read once: (pair, run, orders, Fundamentals,
    IraParity, its lost count, its record of the run, why its settings
    differ from the variant's or None, its IRA export carriers), so the
    readings printed are of the orders compared."""
    provenance = read_runs(directory, [run for p in pairs for run in PAIRS[p]])
    planned = []
    for p in pairs:
        for run in PAIRS[p]:
            path = os.path.join(directory, run + "_results.json")
            body = _load(path)
            orders = orders_of(body, path)
            check_fills(orders, path)
            # A results file that names its backtest names the one recorded.
            # Required: without it nothing binds this file to the run
            # recorded, and an earlier download could pass as this run.
            named = _one(body, "backtestId", path)
            if not isinstance(named, str) or not named:
                raise InputError("{}: no backtestId (the file cannot be bound to its run)".format(path))
            if named != provenance[run][1]:
                raise InputError("{}: backtest {!a}, not the {} recorded".format(path, named, provenance[run][1]))
            records = ira_records(orders, path)
            fundamentals, (reads, hits) = _statistic(body, "Fundamentals", _FUNDAMENTALS, path)
            # A Momentum run reads fundamentals; each read gives at most two
            # hits (momentum/ira_parity_log.py, its fundamentals read).
            if reads == 0 or hits > 2 * reads:
                raise InputError("{}: Fundamentals {!a} is not a possible reading".format(path, fundamentals))
            ira, counts = _statistic(body, "IraParity", _IRA_PARITY, path)
            want = expected_settings(run)
            differ = settings_differ(records, want)
            if differ is None and counts[0] != want["delay"]:
                differ = "IraParity delay={}, the variant {}".format(counts[0], want["delay"])
            planned.append((p, run, orders, fundamentals, ira, counts, provenance[run], differ, len(records)))
    return planned


def _git(args):
    p = subprocess.run(["git"] + list(args), cwd=ROOT, capture_output=True, text=True,
                       encoding="utf-8", errors="backslashreplace", timeout=60)
    return p.returncode, p.stdout + p.stderr


#: Files go build reads that git status does not show when ignored.
_GO_INPUTS = re.compile(r"(^|/)(go\.mod|go\.sum|go\.work(\.sum)?|[^/]*\.go)$")
#: Caller settings that would change what go build compiles; refused rather
#: than cleared, so the run that is recorded is the one the operator set up.
_GO_ENV = ("GOFLAGS", "GOEXPERIMENT")
#: Settings that change the compiled code however they are set (the shell,
#: go env -w); refused when go reports any other than its default. GOROOT
#: is one: it selects the compiler and standard library, and its default is
#: the root of the go binary run, which go reports when GOROOT is not set.
#: GOFIPS140 is another: it selects a frozen copy of Go's crypto module, and
#: go reports its default ("off") when it is not set.
_GO_SETTINGS = ("GOFLAGS", "GOEXPERIMENT", "GOTOOLCHAIN", "CGO_ENABLED", "GOAMD64", "GOARM64",
                "GOARCH", "GOOS", "GOROOT", "GOFIPS140")


def source_check(out, git=_git, environ=None, go=None, version=None):
    """The commit source_state returns; see it."""
    return source_state(out, git=git, environ=environ, go=go, version=version)[0]


def source_state(out, git=_git, environ=None, go=None, version=None):
    """Records and returns the commit cmd/parity is built from and the Go
    toolchain line that builds it, as (commit, toolchain); an
    InputError when git cannot say, the tree has any local change (untracked
    files included), an ignored file go build would read (a .go file,
    go.mod, go.sum, go.work), an index entry marked assume-unchanged or
    skip-worktree, the caller sets GOFLAGS or GOEXPERIMENT, or go env -json
    reports any of _GO_SETTINGS other than its default, or go cannot name
    its version. The report also records the Go version, GOOS/GOARCH and GOROOT, so the
    compiler is part of the evidence; a GOROOT other than the go binary's own
    default is refused like the other settings. The report
    would then name a commit that is not the code compared, and the record
    of a run must be the evidence itself (AGENTS.md rule 6; the runbook,
    "Step 5"). The whole tree is checked: the build compiles packages beyond
    cmd/parity and internal/parity, and go.mod. The Go settings are refused,
    not cleared: refusing is the stricter."""
    environ = os.environ if environ is None else environ
    set_env = [name for name in _GO_ENV if environ.get(name)]
    if set_env:
        raise InputError("unset {} before comparing: it changes what go build compiles".format(
            " and ".join(set_env)))
    go = functools.partial(_go_settings, environ=environ) if go is None else go
    version = functools.partial(_go_version, environ=environ) if version is None else version
    chosen, default = go(False), go(True)
    odd = [name for name in _GO_SETTINGS if chosen.get(name) != default.get(name)]
    if odd:
        raise InputError("go reports {} other than its default (a shell variable or go env -w): it changes "
                         "what go build compiles".format(" and ".join(odd)))
    toolchain = version()
    try:
        status, sha = git(["rev-parse", "HEAD"])
        changed_status, changed = git(["status", "--porcelain", "--untracked-files=all"])
        if status == 0 and changed_status == 0 and not changed.strip():
            ignored_status, ignored = git(["ls-files", "-z", "--others", "--ignored", "--exclude-standard"])
            tags_status, tags = git(["ls-files", "-z", "-v"])
        else:
            ignored_status, ignored, tags_status, tags = 0, "", 0, ""
    except (OSError, subprocess.SubprocessError) as e:
        raise InputError("git could not be run: {}".format(e))
    if status != 0 or changed_status != 0 or ignored_status != 0 or tags_status != 0:
        raise InputError("git could not read the repository: {}".format((sha + changed + ignored + tags).strip()))
    if changed.strip():
        raise InputError("the repository has local changes:\n" + changed.rstrip())
    go_ignored = [f for f in ignored.split("\0") if _GO_INPUTS.search(f)]
    if go_ignored:
        raise InputError("ignored files go build would read:\n" + "\n".join(go_ignored))
    hidden = [line for line in tags.split("\0") if line[:1].islower() or line[:1] == "S"]
    if hidden:
        raise InputError("index entries marked assume-unchanged or skip-worktree:\n" + "\n".join(hidden))
    sha = sha.strip()
    print("cmd/parity source: commit {}".format(sha), file=out)
    print("cmd/parity toolchain: {}".format(toolchain), file=out)
    return sha, toolchain


def _go_env(names, environ, clean):
    """go env -json of names, read in environ (default os.environ), or, with
    clean, in it without the _GO_SETTINGS and without the go env -w file
    (GOENV=off). The wait is the build's: the first go run may download the
    go.mod toolchain. An InputError when go cannot say."""
    env = dict(os.environ if environ is None else environ)
    # As go_build_command: no go.work selects another toolchain or settings
    # than the build uses.
    env["GOWORK"] = "off"
    if clean:
        for name in _GO_SETTINGS:
            env.pop(name, None)
        env["GOENV"] = "off"
    try:
        p = subprocess.run(["go", "env", "-json"] + list(names), cwd=ROOT, env=env,
                           capture_output=True, text=True, encoding="utf-8", errors="backslashreplace",
                           timeout=BUILD_TIMEOUT)
    except (OSError, subprocess.SubprocessError) as e:
        raise InputError("go could not be run to read its settings: {}".format(e))
    try:
        found = json.loads(p.stdout) if p.returncode == 0 else None
    except ValueError:
        found = None
    if not isinstance(found, dict):
        raise InputError("go env -json could not be read: {}".format((p.stdout + p.stderr).strip()[:200]))
    return found


def _go_settings(clean, environ=None):
    """What go env -json says of the _GO_SETTINGS in environ (default
    os.environ), or, with clean, in an environment without them and without
    the go env -w file: the defaults."""
    return _go_env(_GO_SETTINGS, environ, clean)


def _go_version(environ=None):
    """The Go version, target and GOROOT go env -json reports in environ, as one
    line for the report; an InputError when go cannot say."""
    found = _go_env(("GOVERSION", "GOROOT", "GOOS", "GOARCH"), environ, False)
    names = [found.get(n) for n in ("GOVERSION", "GOROOT", "GOOS", "GOARCH")]
    if not all(isinstance(v, str) and v for v in names):
        raise InputError("go env -json named no GOVERSION, GOROOT, GOOS and GOARCH: {!a}".format(found))
    return "{} {}/{} (GOROOT {})".format(names[0], names[2], names[3], names[1])


def source_unchanged(sha, toolchain, git=_git, environ=None, go=None, version=None):
    """The check of source_state again, after the build: an InputError when
    the tree is no longer clean, a Go setting is no longer its default, HEAD
    is no longer sha or the toolchain line (Go version, GOROOT, GOOS and GOARCH)
    is no longer toolchain, as
    the build may then have compiled code other than the commit recorded, or
    with another compiler than the one recorded."""
    now, now_toolchain = source_state(io.StringIO(), git=git, environ=environ, go=go, version=version)
    if now != sha:
        raise InputError("HEAD changed during the build: {} recorded, {} now".format(sha, now))
    if now_toolchain != toolchain:
        raise InputError("the Go toolchain changed during the build: {} recorded, {} now".format(
            toolchain, now_toolchain))


def compare(directory, pair, calendar, runner, out):
    """Compare the pair's runs; returns the exit code (see the module
    docstring) and writes the per-check results to out."""
    # Resolved at once, through symlinks before any "..": cmd/parity runs at
    # the repository root, and a lexical parent can name other inputs.
    directory, calendar = os.path.realpath(directory), os.path.realpath(calendar)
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
        readings = [(item[1], item[3]) for item in planned if item[0] == p]
        if len({f for _, f in readings}) != 1:
            # Same-day pairs (runbook, "Ground rules"): differing readings
            # mean the two runs saw different states of QuantConnect's data.
            print("pair {}: FAIL: the two runs have different Fundamentals readings: {}".format(
                p, "; ".join("{} {}".format(r, f) for r, f in readings)), file=out)
            code = 1
        days = [(item[1], item[6][0]) for item in planned if item[0] == p]
        if len({d for _, d in days}) != 1:
            # Same-day pairs (runbook, "Ground rules") by the day's record.
            print("pair {}: FAIL: the two runs were not run on the same day: {}".format(
                p, "; ".join("{} {}".format(r, d) for r, d in days)), file=out)
            code = 1
    if len(pairs) == 2:
        # The in-sample pair on one day, the held-out pair on another
        # (runbook, "Ground rules").
        shared = sorted({item[6][0] for item in planned if item[0] == "is"}
                        & {item[6][0] for item in planned if item[0] == "oos"})
        if shared:
            print("pairs is and oos: FAIL: the in-sample and held-out pairs share a date: {}".format(
                ", ".join(shared)), file=out)
            code = 1
    try:
        with tempfile.TemporaryDirectory(prefix="parity-892-work-") as work:
            for item in planned:
                code = max(code, _one_run(*item, work, calendar, runner, out))
    except OSError as e:
        print("INPUT ERROR: {}".format(e), file=out)
        code = 2
    print(PASS_LINE if code == 0 else "Overall: FAIL", file=out)
    return code


def _one_run(p, run, orders, fundamentals, ira, counts, provenance, differ, carriers, work, calendar, runner,
             out):
    print("{} backtest {} {} {}".format(run, provenance[1], provenance[2], provenance[0]), file=out)
    print("{} Fundamentals {}".format(run, fundamentals), file=out)
    print("{} IraParity {}".format(run, ira), file=out)
    result = 0
    # logged counts every export sent; each is one IRAPARITY1 carrier in the
    # download, so any other number means a carrier the download lacks.
    if counts[-1] != 0 or counts[1] != carriers:
        print("{} lost IRA exports: FAIL (lost={}, logged={}, carriers in the download={})".format(
            run, counts[-1], counts[1], carriers), file=out)
        result = 1
    if differ is not None:
        print("{} execution settings: FAIL: {}".format(run, differ), file=out)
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
    try:
        sha, toolchain = source_state(sys.stdout)
    except InputError as e:
        print("INPUT ERROR: {}".format(e))
        print("Overall: FAIL (input)")
        return 2
    runner = GoRunner(after_build=lambda: source_unchanged(sha, toolchain))
    try:
        return compare(a.dir, a.pair, a.calendar, runner, sys.stdout)
    finally:
        runner.close()


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
