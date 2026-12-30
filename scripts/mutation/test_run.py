"""The mutation driver's own rules: survivor keys, the baseline, and where a mutant sits.

The weekly job opens an issue only for a survivor the baseline does not
list (docs/manual/mutation-testing.md), so a key that moved with a line
number, or a baseline line read wrongly, would open an issue for nothing or
hide a new survivor.
"""
import ast
import fnmatch
import json
import re
import shlex
import tempfile
import unittest
from pathlib import Path
from unittest import mock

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


class GoRun(unittest.TestCase):
    def manual_package_rerun(self, manual):
        section = manual.split("## What to do with a survivor\n", 1)[1].split("\n## ", 1)[0]
        commands = re.findall(r"`(?:``\w*\n)?\s*(go tool gremlins unleash\b[^`]+)`", section)
        self.assertEqual(len(commands), 1, "expected one gremlins rerun in 'What to do with a survivor'")
        command = commands[0].strip().replace("\\\n", "")
        self.assertNotIn("\n", command, "missing line continuation in 'What to do with a survivor', step 2")
        return shlex.split(command)

    def test_manual_package_rerun_rejects_a_missing_continuation(self):
        manual = (run.ROOT / "docs/manual/mutation-testing.md").read_text()
        broken = manual.replace("--invert-logical \\\n", "--invert-logical \n", 1)
        self.assertNotEqual(broken, manual)
        with self.assertRaisesRegex(AssertionError, "missing line continuation"):
            self.manual_package_rerun(broken)

    def test_manual_package_rerun_matches_the_driver(self):
        manual = (run.ROOT / "docs/manual/mutation-testing.md").read_text()
        command = self.manual_package_rerun(manual)

        # Step 2 of "What to do with a survivor" omits the exclusions for every other package.
        package = "internal/targetweight/momentum"
        self.assertEqual([name for name, files in run.GO_TARGETS if files], [package])
        expected = run.go_command(package, dict(run.GO_TARGETS)[package], 4, Path("$TMPDIR/rerun.json"))
        self.assertEqual(command, expected)

    def test_the_kinds_the_baseline_was_not_recorded_with_are_off(self):
        cmd = run.go_command("internal/orderplan", [], 4, Path("out.json"))
        for flag in ("--invert-assignments=false", "--invert-bwassign=false", "--remove-self-assignments=false",
                     "--invert-logical"):
            self.assertIn(flag, cmd)
        self.assertEqual(cmd[-1], "./internal/orderplan")

    def test_each_mutant_runs_the_whole_package_suite(self):
        # The baseline was recorded with every mutant run against the
        # package's whole suite (docs/manual/mutation-testing.md, "Reading
        # the report"); gremlins 0.10 selects tests per mutant by default.
        cmd = run.go_command("internal/orderplan", [], 4, Path("out.json"))
        self.assertIn("--test-selection=false", cmd)

    def test_a_mutant_with_no_verdict_is_named(self):
        statuses = ["KILLED", "LIVED", "TIMED OUT", "ERRORED", "RUN TIMED OUT", "FLAKY", "SKIPPED", "NOT VIABLE"]
        report = {"files": [{"file_name": "a.go", "mutations": [
            {"status": s, "type": "CONDITIONALS_NEGATION", "line": n, "column": 7}
            for n, s in enumerate(statuses, 1)]}]}
        lines = ["x  {}".format(n) for n in range(1, len(statuses) + 1)]
        self.assertEqual(run.go_no_verdict(report, "internal/orderplan", lambda p: lines),
                         [("internal/orderplan/a.go:{} CONDITIONALS_NEGATION@7".format(n), statuses[n - 1],
                           "internal/orderplan/a.go | - | CONDITIONALS_NEGATION@7 | x {}".format(n))
                          for n in (3, 4, 5, 6, 7, 8)])

    def test_a_baseline_mutant_with_no_verdict_is_not_gone(self):
        # The second of two identical lines has a numbered key: with no verdict on either, both lines are kept.
        baseline = {"k": "untriaged", "k #2": "untriaged", "j": "untriaged"}
        _, gone = run.compare([], baseline, [("a.go:3 X@1", "ERRORED", "k")])
        self.assertEqual(gone, ["j"])

    def test_the_report_lists_a_baseline_mutant_with_no_verdict_as_unsettled(self):
        key = "internal/orderplan/a.go | F | ARITHMETIC_BASE@7 | a + b"
        baseline = {key: "untriaged"}
        others = [("internal/orderplan/a.go:3 ARITHMETIC_BASE@7", "RUN TIMED OUT", key)]
        new, gone = run.compare([], baseline, others)
        text = run.render([], new, gone, baseline, {}, 60, others)
        removals = text.split("remove them from the baseline)")[1].split("## ")[0]
        self.assertNotIn(key, removals)
        self.assertIn("RUN TIMED OUT (keep its baseline line: `{}`)".format(key), text)

    def test_the_report_heads_the_list_of_mutants_with_no_verdict(self):
        text = run.render([], [], [], {}, {}, 60, [("internal/orderplan/a.go:3 ARITHMETIC_BASE@7", "ERRORED", "k")])
        self.assertIn("## Mutants with no verdict, or suspicious, skipped or crashed", text)
        self.assertIn("- `internal/orderplan/a.go:3 ARITHMETIC_BASE@7`: ERRORED", text)


