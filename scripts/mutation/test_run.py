"""The mutation driver's own rules: survivor keys, the baseline, and where a mutant sits.

The weekly job opens an issue only for a survivor the baseline does not
list (docs/manual/mutation-testing.md), so a key that moved with a line
number, or a baseline line read wrongly, would open an issue for nothing or
hide a new survivor.
"""
import unittest

import run


class Keys(unittest.TestCase):
    def test_key_has_no_line_number_and_collapses_whitespace(self):
        key = run.make_key("internal/orderplan/sale.go", "Plan", "CONDITIONALS_BOUNDARY@12", "\tif a  <  b {")
        self.assertEqual(key, "internal/orderplan/sale.go | Plan | CONDITIONALS_BOUNDARY@12 | if a < b {")

    def test_key_without_a_function(self):
        self.assertEqual(run.make_key("a.go", None, "X@1", "x"), "a.go | - | X@1 | x")

    def test_repeats_are_numbered(self):
        self.assertEqual(run.dedupe(["k", "j", "k", "k"]), ["k", "j", "k #2", "k #3"])

    def test_go_function_and_method_names(self):
        lines = ["package p", "func Plan(a int) int {", "\treturn a", "}",
                 "func (s *Sale) Next() bool {", "\treturn true", "}"]
        self.assertEqual(run.go_func_at(lines, 3), "Plan")
        self.assertEqual(run.go_func_at(lines, 6), "Sale.Next")
        self.assertIsNone(run.go_func_at(lines, 1))

    def test_python_function_and_method_names(self):
        self.assertEqual(run.py_func_name("sender.x_validate__mutmut_4"), "validate")
        self.assertEqual(run.py_func_name("sender.x__session_today__mutmut_1"), "_session_today")
        self.assertEqual(run.py_func_name("relay.xǁRelayǁsend__mutmut_12"), "Relay.send")


class Baseline(unittest.TestCase):
    def test_reads_verdicts_and_skips_comments(self):
        text = "# header\n\na.go | F | X@1 | if a || b { | untriaged\nb.py | g | mutmut | x = 1 | equivalent: same value\n"
        self.assertEqual(run.read_baseline(text), {"a.go | F | X@1 | if a || b {": "untriaged",
                                                   "b.py | g | mutmut | x = 1": "equivalent: same value"})

    def test_reads_a_not_run_verdict_with_its_reason(self):
        text = "a.go | F | X@1 | case a < b: | not-run: gremlins sees no coverage on a case\n"
        self.assertEqual(run.read_baseline(text), {"a.go | F | X@1 | case a < b:": "not-run: gremlins sees no coverage on a case"})
        with self.assertRaises(ValueError):
            run.read_baseline("a.go | F | X@1 | x | not-run:\n")

    def test_refuses_an_unknown_verdict(self):
        with self.assertRaisesRegex(ValueError, "line 1"):
            run.read_baseline("a.go | F | X@1 | x | fixed\n")

    def test_refuses_an_equivalent_without_a_reason(self):
        with self.assertRaises(ValueError):
            run.read_baseline("a.go | F | X@1 | x | equivalent:\n")

    def test_refuses_a_line_with_no_verdict(self):
        with self.assertRaises(ValueError):
            run.read_baseline("just-a-key\n")

    def test_new_and_gone(self):
        survivors = [{"key": "a"}, {"key": "b"}]
        new, gone = run.compare(survivors, {"b": "untriaged", "c": "untriaged"})
        self.assertEqual(new, [{"key": "a"}])
        self.assertEqual(gone, ["c"])

    def test_a_not_run_survivor_that_now_lives_is_new(self):
        # A not-run verdict covers a mutant the tester did not run; once it runs and lives it is a real survivor.
        lived = {"key": "a.go | F | X@1 | case x:", "status": "lived"}
        still = {"key": "b.go | F | X@1 | case y:", "status": "not covered"}
        untriaged = {"key": "c.go | F | X@1 | if z {", "status": "lived"}
        new, _ = run.compare([lived, still, untriaged], {lived["key"]: "not-run: case", still["key"]: "not-run: case",
                                                        untriaged["key"]: "untriaged"})
        self.assertEqual(new, [lived])


