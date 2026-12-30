"""Mutation testing of the order path: run both testers, report survivors, compare with the baseline.

The order path is the adapter's sending, hard-limit, session-date, retire and
resend rules and its order mapping (adapter/ibkr), and the engine's order planning,
risk release and the Boost and Momentum decision rules (internal/). Go is
mutated by gremlins, Python by mutmut, both pinned (docs/dependency-policy.md,
"Mutation testers"). A survivor is a deliberate break of the code that every
test still passes; docs/manual/mutation-testing.md says how to read the
report and what to do with one.

Writes into the output directory (default .mutation/):
  report.md          every survivor by file and line, and the run's counts;
  survivors.txt      one key per survivor, the form the baseline uses;
  new-survivors.txt  the survivors the baseline does not list (empty when none).

It exits 0 whenever both testers ran, survivors or not: the weekly job
reports, it never fails a build. Standard library only.
"""
import argparse
import ast
import fnmatch
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
HERE = Path(__file__).resolve().parent
BASELINE = HERE / "baseline.txt"
REQUIREMENTS = HERE / "requirements.txt"
SEP = " | "

# The Go packages on the order path, with the files in them that are not:
# Momentum's backtest harness and its price-history reader decide nothing.
GO_TARGETS = [
    ("internal/orderplan", []),
    ("internal/risklimit", []),
    ("internal/targetweight/boost", []),
    ("internal/targetweight/momentum", ["backtest.go", "history.go"]),
    ("internal/targetweight/glide", []),
]

# The adapter's files on the order path (adapter/ibkr).
PY_SOURCES = ["sender.py", "orders.py", "limits.py", "engine_config.py", "relay.py"]
# Every other module of adapter/ibkr, and why it is not mutated. A module in
# neither list fails test_run.py, so a new one is never left out silently. A
# reason that begins "on the send path" marks code an order's sending, or a
# gate on it, depends on. adapter/marketdata is outside this list: its
# nyse_calendar.py gives the sender, the relay and the limit check their
# trading days, and is not mutated.
PY_NOT_COVERED = {
    "__main__.py": "starts cli.py; decides nothing",
    "account.py": "on the send path: assembles the positions and cash snapshot.py reports; not mutated yet",
    "account_keys.py": "a read-only listing command; sends no order",
    "book_basis.py": "dates an account reading; sends no order",
    "cli.py": "reads the configuration and starts the loop; decides no order",
    "config.py": "on the send path: is_paper_account is the paper-only gate sender.py and real_client.py ask; "
        "not mutated yet",
    "connection.py": "on the send path: needs_reconciliation, gateway_clock_fresh and the order ID floor gate sending; "
        "left out for its waits, which make mutants slow",
    "delivery.py": "delivers market data to the engine; sends no order",
    "engine_client.py": "the engine's socket: carries a reply, decides no order",
    "flex.py": "on the send path: order_id_mark.py saves each order ID through its _write_whole; "
        "the rest reads the cash and costs ledgers once a day and sends no order; not mutated yet",
    "ibapi_pin.py": "checks the installed ibapi build before the start; decides no order",
    "incomplete_read.py": "waits and reads again; sends nothing while it waits",
    "json_names.py": "on the send path: its repeated-name refusal binds the engine reply's decision payload to its "
        "hash, so the relay reads the payload the hash names; also reads the Flex ledgers; not mutated yet",
    "late_reading.py": "judges whether a late account reading stands for the close; nothing calls it yet, so it decides no order",
    "loop.py": "on the send path: wires the sender, the limit check and the relay together and decides when they run; "
               "left out for its size and its waits, and the whole-day scenarios that test it are too slow per mutant",
    "maintenance.py": "reads the scheduled interruption windows; sends no order",
    "margin_reading.py": "on the send path: reports Excess Liquidity during the session, and an urgent reading makes the engine sell; "
        "it also holds back a reading that would spend that sale's one attempt; not mutated yet",
    "masking.py": "masks account numbers in text; decides no order",
    "order_id_mark.py": "on the send path: saves each order ID as used before the order is placed, and refuses a start whose saved mark "
        "cannot be read; not mutated yet",
    "outbox_guard.py": "on the send path: refuses a start whose saved margin readings could be redelivered unjudged; "
        "not mutated yet",
    "probe.py": "reads logs after an install; sends no order",
    "quantities.py": "on the send path: converts shares and units for the sender; small, and reached through the covered files' tests, "
        "but its own lines are not mutated",
    "real_client.py": "on the send path: builds ibapi's order and calls placeOrder; not mutated yet",
    "report_versions.py": "on the send path: says which of IBKR's recorded reports a start can read, and refuses the rest; small, and reached "
        "through the covered files' tests, but its own lines are not mutated",
    "reports.py": "turns IBKR's reports into engine inputs after an order is sent; sends no order",
    "snapshot.py": "on the send path: builds the account readings the engine sizes orders from and limits.py checks; "
        "not mutated yet",
    "spelling.py": "on the send path: one stock's name in IBKR's spelling; small, and reached through the covered files' tests, "
        "but its own lines are not mutated",
    "tws.py": "the interface real_client.py implements; holds no rule of its own",
    "urgent_snapshot.py": "on the send path: decides when the extra full snapshot is read that lets the engine make the urgent sale; "
        "not mutated yet",
    "values.py": "on the send path: reads a number as an exact decimal; small, and reached through the covered files' tests, "
        "but its own lines are not mutated",
    "verdict_record.py": "records each send verdict on paper; nothing calls it yet, so it decides no order",
    "wire.py": "on the send path: loads the trading calendar the sender, the relay and the limit check use, the relay's "
        "reader of the engine's log and the table of schema versions; small, and reached through the covered files' tests, but its own lines are not mutated",
}
# The mutants run: all of PY_SOURCES but relay.py, and of relay.py
# only its send, retire and resend rules and its session dates (the rest of
# relay.py reads and records the engine's log, and its mutants would take
# hours). mutmut matches them as fnmatch patterns over its mutant names, which
# name a method by its class: "xǁClassǁ*" is every method of a class, and the
# class's name alone matches nothing.
RELAY_FUNCTIONS = [
    "xǁRelayǁ_settle", "xǁPendingInputǁhandovers", "x_resend_date", "x_resolve", "x__resolve", "x_retire_order",
    "x__finish_retirement", "x__retirements_of", "x__record_at_broker", "x__found_at_broker", "x__last_decided",
    "x__strike_retirements", "x__recorded_retirement", "x__is_retirement", "x__is_queued_retirement",
    "x__queued_retirements", "x__not_a_queued_retirement", "x__orders_retired", "x_retire", "x__session_today",
    "x__yesterdays_session", "x__last_session", "x__order_session", "x__session_date",
    "x__working_session", "x__reported_order", "xǁReleasedSessionsǁ*", "x__released_sessions",
    "x__limit_refusal_recorded",
]
PY_MUTANTS = ["sender.*", "orders.*", "limits.*", "engine_config.*"] + ["relay.{}__mutmut_*".format(f) for f in RELAY_FUNCTIONS]
# The whole-day scenarios build and start the real engine for each test:
# far too slow to run once per mutant. They stay in make check.
PY_EXCLUDED_TESTS = ["test_scenarios.py"]
# Lines that only raise, log or print: mutating their message text is not an
# order-path decision, and the survivors would bury the ones that are.
PY_DO_NOT_MUTATE = [r"^\s*raise\s", r"^\s*(print|log|logger\.\w+|_log\w*)\("]

