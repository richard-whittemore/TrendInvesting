"""Tests for parity_892_compare.py, the local step of the D7-F IRA parity
runs (docs/research/parity-892-runbook.md): rendering the paste files and
comparing the saved QuantConnect results with cmd/parity -ira, failing
closed. The Go comparator is replaced by a stand-in runner; every input is
synthetic. Standard library only.
"""
import io
import json
import os
import re
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import build_variants
import parity_892_compare as c

HERE = os.path.dirname(os.path.abspath(__file__))


_REAL_GO_SETTINGS = c._go_settings
_REAL_GO_VERSION = c._go_version


def setUpModule():
    # The tests of source_check give it their own go; any other caller gets
    # no Go settings read from this machine.
    for name, fake in (("_go_settings", lambda clean, environ=None: {}),
                       ("_go_version", lambda environ=None: "go1.0 (GOROOT /synthetic/go)")):
        patcher = mock.patch.object(c, name, fake)
        patcher.start()
        unittest.addModuleCleanup(patcher.stop)


#: The checks of an IRA run's report, in the order cmd/parity writes them
#: (internal/parity/ira.go CompareIRA, then the differences check).
_CHECKS = ["ira-months", "ira-export", "ira-plan", "ira-scale", "ira-orders", "ira-sequence", "differences"]


def _rows(run, failing=()):
    """The checks table's rows for run, each check passing unless named in
    failing. Synthetic thresholds and counts."""
    return "".join("| {} | {} | t | 3 | {} | 0 | {} |\n".format(
        run, name, 1 if name in failing else 0, "FAIL" if name in failing else "PASS") for name in _CHECKS)


def _report(run, verdict="PASS", rows=None):
    """A report in cmd/parity's shape (internal/parity/parity.go Markdown)."""
    if rows is None:
        rows = _rows(run, () if verdict == "PASS" else ("ira-plan",))
    return "- {}: 3 months\n\n| Run | Check | Threshold | Compared | Failures | Max difference | Result |\n" \
        "| --- | --- | --- | --- | --- | --- | --- |\n{}\n**Overall: {}**\n\nNo differences.\n".format(
            run, rows, verdict)


def _event(order_id, n, status="filled"):
    return {"orderId": order_id, "orderEventId": n, "time": 917989200.0 + n, "status": status,
            "fillQuantity": 1.0 if status == "filled" else 0.0}


def _record(run="IRA_PARITY", **change):
    """An IRAPARITY1 record's execution settings, as the template writes
    them for run (momentum/parity_export.py, _record and _d7f_fields), with
    change applied (None removes a field). Synthetic: no plan values."""
    record = {"month": "2020-01", "delay": 1, "band": 0.25, "price_band": 0.05, "max_fees": 2.0}
    if "D7F" in run:
        record.update({"share_quantity": "fractional", "fractional_increment": "1",
                       "cash_buffer_fraction": 0.01, "rounding_slack": 0.10})
    for k, v in change.items():
        if v is None:
            record.pop(k, None)
        else:
            record[k] = v
    return record


def _orders(run="IRA_PARITY", record=None):
    tag = "IRAPARITY1 " + json.dumps(_record(run) if record is None else record)
    return {"2": {"id": 2, "tag": tag, "quantity": 1.0, "status": 3,
                  "events": [_event(2, 1, "submitted"), _event(2, 2)]},
            "1": {"id": 1, "tag": "IRAORD1 2020-01 buy", "quantity": 1.0, "status": 3,
                  "events": [_event(1, 1, "submitted"), _event(1, 2)]}}


_STATS = {"Fundamentals": "reads=1 hits=2", "IraParity": "delay=1 logged=1 bytes=9 dummies=0 lost=0"}
_LOST_1 = "delay=1 logged=1 bytes=9 dummies=0 lost=1"
#: Synthetic backtest IDs, one per run, as the results files carry them.
_IDS = {run: "{:032x}".format(n + 1)
        for n, run in enumerate(["IRA_PARITY", "IRA_D7F_PARITY", "OOS_IRA_PARITY", "OOS_IRA_D7F_PARITY"])}
#: The day's record of the runs (runbook, Step 4): the in-sample pair on one
#: day, the held-out pair on another.
_RUNS = "".join("{} {} {} Completed\n".format("2020-01-07" if run.startswith("OOS") else "2020-01-06", run, i)
                for run, i in _IDS.items())


class _Runner:
    """Stands in for the cmd/parity binary the script builds: records each
    call and answers with the exit code and report given for the run named
    in it."""

    def __init__(self, answers):
        self.answers, self.calls = answers, []

    def __call__(self, args):
        self.calls.append(args)
        run = [a.split("=", 1)[0] for a in args if "=" in a][0]
        return self.answers[run]


def _passing(pair):
    return _Runner({r: (0, _report(r)) for r in c.PAIRS[pair]})


def _clean_git(sha, status="", ignored="", tags="H go.mod\n", calls=None):
    """A git stand-in for a clean checkout at sha, unless told otherwise."""
    def git(args):
        if calls is not None:
            calls.append(list(args))
        if args[0] == "rev-parse":
            return 0, sha + "\n"
        if args[0] == "status":
            return 0, status
        if args[:2] == ["ls-files", "-z"] and "--others" in args:
            return 0, ignored.replace("\n", "\0")
        if args[:2] == ["ls-files", "-z"] and "-v" in args:
            return 0, tags.replace("\n", "\0")
        raise AssertionError(args)
    return git


def _script(body):
    """A stand-in build: writes a shell script in place of the binary."""
    def build(binary):
        with open(binary, "w") as f:
            f.write("#!/bin/sh\n{}\n".format(body))
        os.chmod(binary, 0o755)
        return 0, ""
    return build


class CompareTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = self.tmp.name
        self.calendar = os.path.join(self.dir, "calendar.json")
        with open(self.calendar, "w") as f:
            json.dump(["2020-01-02"], f)
        self._runs(_RUNS)

    def _runs(self, text, directory=None):
        with open(os.path.join(directory or self.dir, "runs.txt"), "w", encoding="utf-8") as f:
            f.write(text)

    def tearDown(self):
        self.tmp.cleanup()

    def _path(self, run):
        return os.path.join(self.dir, run + "_results.json")

    def _results(self, run, orders=None, stats=None, extra=None):
        body = {"runtimeStatistics": dict(_STATS) if stats is None else stats,
                "orders": _orders(run) if orders is None else orders, "backtestId": _IDS[run]}
        body.update(extra or {})
        with open(self._path(run), "w") as f:
            json.dump(body, f)

    def _raw(self, run, text):
        with open(self._path(run), "w") as f:
            f.write(text)

    def _orders_of(self, run):
        return c.orders_of(c._load(self._path(run)), run)

    def _compare(self, pair, runner):
        out = io.StringIO()
        code = c.compare(self.dir, pair, self.calendar, runner, out)
        return code, out.getvalue()

    def _compare_at(self, directory, pair, runner):
        out = io.StringIO()
        return c.compare(directory, pair, self.calendar, runner, out), out.getvalue()

    def _go(self, runner):
        try:
            return self._compare("is", runner)
        finally:
            runner.close()

    def _pair(self, pair="is"):
        for run in c.PAIRS[pair]:
            self._results(run)

    # The whole pass, and what each run is compared on.

    def test_a_pair_whose_checks_all_pass_exits_zero(self):
        self._pair()
        code, out = self._compare("is", _passing("is"))
        self.assertEqual(code, 0, out)
        self.assertIn("IRA_D7F_PARITY: PASS", out)
        self.assertIn("IRA_PARITY Fundamentals reads=1 hits=2", out)
        self.assertIn("Overall: PASS", out)

    def test_each_run_is_compared_on_its_planned_months_and_the_calendar(self):
        self._pair("oos")
        runner = _passing("oos")
        self._compare("oos", runner)
        months = ",".join("%04d-%02d" % m for m in build_variants.PARITY_MONTHS_OOS)
        args = runner.calls[0]
        self.assertIn("-ira", args)
        self.assertIn("OOS_IRA_PARITY=" + months, args)
        self.assertEqual(args[args.index("-ira-calendar") + 1], os.path.realpath(self.calendar))
        orders = args[args.index("-ira") + 1].split("=", 1)[1]
        self.assertFalse(orders.startswith(self.dir))   # a per-invocation folder, not DIR/work
        self.assertFalse(os.path.exists(orders))        # removed when the comparison ends

    def test_the_listing_is_in_id_order_with_events(self):
        self._pair()
        seen = []

        def runner(args):
            with open(args[args.index("-ira") + 1].split("=", 1)[1]) as f:
                seen.append(json.load(f))
            run = args[1].split("=", 1)[0]
            return 0, _report(run)
        self.assertEqual(self._compare("is", runner)[0], 0)
        self.assertEqual([o["id"] for o in seen[0]], [1, 2])
        self.assertEqual(len(seen[0][0]["events"]), 2)

    def test_relative_paths_are_resolved_before_anything_runs(self):
        # cmd/parity runs at the repository root, not the caller's folder.
        self._pair()
        runner = _passing("is")
        here = os.getcwd()
        os.chdir(os.path.dirname(self.dir))
        try:
            code = c.compare(os.path.basename(self.dir), "is", os.path.join(os.path.basename(self.dir),
                             "calendar.json"), runner, io.StringIO())
        finally:
            os.chdir(here)
        self.assertEqual(code, 0)
        args = runner.calls[0]
        self.assertEqual(args[args.index("-ira-calendar") + 1], os.path.realpath(self.calendar))

    # The verdict is cmd/parity's own.

    def _with_report(self, status, report):
        self._pair()
        runner = _Runner({"IRA_PARITY": (0, _report("IRA_PARITY")), "IRA_D7F_PARITY": (status, report)})
        return self._compare("is", runner)

    def test_a_failing_check_fails_the_run_and_exits_one(self):
        code, out = self._with_report(1, _report("IRA_D7F_PARITY", "FAIL"))
        self.assertEqual(code, 1)
        self.assertIn("IRA_D7F_PARITY: FAIL", out)
        self.assertIn("Overall: FAIL", out)

    def test_a_pass_needs_the_tool_to_exit_zero(self):
        code, out = self._with_report(1, _report("IRA_D7F_PARITY"))
        self.assertEqual(code, 1, out)

    def test_a_fail_anywhere_in_the_report_fails_the_run(self):
        # A failing row after a blank line, apart from the checks table.
        report = _report("IRA_D7F_PARITY").replace(
            "\n**Overall", "\n| IRA_D7F_PARITY | ira-plan | t | 3 | 1 | 0 | FAIL |\n\n**Overall")
        code, out = self._with_report(0, report)
        self.assertEqual(code, 1, out)

    def test_a_pass_needs_exactly_one_canonical_verdict_line(self):
        base = _report("IRA_D7F_PARITY")
        for report in (base.replace("**Overall: PASS**", ""),
                       base + "\n**Overall: PASS**\n",
                       base.replace("**Overall: PASS**", "**Overall: pass**"),
                       base.replace("**Overall: PASS**", "Overall: PASS"),
                       base.replace("**Overall: PASS**", "**Overall: PASS** "),
                       base.replace("**Overall: PASS**", "**Overall: FAIL**")):
            with self.subTest(report=report):
                code, out = self._with_report(0, report)
                self.assertEqual(code, 1, out)

    # The checks table, read row by row (internal/parity/parity.go Markdown;
    # internal/parity/ira.go CompareIRA writes its checks in one order).

    def test_a_pass_needs_every_check_row_present_in_order(self):
        rows = _rows("IRA_D7F_PARITY").splitlines(True)
        for name, table in (("a row missing", "".join(rows[:-1])),
                            ("a row twice", "".join(rows + rows[-1:])),
                            ("rows out of order", "".join([rows[1], rows[0]] + rows[2:])),
                            ("another run's rows", _rows("IRA_PARITY")),
                            ("an unknown check", "".join(rows).replace("ira-scale", "ira-other")),
                            ("no rows", "")):
            with self.subTest(name=name):
                code, out = self._with_report(0, _report("IRA_D7F_PARITY", rows=table))
                self.assertEqual(code, 2, out)
                self.assertIn("checks table", out)

    def test_a_missing_or_malformed_checks_table_is_an_input_error(self):
        base = _report("IRA_D7F_PARITY")
        header = "| Run | Check | Threshold | Compared | Failures | Max difference | Result |\n"
        rule = "| --- | --- | --- | --- | --- | --- | --- |\n"
        for name, report in (("no header", base.replace(header, "")),
                             ("no separator", base.replace(rule, "")),
                             ("header twice", base.replace(header, header + rule + header)),
                             ("a cell missing", base.replace("| ira-plan | t | 3 | 0 | 0 | PASS |",
                                                             "| ira-plan | t | 3 | 0 | PASS |")),
                             ("a count not a number", base.replace("| ira-plan | t | 3 |", "| ira-plan | t | x |")),
                             ("a lower-case result", base.replace("| ira-plan | t | 3 | 0 | 0 | PASS |",
                                                                  "| ira-plan | t | 3 | 0 | 0 | pass |")),
                             ("no blank line after the table", base.replace(
                                 "| differences | t | 3 | 0 | 0 | PASS |\n\n",
                                 "| differences | t | 3 | 0 | 0 | PASS |\n**x**\n\n"))):
            with self.subTest(name=name):
                code, out = self._with_report(0, report)
                self.assertEqual(code, 2, out)
                self.assertIn("checks table", out)

    def test_a_row_whose_result_does_not_follow_from_its_counts_is_an_input_error(self):
        # cmd/parity's Check.Pass: no failures, and something compared
        # unless the check may be empty (only differences may).
        base = _report("IRA_D7F_PARITY")
        for name, report in (("a pass with failures", base.replace("| ira-plan | t | 3 | 0 | 0 | PASS |",
                                                                    "| ira-plan | t | 3 | 1 | 0 | PASS |")),
                             ("a pass that compared nothing", base.replace("| ira-plan | t | 3 | 0 | 0 | PASS |",
                                                                            "| ira-plan | t | 0 | 0 | 0 | PASS |"))):
            with self.subTest(name=name):
                code, out = self._with_report(0, report)
                self.assertEqual(code, 2, out)
                self.assertIn("checks table", out)

    def test_an_empty_differences_check_passes(self):
        report = _report("IRA_D7F_PARITY").replace("| differences | t | 3 |", "| differences | t | 0 |")
        code, out = self._with_report(0, report)
        self.assertEqual(code, 0, out)

    def test_a_threshold_with_its_own_punctuation_is_read(self):
        report = _report("IRA_D7F_PARITY").replace("| ira-scale | t |", "| ira-scale | shares exact; abs <= 1e-09 (x) |")
        code, out = self._with_report(0, report)
        self.assertEqual(code, 0, out)

    def test_a_failing_row_fails_the_run(self):
        for check in _CHECKS:
            with self.subTest(check=check):
                rows = _rows("IRA_D7F_PARITY", (check,))
                code, out = self._with_report(1, _report("IRA_D7F_PARITY", "FAIL", rows=rows))
                self.assertEqual(code, 1, out)

    def test_passed_reads_the_rows_not_only_the_verdict(self):
        # A well-formed FAIL row is refused by passed() itself, even under a
        # PASS verdict line and exit 0.
        report = _report("IRA_D7F_PARITY")
        rows = c.checks_table("IRA_D7F_PARITY", report)
        self.assertTrue(c.passed(0, report, rows))
        failing = [r[:3] + ("FAIL",) + r[4:] for r in rows]
        failing[2] = rows[2]
        self.assertFalse(c.passed(0, report, failing))

    def test_the_tool_unable_to_compare_is_an_input_error(self):
        self._pair()
        runner = _Runner({r: (2, "parity: no tagged order") for r in c.PAIRS["is"]})
        code, out = self._compare("is", runner)
        self.assertEqual(code, 2)
        self.assertIn("could not compare", out)

    # The results file, read strictly.

    def test_a_missing_results_file_is_an_input_error_and_nothing_runs(self):
        self._results("IRA_PARITY")
        runner = _Runner({})
        code, out = self._compare("is", runner)
        self.assertEqual(code, 2)
        self.assertIn("IRA_D7F_PARITY_results.json", out)
        self.assertEqual(runner.calls, [])

    def test_an_unreadable_results_file_is_an_input_error(self):
        self._results("IRA_PARITY")
        self._raw("IRA_D7F_PARITY", "{not json")
        self.assertEqual(self._compare("is", _Runner({}))[0], 2)

    def test_results_without_orders_are_an_input_error(self):
        self._results("IRA_PARITY")
        self._raw("IRA_D7F_PARITY", json.dumps({"runtimeStatistics": _STATS}))
        code, out = self._compare("is", _Runner({}))
        self.assertEqual(code, 2)
        self.assertIn("no orders", out)

    def test_a_bare_list_is_not_a_results_file(self):
        self._raw("IRA_PARITY", json.dumps([{"id": 1, "tag": "a", "events": [_event(1, 1)]}]))
        with self.assertRaises(c.InputError):
            self._orders_of("IRA_PARITY")

    def test_a_duplicate_key_is_an_input_error(self):
        order = json.dumps({"id": 1, "tag": "a", "events": [_event(1, 1)]})
        self._raw("IRA_PARITY", '{"runtimeStatistics": {}, "orders": {"1": %s, "1": %s}}' % (order, order))
        with self.assertRaisesRegex(c.InputError, "duplicate key"):
            c._load(self._path("IRA_PARITY"))

    def test_both_orders_and_Orders_is_an_input_error(self):
        self._results("IRA_PARITY", extra={"Orders": _orders()})
        with self.assertRaisesRegex(c.InputError, "duplicate key"):
            self._orders_of("IRA_PARITY")

    def test_a_case_variant_duplicate_key_at_any_level_is_an_input_error(self):
        # Go's encoding/json matches field names without regard to case, so
        # the later of fillQuantity and FillQuantity would win there unseen.
        event = json.dumps(_event(1, 1))[:-1]
        for order in ('{"id": 1, "ID": 2, "tag": "a", "events": [%s}]}' % event,
                      '{"id": 1, "tag": "a", "Tag": "b", "events": [%s}]}' % event,
                      '{"id": 1, "tag": "a", "events": [%s, "FillQuantity": 0.0}]}' % event):
            with self.subTest(order=order):
                self._raw("IRA_PARITY", '{"runtimeStatistics": {}, "orders": [%s]}' % order)
                with self.assertRaisesRegex(c.InputError, "duplicate key"):
                    c._load(self._path("IRA_PARITY"))

    def test_an_order_key_that_is_not_its_id_is_an_input_error(self):
        self._results("IRA_PARITY", orders={"7": _orders()["1"]})
        with self.assertRaisesRegex(c.InputError, "does not match"):
            self._orders_of("IRA_PARITY")

    def test_order_ids_must_be_positive_unique_and_in_range(self):
        for bad in (0, -1, 2 ** 63, True, "1"):
            with self.subTest(id=bad):
                self._results("IRA_PARITY", orders=[{"id": bad, "tag": "a", "events": [_event(1, 1)]}])
                with self.assertRaises(c.InputError):
                    self._orders_of("IRA_PARITY")
        self._results("IRA_PARITY", orders=[{"id": 1, "tag": "a", "events": [_event(1, 1)]},
                                            {"id": 1, "tag": "b", "events": [_event(1, 2)]}])
        with self.assertRaisesRegex(c.InputError, "twice"):
            self._orders_of("IRA_PARITY")

    def test_a_tag_must_be_present_and_text(self):
        for order in ({"id": 1, "events": [_event(1, 1)]}, {"id": 1, "tag": None, "events": [_event(1, 1)]}):
            with self.subTest(order=order):
                self._results("IRA_PARITY", orders=[order])
                with self.assertRaises(c.InputError):
                    self._orders_of("IRA_PARITY")
        self._results("IRA_PARITY", orders=[{"id": 1, "tag": "", "events": [_event(1, 1)]}])
        self.assertEqual(self._orders_of("IRA_PARITY")[0]["tag"], "")

    def test_an_order_without_events_is_an_input_error_and_nothing_runs(self):
        # cmd/parity reads fills and cancel times only from an order's
        # events; without them a run would read as a FAIL.
        self._results("IRA_PARITY")
        self._results("IRA_D7F_PARITY", orders={"1": {"id": 1, "tag": "x"}})
        runner = _Runner({})
        code, out = self._compare("is", runner)
        self.assertEqual(code, 2, out)
        self.assertIn("no events", out)
        self.assertEqual(runner.calls, [])

    def test_an_event_without_a_fill_quantity_is_an_input_error_and_nothing_runs(self):
        # cmd/parity reads an event without fillQuantity as fills unknown,
        # which would show as an ira-orders FAIL instead of a bad download.
        bad = dict(_event(1, 1))
        bad.pop("fillQuantity")
        for event in (bad, dict(_event(1, 1), fillQuantity=None), dict(_event(1, 1), fillQuantity="1")):
            with self.subTest(event=event):
                self._results("IRA_PARITY")
                self._results("IRA_D7F_PARITY", orders={"1": {"id": 1, "tag": "x", "events": [event]}})
                runner = _Runner({})
                code, out = self._compare("is", runner)
                self.assertEqual(code, 2, out)
                self.assertIn("fillQuantity", out)
                self.assertEqual(runner.calls, [])

    def test_order_events_listed_apart_are_attached_to_their_orders(self):
        for key in ("orderEvents", "OrderEvents"):
            with self.subTest(key=key):
                self._results("IRA_PARITY", orders={"2": {"id": 2, "tag": "b"}, "1": {"id": 1, "tag": "a"}},
                              extra={key: [_event(2, 2), _event(1, 1, "submitted"), _event(2, 1, "submitted"),
                                           _event(1, 2)]})
                orders = self._orders_of("IRA_PARITY")
                self.assertEqual([[e["orderEventId"] for e in o["events"]] for o in orders], [[1, 2], [1, 2]])
                self.assertEqual({e["orderId"] for e in orders[1]["events"]}, {2})

    def test_an_order_the_listed_events_leave_out_is_an_input_error(self):
        self._results("IRA_PARITY", orders={"2": {"id": 2, "tag": "b"}, "1": {"id": 1, "tag": "a"}},
                      extra={"orderEvents": [_event(1, 1)]})
        with self.assertRaisesRegex(c.InputError, "order 2 has no events"):
            self._orders_of("IRA_PARITY")

    def test_a_listed_event_for_no_order_is_an_input_error(self):
        self._results("IRA_PARITY", orders={"1": {"id": 1, "tag": "a"}},
                      extra={"orderEvents": [_event(1, 1), _event(9, 1)]})
        with self.assertRaisesRegex(c.InputError, "order 9"):
            self._orders_of("IRA_PARITY")

    def test_events_both_nested_and_listed_apart_are_an_input_error(self):
        self._results("IRA_PARITY", extra={"orderEvents": [_event(1, 3)]})
        with self.assertRaises(c.InputError):
            self._orders_of("IRA_PARITY")
        # Order 2 nested, order 1 listed apart: one file, two shapes.
        self._results("IRA_PARITY", orders={"2": _orders()["2"], "1": {"id": 1, "tag": "a"}},
                      extra={"orderEvents": [_event(1, 1)]})
        with self.assertRaisesRegex(c.InputError, "both"):
            self._orders_of("IRA_PARITY")

    def test_nested_events_in_any_letter_case_beside_listed_events_are_an_input_error(self):
        # Go's encoding/json matches field names regardless of case, so an
        # order's Events is its events too.
        for key in ("Events", "EVENTS"):
            with self.subTest(key=key):
                self._results("IRA_PARITY", orders={"1": {"id": 1, "tag": "a", key: [_event(1, 1)]}},
                              extra={"orderEvents": [_event(1, 1)]})
                with self.assertRaisesRegex(c.InputError, "both"):
                    self._orders_of("IRA_PARITY")

    def test_a_nan_or_infinity_constant_is_an_input_error(self):
        for const in ("NaN", "Infinity", "-Infinity"):
            with self.subTest(const=const):
                self._raw("IRA_PARITY", '{"runtimeStatistics": {}, "orders": [{"id": 1, "tag": "a", '
                          '"events": [{"orderId": 1, "orderEventId": 1, "fillQuantity": %s}]}]}' % const)
                with self.assertRaisesRegex(c.InputError, "not a JSON number"):
                    c._load(self._path("IRA_PARITY"))

    def test_the_source_commit_is_recorded(self):
        out = io.StringIO()
        sha = "a" * 40
        self.assertEqual(c.source_check(out, git=_clean_git(sha), environ={}), sha)
        self.assertIn("cmd/parity source: commit " + sha, out.getvalue())

    def test_local_changes_to_the_comparator_are_an_input_error(self):
        answers = {"rev-parse": (0, "a" * 40 + "\n"), "status": (0, " M internal/parity/ira.go\n")}
        with self.assertRaisesRegex(c.InputError, "local changes"):
            c.source_check(io.StringIO(), git=lambda args: answers[args[0]], environ={})
        with self.assertRaisesRegex(c.InputError, "git"):
            c.source_check(io.StringIO(), git=lambda args: (128, "fatal"), environ={})

    def test_any_change_anywhere_in_the_tree_is_an_input_error(self):
        # The build compiles more than cmd/parity: the whole tree, every
        # untracked file, no pathspec.
        calls = []

        def git(args):
            calls.append(list(args))
            if args[0] == "rev-parse":
                return 0, "a" * 40 + "\n"
            return 0, "?? internal/sizing/extra.go\n"
        with self.assertRaisesRegex(c.InputError, "local changes"):
            c.source_check(io.StringIO(), git=git, environ={})
        self.assertIn(["status", "--porcelain", "--untracked-files=all"], calls)

    def test_ignored_go_sources_are_an_input_error(self):
        # git status omits ignored files, yet go build compiles an ignored
        # .go file and reads an ignored go.work.
        for name in ("internal/sizing/local.go", "go.work", "go.mod", "sub/go.sum"):
            git = _clean_git("a" * 40, ignored="build/out.bin\n" + name + "\n")
            with self.assertRaisesRegex(c.InputError, "ignored"):
                c.source_check(io.StringIO(), git=git, environ={})
        calls = []
        git = _clean_git("a" * 40, ignored="build/out.bin\nnotes.txt\n", calls=calls)
        c.source_check(io.StringIO(), git=git, environ={})
        self.assertIn(["ls-files", "-z", "--others", "--ignored", "--exclude-standard"], calls)

    def test_hidden_index_entries_are_an_input_error(self):
        # Assume-unchanged (a lowercase tag) and skip-worktree (S) hide an
        # edit from git status.
        for tag in ("h", "s", "S"):
            git = _clean_git("a" * 40, tags="H go.mod\n" + tag + " internal/sizing/sizing.go\n")
            with self.assertRaisesRegex(c.InputError, "assume-unchanged or skip-worktree"):
                c.source_check(io.StringIO(), git=git, environ={})
        calls = []
        c.source_check(io.StringIO(), git=_clean_git("a" * 40, calls=calls), environ={})
        self.assertIn(["ls-files", "-z", "-v"], calls)

    def test_a_caller_go_environment_is_an_input_error(self):
        for name in ("GOFLAGS", "GOEXPERIMENT"):
            with self.assertRaisesRegex(c.InputError, name):
                c.source_check(io.StringIO(), git=_clean_git("a" * 40), environ={name: "x"})

    def test_a_go_setting_other_than_the_default_is_an_input_error(self):
        # go env -w, a shell GOTOOLCHAIN, CGO_ENABLED, GOAMD64, GOARM64 or GOFIPS140
        # change the compiled code without GOFLAGS or GOEXPERIMENT in the
        # caller's environment.
        defaults = {"GOEXPERIMENT": "", "GOTOOLCHAIN": "auto", "CGO_ENABLED": "1", "GOAMD64": "v1",
                    "GOARCH": "arm64", "GOOS": "darwin", "GOROOT": "/synthetic/go", "GOFIPS140": "off"}
        for name, value in (("GOEXPERIMENT", "synctest"), ("GOTOOLCHAIN", "go1.20"),
                            ("CGO_ENABLED", "0"), ("GOAMD64", "v3"), ("GOARM64", "v9.0"),
                            ("GOARCH", "amd64"), ("GOOS", "linux"), ("GOROOT", "/synthetic/other-go"),
                            ("GOFIPS140", "v1.0.0")):
            with self.subTest(name=name):
                go = lambda clean, name=name, value=value: defaults if clean else dict(defaults, **{name: value})
                with self.assertRaisesRegex(c.InputError, name):
                    c.source_check(io.StringIO(), git=_clean_git("a" * 40), environ={}, go=go)
        self.assertEqual(c.source_check(io.StringIO(), git=_clean_git("a" * 40), environ={},
                                        go=lambda clean: defaults), "a" * 40)

    def test_go_settings_are_read_with_go_env_json_against_a_clean_environment(self):
        calls = []

        def run(args, **kw):
            calls.append((list(args), dict(kw.get("env") or {})))
            return subprocess.CompletedProcess(args, 0, stdout='{"GOTOOLCHAIN": "auto"}', stderr="")
        with mock.patch.object(c.subprocess, "run", run), \
                mock.patch.dict(os.environ, {"GOTOOLCHAIN": "go1.20", "GOFLAGS": "-x", "GOROOT": "/synthetic/other-go"}):
            _REAL_GO_SETTINGS(False)
            _REAL_GO_SETTINGS(True)
        self.assertEqual(calls[0][0][:3], ["go", "env", "-json"])
        self.assertEqual(calls[0][1]["GOTOOLCHAIN"], "go1.20")
        self.assertNotIn("GOTOOLCHAIN", calls[1][1])
        self.assertEqual(calls[0][1]["GOROOT"], "/synthetic/other-go")
        self.assertNotIn("GOROOT", calls[1][1])
        self.assertEqual(calls[1][1]["GOENV"], "off")

    def test_go_env_is_read_with_the_builds_workspace_setting(self):
        # go build runs with GOWORK=off, so the settings and toolchain recorded
        # must be read the same way, in the chosen and in the clean read.
        calls = []

        def run(args, **kw):
            calls.append(dict(kw.get("env") or {}))
            return subprocess.CompletedProcess(args, 0, stdout='{"GOVERSION": "go1", "GOROOT": "/g", "GOOS": "darwin", "GOARCH": "arm64"}', stderr="")
        with mock.patch.object(c.subprocess, "run", run):
            _REAL_GO_SETTINGS(False, {"GOWORK": "/elsewhere/go.work"})
            _REAL_GO_SETTINGS(True, {"GOWORK": "/elsewhere/go.work"})
            _REAL_GO_VERSION({"GOWORK": "/elsewhere/go.work"})
        self.assertEqual([env.get("GOWORK") for env in calls], ["off", "off", "off"])

    def test_every_go_setting_is_removed_from_the_clean_environment(self):
        calls = []

        def run(args, **kw):
            calls.append(dict(kw.get("env") or {}))
            return subprocess.CompletedProcess(args, 0, stdout="{}", stderr="")
        shell = {name: "x" for name in c._GO_SETTINGS}
        with mock.patch.object(c.subprocess, "run", run):
            _REAL_GO_SETTINGS(True, shell)
        self.assertEqual(len(c._GO_SETTINGS), 10)
        for name in c._GO_SETTINGS:
            self.assertNotIn(name, calls[0])

    def test_go_settings_are_read_from_the_environment_given(self):
        calls = []

        def run(args, **kw):
            calls.append(dict(kw.get("env") or {}))
            return subprocess.CompletedProcess(args, 0, stdout='{"GOVERSION": "go1", "GOROOT": "/g", "GOOS": "darwin", "GOARCH": "arm64"}', stderr="")
        with mock.patch.object(c.subprocess, "run", run), mock.patch.dict(os.environ, {"GOTOOLCHAIN": "from-os"}):
            _REAL_GO_SETTINGS(False, {"GOTOOLCHAIN": "from-caller"})
            _REAL_GO_VERSION({"GOTOOLCHAIN": "from-caller"})
        self.assertEqual(calls[0]["GOTOOLCHAIN"], "from-caller")
        self.assertEqual(calls[1]["GOTOOLCHAIN"], "from-caller")

    def test_source_check_hands_its_environment_to_the_default_go_readers(self):
        got = []
        with mock.patch.object(c, "_go_settings", lambda clean, environ=None: got.append(environ) or {}), \
                mock.patch.object(c, "_go_version", lambda environ=None: got.append(environ) or "go1"):
            env = {"GOTOOLCHAIN": "given"}
            c.source_check(io.StringIO(), git=_clean_git("a" * 40), environ=env)
        self.assertEqual(got, [env, env, env])

    def test_go_readers_wait_as_long_as_the_build(self):
        # A default machine may first download the go.mod toolchain.
        seen = []

        def run(args, **kw):
            seen.append(kw.get("timeout"))
            return subprocess.CompletedProcess(args, 0, stdout='{"GOVERSION": "go1", "GOROOT": "/g", "GOOS": "darwin", "GOARCH": "arm64"}', stderr="")
        with mock.patch.object(c.subprocess, "run", run):
            _REAL_GO_SETTINGS(False)
            _REAL_GO_VERSION()
        self.assertEqual(seen, [c.BUILD_TIMEOUT, c.BUILD_TIMEOUT])

    def test_the_report_names_the_go_version(self):
        out = io.StringIO()
        c.source_check(out, git=_clean_git("a" * 40), environ={}, version=lambda: "go1.99 (GOROOT /synthetic/go)")
        self.assertIn("go1.99 (GOROOT /synthetic/go)", out.getvalue())

    def test_the_toolchain_line_names_the_target_architecture(self):
        # GOARCH changes the compiled floating-point code (FMA fusion), so the
        # recorded line must show it.
        def run(args, **kw):
            return subprocess.CompletedProcess(args, 0, stdout=json.dumps(
                {"GOVERSION": "go1.99", "GOROOT": "/g", "GOOS": "darwin", "GOARCH": "arm64"}), stderr="")
        with mock.patch.object(c.subprocess, "run", run):
            line = _REAL_GO_VERSION()
        self.assertIn("darwin/arm64", line)

    def test_a_go_version_that_cannot_be_read_is_an_input_error(self):
        def unreadable():
            raise c.InputError("go env -json could not be read")
        with self.assertRaises(c.InputError):
            c.source_check(io.StringIO(), git=_clean_git("a" * 40), environ={}, version=unreadable)
        for done in (subprocess.CompletedProcess([], 1, stdout="", stderr="boom"),
                     subprocess.CompletedProcess([], 0, stdout="{}", stderr=""),
                     subprocess.CompletedProcess([], 0, stdout='{"GOVERSION": "", "GOROOT": "/g", "GOOS": "darwin", "GOARCH": "arm64"}', stderr="")):
            with self.subTest(done=done), mock.patch.object(c.subprocess, "run", return_value=done):
                with self.assertRaises(c.InputError):
                    _REAL_GO_VERSION()
        with mock.patch.object(c.subprocess, "run", side_effect=OSError("no go")):
            with self.assertRaises(c.InputError):
                _REAL_GO_VERSION()

    def test_go_settings_that_cannot_be_read_are_an_input_error(self):
        for done in (subprocess.CompletedProcess([], 1, stdout="", stderr="boom"),
                     subprocess.CompletedProcess([], 0, stdout="not json", stderr=""),
                     subprocess.CompletedProcess([], 0, stdout="[1]", stderr="")):
            with self.subTest(done=done), mock.patch.object(c.subprocess, "run", return_value=done):
                with self.assertRaises(c.InputError):
                    _REAL_GO_SETTINGS(False)
        with mock.patch.object(c.subprocess, "run", side_effect=OSError("no go")):
            with self.assertRaises(c.InputError):
                _REAL_GO_SETTINGS(False)

    def test_the_source_is_checked_again_after_the_build(self):
        c.source_unchanged("a" * 40, "go1.0 (GOROOT /synthetic/go)", git=_clean_git("a" * 40), environ={})
        with self.assertRaisesRegex(c.InputError, "changed during the build"):
            c.source_unchanged("a" * 40, "go1.0 (GOROOT /synthetic/go)", git=_clean_git("b" * 40), environ={})
        dirty = _clean_git("a" * 40, status=" M go.mod\n")
        with self.assertRaisesRegex(c.InputError, "local changes"):
            c.source_unchanged("a" * 40, "go1.0 (GOROOT /synthetic/go)", git=dirty, environ={})

    def test_a_compiler_changed_during_the_build_is_an_input_error(self):
        c.source_unchanged("a" * 40, "go1.99 (GOROOT /g)", git=_clean_git("a" * 40), environ={},
                           version=lambda: "go1.99 (GOROOT /g)")
        with self.assertRaisesRegex(c.InputError, "toolchain changed during the build"):
            c.source_unchanged("a" * 40, "go1.99 (GOROOT /g)", git=_clean_git("a" * 40), environ={},
                               version=lambda: "go1.100 (GOROOT /g2)")

    def test_source_state_returns_the_commit_and_the_toolchain(self):
        self.assertEqual(c.source_state(io.StringIO(), git=_clean_git("a" * 40), environ={},
                                        version=lambda: "go1.99 (GOROOT /g)"),
                         ("a" * 40, "go1.99 (GOROOT /g)"))

    def test_a_go_setting_changed_during_the_build_is_an_input_error(self):
        defaults = {"CGO_ENABLED": "1"}
        c.source_unchanged("a" * 40, "go1.0 (GOROOT /synthetic/go)", git=_clean_git("a" * 40), environ={},
                           go=lambda clean: defaults)
        with self.assertRaisesRegex(c.InputError, "CGO_ENABLED"):
            c.source_unchanged("a" * 40, "go1.0 (GOROOT /synthetic/go)", git=_clean_git("a" * 40), environ={},
                               go=lambda clean: defaults if clean else {"CGO_ENABLED": "0"})

    def test_a_source_change_during_the_build_is_an_input_error(self):
        self._pair()

        def moved():
            raise c.InputError("HEAD changed during the build")
        code, out = self._go(c.GoRunner(build=_script("exit 0"), after_build=moved))
        self.assertEqual(code, 2)
        self.assertIn("changed during the build", out)

    # Fill quantities reconciled with each order's quantity and final status
    # (internal/parity/ira.go DecodeOrders: fills are the events' fill
    # quantities; QuantConnect's OrderStatus, Filled = 3).

    def _fills(self, quantity, status, fills):
        orders = _orders("IRA_PARITY")
        order = orders["1"]
        order["events"] = [dict(_event(1, n + 1), fillQuantity=q) for n, q in enumerate(fills)]
        for key, value in (("quantity", quantity), ("status", status)):
            if value is c.ABSENT:
                order.pop(key)
            else:
                order[key] = value
        self._pair()
        self._results("IRA_PARITY", orders=orders)
        return self._compare("is", _passing("is"))

    def test_consistent_fills_pass(self):
        for name, quantity, status, fills in (("filled in one", 4.0, 3, [4.0]),
                                              ("filled in parts", 4, 3, [0.0, 1.0, 3.0]),
                                              ("a sell filled", -4.0, 3, [-1.0, -3.0]),
                                              ("fractional parts", 0.3, 3, [0.1, 0.2]),
                                              ("cancelled unfilled", 4.0, 5, [0.0]),
                                              ("cancelled part filled", 4.0, 5, [1.0]),
                                              ("partly filled", -4.0, 2, [-1.0]),
                                              ("working", 4.0, 1, [0.0]),
                                              ("refused", 4.0, 7, [0.0])):
            with self.subTest(name=name):
                code, out = self._fills(quantity, status, fills)
                self.assertEqual(code, 0, out)

    def test_inconsistent_fills_are_an_input_error_naming_the_order(self):
        for name, quantity, status, fills in (("filled but short", 4.0, 3, [1.0]),
                                              ("filled but nothing filled", 4.0, 3, [0.0]),
                                              ("fills beyond the quantity", 4.0, 2, [3.0, 2.0]),
                                              ("filled beyond the quantity", 4.0, 3, [5.0]),
                                              ("a fill against the direction", 4.0, 3, [5.0, -1.0]),
                                              ("a sell filled as a buy", -4.0, 3, [4.0]),
                                              ("fills in full but cancelled", 4.0, 5, [4.0]),
                                              ("fills in full but partly filled", 4.0, 2, [4.0]),
                                              ("fills but submitted", 4.0, 1, [1.0]),
                                              ("fills but new", 4.0, 0, [1.0]),
                                              ("fills but refused", 4.0, 7, [1.0]),
                                              ("an unknown status", 4.0, 4, [0.0]),
                                              ("a status not an integer", 4.0, "Filled", [4.0]),
                                              ("a boolean status", 4.0, True, [0.0]),
                                              ("no status", 4.0, c.ABSENT, [4.0]),
                                              ("no quantity", c.ABSENT, 3, [4.0]),
                                              ("a quantity not a number", "4", 3, [4.0]),
                                              ("a boolean quantity", True, 3, [1.0]),
                                              ("a zero quantity", 0.0, 3, [0.0]),
                                              ("a quantity too large for a float", 10 ** 400, 3, [4.0]),
                                              ("a fill too large for a float", 4.0, 3, [10 ** 400])):
            with self.subTest(name=name):
                code, out = self._fills(quantity, status, fills)
                self.assertEqual(code, 2, out)
                self.assertIn("order 1", out)

    def test_a_nan_or_infinite_quantity_is_refused_in_the_file_and_by_check_fills(self):
        # The results file's reader refuses NaN and Infinity as JSON; the
        # fill check refuses them on its own too, so neither guard rests on
        # the other.
        for name, quantity, fills in (("a NaN fill", 4.0, [float("nan")]),
                                      ("an infinite fill", 4.0, [float("inf")]),
                                      ("a NaN quantity", float("nan"), [4.0]),
                                      ("an infinite quantity", -float("inf"), [4.0])):
            with self.subTest(name=name):
                code, out = self._fills(quantity, 3, fills)
                self.assertEqual(code, 2, out)
                self.assertIn("not a JSON number", out)
                order = {"id": 1, "quantity": quantity, "status": 3,
                         "events": [{"fillQuantity": f} for f in fills]}
                with self.assertRaisesRegex(c.InputError, "order 1"):
                    c.check_fills([order], "results")

    def test_nested_events_get_the_checks_of_listed_events(self):
        for events, why in (([_event(1, 1), _event(2, 2)], "another order"),
                            ([dict(_event(1, 1), orderId=None)], "orderId"),
                            ([_event(1, 1), _event(1, 1)], "twice"),
                            ([dict(_event(1, 1), orderEventId="1")], "orderEventId")):
            with self.subTest(why=why):
                self._results("IRA_PARITY", orders={"1": {"id": 1, "tag": "a", "events": events}})
                with self.assertRaises(c.InputError):
                    self._orders_of("IRA_PARITY")

    def test_nested_events_are_put_in_event_order(self):
        self._results("IRA_PARITY", orders={"1": {"id": 1, "tag": "a", "events": [_event(1, 2), _event(1, 1)]}})
        self.assertEqual([e["orderEventId"] for e in self._orders_of("IRA_PARITY")[0]["events"]], [1, 2])

    # The runtime statistics.

    def test_a_missing_fundamentals_reading_is_an_input_error(self):
        # Same-day pairs (runbook, "Ground rules"): without the reading
        # nothing shows that both runs saw the same state of the data.
        self._results("IRA_PARITY")
        self._results("IRA_D7F_PARITY", stats={"IraParity": _STATS["IraParity"]})
        runner = _Runner({})
        code, out = self._compare("is", runner)
        self.assertEqual(code, 2, out)
        self.assertIn("no Fundamentals reading", out)
        self.assertEqual(runner.calls, [])

    def test_a_pair_whose_fundamentals_readings_differ_fails(self):
        self._results("IRA_PARITY")
        self._results("IRA_D7F_PARITY", stats=dict(_STATS, Fundamentals="reads=2 hits=3"))
        code, out = self._compare("is", _passing("is"))
        self.assertEqual(code, 1, out)
        self.assertIn("pair is: FAIL", out)
        self.assertIn("different Fundamentals readings", out)
        self.assertIn("Overall: FAIL", out)

    def test_a_run_that_lost_an_export_fails(self):
        self._results("IRA_PARITY")
        self._results("IRA_D7F_PARITY", stats=dict(_STATS, IraParity=_LOST_1))
        code, out = self._compare("is", _passing("is"))
        self.assertEqual(code, 1, out)
        self.assertIn("IRA_D7F_PARITY lost IRA exports: FAIL", out)

    def test_a_missing_or_unreadable_iraparity_reading_is_an_input_error(self):
        for reading in (None, "delay=1 logged=2", "lost=x", "lost=0 lost=0", "lost=0", "lost=0\tlost=3",
                        "delay=1 logged=2 bytes=9 dummies=0 lost=0\tlost=3",
                        "delay=1 logged=2 bytes=9 dummies=0 lost=0 lost=3",
                        "delay=1 logged=2 bytes=9 dummies=0 lost=\u00b2",
                        "delay=1 logged=2 bytes=9 dummies=0 lost=0\n",
                        " delay=1 logged=2 bytes=9 dummies=0 lost=0",
                        "delay=1 logged=2 bytes=9 dummies=0 lost=00",
                        "delay=1 logged=2 bytes=9 dummies=0 lost=" + "9" * 40):
            with self.subTest(reading=reading):
                stats = dict(_STATS)
                if reading is None:
                    del stats["IraParity"]
                else:
                    stats["IraParity"] = reading
                self._results("IRA_PARITY")
                self._results("IRA_D7F_PARITY", stats=stats)
                self.assertEqual(self._compare("is", _Runner({}))[0], 2)

    def test_a_fundamentals_reading_not_in_its_exact_form_is_an_input_error(self):
        # Both runs of the pair carry the same reading, so only its form,
        # not the equality gate, can refuse it.
        for reading in ("not recorded", "reads=1 hits=3", "reads=0 hits=0", "reads=1 hits=2\n",
                        "reads=1  hits=2", "reads=01 hits=2", "Reads=1 hits=2", "reads=\u00b9 hits=0"):
            with self.subTest(reading=reading):
                for run in c.PAIRS["is"]:
                    self._results(run, stats=dict(_STATS, Fundamentals=reading))
                runner = _passing("is")
                code, out = self._compare("is", runner)
                self.assertEqual(code, 2, out)
                self.assertEqual(runner.calls, [])

    # Each exported month's execution settings are the variant's.

    def test_a_record_with_other_execution_settings_fails(self):
        for run, change in (("IRA_D7F_PARITY", {"delay": 3}), ("IRA_D7F_PARITY", {"band": 0.2}),
                            ("IRA_D7F_PARITY", {"price_band": 0.1}), ("IRA_D7F_PARITY", {"max_fees": 1.0}),
                            ("IRA_D7F_PARITY", {"rounding_slack": 0.2}),
                            ("IRA_D7F_PARITY", {"cash_buffer_fraction": 0.0}),
                            ("IRA_D7F_PARITY", {"share_quantity": None}),
                            ("IRA_D7F_PARITY", {"fractional_increment": None}),
                            ("IRA_D7F_PARITY", {"delay": None}), ("IRA_D7F_PARITY", {"delay": True}),
                            ("IRA_PARITY", {"share_quantity": "fractional"}),
                            ("IRA_PARITY", {"rounding_slack": 0.10}),
                            ("IRA_PARITY", {"Share_Quantity": "fractional"}),
                            ("IRA_D7F_PARITY", {"rounding_slack": None, "Rounding_Slack": 0.2})):
            with self.subTest(run=run, change=change):
                self._pair()
                self._results(run, orders=_orders(run, _record(run, **change)))
                code, out = self._compare("is", _passing("is"))
                self.assertEqual(code, 1, out)
                self.assertIn("{} execution settings: FAIL".format(run), out)

    def test_an_iraparity_delay_other_than_the_variants_fails(self):
        self._pair()
        self._results("IRA_D7F_PARITY", stats=dict(_STATS, IraParity="delay=3 logged=1 bytes=9 dummies=0 lost=0"))
        code, out = self._compare("is", _passing("is"))
        self.assertEqual(code, 1, out)
        self.assertIn("IRA_D7F_PARITY execution settings: FAIL", out)

    def test_an_ira_record_that_is_not_one_json_object_is_an_input_error(self):
        for tag in ("IRAPARITY1 not json", "IRAPARITY1 [1]", "IRAPARITY1 NaN",
                    'IRAPARITY1 {"delay": 1, "delay": 3}', 'IRAPARITY1 {"delay": 1, "Delay": 3}'):
            with self.subTest(tag=tag):
                self._pair()
                orders = _orders("IRA_PARITY")
                orders["2"]["tag"] = tag
                self._results("IRA_PARITY", orders=orders)
                self.assertEqual(self._compare("is", _Runner({}))[0], 2)

    # logged= is reconciled with the IRA export carriers in the download.

    def test_a_logged_count_other_than_the_carriers_fails(self):
        for logged in (0, 2):
            with self.subTest(logged=logged):
                self._pair()
                self._results("IRA_PARITY", stats=dict(
                    _STATS, IraParity="delay=1 logged={} bytes=9 dummies=0 lost=0".format(logged)))
                code, out = self._compare("is", _passing("is"))
                self.assertEqual(code, 1, out)
                self.assertIn("IRA_PARITY lost IRA exports: FAIL", out)

    # Both results are bound to the day's record of the runs.

    def test_the_report_names_each_runs_backtest(self):
        self._pair()
        code, out = self._compare("is", _passing("is"))
        self.assertEqual(code, 0, out)
        self.assertIn("IRA_PARITY backtest {} Completed 2020-01-06".format(_IDS["IRA_PARITY"]), out)

    def test_missing_or_unusable_provenance_is_an_input_error(self):
        lines = _RUNS.splitlines(True)
        d7f = "2020-01-06 IRA_D7F_PARITY {:032x} Completed\n".format(2)
        for text in (None, "", lines[0], lines[0] + lines[1].replace("Completed", "RuntimeError"),
                     lines[0] + d7f + d7f, lines[0] + lines[1].replace("{:032x}".format(2), "{:032x}".format(1)),
                     lines[0] + lines[1].replace("2020-01-06", "2020-02-30"),
                     lines[0] + lines[1].replace(" Completed", "  Completed"),
                     lines[0] + lines[1] + "2020-01-06 IRA_OTHER {:032x} Completed\n".format(9),
                     lines[0] + lines[1].replace("{:032x}".format(2), "")):
            with self.subTest(text=text):
                self._pair()
                if text is None:
                    os.remove(os.path.join(self.dir, "runs.txt"))
                else:
                    self._runs(text)
                runner = _Runner({})
                self.assertEqual(self._compare("is", runner)[0], 2)
                self.assertEqual(runner.calls, [])

    def test_a_pair_run_on_different_days_fails(self):
        self._pair()
        lines = _RUNS.splitlines(True)
        self._runs(lines[0] + lines[1].replace("2020-01-06", "2020-01-07"))
        code, out = self._compare("is", _passing("is"))
        self.assertEqual(code, 1, out)
        self.assertIn("pair is: FAIL: the two runs were not run on the same day", out)

    def test_a_results_file_naming_another_backtest_is_an_input_error(self):
        self._pair()
        self._results("IRA_PARITY", extra={"backtestId": "{:032x}".format(7)})
        self.assertEqual(self._compare("is", _Runner({}))[0], 2)
        body = json.load(open(self._path("IRA_PARITY")))
        del body["backtestId"]
        body["BacktestID"] = _IDS["IRA_PARITY"]    # its name in any letter case
        with open(self._path("IRA_PARITY"), "w") as f:
            json.dump(body, f)
        self.assertEqual(self._compare("is", _passing("is"))[0], 0)

    def test_a_results_file_without_its_backtest_id_is_an_input_error(self):
        # Without it nothing binds the file compared to the run recorded.
        for value in (None, "absent", 7, ""):
            with self.subTest(value=value):
                self._pair()
                body = json.load(open(self._path("IRA_PARITY")))
                if value == "absent":
                    del body["backtestId"]
                else:
                    body["backtestId"] = value
                with open(self._path("IRA_PARITY"), "w") as f:
                    json.dump(body, f)
                runner = _Runner({})
                self.assertEqual(self._compare("is", runner)[0], 2)
                self.assertEqual(runner.calls, [])

    def test_a_runs_file_with_undecodable_bytes_is_an_input_error(self):
        self._pair()
        with open(os.path.join(self.dir, "runs.txt"), "wb") as f:
            f.write(_RUNS.encode("utf-8").replace(b"Completed", b"Comp\xffleted", 1))
        runner = _Runner({})
        self.assertEqual(self._compare("is", runner)[0], 2)
        self.assertEqual(runner.calls, [])
        with self.assertRaisesRegex(c.InputError, "cannot read"):
            c.read_runs(self.dir, c.PAIRS["is"])

    def test_a_backtest_id_twice_in_another_case_is_an_input_error(self):
        self._runs("2020-01-06 IRA_PARITY abcdef0123456789 Completed\n"
                   "2020-01-06 IRA_D7F_PARITY ABCDEF0123456789 Completed\n")
        with self.assertRaisesRegex(c.InputError, "listed twice"):
            c.read_runs(self.dir, c.PAIRS["is"])

    def test_both_pairs_on_one_day_fail(self):
        # The in-sample pair on one day, the held-out pair on another
        # (runbook, "Ground rules").
        for pair in ("is", "oos"):
            self._pair(pair)
        code, out = self._compare("both", _Runner({r: (0, _report(r)) for r in c.PAIRS["is"] + c.PAIRS["oos"]}))
        self.assertEqual(code, 0, out)
        self._runs(_RUNS.replace("2020-01-07", "2020-01-06"))
        code, out = self._compare("both", _Runner({r: (0, _report(r)) for r in c.PAIRS["is"] + c.PAIRS["oos"]}))
        self.assertEqual(code, 1, out)
        self.assertIn("pairs is and oos: FAIL: the in-sample and held-out pairs share a date: 2020-01-06", out)
        # A split in-sample pair overlapping the held-out day: named as such.
        lines = _RUNS.splitlines(True)
        self._runs(lines[0] + lines[1].replace("2020-01-06", "2020-01-07") + lines[2] + lines[3])
        code, out = self._compare("both", _Runner({r: (0, _report(r)) for r in c.PAIRS["is"] + c.PAIRS["oos"]}))
        self.assertEqual(code, 1, out)
        self.assertIn("pair is: FAIL: the two runs were not run on the same day", out)
        self.assertIn("share a date: 2020-01-07", out)
        self.assertNotIn("both were run", out)

    def test_a_field_name_that_only_unicode_folds_to_one_read_is_an_input_error(self):
        # Field names are matched in ASCII letter case only; a look-alike
        # (a ligature, the Kelvin or long s sign) is refused at load, in
        # _no_duplicates, by name, never read nor ignored. The later
        # look-alike check in _one is kept as a second guard.
        for name in ("backte\ufb06Id", "bac\u212atestId", "backte\u017ftId"):
            with self.subTest(name=name):
                self._pair()
                body = json.load(open(self._path("IRA_PARITY")))
                body[name] = body.pop("backtestId")
                with open(self._path("IRA_PARITY"), "w") as f:
                    json.dump(body, f)
                runner = _Runner({})
                self.assertEqual(self._compare("is", runner)[0], 2)
                self.assertEqual(runner.calls, [])
                with self.assertRaisesRegex(c.InputError, "non-ASCII key " + re.escape(ascii(name))):
                    c._load(self._path("IRA_PARITY"))
        # Alongside valid nested events: refused, not ignored as a second
        # event source.
        orders = _orders("IRA_PARITY")
        events = [dict(e) for o in orders.values() for e in o["events"]]
        self._results("IRA_PARITY", orders=orders, extra={"orderEvent\u017f": events})
        with self.assertRaisesRegex(c.InputError, "non-ASCII key 'orderEvent\\\\u017f'"):
            self._orders_of("IRA_PARITY")

    def test_a_non_ascii_key_at_any_level_is_an_input_error(self):
        # Go's and Python's case folding are defined differently, so a
        # non-ASCII key's duplicate status cannot be judged alike on both
        # sides. Every non-ASCII key is refused, whichever letter it contains.
        def order_id(orders):
            orders["1"]["\u0131d"] = 6

        def fill(orders):
            orders["1"]["events"][1]["f\u0131llQuantity"] = 100

        def capital(orders):
            orders["2"]["events"][0]["orderEvent\u0130d"] = 9

        for change, key in ((order_id, "\u0131d"), (fill, "f\u0131llQuantity"),
                            (capital, "orderEvent\u0130d")):
            with self.subTest(key=key):
                self._pair()
                orders = _orders("IRA_PARITY")
                change(orders)
                self._results("IRA_PARITY", orders=orders)
                runner = _Runner({})
                self.assertEqual(self._compare("is", runner)[0], 2)
                self.assertEqual(runner.calls, [])
                with self.assertRaisesRegex(c.InputError, "non-ASCII key " + re.escape(ascii(key))):
                    self._orders_of("IRA_PARITY")
        for name in ("backtest\u0131d", "backtest\u0130d"):
            with self.subTest(name=name):
                self._pair()
                self._results("IRA_PARITY", extra={name: _IDS["IRA_D7F_PARITY"]})
                runner = _Runner({})
                self.assertEqual(self._compare("is", runner)[0], 2)
                self.assertEqual(runner.calls, [])
                with self.assertRaisesRegex(c.InputError, "non-ASCII key " + re.escape(ascii(name))):
                    c._load(self._path("IRA_PARITY"))

    def test_a_non_ascii_key_is_reported_escaped_on_an_ascii_only_stream(self):
        # The refusal prints the key; a printable non-ASCII character must
        # not make an ASCII-only output raise instead of exiting 2.
        self._pair()
        self._results("IRA_PARITY", extra={"orderEvent\u017f": []})
        raw = io.BytesIO()
        out = io.TextIOWrapper(raw, encoding="ascii", errors="strict")
        code = c.compare(self.dir, "is", self.calendar, _Runner({}), out)
        out.flush()
        self.assertEqual(code, 2)
        self.assertIn("non-ASCII key 'orderEvent\\u017f'", raw.getvalue().decode("ascii"))

    def test_a_non_ascii_value_is_reported_escaped_on_an_ascii_only_stream(self):
        # Every refusal that prints a value read from a file must escape it:
        # an ASCII-only output stream raises on a printable non-ASCII
        # character, which would exit 1 instead of the documented 2.
        odd = "caf\u00e9"

        def order_id():
            self._results("IRA_PARITY", orders=[{"id": odd, "tag": "x"}])

        def statistic():
            self._results("IRA_PARITY", stats={"Fundamentals": odd, "IraParity": _STATS["IraParity"]})

        def runs_line():
            self._runs(odd + "\n")

        def backtest_id():
            self._results("IRA_PARITY", extra={"backtestId": odd})

        def event_order_id():
            orders = _orders("IRA_PARITY")
            events = [dict(e) for o in orders.values() for e in o.pop("events")]
            events[0]["orderId"] = odd
            self._results("IRA_PARITY", orders=orders, extra={"orderEvents": events})

        def setting_value():
            self._results("IRA_PARITY", orders=_orders("IRA_PARITY", _record(delay=odd)))

        def setting_month():
            self._results("IRA_PARITY", orders=_orders("IRA_PARITY", _record(month=odd, delay=9)))

        def extra_fields_month():
            self._results("IRA_PARITY", orders=_orders("IRA_PARITY", _record(month=odd, share_quantity="whole")))

        def comparator_report():
            pass

        failing = _Runner({r: (2, "report " + odd) for r in c.PAIRS["is"]})
        for name, setup, runner, expected in (
                ("order id", order_id, _Runner({}), 2), ("statistic", statistic, _Runner({}), 2),
                ("runs line", runs_line, _Runner({}), 2), ("backtest id", backtest_id, _Runner({}), 2),
                ("event order id", event_order_id, _Runner({}), 2),
                ("setting value", setting_value, _passing("is"), 1),
                ("setting month", setting_month, _passing("is"), 1),
                ("sizing fields month", extra_fields_month, _passing("is"), 1),
                ("comparator report", comparator_report, failing, 2)):
            with self.subTest(name=name):
                self._pair()
                self._runs(_RUNS)
                setup()
                raw = io.BytesIO()
                out = io.TextIOWrapper(raw, encoding="ascii", errors="strict")
                code = c.compare(self.dir, "is", self.calendar, runner, out)
                out.flush()
                self.assertEqual(code, expected)
                self.assertIn("caf\\xe9", raw.getvalue().decode("ascii"))

    def test_a_non_ascii_key_in_ignored_results_metadata_is_an_input_error(self):
        # A chart or series name the comparison never reads is still refused:
        # the whole file is decoded under the same rule.
        for name in ("Equity\u017f", "Equity\u0131"):
            with self.subTest(name=name):
                self._pair()
                self._results("IRA_PARITY", extra={"charts": {name: {"series": {}}}})
                runner = _Runner({})
                code, out = self._compare("is", runner)
                self.assertEqual(code, 2, out)
                self.assertEqual(runner.calls, [])
                self.assertIn("non-ASCII key " + ascii(name), out)

    def test_a_non_ascii_value_in_ignored_metadata_or_under_an_ascii_key_is_not_refused(self):
        # Only field names are refused; values are never read for their
        # letters, so a non-ASCII value (and a name's neighbours) pass.
        self._pair()
        self._results("IRA_PARITY", extra={"charts": {"Equity": {"series": {"name": "caf\u00e9 \u0131"}}},
                                           "note": "\u0131\u0130\u017f"})
        body = c._load(self._path("IRA_PARITY"))
        self.assertEqual(body["note"], "\u0131\u0130\u017f")
        self.assertEqual(self._orders_of("IRA_PARITY")[0]["id"], 1)

    def test_an_ira_record_with_a_non_ascii_field_name_is_an_input_error(self):
        self._pair()
        self._results("IRA_PARITY", orders=_orders("IRA_PARITY", _record("IRA_PARITY", **{
            "\u017fhare_quantity": "fractional"})))
        self.assertEqual(self._compare("is", _Runner({}))[0], 2)

    def test_an_unreadable_template_or_default_is_an_input_error(self):
        bad = os.path.join(self.dir, "template.py")
        with open(bad, "w") as f:
            f.write("".join("    {} = 1\n".format(n) for n in ("EXEC_DELAY", "PRICE_BAND", "MAX_FEES",
                    "SHARE_QUANTITY", "FRACTIONAL_INCREMENT", "CASH_BUFFER_FRACTION", "ROUNDING_SLACK"))
                    + "    REBALANCE_BAND = float(1)\n")
        params = build_variants.VARIANTS["IRA_PARITY"][1]
        for template in (bad, os.path.join(self.dir, "missing.py")):
            with self.subTest(template=template):
                self._pair()
                with mock.patch.dict(build_variants.VARIANTS, {"IRA_PARITY": (template, params)}):
                    self.assertEqual(self._compare("is", _Runner({}))[0], 2)

    # The report's pass is marked provisional.

    def test_the_overall_pass_line_names_its_caveat(self):
        self._pair()
        code, out = self._compare("is", _passing("is"))
        self.assertEqual(code, 0, out)
        self.assertIn("Overall: PASS (provisional: cmd/parity PASS plus format checks; see the runbook, Step 5)",
                      out.splitlines()[-1])

    # Events listed apart are found under their name in any letter case.

    def test_events_listed_apart_in_another_case_are_recognised(self):
        for listed in ([_event(1, 1)], None):
            with self.subTest(listed=listed):
                self._results("IRA_PARITY", extra={"ORDEREVENTS": listed})
                with self.assertRaises(c.InputError):
                    self._orders_of("IRA_PARITY")

    def test_events_listed_apart_alone_in_another_case_are_read(self):
        orders = _orders("IRA_PARITY")
        events = [e for o in orders.values() for e in o.pop("events")]
        self._results("IRA_PARITY", orders=orders, extra={"ORDEREVENTS": events})
        self.assertEqual([len(o["events"]) for o in self._orders_of("IRA_PARITY")], [2, 2])

    # Other inputs.

    def test_paths_are_resolved_through_symlinks_before_parent_steps(self):
        # link/.. is the link's physical parent, not the folder lexically
        # above it.
        real = os.path.join(os.path.realpath(self.dir), "real")
        os.makedirs(os.path.join(real, "sub"))
        os.makedirs(os.path.join(real, "runs"))
        os.symlink(os.path.join(real, "sub"), os.path.join(self.dir, "link"))
        for run in c.PAIRS["is"]:
            self._results(run)
            os.rename(self._path(run), os.path.join(real, "runs", run + "_results.json"))
        self._runs(_RUNS, os.path.join(real, "runs"))
        code, out = self._compare_at(os.path.join(self.dir, "link", "..", "runs"), "is", _passing("is"))
        self.assertEqual(code, 0, out)

    def test_a_missing_calendar_is_an_input_error(self):
        self._pair()
        os.remove(self.calendar)
        self.assertEqual(self._compare("is", _Runner({}))[0], 2)

    def test_both_pairs_need_all_four_runs(self):
        self._pair()
        self.assertEqual(self._compare("both", _Runner({}))[0], 2)

    def test_an_unknown_pair_is_refused(self):
        with self.assertRaises(SystemExit):
            c.main(["compare", "--pair", "all"])

    # The comparator: built, bounded and cleaned up.

    def test_the_comparator_is_built_on_the_shared_machine_limits(self):
        # Built, not "go run": go run reports the tool's exit 2 (cannot
        # compare) as its own exit 1, which would read as a FAIL.
        cmd, env = c.go_build_command("/x/parity")
        self.assertEqual(cmd, ["go", "build", "-o", "/x/parity", "./cmd/parity"])
        self.assertEqual((env["GOMAXPROCS"], env["GOFLAGS"]), ("3", "-p=2"))
        # No go.work the environment or a parent folder selects.
        self.assertEqual(env["GOWORK"], "off")

    def test_a_failed_build_is_an_input_error(self):
        self._pair()
        code, out = self._go(c.GoRunner(build=lambda binary: (1, "compile error")))
        self.assertEqual(code, 2)
        self.assertIn("compile error", out)

    def test_a_build_that_times_out_is_an_input_error(self):
        self._pair()

        def slow(binary):
            raise subprocess.TimeoutExpired(["go", "build"], c.BUILD_TIMEOUT)
        code, out = self._go(c.GoRunner(build=slow))
        self.assertEqual(code, 2)
        self.assertIn("timed out after 900 s", out)

    def test_a_build_that_cannot_start_is_an_input_error(self):
        self._pair()

        def missing(binary):
            raise FileNotFoundError("go")
        self.assertEqual(self._go(c.GoRunner(build=missing))[0], 2)

    def test_a_run_that_times_out_is_an_input_error(self):
        self._pair()
        code, out = self._go(c.GoRunner(build=_script("sleep 5"), run_timeout=0.2))
        self.assertEqual(code, 2, out)
        self.assertIn("cmd/parity timed out after 0.2 s", out)

    def test_a_run_printing_non_ascii_is_read_under_an_ascii_locale(self):
        # A child interpreter with an ASCII locale and no UTF-8 mode, where
        # the default text decoding of the run's output would raise.
        code = (
            "import parity_892_compare as c\n"
            "import test_parity_892_compare as t\n"
            "r = c.GoRunner(build=t._script(\"printf 'caf\\\\303\\\\251 \\\\377 done'\"))\n"
            "try:\n"
            "    status, out = r(['-ira', 'X=y'])\n"
            "finally:\n"
            "    r.close()\n"
            "print(status, ascii(out))\n")
        env = dict(os.environ, PYTHONUTF8="0", PYTHONCOERCECLOCALE="0", LC_ALL="C", LANG="C")
        p = subprocess.run([sys.executable, "-c", code], cwd=HERE, env=env,
                           capture_output=True, text=True, timeout=60)
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertIn("0 ", p.stdout)
        self.assertIn("done", p.stdout)
        self.assertIn("caf\\xe9 \\\\xff done", p.stdout)

    def _ascii_locale_child(self, body, fake):
        # Runs body in a child with an ASCII locale and a fake tool first on
        # PATH that prints a valid and an invalid UTF-8 byte sequence.
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, fake)
            with open(path, "w") as f:
                f.write("#!/bin/sh\nprintf 'caf\\303\\251 \\377 done'\nexit 0\n")
            os.chmod(path, 0o755)
            env = dict(os.environ, PYTHONUTF8="0", PYTHONCOERCECLOCALE="0", LC_ALL="C", LANG="C",
                       PATH=d + os.pathsep + os.environ.get("PATH", ""))
            p = subprocess.run([sys.executable, "-c", "import parity_892_compare as c\n" + body],
                               cwd=HERE, env=env, capture_output=True, text=True, timeout=60)
        self.assertEqual(p.returncode, 0, p.stderr)
        return p.stdout

    def test_git_output_is_read_with_undecodable_bytes_escaped(self):
        out = self._ascii_locale_child("print(ascii(c._git(['status'])))\n", "git")
        self.assertIn("caf\\xe9 \\\\xff done", out)

    def test_go_build_output_is_read_with_undecodable_bytes_escaped(self):
        unused = os.path.join(tempfile.gettempdir(), "unused")
        out = self._ascii_locale_child("print(ascii(c._go_build(%r)))\n" % unused, "go")
        self.assertIn("caf\\xe9 \\\\xff done", out)

    def _ascii_child_in_dir(self, body, files):
        # Runs body in a child with an ASCII locale and no UTF-8 mode, in a
        # folder (named d there) holding files, a {name: bytes} map.
        with tempfile.TemporaryDirectory() as d:
            for name, data in files.items():
                with open(os.path.join(d, name), "wb") as f:
                    f.write(data)
            env = dict(os.environ, PYTHONUTF8="0", PYTHONCOERCECLOCALE="0", LC_ALL="C", LANG="C")
            p = subprocess.run([sys.executable, "-c", "import parity_892_compare as c\nd = %r\n" % d + body],
                               cwd=HERE, env=env, capture_output=True, text=True, timeout=60)
        self.assertEqual(p.returncode, 0, p.stderr)
        return p.stdout

    def test_runs_file_is_read_as_utf_8_under_an_ascii_locale(self):
        line = "2020-01-06 IRA_PARITY abcdef01 Compl\u00e9ted\n".encode("utf-8")
        out = self._ascii_child_in_dir(
            "try:\n    c.read_runs(d, ['IRA_PARITY'])\nexcept c.InputError as e:\n    print(ascii(str(e)))\n",
            {"runs.txt": line})
        self.assertIn("not in the form", out)
        self.assertIn("Compl\\\\xe9ted", out)

    def test_results_file_is_read_as_utf_8_under_an_ascii_locale(self):
        out = self._ascii_child_in_dir("print(ascii(c._load(d + '/r.json')))\n",
                                       {"r.json": '{"name": "caf\u00e9"}'.encode("utf-8")})
        self.assertIn("caf\\xe9", out)

    def test_an_undecodable_results_file_is_an_input_error(self):
        path = os.path.join(self.dir, "bad.json")
        with open(path, "wb") as f:
            f.write(b'{"name": "caf\xff"}')
        with self.assertRaisesRegex(c.InputError, "cannot read"):
            c._load(path)

    def test_the_build_folder_is_removed_on_close(self):
        runner = c.GoRunner(build=_script("exit 0"))
        self.assertEqual(runner(["-ira", "X=y"])[0], 0)
        folder = os.path.dirname(runner.binary)
        self.assertTrue(os.path.isdir(folder))
        runner.close()
        self.assertFalse(os.path.exists(folder))
        runner.close()   # twice is harmless

    def test_the_timeouts_are_set(self):
        self.assertEqual((c.BUILD_TIMEOUT, c.RUN_TIMEOUT), (900, 600))