class GoReport(unittest.TestCase):
    good = {"schema_version": 1, "baseline_verified": True, "files": [
        {"file_name": "a.go", "mutations": [{"status": "KILLED", "type": "X", "line": 1, "column": 1}]}]}

    def test_a_verified_report_is_accepted(self):
        run.check_go_report(self.good, "r.json")

    def test_a_report_that_is_no_evidence_is_refused(self):
        unfinished = [{"file_name": "a.go", "mutations": [dict(self.good["files"][0]["mutations"][0], status=s)]}
                      for s in ("RUNNABLE", "NEW STATUS")]
        for change, why in [({"schema_version": None}, "schema_version"), ({"schema_version": 2}, "schema_version"),
                            ({"baseline_verified": False}, "baseline_verified"),
                            ({"baseline_verified": None}, "baseline_verified"), ({"files": None}, "files"),
                            ({"files": unfinished[:1]}, "RUNNABLE"), ({"files": unfinished[1:]}, "NEW STATUS")]:
            with self.assertRaisesRegex(SystemExit, "r.json.*" + why):
                run.check_go_report(dict(self.good, **change), "r.json")
        with self.assertRaisesRegex(SystemExit, "schema_version"):
            run.check_go_report({}, "r.json")

    def test_a_report_that_is_no_json_object_is_refused(self):
        for report in ([], None, "report", 1):
            with self.subTest(report=report), self.assertRaisesRegex(SystemExit, "r.json.*no JSON object"):
                run.check_go_report(report, "r.json")

    def test_a_malformed_record_is_refused(self):
        record = self.good["files"][0]["mutations"][0]
        files = [("a file that is no object", ["a.go"]), ("file_name", [{"mutations": [record]}]),
                 ("file_name", [{"file_name": 3, "mutations": [record]}]), ("mutations", [{"file_name": "a.go"}]),
                 ("mutations", [{"file_name": "a.go", "mutations": {}}]),
                 ("a mutation that is no object", [{"file_name": "a.go", "mutations": ["KILLED"]}])]
        for field, bad in [("type", 3), ("status", 3), ("line", "1"), ("line", 0), ("line", True),
                           ("column", "1"), ("column", 0), ("column", True)]:
            files.append((field, [{"file_name": "a.go", "mutations": [dict(record, **{field: bad})]}]))
        for field in ("type", "status", "line", "column"):
            short = {k: v for k, v in record.items() if k != field}
            files.append((field, [{"file_name": "a.go", "mutations": [short]}]))
        for why, bad in files:
            with self.subTest(why=why, files=bad):
                with self.assertRaisesRegex(SystemExit, "r.json.*" + why):
                    run.check_go_report(dict(self.good, files=bad), "r.json")
        with self.assertRaisesRegex(SystemExit, "schema_version"):
            run.check_go_report(dict(self.good, schema_version=True), "r.json")

    def test_every_mutant_must_sit_on_a_real_position_whatever_its_status(self):
        # A record off its file, or under another name for it, would key its
        # baseline line differently and report that line as gone.
        lines = {"internal/x/a.go": ["a := b", "\u00e9"]}
        def at(file_name="a.go", line=1, column=1, status="KILLED"):
            return {"schema_version": 1, "baseline_verified": True, "files": [{"file_name": file_name, "mutations": [
                {"status": status, "type": "X", "line": line, "column": column}]}]}
        for status in ("KILLED", "LIVED", "NOT VIABLE", "TIMED OUT"):
            run.check_go_positions(at(status=status, line=1, column=6), "r.json", "internal/x", lines.__getitem__)
            run.check_go_positions(at(status=status, line=2, column=2), "r.json", "internal/x", lines.__getitem__)
            for report, why in [(at(status=status, line=3), "line 3"), (at(status=status, column=7), "column 7"),
                                (at(status=status, line=2, column=3), "column 3")]:
                with self.subTest(status=status, why=why):
                    with self.assertRaisesRegex(SystemExit, "r.json.*internal/x/a.go.*" + why):
                        run.check_go_positions(report, "r.json", "internal/x", lines.__getitem__)
        for name in ("./a.go", "../x/a.go", "/a.go", "b//a.go", "b/./a.go", "b/../a.go", "a.go/", "b\\a.go"):
            with self.subTest(file_name=name):
                with self.assertRaisesRegex(SystemExit, "r.json.*file_name"):
                    run.check_go_positions(at(file_name=name), "r.json", "internal/x", lines.__getitem__)

    def test_source_lines_are_split_as_go_counts_them_and_spelled_as_on_disk(self):
        # Go starts a line only at LF, so U+2028 in a comment is no line
        # break; and on a case-insensitive disk A.go opens a.go under another key.
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / "internal" / "x").mkdir(parents=True)
            (Path(tmp) / "internal" / "x" / "a.go").write_bytes("a // \u2028 b\r\nc\n".encode())
            self.assertEqual(run.go_source_lines(Path(tmp), "r.json", "internal/x/a.go"), ["a // \u2028 b", "c", ""])
            for alias in ("internal/x/A.go", "internal/X/a.go", "internal/x/b.go"):
                with self.subTest(path=alias):
                    with self.assertRaisesRegex(SystemExit, "r.json.*" + alias):
                        run.go_source_lines(Path(tmp), "r.json", alias)

    def test_the_run_checks_positions_before_reading_any_verdict(self):
        report = dict(self.good, files=[{"file_name": "a.go", "mutations": [
            {"status": "KILLED", "type": "X", "line": 9, "column": 1}]}])
        def fake(cmd, **kwargs):
            Path(cmd[cmd.index("--output") + 1]).write_text(json.dumps(report))
        held = {"internal/x/a.go | F | X@1 | a": "untriaged"}
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(run, "GO_TARGETS", [("internal/x", [])]), \
                mock.patch.object(run, "ROOT", Path(tmp)), mock.patch.object(run.subprocess, "run", fake):
            (Path(tmp) / "internal" / "x").mkdir(parents=True)
            (Path(tmp) / "internal" / "x" / "a.go").write_text("a\n")
            with self.assertRaisesRegex(SystemExit, "go-internal-x.json.*line 9"):
                run.run_go(Path(tmp), 1, lambda m: None, held)

    def test_the_run_reads_each_source_once_so_verdicts_use_the_checked_lines(self):
        report = dict(self.good, files=[{"file_name": "a.go", "mutations": [
            {"status": "LIVED", "type": "X", "line": 2, "column": 1}]}])
        def fake(cmd, **kwargs):
            Path(cmd[cmd.index("--output") + 1]).write_text(json.dumps(report))
        real = run.go_source_lines
        reads = []
        def shrinking(root, name, path):
            reads.append(path)
            if len(reads) > 1:
                (root / path).write_text("a\n")
            return real(root, name, path)
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(run, "GO_TARGETS", [("internal/x", [])]), \
                mock.patch.object(run, "ROOT", Path(tmp)), mock.patch.object(run.subprocess, "run", fake), \
                mock.patch.object(run, "go_source_lines", shrinking):
            (Path(tmp) / "internal" / "x").mkdir(parents=True)
            (Path(tmp) / "internal" / "x" / "a.go").write_text("a\nb\n")
            survivors, _, _ = run.run_go(Path(tmp), 1, lambda m: None, {})
        self.assertEqual(reads, ["internal/x/a.go"])
        self.assertEqual([s["text"] for s in survivors], ["b"])

    def test_a_package_with_no_mutants_does_not_empty_its_baseline(self):
        def gremlins(files):
            def fake(cmd, **kwargs):
                Path(cmd[cmd.index("--output") + 1]).write_text(json.dumps(dict(self.good, files=files)))
            return fake

        held = {"internal/x/a.go | F | X@1 | a": "untriaged"}
        other = {"internal/xy/a.go | F | X@1 | a": "untriaged"}
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(run, "GO_TARGETS", [("internal/x", [])]), \
                mock.patch.object(run, "ROOT", Path(tmp)):
            (Path(tmp) / "internal" / "x").mkdir(parents=True)
            (Path(tmp) / "internal" / "x" / "a.go").write_text("a\n")
            for files in ([], [{"file_name": "a.go", "mutations": []}]):
                with mock.patch.object(run.subprocess, "run", gremlins(files)):
                    with self.assertRaisesRegex(SystemExit, "no mutant.*internal/x"):
                        run.run_go(Path(tmp), 1, lambda m: None, held)
                    self.assertEqual(run.run_go(Path(tmp), 1, lambda m: None, other), ([], {}, []))

    def test_the_run_refuses_an_unverified_report_and_never_reads_an_old_one(self):
        def gremlins(report):
            def fake(cmd, **kwargs):
                if report is not None:
                    Path(cmd[cmd.index("--output") + 1]).write_text(json.dumps(report))
            return fake

        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(run, "GO_TARGETS", [("internal/x", [])]):
            with mock.patch.object(run.subprocess, "run", gremlins(dict(self.good, baseline_verified=False))):
                with self.assertRaisesRegex(SystemExit, "baseline_verified"):
                    run.run_go(Path(tmp), 1, lambda m: None, {})
            with mock.patch.object(run.subprocess, "run", gremlins(None)):
                with self.assertRaises(FileNotFoundError):
                    run.run_go(Path(tmp), 1, lambda m: None, {})