class Go(unittest.TestCase):
    def test_only_lived_and_not_covered_survive(self):
        report = {"files": [{"file_name": "sale.go", "mutations": [
            {"type": "CONDITIONALS_BOUNDARY", "status": "LIVED", "line": 2, "column": 7},
            {"type": "ARITHMETIC_BASE", "status": "NOT COVERED", "line": 3, "column": 9},
            {"type": "CONDITIONALS_NEGATION", "status": "KILLED", "line": 2, "column": 7},
            {"type": "CONDITIONALS_NEGATION", "status": "TIMED OUT", "line": 2, "column": 7}]}]}
        lines = ["func Plan() {", "\tif a < b {", "\t\tc = a + b", "}"]
        got = run.go_survivors(report, "internal/orderplan", lambda p: lines)
        self.assertEqual([(s["path"], s["line"], s["status"], s["func"], s["what"]) for s in got],
                         [("internal/orderplan/sale.go", 2, "lived", "Plan", "CONDITIONALS_BOUNDARY@7"),
                          ("internal/orderplan/sale.go", 3, "not covered", "Plan", "ARITHMETIC_BASE@9")])


class MessageOnly(unittest.TestCase):
    def at(self, text, operator):
        """The gremlins column (1-based) of operator's first occurrence in text."""
        return text.index(operator) + 1

    def test_arithmetic_inside_a_message_is_message_only(self):
        for text, op in [('\treturn fmt.Errorf("order %d: %w", i+1, err)', "+"),
                         ('\tdirection = fmt.Sprintf("a decrease of %s", -c)', "-c")]:
            for kind in ("ARITHMETIC_BASE", "INVERT_NEGATIVES"):
                what = "{}@{}".format(kind, self.at(text, op))
                self.assertTrue(run.message_only({"what": what, "text": text}), (what, text))

    def test_arithmetic_outside_the_call_on_a_message_line_is_not(self):
        text = '\tout := g.refusal(o, f, fmt.Sprintf("order %d", i+1), held-working)'
        self.assertFalse(run.message_only({"what": "ARITHMETIC_BASE@{}".format(self.at(text, "-w")), "text": text}))
        self.assertTrue(run.message_only({"what": "ARITHMETIC_BASE@{}".format(self.at(text, "+")), "text": text}))

    def test_a_parenthesis_inside_a_string_does_not_move_the_call_end(self):
        # An open parenthesis in the format string must not stretch the call over the arithmetic after it.
        text = '\tx := fmt.Sprintf("(%d", a) + b-c'
        self.assertFalse(run.message_only({"what": "ARITHMETIC_BASE@{}".format(self.at(text, "-c")), "text": text}))
        # A closing one must not end the call before the arithmetic inside it.
        text = '\treturn fmt.Errorf("step 1) %d", i+1)'
        self.assertTrue(run.message_only({"what": "ARITHMETIC_BASE@{}".format(self.at(text, "+")), "text": text}))
        # Escaped quotes, raw strings and rune literals are skipped the same way.
        text = '\treturn fmt.Errorf("a \\" ) %d", `)`, \')\', i+1)'
        self.assertTrue(run.message_only({"what": "ARITHMETIC_BASE@{}".format(self.at(text, "+")), "text": text}))

    def test_a_condition_on_a_message_line_is_not(self):
        self.assertFalse(run.message_only({"what": "CONDITIONALS_BOUNDARY@3",
                                           "text": 'return fmt.Errorf("x %d", n), n > 0'}))
        self.assertFalse(run.message_only({"what": "ARITHMETIC_BASE@3", "text": "quantity := held - working"}))
        self.assertFalse(run.message_only({"what": "mutmut", "text": 'raise ValueError("x")'}))