class RenderTest(unittest.TestCase):
    def test_render_writes_each_project_with_its_helper_and_needs_no_rates(self):
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "paste")
            c.render_all(out)
            self.assertEqual(sorted(os.listdir(out)), sorted(c.PAIRS["is"] + c.PAIRS["oos"]))
            with open(os.path.join(out, "IRA_D7F_PARITY", "main.py")) as f:
                src = f.read()
            self.assertIn('SHARE_QUANTITY = \'fractional\'', src)
            self.assertIn("CASH_BUFFER_FRACTION = 0.01", src)
            with open(os.path.join(HERE, "momentum", "parity_export.py")) as f, \
                    open(os.path.join(out, "IRA_D7F_PARITY", "parity_export.py")) as g:
                self.assertEqual(f.read(), g.read())

    def test_render_refuses_a_folder_inside_the_repository(self):
        with self.assertRaises(SystemExit):
            c.render_all(os.path.join(HERE, "paste-here"))

    def test_the_repository_check_matches_a_differently_cased_path(self):
        # On a case-insensitive Mac volume another spelling of the checkout
        # is the same folder; os.path.samefile says so.
        same = lambda a, b: a.lower() == b.lower()
        other = os.path.join(c.ROOT.upper(), "paste")
        with mock.patch.object(os.path, "samefile", same):
            self.assertTrue(c._inside_repo(other))
            self.assertFalse(c._inside_repo(os.path.join(os.path.dirname(c.ROOT), "elsewhere-x")))

    def test_render_refuses_an_existing_symlink_target(self):
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "paste")
            os.makedirs(os.path.join(out, "IRA_PARITY"))
            os.symlink(os.path.join(d, "elsewhere.py"), os.path.join(out, "IRA_PARITY", "main.py"))
            with self.assertRaises(SystemExit):
                c.render_all(out)
            self.assertFalse(os.path.exists(os.path.join(d, "elsewhere.py")))

    def test_render_refuses_to_overwrite_a_rendered_file(self):
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "paste")
            c.render_all(out)
            with open(os.path.join(out, "IRA_PARITY", "main.py"), "w") as f:
                f.write("pasted earlier")
            with self.assertRaises(SystemExit) as e:
                c.render_all(out)
            self.assertEqual(e.exception.code, 2)
            with open(os.path.join(out, "IRA_PARITY", "main.py")) as f:
                self.assertEqual(f.read(), "pasted earlier")

    def test_render_checks_every_target_before_writing_any(self):
        # One earlier file anywhere refuses the whole render: no run gets a
        # fresh main.py beside an earlier helper, nor fresh runs beside it.
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "paste")
            os.makedirs(os.path.join(out, "OOS_IRA_D7F_PARITY"))
            with open(os.path.join(out, "OOS_IRA_D7F_PARITY", "parity_export.py"), "w") as f:
                f.write("pasted earlier")
            with self.assertRaises(SystemExit) as e:
                c.render_all(out)
            self.assertEqual(e.exception.code, 2)
            self.assertEqual(os.listdir(out), ["OOS_IRA_D7F_PARITY"])
            self.assertEqual(os.listdir(os.path.join(out, "OOS_IRA_D7F_PARITY")), ["parity_export.py"])

    def test_a_file_appearing_after_the_check_is_a_refusal_and_nothing_is_left(self):
        # The exclusive write refuses a file that appears after the
        # existence check: exit 2, the earlier file kept, and the files this
        # render wrote removed, so no mixture is left.
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "paste")
            c.render_all(out)
            for name in ("main.py", "parity_export.py"):
                os.remove(os.path.join(out, "IRA_PARITY", name))
            with open(os.path.join(out, "IRA_D7F_PARITY", "parity_export.py"), "w") as f:
                f.write("pasted earlier")
            os.remove(os.path.join(out, "IRA_D7F_PARITY", "main.py"))
            with mock.patch.object(c.os.path, "lexists", return_value=False):
                with self.assertRaises(SystemExit) as e:
                    c.render_all(out)
            self.assertEqual(e.exception.code, 2)
            with open(os.path.join(out, "IRA_D7F_PARITY", "parity_export.py")) as f:
                self.assertEqual(f.read(), "pasted earlier")
            self.assertEqual(os.listdir(os.path.join(out, "IRA_PARITY")), [])
            self.assertEqual(os.listdir(os.path.join(out, "IRA_D7F_PARITY")), ["parity_export.py"])

    def test_an_ignored_go_file_with_a_non_ascii_name_is_found(self):
        # Without -z git quotes such a path ("caf\\303\\251.go"), and the .go
        # suffix check would miss the quoted form's closing quote.
        git = _clean_git("a" * 40, ignored="internal/caf\u00e9.go\n")
        with self.assertRaisesRegex(c.InputError, "ignored"):
            c.source_check(io.StringIO(), git=git, environ={})

    def test_a_write_error_while_rendering_removes_what_was_written(self):
        # A full disk or a name taken by a plain file is a refusal (exit 2)
        # that leaves none of this render's files, as a file that appeared.
        real_open = open
        seen = []

        def failing(path, mode="r", *a, **k):
            if mode == "x":
                seen.append(path)
                if len(seen) == 3:
                    raise OSError(28, "No space left on device")
            return real_open(path, mode, *a, **k)
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "paste")
            with mock.patch("builtins.open", failing):
                with self.assertRaises(SystemExit) as e:
                    c.render_all(out)
            self.assertEqual(e.exception.code, 2)
            for folder in os.listdir(out):
                self.assertEqual(os.listdir(os.path.join(out, folder)), [])

    def _render_failing_on_third_write(self, error):
        real_open = open
        seen = []

        def failing(path, mode="r", *a, **k):
            if mode == "x":
                seen.append((path, k.get("encoding")))
                if len(seen) == 3:
                    raise error
            return real_open(path, mode, *a, **k)
        return failing, seen

    def test_rendered_files_are_written_as_utf_8(self):
        failing, seen = self._render_failing_on_third_write(OSError(28, "full"))
        with tempfile.TemporaryDirectory() as d:
            with mock.patch("builtins.open", failing):
                with self.assertRaises(SystemExit):
                    c.render_all(os.path.join(d, "paste"))
        self.assertTrue(all(enc == "utf-8" for _, enc in seen))

    def test_any_error_while_rendering_is_a_refusal_and_nothing_is_left(self):
        failing, _ = self._render_failing_on_third_write(UnicodeEncodeError("ascii", "\u00e9", 0, 1, "x"))
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "paste")
            with mock.patch("builtins.open", failing):
                with self.assertRaises(SystemExit) as e:
                    c.render_all(out)
            self.assertEqual(e.exception.code, 2)
            for folder in os.listdir(out):
                self.assertEqual(os.listdir(os.path.join(out, folder)), [])

    def test_an_interrupt_while_rendering_removes_the_files_and_propagates(self):
        failing, _ = self._render_failing_on_third_write(KeyboardInterrupt())
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "paste")
            with mock.patch("builtins.open", failing):
                with self.assertRaises(KeyboardInterrupt):
                    c.render_all(out)
            for folder in os.listdir(out):
                self.assertEqual(os.listdir(os.path.join(out, folder)), [])

    def test_a_failed_removal_does_not_stop_the_cleanup_and_is_reported(self):
        failing, _ = self._render_failing_on_third_write(OSError(28, "full"))
        real_remove = os.remove
        tried = []

        def remove(path):
            tried.append(path)
            if len(tried) == 1:
                raise PermissionError(13, "denied")
            real_remove(path)
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "paste")
            err = io.StringIO()
            with mock.patch("builtins.open", failing), mock.patch.object(c.os, "remove", remove), \
                    mock.patch("sys.stderr", err):
                with self.assertRaises(SystemExit) as e:
                    c.render_all(out)
            self.assertEqual(e.exception.code, 2)
            self.assertEqual(len(tried), 2)
            self.assertIn(tried[0], err.getvalue())
            self.assertNotIn("nothing from this render was kept", err.getvalue())
            self.assertIn("kept: " + tried[0], err.getvalue())

    def test_a_run_folder_taken_by_a_plain_file_is_a_refusal(self):
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "paste")
            os.makedirs(out)
            with open(os.path.join(out, "IRA_D7F_PARITY"), "w") as f:
                f.write("a plain file")
            with self.assertRaises(SystemExit) as e:
                c.render_all(out)
            self.assertEqual(e.exception.code, 2)
            self.assertEqual(os.listdir(os.path.join(out, "IRA_PARITY")), [])

    def test_main_checks_the_source_again_after_the_build(self):
        seen = {}

        def fake_compare(directory, pair, calendar, runner, out):
            seen["runner"] = runner
            return 0
        with mock.patch.object(c, "source_state", return_value=("a" * 40, "go1.0 (GOROOT /g)")), \
                mock.patch.object(c, "compare", fake_compare), \
                mock.patch.object(c, "source_unchanged") as again:
            self.assertEqual(c.main(["compare"]), 0)
            seen["runner"].after_build()
        again.assert_called_once_with("a" * 40, "go1.0 (GOROOT /g)")

    def test_the_repository_check_resolves_a_symlinked_root(self):
        with tempfile.TemporaryDirectory() as d:
            real = os.path.join(os.path.realpath(d), "repo")
            os.mkdir(real)
            link = os.path.join(d, "link")
            os.symlink(real, link)
            saved = c.ROOT
            c.ROOT = link
            try:
                self.assertTrue(c._inside_repo(os.path.join(real, "paste")))
                self.assertTrue(c._inside_repo(os.path.join(link, "paste")))
                self.assertFalse(c._inside_repo(os.path.join(d, "elsewhere")))
            finally:
                c.ROOT = saved


if __name__ == "__main__":
    unittest.main()