class Main(unittest.TestCase):
    def test_the_report_names_the_unsettled_mutants_of_both_testers(self):
        go = ([], {}, [("internal/orderplan/a.go:3 ARITHMETIC_BASE@7", "ERRORED", "g")])
        py = ([], {}, [("sender.x_f__mutmut_1", "timeout", "p")])
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(run, "run_go", return_value=go), \
                mock.patch.object(run, "run_py", return_value=py), mock.patch("builtins.print"), \
                mock.patch.object(run, "BASELINE", Path(tmp) / "baseline.txt"):
            run.BASELINE.write_text("g | untriaged\np | untriaged\n")
            out = Path(tmp) / "out"
            self.assertEqual(run.main(["--out", str(out)]), 0)
            text = (out / "report.md").read_text()
        removals = text.split("remove them from the baseline)")[1].split("## ")[0]
        for key in ("g", "p"):
            self.assertNotIn("`{}`".format(key), removals)
            self.assertIn("(keep its baseline line: `{}`)".format(key), text)
        self.assertIn("`internal/orderplan/a.go:3 ARITHMETIC_BASE@7`: ERRORED", text)
        self.assertIn("`sender.x_f__mutmut_1`: timeout", text)


class PythonRun(unittest.TestCase):
    def test_a_mutant_with_no_verdict_carries_its_baseline_key(self):
        def mutmut(cmd, **kwargs):
            if cmd[1] == "run":
                mutants = kwargs["cwd"] / "mutants"
                mutants.mkdir()
                (mutants / "sender.py").write_text("def x_f__mutmut_orig():\n    a = 1\n"
                                                   "def x_f__mutmut_1():\n    a = 2\n")
                (mutants / "sender.py.spans").write_text(json.dumps(
                    {"spans": {"x_f__mutmut_orig": [1, 2], "x_f__mutmut_1": [3, 4]}}))
            return mock.Mock(stdout="    sender.x_f__mutmut_1: timeout\n")

        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(run, "venv_python", return_value=Path(tmp)), \
                mock.patch.object(run, "require_complete"), mock.patch.object(run.subprocess, "run", mutmut):
            survivors, _, unsettled = run.run_py(Path(tmp), 1, "python3", lambda m: None)
        self.assertEqual(survivors, [])
        self.assertEqual(unsettled, [("sender.x_f__mutmut_1", "timeout", "adapter/ibkr/sender.py | f | mutmut | a = 2")])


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

    def test_the_limit_check_and_the_released_order_sessions_are_mutated(self):
        self.assertTrue(run.in_scope("limits.x_check__mutmut_1"))
        self.assertTrue(run.in_scope("limits.xǁLimitCheckǁ__call____mutmut_1"))
        for name in ("_working_session", "_reported_order", "_released_sessions", "_limit_refusal_recorded"):
            self.assertTrue(run.in_scope("relay.x_{}__mutmut_1".format(name)), name)

    def test_a_listed_class_is_mutated_in_every_method(self):
        # mutmut names a mutant by its class and method, never by the class alone.
        for method in ("__init__", "__call__"):
            self.assertTrue(run.in_scope("relay.xǁReleasedSessionsǁ{}__mutmut_2".format(method)), method)
        self.assertFalse(run.in_scope("relay.xǁReleasedContractsǁ__call____mutmut_2"))

    def test_results_lines(self):
        text = "    sender.x_validate__mutmut_4: survived\n\n    sender.x_f__mutmut_1: no tests\n   \n"
        self.assertEqual(run.parse_results(text), [("sender.x_validate__mutmut_4", "survived"),
                                                    ("sender.x_f__mutmut_1", "no tests")])

    def test_a_results_line_this_driver_cannot_read_stops_the_run(self):
        # The pinned mutmut prints nothing but "    <mutant>: <status>" lines.
        # A line of another shape, a mutant with no status among them, would
        # otherwise be dropped and its mutant read as never made.
        good = "    sender.x_validate__mutmut_4: survived\n"
        for line in ("    sender.x_f__mutmut_1: ", "    sender.x_f__mutmut_1:", "sender.x_f__mutmut_1 survived",
                     "noise"):
            with self.subTest(line=line), self.assertRaisesRegex(SystemExit, re.escape(repr(line))):
                run.parse_results(good + line + "\n")

    def test_the_run_refuses_a_mutant_with_no_status(self):
        def mutmut(cmd, **kwargs):
            names = (p.replace("*", "x_f__mutmut_1") if p.endswith(".*") else p.replace("*", "1") for p in run.PY_MUTANTS)
            return mock.Mock(stdout="".join("    {}: killed\n".format(n) for n in names)
                             + "    sender.x_f__mutmut_2: \n")

        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(run, "venv_python", return_value=Path(tmp)), \
                mock.patch.object(run.subprocess, "run", mutmut):
            with self.assertRaisesRegex(SystemExit, "sender.x_f__mutmut_2"):
                run.run_py(Path(tmp), 1, "python3", lambda m: None)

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

    def test_a_pattern_that_matched_no_mutant_is_named(self):
        # mutmut skips a decorated function, so its name can exist while nothing of it is mutated.
        results = [("sender.x_f__mutmut_1", "killed"), ("relay.xǁCǁm__mutmut_2", "survived")]
        patterns = ["sender.*", "relay.xǁCǁ*__mutmut_*", "relay.x__working_session__mutmut_*"]
        self.assertEqual(run.without_mutants(patterns, results), ["relay.x__working_session__mutmut_*"])

    def test_a_run_with_a_pattern_that_matched_no_mutant_stops(self):
        results = [(p.replace("*", "1"), "killed") for p in run.PY_MUTANTS]
        run.require_complete(results)
        with self.assertRaisesRegex(SystemExit, "x__working_session"):
            run.require_complete([r for r in results if "x__working_session" not in r[0]])
        with self.assertRaisesRegex(SystemExit, "not checked"):
            run.require_complete(results + [("sender.x_f__mutmut_9", "not checked")])

    def test_a_status_this_driver_does_not_read_stops_the_run(self):
        # Anything but a known status would otherwise be counted as killed,
        # and a baseline entry for it reported as no longer surviving.
        results = [(p.replace("*", "1"), "killed") for p in run.PY_MUTANTS]
        for status in ("caught by a new check", "Survived", "", "caught by type check"):
            with self.subTest(status=status), self.assertRaisesRegex(SystemExit, "status"):
                run.require_complete(results + [("relay.x_journalled_fills__mutmut_1", status)])
        for status in ("killed", "survived", "no tests") + run.PY_UNSETTLED:
            run.require_complete(results + [("sender.x_f__mutmut_9", status)])

    def test_the_run_refuses_results_with_an_unknown_status_before_counting_them(self):
        def mutmut(cmd, **kwargs):
            names = (p.replace("*", "x_f__mutmut_1") if p.endswith(".*") else p.replace("*", "1") for p in run.PY_MUTANTS)
            return mock.Mock(stdout="".join("    {}: killed\n".format(n) for n in names)
                             + "    sender.x_f__mutmut_2: renamed survivor\n")

        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(run, "venv_python", return_value=Path(tmp)), \
                mock.patch.object(run.subprocess, "run", mutmut):
            with self.assertRaisesRegex(SystemExit, "renamed survivor"):
                run.run_py(Path(tmp), 1, "python3", lambda m: None)

    def test_the_configuration_the_limits_come_from_is_mutated(self):
        self.assertTrue(run.in_scope("engine_config.x_load_limits__mutmut_1"))

    def test_an_interrupted_check_stops_the_run_too(self):
        # mutmut's "check was interrupted by user" is pytest's exit 2, a collection error among them: not a result.
        results = [("orders.x_g__mutmut_1", "check was interrupted by user"), ("orders.x_g__mutmut_2", "segfault")]
        self.assertEqual(run.unchecked(results), ["orders.x_g__mutmut_1"])
        self.assertIn("segfault", run.PY_UNSETTLED)

    def test_the_report_lists_mutants_that_timed_out_or_were_suspicious_or_skipped(self):
        text = run.render([], [], [], {}, {}, 60, [("orders.x_g__mutmut_3", "timeout", "g"), ("sender.x_h__mutmut_1", "skipped", "h")])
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