# The adapter's suites are unittest's, run by mutmut through pytest. pytest's
# log capture formats every record, and a test deliberately logs one that
# cannot be formatted, which unittest never formats.
PYTEST_ARGS = ["-p", "no:logging"]

GO_SURVIVING = {"LIVED": "lived", "NOT COVERED": "not covered"}
# gremlins statuses that say nothing about the tests: each such mutant is
# named in the report so a person can look at it. NOT VIABLE is a mutant
# that did not build. SKIPPED is one gremlins was told not to test (a
# suppression directive in the source, or --diff); an interrupted run writes
# no report.
GO_NO_VERDICT = ("TIMED OUT", "RUN TIMED OUT", "ERRORED", "FLAKY", "SKIPPED", "NOT VIABLE")
# The other statuses a finished run reports. Any status in none of these
# three, RUNNABLE among them, makes the report no evidence.
GO_VERDICT = tuple(GO_SURVIVING) + ("KILLED",)
GO_SCHEMA_VERSION = 1
# gremlins kinds that are on by default and turned off here, because the
# baseline was not recorded with them (docs/manual/mutation-testing.md,
# "Reading the report").
GO_DISABLED = ["--invert-assignments=false", "--invert-bwassign=false", "--remove-self-assignments=false"]
# gremlins 0.10 runs only the tests that reach a mutant's line by default;
# the baseline was recorded with each mutant run against the package's whole
# suite, so that stays (docs/manual/mutation-testing.md, "Reading the report").
GO_WHOLE_SUITE = ["--test-selection=false"]
PY_SURVIVING = {"survived": "lived", "no tests": "not covered"}
# mutmut statuses that are neither killed nor survived: counted, and each
# mutant named in the report so a person can look at it.
PY_UNSETTLED = ("timeout", "suspicious", "skipped", "segfault")
# mutmut statuses that are no result at all: the mutant was never checked,
# or pytest stopped (exit 2, a collection error among its causes). Either
# stops the run, which would otherwise report too few survivors.
PY_UNCHECKED = ("not checked", "check was interrupted by user")
# mutmut's verdict that the tests caught the mutant. Every status the
# pinned mutmut can print is in PY_SURVIVING, PY_UNSETTLED, PY_UNCHECKED or
# here, save "caught by type check", which only a configured type checker
# gives and this driver configures none. Any other status stops the run:
# read as killed, it would hide a survivor and report its baseline line as
# no longer surviving.
PY_KILLED = ("killed",)
# Wall-clock bound on the mutmut install (docs/development.md, "Retried downloads").
MUTMUT_INSTALL_SECONDS = 300


