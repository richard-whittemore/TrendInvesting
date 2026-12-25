"""Tests for parity_892_compare.py, the local step of the D7-F IRA parity
runs (docs/research/parity-892-runbook.md): rendering the paste files and
comparing the saved QuantConnect results with cmd/parity -ira, failing
closed. The Go comparator is replaced by a stand-in runner; every input is
synthetic. Standard library only.
"""
import io
import json
import os
import subprocess
import tempfile
import unittest

import build_variants
import parity_892_compare as c

HERE = os.path.dirname(os.path.abspath(__file__))

_ALL_PASS = tuple((n, "PASS") for n in c.REQUIRED)


def _row(run, name, result):
    compared = 0 if name == "differences" else 3
    failures = 0 if result == "PASS" else 1
    return "| {} | {} | t | {} | {} | 0 | {} |\n".format(run, name, compared, failures, result)


def _table(run, results, verdict=None):
    """A report in cmd/parity's shape (internal/parity/parity.go Markdown)."""
    if verdict is None:
        verdict = "PASS" if all(r == "PASS" for _, r in results) else "FAIL"
    rows = "".join(_row(run, n, r) for n, r in results)
    return "- {}: 3 months\n\n{}\n{}\n{}\n**Overall: {}**\n\nNo differences.\n".format(
        run, c._HEADER, c._RULE, rows, verdict)


def _event(order_id, n, status="filled"):
    return {"orderId": order_id, "orderEventId": n, "time": 917989200.0 + n, "status": status,
            "fillQuantity": 1.0 if status == "filled" else 0.0}


def _orders():
    return {"2": {"id": 2, "tag": "IRAPARITY1 {}", "events": [_event(2, 1, "submitted"), _event(2, 2)]},
            "1": {"id": 1, "tag": "IRAORD1 2020-01 buy", "events": [_event(1, 1, "submitted"), _event(1, 2)]}}