class Targets(unittest.TestCase):
    """What the run covers still exists, and an adapter module is never left out silently."""

    ADAPTER = run.ROOT / "adapter" / "ibkr"

    @staticmethod
    def go_sources(package):
        """A package's Go files that gremlins can mutate: its tests are not among them."""
        return [p.name for p in package.glob("*.go") if not p.name.endswith("_test.go")]

    def test_a_go_package_of_tests_alone_has_no_sources(self):
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / "a_test.go").write_text("package a\n")
            self.assertEqual(self.go_sources(Path(tmp)), [])
            (Path(tmp) / "a.go").write_text("package a\n")
            self.assertEqual(self.go_sources(Path(tmp)), ["a.go"])

    def test_unmatched_names_a_listed_function_class_or_method_the_source_lacks(self):
        source = "def f():\n    pass\nclass C:\n    def m(self):\n        pass\n"
        self.assertEqual(run.unmatched(["x_f", "xǁCǁm", "xǁCǁ*"], source), [])
        self.assertEqual(run.unmatched(["x_f", "x_gone", "xǁCǁgone", "xǁGoneǁ*", "x_m"], source),
                         ["x_gone", "xǁCǁgone", "xǁGoneǁ*", "x_m"])

    def test_every_listed_relay_name_exists(self):
        self.assertEqual(run.unmatched(run.RELAY_FUNCTIONS, (self.ADAPTER / "relay.py").read_text()), [],
                         "RELAY_FUNCTIONS names something relay.py no longer has: renamed code is no longer mutated")

    def test_every_listed_file_and_package_exists(self):
        for name in run.PY_SOURCES:
            self.assertTrue((self.ADAPTER / name).is_file(), name)
        for name in run.PY_EXCLUDED_TESTS:
            self.assertTrue((self.ADAPTER / "tests" / name).is_file(), name)
        for package, excluded in run.GO_TARGETS:
            self.assertTrue(self.go_sources(run.ROOT / package), package)
            for name in excluded:
                self.assertTrue((run.ROOT / package / name).is_file(), package + "/" + name)

    def test_every_adapter_module_is_covered_or_left_out_with_a_reason(self):
        modules = {p.name for p in self.ADAPTER.glob("*.py")}
        self.assertEqual(modules, set(run.PY_SOURCES) | set(run.PY_NOT_COVERED),
                         "a new adapter module goes in PY_SOURCES, or in PY_NOT_COVERED with its reason; a removed one leaves")
        self.assertEqual(set(run.PY_SOURCES) & set(run.PY_NOT_COVERED), set())
        for name, reason in run.PY_NOT_COVERED.items():
            self.assertTrue(reason.strip(), name)
        self.assertEqual(list(run.PY_NOT_COVERED), sorted(run.PY_NOT_COVERED), "PY_NOT_COVERED is kept in name order")

    def test_a_module_left_out_because_nothing_calls_it_is_imported_by_none(self):
        for module in ("late_reading", "verdict_record"):
            if module + ".py" not in run.PY_NOT_COVERED:
                continue
            importers = []
            for path in sorted(self.ADAPTER.glob("*.py")):
                for node in ast.walk(ast.parse(path.read_text())):
                    names = ([alias.name for alias in node.names] if isinstance(node, ast.Import)
                             else [node.module] if isinstance(node, ast.ImportFrom) else [])
                    if module in names:
                        importers.append(path.name)
            self.assertEqual(importers, [], module + ".py is in use, so its PY_NOT_COVERED reason (nothing calls "
                                            "it yet) is no longer true: move it to PY_SOURCES, or give the reason "
                                            "it is still left out and change this test")

    def test_every_pattern_names_code_that_exists_and_every_covered_module_has_one(self):
        names = {name[:-3]: ["{}.{}__mutmut_1".format(name[:-3], n)
                             for n in run.mangled_names((self.ADAPTER / name).read_text())] for name in run.PY_SOURCES}
        for pattern in run.PY_MUTANTS:
            module = pattern.split(".", 1)[0]
            self.assertTrue(any(fnmatch.fnmatchcase(n, pattern) for n in names.get(module, [])), pattern)
        for module, mutants in names.items():
            self.assertTrue(any(run.in_scope(n) for n in mutants), module)