# ---- keys -------------------------------------------------------------------

def normalise(text):
    """One line of source with its whitespace collapsed: the part of a key that survives a re-indent."""
    return " ".join(text.split())


def make_key(path, func, what, text):
    """The baseline key of one survivor: file, function, mutation and line text, never a line number."""
    return SEP.join([path, func or "-", what, normalise(text)])


def dedupe(keys):
    """Suffix each repeat of one key with " #N", N counting from 2, so each survivor has its own key."""
    seen = {}
    out = []
    for key in keys:
        seen[key] = seen.get(key, 0) + 1
        out.append(key if seen[key] == 1 else "{} #{}".format(key, seen[key]))
    return out


def go_func_at(lines, line):
    """The name of the Go function whose body holds the 1-based line, Receiver.Name for a method."""
    for i in range(min(line, len(lines)) - 1, -1, -1):
        m = re.match(r"^func\s+(?:\(\s*\w*\s*\*?(\w+)[^)]*\)\s*)?(\w+)", lines[i])
        if m:
            return "{}.{}".format(m.group(1), m.group(2)) if m.group(1) else m.group(2)
    return None


def py_func_name(mutant):
    """The function a mutmut mutant name mutates: module.x_name__mutmut_3 -> name, xǁClassǁname -> Class.name."""
    name = mutant.split(".", 1)[1]
    name = re.sub(r"__mutmut_\w+$", "", name)
    if name.startswith("xǁ"):
        return ".".join(p for p in name[2:].split("ǁ") if p)
    return name[2:] if name.startswith("x_") else name


# ---- baseline ---------------------------------------------------------------