_STATS = {"Fundamentals": "reads=1 hits=2", "IraParity": "delay=1 logged=2 bytes=9 dummies=0 lost=0"}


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
    return _Runner({r: (0, _table(r, _ALL_PASS)) for r in c.PAIRS[pair]})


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

    def tearDown(self):
        self.tmp.cleanup()

    def _path(self, run):
        return os.path.join(self.dir, run + "_results.json")

    def _results(self, run, orders=None, stats=None, extra=None):
        body = {"runtimeStatistics": dict(_STATS) if stats is None else stats,
                "orders": _orders() if orders is None else orders}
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
        self.assertIn("IRA_D7F_PARITY ira-plan PASS", out)
        self.assertIn("IRA_D7F_PARITY differences PASS", out)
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
        self.assertEqual(args[args.index("-ira-calendar") + 1], self.calendar)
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
            return 0, _table(run, _ALL_PASS)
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

    # The report, read strictly.

    def test_a_failing_check_fails_the_run_and_exits_one(self):
        self._pair()
        failing = tuple((n, "FAIL" if n == "ira-plan" else r) for n, r in _ALL_PASS)
        runner = _Runner({"IRA_PARITY": (0, _table("IRA_PARITY", _ALL_PASS)),
                          "IRA_D7F_PARITY": (1, _table("IRA_D7F_PARITY", failing))})
        code, out = self._compare("is", runner)
        self.assertEqual(code, 1)
        self.assertIn("IRA_D7F_PARITY ira-plan FAIL", out)
        self.assertIn("Overall: FAIL", out)

    def test_each_check_missing_from_a_report_fails(self):
        for name in c.REQUIRED:
            with self.subTest(name=name):
                self._pair()
                short = tuple(x for x in _ALL_PASS if x[0] != name)
                runner = _Runner({r: (0, _table(r, short)) for r in c.PAIRS["is"]})
                code, out = self._compare("is", runner)
                self.assertEqual(code, 1, out)
                self.assertIn("IRA_PARITY {} MISSING".format(name), out)

    def test_every_check_cmd_parity_emits_is_required(self):
        self.assertEqual(c.REQUIRED, ("ira-months", "ira-export", "ira-plan", "ira-scale", "ira-orders",
                                      "ira-sequence", "differences"))

    def _bad_report(self, report, status=0):
        self._pair()
        runner = _Runner({"IRA_PARITY": (0, _table("IRA_PARITY", _ALL_PASS)), "IRA_D7F_PARITY": (status, report)})
        return self._compare("is", runner)

    def test_a_check_reported_twice_is_an_input_error(self):
        code, out = self._bad_report(_table("IRA_D7F_PARITY", _ALL_PASS + (("ira-plan", "PASS"),)))
        self.assertEqual(code, 2, out)

    def test_a_malformed_row_is_an_input_error(self):
        report = _table("IRA_D7F_PARITY", _ALL_PASS).replace("| ira-plan | t | 3 | 0 | 0 | PASS |",
                                                             "| ira-plan | t | 3 | 0 | 0 | FAIL")
        self.assertEqual(self._bad_report(report)[0], 2)

    def test_a_row_whose_result_contradicts_its_counts_is_an_input_error(self):
        report = _table("IRA_D7F_PARITY", _ALL_PASS).replace("| ira-plan | t | 3 | 0 |", "| ira-plan | t | 3 | 2 |")
        self.assertEqual(self._bad_report(report)[0], 2)

    def test_a_check_that_compared_nothing_cannot_pass(self):
        report = _table("IRA_D7F_PARITY", _ALL_PASS).replace("| ira-orders | t | 3 |", "| ira-orders | t | 0 |")
        self.assertEqual(self._bad_report(report)[0], 2)

    def test_a_verdict_contradicting_the_rows_is_an_input_error(self):
        self.assertEqual(self._bad_report(_table("IRA_D7F_PARITY", _ALL_PASS, verdict="FAIL"), status=1)[0], 2)

    def test_two_verdicts_are_an_input_error(self):
        report = _table("IRA_D7F_PARITY", _ALL_PASS) + "\n**Overall: PASS**\n"
        self.assertEqual(self._bad_report(report)[0], 2)

    def test_no_verdict_is_an_input_error(self):
        report = _table("IRA_D7F_PARITY", _ALL_PASS).replace("**Overall: PASS**", "")
        self.assertEqual(self._bad_report(report)[0], 2)

    def test_a_pass_needs_the_tool_to_exit_zero_too(self):
        self.assertEqual(self._bad_report(_table("IRA_D7F_PARITY", _ALL_PASS), status=1)[0], 2)

    def test_a_report_saying_fail_while_the_tool_exits_zero_is_an_input_error(self):
        failing = tuple((n, "FAIL" if n == "ira-scale" else r) for n, r in _ALL_PASS)
        self.assertEqual(self._bad_report(_table("IRA_D7F_PARITY", failing), status=0)[0], 2)

    def test_a_row_of_another_run_is_an_input_error(self):
        report = _table("IRA_D7F_PARITY", _ALL_PASS).replace("| IRA_D7F_PARITY | ira-plan", "| IRA_PARITY | ira-plan")
        self.assertEqual(self._bad_report(report)[0], 2)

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
        with self.assertRaisesRegex(c.InputError, "both"):
            self._orders_of("IRA_PARITY")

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
        self._results("IRA_D7F_PARITY", stats=dict(_STATS, Fundamentals="reads=1 hits=3"))
        code, out = self._compare("is", _passing("is"))
        self.assertEqual(code, 1, out)
        self.assertIn("pair is: FAIL", out)
        self.assertIn("different Fundamentals readings", out)
        self.assertIn("Overall: FAIL", out)

    def test_a_run_that_lost_an_export_fails(self):
        self._results("IRA_PARITY")
        self._results("IRA_D7F_PARITY", stats=dict(_STATS, IraParity="delay=1 logged=2 bytes=9 dummies=0 lost=1"))
        code, out = self._compare("is", _passing("is"))
        self.assertEqual(code, 1, out)
        self.assertIn("IRA_D7F_PARITY lost IRA exports: FAIL", out)

    def test_a_missing_or_unreadable_iraparity_reading_is_an_input_error(self):
        for reading in (None, "delay=1 logged=2", "lost=x", "lost=0 lost=0"):
            with self.subTest(reading=reading):
                stats = dict(_STATS)
                if reading is None:
                    del stats["IraParity"]
                else:
                    stats["IraParity"] = reading
                self._results("IRA_PARITY")
                self._results("IRA_D7F_PARITY", stats=stats)
                self.assertEqual(self._compare("is", _Runner({}))[0], 2)

    # Other inputs.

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

    def test_render_refuses_an_existing_symlink_target(self):
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "paste")
            os.makedirs(os.path.join(out, "IRA_PARITY"))
            os.symlink(os.path.join(d, "elsewhere.py"), os.path.join(out, "IRA_PARITY", "main.py"))
            with self.assertRaises(SystemExit):
                c.render_all(out)
            self.assertFalse(os.path.exists(os.path.join(d, "elsewhere.py")))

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