class MutmutInstall(unittest.TestCase):
    """The mutmut install has a deadline of its own, like the Ruff install
    (docs/development.md, "Retried downloads")."""

    def install(self, pip):
        calls = []

        def fake_run(cmd, **kwargs):
            calls.append((cmd, kwargs))
            if "pip" in cmd:
                return pip(cmd, **kwargs)
            Path(cmd[-1]).mkdir(parents=True)  # python -m venv <dir>
            return mock.Mock(returncode=0)

        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(run.subprocess, "run", fake_run):
            out = Path(tmp)
            try:
                run.venv_python(out, "python3", lambda m: None)
                raised = None
            except SystemExit as e:
                raised = e
            stamped = (out / "venv" / "requirements.sha256").exists()
        return calls, raised, stamped

    def test_the_pip_install_runs_under_a_five_minute_deadline(self):
        calls, raised, stamped = self.install(lambda cmd, **kwargs: mock.Mock(returncode=0))
        pip = [kwargs for cmd, kwargs in calls if "pip" in cmd]
        self.assertEqual(len(pip), 1)
        self.assertEqual(pip[0].get("timeout"), 300)
        self.assertIsNone(raised)
        self.assertTrue(stamped)

    def test_an_install_past_its_deadline_stops_the_run_and_records_nothing(self):
        def hang(cmd, **kwargs):
            raise run.subprocess.TimeoutExpired(cmd, kwargs.get("timeout"))

        _, raised, stamped = self.install(hang)
        self.assertIsNotNone(raised)
        self.assertIn("300", str(raised.code))
        self.assertIn("mutmut", str(raised.code))
        # No stamp: the next run rebuilds the environment instead of trusting
        # a half-finished install.
        self.assertFalse(stamped)