class Python(unittest.TestCase):
    def test_relay_is_mutated_only_in_its_retire_resend_and_session_rules(self):
        self.assertTrue(run.in_scope("sender.x_validate__mutmut_4"))
        self.assertTrue(run.in_scope("orders.x_parse_execution_time__mutmut_31"))
        self.assertTrue(run.in_scope("relay.x_resend_date__mutmut_1"))
        self.assertTrue(run.in_scope("relay.xǁRelayǁ_settle__mutmut_12"))
        self.assertTrue(run.in_scope("relay.x_retire_order__mutmut_2"))
        self.assertFalse(run.in_scope("relay.x_journalled_fills__mutmut_1"))
        self.assertFalse(run.in_scope("relay.xǁOutboxǁsave__mutmut_1"))

    def test_results_lines(self):
        text = "    sender.x_validate__mutmut_4: survived\n    sender.x_f__mutmut_1: no tests\nnoise\n"
        self.assertEqual(run.parse_results(text), [("sender.x_validate__mutmut_4", "survived"),
                                                    ("sender.x_f__mutmut_1", "no tests")])

    def test_mutant_line_maps_to_the_original_file(self):
        mutated = ["def x_f__mutmut_orig(a):", "    b = 1", "    return a < b",
                   "def x_f__mutmut_1(a):", "    b = 1", "    return a <= b"]
        spans = {"x_f__mutmut_orig": [1, 3], "x_f__mutmut_1": [4, 6]}
        self.assertEqual(run.mutant_line(mutated, spans, "m.x_f__mutmut_1", 40), (42, "    return a <= b"))

    def test_a_mutated_default_argument_keys_without_the_mutant_number(self):
        # mutmut mutates a simple default on the def line itself; the key must not carry the shifting __mutmut_N.
        mutated = ["def x_f__mutmut_orig(a, b=1):", "    return a < b",
                   "def x_f__mutmut_7(a, b=2):", "    return a < b"]
        spans = {"x_f__mutmut_orig": [1, 2], "x_f__mutmut_7": [3, 4]}
        self.assertEqual(run.mutant_line(mutated, spans, "m.x_f__mutmut_7", 40), (40, "def x_f(a, b=2):"))

    def test_an_unchecked_mutant_in_scope_is_reported(self):
        results = [("sender.x_f__mutmut_1", "not checked"), ("sender.x_f__mutmut_2", "killed"),
                   ("relay.x_journalled_fills__mutmut_1", "not checked"), ("orders.x_g__mutmut_3", "timeout")]
        self.assertEqual(run.unchecked(results), ["sender.x_f__mutmut_1"])

    def test_an_interrupted_check_stops_the_run_too(self):
        # mutmut's "check was interrupted by user" is pytest's exit 2, a collection error among them: not a result.
        results = [("orders.x_g__mutmut_1", "check was interrupted by user"), ("orders.x_g__mutmut_2", "segfault")]
        self.assertEqual(run.unchecked(results), ["orders.x_g__mutmut_1"])
        self.assertIn("segfault", run.PY_UNSETTLED)

    def test_the_report_lists_mutants_that_timed_out_or_were_suspicious_or_skipped(self):
        text = run.render([], [], [], {}, {}, 60, [("orders.x_g__mutmut_3", "timeout"), ("sender.x_h__mutmut_1", "skipped")])
        self.assertIn("- `orders.x_g__mutmut_3`: timeout", text)
        self.assertIn("- `sender.x_h__mutmut_1`: skipped", text)

    def test_def_lines_include_methods(self):
        self.assertEqual(run.def_lines("import x\n\ndef f():\n    pass\nclass C:\n    def m(self):\n        pass\n"),
                         {"f": 3, "C.m": 6})

    def test_only_tests_that_import_a_mutated_module_run(self):
        files = {"test_sender.py": "from sender import OrderRequest\n",
                 "test_loop.py": "import relay\nimport loop\n",
                 "test_cli.py": "import cli\n",
                 "test_scenarios.py": "from relay import Relay\n",
                 "test_orders.py": "from orders import collect_broker_orders, x\n"}
        self.assertEqual(run.order_path_tests(files, ["sender.py", "orders.py", "relay.py"], ["test_scenarios.py"]),
                         ["tests/test_loop.py", "tests/test_orders.py", "tests/test_sender.py"])

    def test_config_lists_every_value(self):
        cfg = run.mutmut_config(["sender.py"], ["loop.py"], ["tests/test_sender.py"])
        self.assertIn("source_paths=\n    sender.py\n", cfg)
        self.assertIn("also_copy=\n    loop.py\n", cfg)
        self.assertIn("pytest_add_cli_args_test_selection=\n    tests/test_sender.py\n", cfg)
        self.assertIn("do_not_mutate_patterns=\n", cfg)
        # The suites are unittest's: pytest's log capture would format a
        # record a test deliberately leaves unformattable.
        self.assertIn("pytest_add_cli_args=\n    -p\n    no:logging\n", cfg)
        # A mutant that makes a test wait is stopped at five times the
        # tests' own time, not mutmut's fifteen.
        self.assertIn("timeout_multiplier=5\n", cfg)


if __name__ == "__main__":
    unittest.main()
