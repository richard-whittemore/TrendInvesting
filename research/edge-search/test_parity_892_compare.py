"""Tests for parity_892_compare.py, the local step of the D7-F IRA parity
runs (docs/research/parity-892-runbook.md): rendering the paste files and
comparing the saved QuantConnect results with cmd/parity -ira, failing
closed. The Go comparator is replaced by a stand-in runner; every input is
synthetic. Standard library only.
"""
import io
import json
import os
import tempfile
import unittest

import build_variants
import parity_892_compare as c

HERE = os.path.dirname(os.path.abspath(__file__))


def _table(run, results):
    rows = "".join("| {} | {} | t | 3 | 0 | 0 | {} |\n".format(run, name, r) for name, r in results)
    return "- {}: 3 months\n\n| Run | Check | Threshold | Compared | Failures | Max difference | Result |\n" \
           "| --- | --- | --- | --- | --- | --- | --- |\n{}".format(run, rows)


_ALL_PASS = (("ira-months", "PASS"), ("ira-export", "PASS"), ("ira-plan", "PASS"), ("ira-scale", "PASS"),
             ("ira-orders", "PASS"), ("ira-sequence", "PASS"))


class _Runner:
    """Stands in for go run ./cmd/parity: records each call and answers
    with the exit code and report given for the run named in it."""

    def __init__(self, answers):
        self.answers, self.calls = answers, []

    def __call__(self, args):
        self.calls.append(args)
        run = [a.split("=", 1)[0] for a in args if "=" in a][0]
        code, out = self.answers[run]
        return code, out


class CompareTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = self.tmp.name
        self.calendar = os.path.join(self.dir, "calendar.json")
        with open(self.calendar, "w") as f:
            json.dump(["2020-01-02"], f)

    def tearDown(self):
        self.tmp.cleanup()

    def _results(self, run, orders=None, stats=None):
        body = {"runtimeStatistics": stats if stats is not None else {"Fundamentals": "reads=1 hits=2"},
                "orders": orders if orders is not None else {"2": {"id": 2, "tag": "IRAPARITY1 {}"},
                                                             "1": {"id": 1, "tag": "IRAORD1 2020-01 buy"}}}
        with open(os.path.join(self.dir, run + "_results.json"), "w") as f:
            json.dump(body, f)

    def _compare(self, pair, runner):
        out = io.StringIO()
        code = c.compare(self.dir, pair, self.calendar, runner, out)
        return code, out.getvalue()

    def test_a_pair_whose_checks_all_pass_exits_zero(self):
        for run in c.PAIRS["is"]:
            self._results(run)
        runner = _Runner({r: (0, _table(r, _ALL_PASS)) for r in c.PAIRS["is"]})
        code, out = self._compare("is", runner)
        self.assertEqual(code, 0, out)
        self.assertIn("IRA_D7F_PARITY ira-plan PASS", out)
        self.assertIn("IRA_PARITY Fundamentals reads=1 hits=2", out)
        self.assertIn("Overall: PASS", out)

    def test_each_run_is_compared_on_its_planned_months_and_the_calendar(self):
        for run in c.PAIRS["oos"]:
            self._results(run)
        runner = _Runner({r: (0, _table(r, _ALL_PASS)) for r in c.PAIRS["oos"]})
        self._compare("oos", runner)
        months = ",".join("%04d-%02d" % m for m in build_variants.PARITY_MONTHS_OOS)
        args = runner.calls[0]
        self.assertIn("-ira", args)
        self.assertIn("OOS_IRA_PARITY=" + months, args)
        self.assertEqual(args[args.index("-ira-calendar") + 1], self.calendar)
        orders = args[args.index("-ira") + 1].split("=", 1)[1]
        with open(orders) as f:
            self.assertEqual([o["id"] for o in json.load(f)], [1, 2])   # a list, in ID order

    def test_a_failing_check_fails_the_run_and_exits_one(self):
        for run in c.PAIRS["is"]:
            self._results(run)
        failing = tuple((n, "FAIL" if n == "ira-plan" else r) for n, r in _ALL_PASS)
        runner = _Runner({"IRA_PARITY": (0, _table("IRA_PARITY", _ALL_PASS)),
                          "IRA_D7F_PARITY": (1, _table("IRA_D7F_PARITY", failing))})
        code, out = self._compare("is", runner)
        self.assertEqual(code, 1)
        self.assertIn("IRA_D7F_PARITY ira-plan FAIL", out)
        self.assertIn("Overall: FAIL", out)

    def test_a_report_saying_fail_fails_even_when_the_tool_exits_zero(self):
        for run in c.PAIRS["is"]:
            self._results(run)
        failing = tuple((n, "FAIL" if n == "ira-scale" else r) for n, r in _ALL_PASS)
        runner = _Runner({r: (0, _table(r, failing)) for r in c.PAIRS["is"]})
        self.assertEqual(self._compare("is", runner)[0], 1)

    def test_a_report_missing_a_required_check_fails(self):
        for run in c.PAIRS["is"]:
            self._results(run)
        short = tuple(x for x in _ALL_PASS if x[0] != "ira-sequence")
        runner = _Runner({r: (0, _table(r, short)) for r in c.PAIRS["is"]})
        code, out = self._compare("is", runner)
        self.assertEqual(code, 1)
        self.assertIn("ira-sequence MISSING", out)

    def test_the_tool_unable_to_compare_is_an_input_error(self):
        for run in c.PAIRS["is"]:
            self._results(run)
        runner = _Runner({r: (2, "parity: no tagged order") for r in c.PAIRS["is"]})
        code, out = self._compare("is", runner)
        self.assertEqual(code, 2)
        self.assertIn("could not compare", out)

    def test_a_missing_results_file_is_an_input_error_and_nothing_runs(self):
        self._results("IRA_PARITY")
        runner = _Runner({})
        code, out = self._compare("is", runner)
        self.assertEqual(code, 2)
        self.assertIn("IRA_D7F_PARITY_results.json", out)
        self.assertEqual(runner.calls, [])

    def test_an_unreadable_results_file_is_an_input_error(self):
        self._results("IRA_PARITY")
        with open(os.path.join(self.dir, "IRA_D7F_PARITY_results.json"), "w") as f:
            f.write("{not json")
        self.assertEqual(self._compare("is", _Runner({}))[0], 2)

    def test_results_without_orders_are_an_input_error(self):
        self._results("IRA_PARITY")
        with open(os.path.join(self.dir, "IRA_D7F_PARITY_results.json"), "w") as f:
            json.dump({"runtimeStatistics": {}}, f)
        code, out = self._compare("is", _Runner({}))
        self.assertEqual(code, 2)
        self.assertIn("no orders", out)

    def test_an_order_without_an_integer_id_is_an_input_error(self):
        self._results("IRA_PARITY")
        self._results("IRA_D7F_PARITY", orders={"1": {"Id": 1, "Tag": "x"}})
        self.assertEqual(self._compare("is", _Runner({}))[0], 2)

    def test_a_list_of_orders_is_accepted_as_is(self):
        self._results("IRA_PARITY", orders=[{"id": 3, "tag": "a"}, {"id": 1, "tag": "b"}])
        self.assertEqual([o["id"] for o in c.orders_of(os.path.join(self.dir, "IRA_PARITY_results.json"))], [1, 3])

    def test_a_missing_calendar_is_an_input_error(self):
        for run in c.PAIRS["is"]:
            self._results(run)
        os.remove(self.calendar)
        self.assertEqual(self._compare("is", _Runner({}))[0], 2)

    def test_both_pairs_need_all_four_runs(self):
        for run in c.PAIRS["is"]:
            self._results(run)
        self.assertEqual(self._compare("both", _Runner({}))[0], 2)

    def test_an_unknown_pair_is_refused(self):
        with self.assertRaises(SystemExit):
            c.main(["compare", "--pair", "all"])

    def test_the_comparator_is_built_on_the_shared_machine_limits(self):
        # Built, not "go run": go run reports the tool's exit 2 (cannot
        # compare) as its own exit 1, which would read as a FAIL.
        cmd, env = c.go_build_command("/x/parity")
        self.assertEqual(cmd, ["go", "build", "-o", "/x/parity", "./cmd/parity"])
        self.assertEqual((env["GOMAXPROCS"], env["GOFLAGS"]), ("3", "-p=2"))

    def test_a_failed_build_is_an_input_error(self):
        for run in c.PAIRS["is"]:
            self._results(run)
        code, out = self._compare("is", c.GoRunner(build=lambda work: (1, "compile error")))
        self.assertEqual(code, 2)
        self.assertIn("compile error", out)


class RenderTest(unittest.TestCase):
    def test_render_writes_each_project_with_its_helper(self):
        with tempfile.TemporaryDirectory() as d:
            rates = os.path.join(d, "TB3MS.csv")
            with open(rates, "w") as f:
                f.write("observation_date,TB3MS\n1991-12-01,4.00\n1992-01-01,3.80\n")
            out = os.path.join(d, "paste")
            c.render_all(rates, out)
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
            c.render_all("unused.csv", os.path.join(HERE, "paste-here"))


if __name__ == "__main__":
    unittest.main()