class WorkspaceOwnership(unittest.TestCase):
    """The run deletes and rebuilds out/venv and out/py, so it does so only in a
    directory it created (it writes run.WORKSPACE_MARKER there)."""

    def test_a_new_workspace_is_marked(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "out"
            run.claim_workspace(out)
            self.assertTrue((out / run.WORKSPACE_MARKER).is_file())

    def test_a_marked_workspace_is_reused(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "out"
            run.claim_workspace(out)
            (out / "venv").mkdir()
            run.claim_workspace(out)
            self.assertTrue((out / "venv").is_dir())

    def test_an_unmarked_directory_holding_venv_or_py_is_refused_and_left_alone(self):
        for name in ("venv", "py"):
            with self.subTest(name=name), tempfile.TemporaryDirectory() as tmp:
                out = Path(tmp)
                (out / name).mkdir()
                (out / name / "precious.txt").write_text("keep")
                with self.assertRaisesRegex(SystemExit, "not created by this tool"):
                    run.claim_workspace(out)
                self.assertEqual((out / name / "precious.txt").read_text(), "keep")
                self.assertFalse((out / run.WORKSPACE_MARKER).exists())

    def test_an_empty_existing_directory_is_claimed(self):
        with tempfile.TemporaryDirectory() as tmp:
            run.claim_workspace(Path(tmp))
            self.assertTrue((Path(tmp) / run.WORKSPACE_MARKER).is_file())

    def test_a_non_empty_unmarked_directory_is_not_claimed_and_is_refused(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp)
            (out / "report.md").write_text("old")
            with self.assertRaisesRegex(SystemExit, "not created by this tool"):
                run.claim_workspace(out)
            self.assertFalse((out / run.WORKSPACE_MARKER).exists())
            # Something of someone else's appears afterwards: still not deleted.
            (out / "venv").mkdir()
            (out / "venv" / "precious.txt").write_text("keep")
            with self.assertRaisesRegex(SystemExit, "not created by this tool"):
                run.refuse_unowned(out)
            self.assertEqual((out / "venv" / "precious.txt").read_text(), "keep")

    def test_the_environment_and_work_copy_are_not_deleted_without_the_marker(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp)
            (out / "venv").mkdir()
            (out / "py").mkdir()
            with mock.patch.object(run.subprocess, "run") as sub:
                with self.assertRaisesRegex(SystemExit, "not created by this tool"):
                    run.venv_python(out, "python3", lambda m: None)
                with self.assertRaisesRegex(SystemExit, "not created by this tool"):
                    run.run_py(out, 1, "python3", lambda m: None)
            sub.assert_not_called()
            self.assertTrue((out / "venv").is_dir() and (out / "py").is_dir())


if __name__ == "__main__":
    unittest.main()