def read_baseline(text):
    """The baseline's entries: key -> verdict, comments and blanks skipped.

    A verdict is "untriaged", "equivalent: <why no test can tell it apart>",
    or "not-run: <why the tester reports it without running it>".
    """
    entries = {}
    for n, raw in enumerate(text.splitlines(), 1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if SEP not in line:
            raise ValueError("baseline line {}: no verdict".format(n))
        key, verdict = line.rsplit(SEP, 1)
        if not (verdict == "untriaged" or re.match(r"^(equivalent|not-run): \S", verdict)):
            raise ValueError("baseline line {}: verdict must be 'untriaged', 'equivalent: <reason>' or "
                             "'not-run: <reason>'".format(n))
        entries[key] = verdict
    return entries


def unnumbered(key):
    """A key without dedupe's " #N" suffix."""
    return re.sub(r" #\d+$", "", key)


def compare(survivors, baseline, unsettled=()):
    """The survivors the baseline does not list, and the baseline keys that no longer survive.

    unsettled holds the mutants with no verdict, as (name, status, key): no
    test was shown to kill them, so no baseline line with their key, however
    numbered, is reported as no longer surviving.

    A not-run verdict covers only a mutant the tester reported without
    running it: once that mutant runs and lives, it is new.
    """
    current = {s["key"] for s in survivors}
    new = [s for s in survivors if s["key"] not in baseline
           or (baseline[s["key"]].startswith("not-run") and s.get("status") == "lived")]
    kept = {key for _, _, key in unsettled}
    gone = sorted(k for k in baseline if k not in current and unnumbered(k) not in kept)
    return new, gone


# ---- Go: gremlins -------------------------------------------------------------

def line_text(lines, line):
    """The 1-based line of a mutant's file, which check_go_positions has already shown the file has."""
    return lines[line - 1]

def go_survivors(report, package, source_lines):
    """Survivors from one gremlins JSON report: source_lines(file) gives a file's lines.

    The caller must have run check_go_positions on the report with the same
    source_lines, and source_lines must return the very lines that check saw
    (run_go reads each file once), so every mutant's line is in its file.
    """
    out = []
    for f in report.get("files", []):
        path = "{}/{}".format(package, f["file_name"])
        lines = source_lines(path)
        for m in f["mutations"]:
            status = GO_SURVIVING.get(m["status"])
            if not status:
                continue
            text = line_text(lines, m["line"])
            out.append({"path": path, "line": m["line"], "status": status, "func": go_func_at(lines, m["line"]),
                        "what": "{}@{}".format(m["type"], m["column"]), "text": text})
    return out


def go_no_verdict(report, package, source_lines):
    """The mutants of one gremlins JSON report with a status in GO_NO_VERDICT, as (name, status, key).

    The caller must have run check_go_positions on the report with the same
    source_lines, and source_lines must return the very lines that check saw
    (run_go reads each file once), so every mutant's line is in its file.
    """
    out = []
    for f in report.get("files", []):
        path = "{}/{}".format(package, f["file_name"])
        lines = source_lines(path)
        for m in f["mutations"]:
            if m["status"] not in GO_NO_VERDICT:
                continue
            what = "{}@{}".format(m["type"], m["column"])
            text = line_text(lines, m["line"])
            out.append(("{}:{} {}".format(path, m["line"], what), m["status"],
                        make_key(path, go_func_at(lines, m["line"]), what, text)))
    return out


def check_go_report(report, name):
    """Stop the run (SystemExit) when a gremlins JSON report is no evidence about the tests.

    That is a report that is no JSON object, a schema this driver does not
    read, a run that never showed the unmutated tests passing, a report with
    no list of files, a file or mutation record missing a field or holding
    the wrong type, or a mutant whose status is neither a verdict nor a
    known absence of one.
    """
    def refuse(why):
        raise SystemExit("gremlins report {} refused: {}".format(name, why))

    def require(record, what, fields):
        if not isinstance(record, dict):
            refuse("it has {} that is no object".format(what))
        for field, kind in fields:
            value = record.get(field)
            # An exact type: bool passes for int otherwise. Lines and columns count from 1.
            if type(value) is not kind or (kind is int and value < 1) or (kind is str and not value):
                refuse("{} has a missing or invalid {}: {!r}".format(what, field, value))

    if not isinstance(report, dict):
        refuse("it is no JSON object")
    if type(report.get("schema_version")) is not int or report["schema_version"] != GO_SCHEMA_VERSION:
        refuse("schema_version is {!r}, not {}".format(report.get("schema_version"), GO_SCHEMA_VERSION))
    if report.get("baseline_verified") is not True:
        refuse("baseline_verified is not true: the unmutated tests were not shown to pass")
    if not isinstance(report.get("files"), list):
        refuse("it has no list of files")
    for f in report["files"]:
        require(f, "a file", [("file_name", str), ("mutations", list)])
        for m in f["mutations"]:
            require(m, "a mutation", [("type", str), ("status", str), ("line", int), ("column", int)])
            if m["status"] not in GO_VERDICT + GO_NO_VERDICT:
                refuse("a mutant in {} has status {}".format(f["file_name"], m["status"]))


def go_source_lines(root, name, path):
    """The lines of a Go file a gremlins report names, split as Go counts them.

    Go starts a line only at LF, so a U+2028 in a comment is no break here
    either (str.splitlines would make it one) and a CR before the LF is
    dropped. Every part of path must be spelled as on disk: on a
    case-insensitive disk A.go opens a.go under another baseline key, so a
    report naming it is refused (SystemExit) like a file that is not there.
    """
    here = root
    for part in path.split("/"):
        if not here.is_dir() or part not in os.listdir(here):
            raise SystemExit("gremlins report {} refused: {} is not a file of the checkout as spelled".format(name, path))
        here = here / part
    return [line[:-1] if line.endswith("\r") else line for line in here.read_bytes().decode("utf-8").split("\n")]


def check_go_positions(report, name, package, source_lines):
    """Stop the run (SystemExit) when a mutant of a checked report is not on a real source position.

    Every record counts, whatever its status: a KILLED record on a line its
    file lacks is no evidence either. file_name must be a plain path inside
    the package (no "." or ".." part, no empty part, not absolute), since
    ./a.go reads the same file under another baseline key. The line must be
    one the file has and the column, a 1-based byte offset as Go counts
    token positions, must fall inside that line.
    """
    def refuse(why):
        raise SystemExit("gremlins report {} refused: {}".format(name, why))

    for f in report["files"]:
        file_name = f["file_name"]
        parts = file_name.split("/")
        if "\\" in file_name or any(part in ("", ".", "..") for part in parts):
            refuse("file_name {!r} is not a plain path inside {}".format(file_name, package))
        path = "{}/{}".format(package, file_name)
        lines = source_lines(path)
        for m in f["mutations"]:
            if m["line"] > len(lines):
                refuse("{} has no line {}".format(path, m["line"]))
            if m["column"] > len(lines[m["line"] - 1].encode()):
                refuse("{} line {} has no column {}".format(path, m["line"], m["column"]))


def message_only(survivor):
    """A Go arithmetic mutant on a line that builds an error or a message: it changes only wording.

    The Go side of PY_DO_NOT_MUTATE: gremlins cannot be told to skip a line,
    so such survivors are counted in the report but kept out of the
    baseline. Only a mutation inside the call's parentheses counts; a
    condition, or arithmetic elsewhere on the same line, never does.
    """
    kind, _, column = survivor["what"].partition("@")
    if kind not in ("ARITHMETIC_BASE", "INVERT_NEGATIVES") or not column.isdigit():
        return False
    text, at = survivor["text"], int(column) - 1
    for call in re.finditer(r"\b(fmt\.Errorf|fmt\.Sprintf|errors\.New)\(", text):
        depth, end, quote, i = 0, len(text), None, call.end() - 1
        while i < len(text):
            c = text[i]
            if quote:
                # Inside a "..." string or a '...' rune a backslash escapes
                # the next character; a `...` raw string has no escapes.
                if c == "\\" and quote != "`":
                    i += 1
                elif c == quote:
                    quote = None
            elif c in "\"'`":
                quote = c
            elif c in "()":
                depth += 1 if c == "(" else -1
                if depth == 0:
                    end = i
                    break
            i += 1
        if call.end() <= at < end:
            return True
    return False


def go_command(package, excluded, workers, target):
    """The gremlins command that mutates one package and writes its JSON report to target."""
    cmd = ["go", "tool", "gremlins", "unleash", "--silent", "--invert-logical"] + GO_DISABLED + GO_WHOLE_SUITE
    cmd += ["--workers", str(workers), "--timeout-coefficient", "50", "--output", str(target)]
    for name in excluded:
        cmd += ["--exclude-files", re.escape(name) + "$"]
    return cmd + ["./" + package]


def run_go(out, workers, log, baseline):
    survivors, counts, others = [], {}, []
    (out / "gremlins.log").write_text("")
    for package, excluded in GO_TARGETS:
        target = out / ("go-" + package.replace("/", "-") + ".json")
        cmd = go_command(package, excluded, workers, target)
        # A report left by an earlier run must not stand in for this one's.
        target.unlink(missing_ok=True)
        log("gremlins: " + package)
        with open(out / "gremlins.log", "a") as output:
            subprocess.run(cmd, cwd=ROOT, check=True, stdout=output, stderr=subprocess.STDOUT)
        report = json.loads(target.read_text())
        # One read per file: the position check and the verdicts must see the
        # same lines, so a file changed mid-run cannot pass the check and then
        # be read past its end.
        read = {}
        def source_lines(p, name=target.name, read=read):
            if p not in read:
                read[p] = go_source_lines(ROOT, name, p)
            return read[p]

        check_go_report(report, target.name)
        check_go_positions(report, target.name, package, source_lines)
        # gremlins succeeds with nothing in scope, which would read as every
        # baseline entry of the package no longer surviving.
        if not any(f["mutations"] for f in report["files"]) and any(
                os.path.dirname(key.split(SEP)[0]) == package for key in baseline):
            raise SystemExit("gremlins report {} refused: no mutant in {}, which the baseline has entries for".format(
                target.name, package))
        for f in report["files"]:
            for m in f["mutations"]:
                counts[m["status"]] = counts.get(m["status"], 0) + 1
        survivors += go_survivors(report, package, source_lines)
        others += go_no_verdict(report, package, source_lines)
    return survivors, counts, others


# ---- Python: mutmut -----------------------------------------------------------

def mutmut_config(sources, also_copy, tests):
    """The setup.cfg [mutmut] section for the work copy."""
    def block(name, values):
        return "{}=\n{}\n".format(name, "".join("    {}\n".format(v) for v in values))
    return ("[mutmut]\n" + block("source_paths", sources) + block("also_copy", also_copy)
            + block("pytest_add_cli_args_test_selection", tests) + block("do_not_mutate_patterns", PY_DO_NOT_MUTATE)
            + block("pytest_add_cli_args", PYTEST_ARGS)
            # A mutant that makes a relay test wait (a lock, a close timeout)
            # holds a worker until mutmut's timeout; at its default of fifteen
            # times the tests' own time the run takes hours. A timed-out
            # mutant counts as caught: it changed what the tests saw.
            + "timeout_multiplier=5\n")


def in_scope(mutant):
    """Whether a mutmut mutant name is one of PY_MUTANTS."""
    return any(fnmatch.fnmatchcase(mutant, p) for p in PY_MUTANTS)


def without_mutants(patterns, results):
    """The patterns that match no mutant in mutmut's results."""
    return [p for p in patterns if not any(fnmatch.fnmatchcase(m, p) for m, _ in results)]


def require_complete(results):
    """Stop the run (SystemExit) when mutmut's results leave part of the order path unchecked.

    Otherwise the report would show too few survivors. A status outside the
    known ones (PY_KILLED's comment) stops it too, whatever its mutant. A
    pattern can match no mutant while its function still exists: mutmut
    skips a function with any decorator but a single staticmethod or
    classmethod. A class or whole-file pattern still passes when only some of its functions are
    skipped, as orders.py's partially_filled property is.
    """
    known = tuple(PY_SURVIVING) + PY_UNSETTLED + PY_UNCHECKED + PY_KILLED
    strange = ["{}: {}".format(m, status) for m, status in results if status not in known]
    if strange:
        raise SystemExit("mutmut reported {} mutant(s) with a status this driver does not read: {}".format(
            len(strange), ", ".join(strange)))
    missing = unchecked(results)
    if missing:
        raise SystemExit("mutmut left {} mutant(s) on the order path not checked: {}".format(
            len(missing), ", ".join(missing)))
    empty = without_mutants(PY_MUTANTS, results)
    if empty:
        raise SystemExit("mutmut made no mutant for {} listed pattern(s): {}".format(len(empty), ", ".join(empty)))


def mangled_names(source):
    """Every function and method of a Python source as mutmut names it: x_name, xǁClassǁname."""
    names = []
    for name in def_lines(source):
        owner, _, function = name.rpartition(".")
        names.append("xǁ{}ǁ{}".format(owner, function) if owner else "x_" + function)
    return names


def unmatched(patterns, source):
    """The patterns (RELAY_FUNCTIONS' form) that name no function or method of a Python source.

    mutmut ignores a pattern that matches nothing, so a renamed function
    would otherwise stop being mutated with no sign of it.
    """
    names = mangled_names(source)
    return [p for p in patterns if not any(fnmatch.fnmatchcase(n, p) for n in names)]


def order_path_tests(files, sources, excluded):
    """The test files (name -> text) that import a mutated module, as tests/<name>, sorted.

    The adapter's other suites cannot catch a mutant in these files, and some
    of them need the repository's own layout, which mutmut's copy lacks.
    """
    modules = "|".join(re.escape(s[:-3]) for s in sources)
    imports = re.compile(r"^\s*(from\s+({0})\s+import\b|import\s+({0})\b)".format(modules), re.MULTILINE)
    return sorted("tests/" + name for name, text in files.items() if name not in excluded and imports.search(text))


def unchecked(results):
    """The in-scope mutants mutmut has no result for (PY_UNCHECKED): a run that did not finish."""
    return [m for m, status in results if status in PY_UNCHECKED and in_scope(m)]


def parse_results(text):
    """mutmut results' lines "    module.x_f__mutmut_3: survived" as (name, status).

    The pinned mutmut prints no other line, so any other non-blank line,
    a mutant with no status among them, stops the run (SystemExit). Dropped,
    its mutant would read as never made.
    """
    out = []
    for line in text.splitlines():
        if not line.strip():
            continue
        m = re.match(r"^\s+(\S+__mutmut_\d+): (.+)$", line)
        if not m:
            raise SystemExit("mutmut results holds a line this driver cannot read: {!r}".format(line))
        out.append((m.group(1), m.group(2).strip()))
    return out


def mutant_line(mutated_lines, spans, mutant, def_line):
    """The original file's line a mutant changes, and the changed line as mutated.

    spans maps a mutant's function to its 1-based line range in the mutated
    file; the original function is <name>__mutmut_orig. def_line is the
    original file's line of that function's def.
    """
    local = mutant.split(".", 1)[1]
    orig = re.sub(r"__mutmut_\d+$", "__mutmut_orig", local)
    a0, a1 = spans[orig]
    b0, b1 = spans[local]
    a, b = mutated_lines[a0 - 1:a1], mutated_lines[b0 - 1:b1]
    start = next((i for i, t in enumerate(a) if re.match(r"\s*(async\s+)?def\s", t)), 0)

    def unmangled(text):
        # The def line names the copy (x_f__mutmut_orig, x_f__mutmut_7); the
        # number shifts as mutants are added, so it never enters a key.
        return re.sub(r"__mutmut_(\d+|orig)\b", "", text)
    for i in range(start, max(len(a), len(b))):
        x = a[i] if i < len(a) else ""
        y = b[i] if i < len(b) else ""
        if unmangled(x) != unmangled(y):
            return def_line + i - start, unmangled(y)
    return def_line, unmangled(b[start]) if start < len(b) else ""


def def_lines(source):
    """Each function's def line in a Python source: name or Class.name -> line."""
    out = {}

    def visit(node, prefix):
        for child in ast.iter_child_nodes(node):
            if isinstance(child, (ast.FunctionDef, ast.AsyncFunctionDef)):
                out.setdefault(prefix + child.name, child.lineno)
            elif isinstance(child, ast.ClassDef):
                visit(child, prefix + child.name + ".")
    visit(ast.parse(source), "")
    return out


WORKSPACE_MARKER = ".mutation-workspace"


def claim_workspace(out):
    """Mark out as this tool's when the tool is the one making it, or stop the run (SystemExit).

    The run deletes and rebuilds out/venv and out/py, so it must never do
    that to a directory of someone else's. The marker is written only when
    out does not exist yet or exists empty; a non-empty directory without
    the marker is left unclaimed and refused here, and the delete paths
    refuse it again (refuse_unowned), whatever it holds by then.
    """
    marker = out / WORKSPACE_MARKER
    if marker.exists():
        return
    if not out.exists() or not any(out.iterdir()):
        out.mkdir(parents=True, exist_ok=True)
        marker.write_text("made by scripts/mutation/run.py; its venv and py directories are rebuilt\n")
        return
    refuse_unowned(out)


def refuse_unowned(out):
    """Stop the run (SystemExit) when out is a non-empty directory without the workspace marker: its contents are not this tool's to delete."""
    if (out / WORKSPACE_MARKER).exists() or not out.is_dir() or not any(out.iterdir()):
        return
    raise SystemExit("{} holds files not created by this tool (no {} file); refusing to delete anything in it. "
                     "Choose another --out, or empty it yourself.".format(out, WORKSPACE_MARKER))


def venv_python(out, python, log):
    """A virtual environment with the pinned mutmut, rebuilt when requirements.txt changes."""
    venv = out / "venv"
    stamp = venv / "requirements.sha256"
    want = hashlib.sha256(REQUIREMENTS.read_bytes()).hexdigest()
    if not (stamp.exists() and stamp.read_text().strip() == want):
        refuse_unowned(out)
        shutil.rmtree(venv, ignore_errors=True)
        log("mutmut: creating its environment with " + python)
        subprocess.run([python, "-m", "venv", str(venv)], check=True)
        # The install, pip's retries included, has the same five-minute
        # deadline as the Ruff install (docs/development.md, "Retried
        # downloads"). Past it pip is killed and the run stops; no stamp is
        # written, so the next run rebuilds the environment.
        try:
            subprocess.run([str(venv / "bin" / "python"), "-m", "pip", "install", "--quiet", "--retries", "5", "--require-hashes",
                            "--only-binary", ":all:", "--no-deps", "-r", str(REQUIREMENTS)],
                           check=True, timeout=MUTMUT_INSTALL_SECONDS)
        except subprocess.TimeoutExpired:
            raise SystemExit("mutmut install did not finish within {} s; stopped".format(MUTMUT_INSTALL_SECONDS))
        stamp.write_text(want + "\n")
    return venv / "bin"


def run_py(out, workers, python, log):
    refuse_unowned(out)
    bin_dir = venv_python(out, python, log)
    work = out / "py" / "ibkr"
    shutil.rmtree(work.parent, ignore_errors=True)
    src = ROOT / "adapter" / "ibkr"
    shutil.copytree(src, work, ignore=shutil.ignore_patterns("__pycache__", ".pytest_cache"))
    # wire.py loads ../marketdata beside its own file; mutmut's copy of it lives in mutants/.
    (work / "marketdata").symlink_to(ROOT / "adapter" / "marketdata")
    # Tests that read the repository (deploy/etc, ...) find it three levels
    # above their own file; from mutants/tests that is the work copy's parent.
    for entry in ROOT.iterdir():
        if entry.name not in (".git", ".mutation", work.name):
            (work.parent / entry.name).symlink_to(entry)
    also_copy = sorted(p.name for p in work.glob("*.py") if p.name not in PY_SOURCES)
    tests = order_path_tests({p.name: p.read_text() for p in (work / "tests").glob("test_*.py")}, PY_SOURCES,
                             PY_EXCLUDED_TESTS)
    (work / "setup.cfg").write_text(mutmut_config(PY_SOURCES, also_copy, tests))
    log("mutmut: " + ", ".join(PY_SOURCES) + " (its output: " + str(out / "mutmut.log") + ")")
    with open(out / "mutmut.log", "w") as output:
        subprocess.run([str(bin_dir / "mutmut"), "run", "--max-children", str(workers)] + PY_MUTANTS, cwd=work,
                       check=True, stdout=output, stderr=subprocess.STDOUT)
    results = subprocess.run([str(bin_dir / "mutmut"), "results", "--all", "true"], cwd=work, check=True,
                             capture_output=True, text=True).stdout
    pairs = parse_results(results)
    require_complete(pairs)
    counts, survivors, others, cache = {}, [], [], {}
    for mutant, status in pairs:
        if not in_scope(mutant):
            continue
        counts[status] = counts.get(status, 0) + 1
        kind = PY_SURVIVING.get(status)
        if not kind and status not in PY_UNSETTLED:
            continue
        module = mutant.split(".", 1)[0]
        if module not in cache:
            mutated = (work / "mutants" / (module + ".py")).read_text().splitlines()
            spans = json.loads((work / "mutants" / (module + ".py.spans")).read_text())["spans"]
            cache[module] = (mutated, spans, def_lines((src / (module + ".py")).read_text()))
        mutated, spans, defs = cache[module]
        func = py_func_name(mutant)
        line, text = mutant_line(mutated, spans, mutant, defs.get(func, 0))
        path = "adapter/ibkr/{}.py".format(module)
        if kind:
            survivors.append({"path": path, "line": line, "status": kind, "func": func, "what": "mutmut",
                              "text": text})
        else:
            others.append((mutant, status, make_key(path, func, "mutmut", text)))
    return survivors, counts, others


# ---- report -------------------------------------------------------------------

def assign_keys(survivors):
    survivors.sort(key=lambda s: (s["path"], s["line"], s["what"], s["text"]))
    keys = dedupe([make_key(s["path"], s["func"], s["what"], s["text"]) for s in survivors])
    for s, k in zip(survivors, keys):
        s["key"] = k
    return survivors


def render(survivors, new, gone, baseline, counts, elapsed, others=()):
    lines = ["# Mutation testing: the order path", "",
             "Run time: {:.0f} minutes. Survivors: {} ({} not in the baseline; {} baseline entries no longer survive)."
             .format(elapsed / 60, len(survivors), len(new), len(gone)), "",
             "| Tester | Status | Mutants |", "| --- | --- | --- |"]
    for tester in sorted(counts):
        for status, n in sorted(counts[tester].items()):
            lines.append("| {} | {} | {} |".format(tester, status, n))
    lines += ["", "## New survivors (not in the baseline)", ""]
    lines += ["- `{}:{}` {} — `{}`".format(s["path"], s["line"], s["status"], s["key"]) for s in new] or ["None."]
    lines += ["", "## Baseline entries that no longer survive (remove them from the baseline)", ""]
    lines += ["- `{}`".format(k) for k in gone] or ["None."]
    lines += ["", "## Mutants with no verdict, or suspicious, skipped or crashed", ""]
    for m, status, key in others:
        kept = ["`{}`".format(k) for k in baseline if unnumbered(k) == key]
        keep = " (keep its baseline line: {})".format(", ".join(kept)) if kept else ""
        lines.append("- `{}`: {}{}".format(m, status, keep))
    if not others:
        lines.append("None.")
    lines += ["", "## Every survivor, by file and line", ""]
    path = None
    for s in survivors:
        if s["path"] != path:
            path = s["path"]
            lines += ["", "### " + path, ""]
        verdict = baseline.get(s["key"], "NEW")
        lines.append("- line {} ({}, {}, {}): `{}` — {}".format(s["line"], s["func"], s["what"], s["status"],
                                                                 normalise(s["text"]), verdict))
    return "\n".join(lines) + "\n"


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("--out", default=str(ROOT / ".mutation"))
    p.add_argument("--workers", type=int, default=int(os.environ.get("MUTATION_WORKERS", "4")))
    p.add_argument("--python", default=os.environ.get("MUTATION_PYTHON", "python3"),
                   help="the interpreter mutmut's environment is made from (Python 3.12, as on the server)")
    p.add_argument("--only", choices=["go", "python"])
    args = p.parse_args(argv)
    out = Path(args.out).resolve()
    claim_workspace(out)
    started = time.monotonic()

    def log(msg):
        print("[{:5.0f}s] {}".format(time.monotonic() - started, msg), flush=True)

    baseline = read_baseline(BASELINE.read_text())
    survivors, counts, others = [], {}, []
    if args.only in (None, "go"):
        s, c, others = run_go(out, args.workers, log, baseline)
        c["survived, message only (kept out of the baseline)"] = sum(1 for x in s if message_only(x))
        survivors += [x for x in s if not message_only(x)]
        counts["gremlins (Go)"] = c
    if args.only in (None, "python"):
        s, c, unsettled = run_py(out, args.workers, args.python, log)
        others += unsettled
        survivors += s
        counts["mutmut (Python)"] = c
    assign_keys(survivors)
    if args.only:
        prefix = "internal/" if args.only == "go" else "adapter/"
        baseline = {k: v for k, v in baseline.items() if k.startswith(prefix)}
    new, gone = compare(survivors, baseline, others)
    elapsed = time.monotonic() - started
    (out / "report.md").write_text(render(survivors, new, gone, baseline, counts, elapsed, others))
    (out / "survivors.txt").write_text("".join("{}\t{}:{}\t{}\n".format(s["key"], s["path"], s["line"], s["status"])
                                               for s in survivors))
    (out / "new-survivors.txt").write_text("".join("{}:{} {}\n".format(s["path"], s["line"], s["key"]) for s in new))
    log("done: {} survivors, {} new, {} gone; report in {}".format(len(survivors), len(new), len(gone),
                                                                  out / "report.md"))
    return 0


if __name__ == "__main__":
    sys.exit(main())
