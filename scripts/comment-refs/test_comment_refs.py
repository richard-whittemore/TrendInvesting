"""Tests for comment_refs: the source comment standard's mechanical half
(docs/development.md, "Source comment standard"). Each refused fixture marks
every line the checker must report with the word REFUSED; each allowed
fixture must produce no finding at all."""

import io
import os
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stdout

import comment_refs

HERE = os.path.dirname(os.path.abspath(__file__))
TESTDATA = os.path.join(HERE, "testdata")


def marked_lines(path):
    with open(path, encoding="utf-8") as f:
        return {n for n, line in enumerate(f, 1) if "REFUSED" in line}


def reported_lines(path):
    return {finding.line for finding in comment_refs.check_file(path)}


class FixtureTest(unittest.TestCase):
    def test_refused_fixtures_report_exactly_the_marked_lines(self):
        for name in ("refused.go", "refused.py", "refused.sh", "refused.toml",
                     "refused.env", "refused.conf"):
            path = os.path.join(TESTDATA, name)
            with self.subTest(name):
                want = marked_lines(path)
                self.assertTrue(want, "fixture marks no line")
                self.assertEqual(reported_lines(path), want)

    def test_allowed_fixtures_report_nothing(self):
        for name in ("allowed.go", "allowed.py", "allowed.sh"):
            path = os.path.join(TESTDATA, name)
            with self.subTest(name):
                self.assertEqual(comment_refs.check_file(path), [])


class TextTest(unittest.TestCase):
    """The reference patterns, on comment text alone."""

    def test_refused_text(self):
        for text in (
            "see ticket #2",
            "PR #1",
            "PR 45",
            "PRs #3 and #4",
            "pull request 7",
            "issue 12",
            "Issue #31's fixture",
            "tickets 4",
            "(#81)",
            "#14: Units was added",
            "per review",
            "a review-round fix",
            "review round 3",
            "on this branch",
            "https://github.com/o/r/issues/41",
            "https://github.com/o/r/pull/601",
            "richard-whittemore/TrendInvesting#432",
            "owner/repo#12",
            "GH-432",
        ):
            with self.subTest(text):
                self.assertTrue(comment_refs.references(text), text)

    def test_allowed_text(self):
        for text in (
            "ADR 0026",
            "docs/manual/boost.md",
            "#fff and #1a2b3c",
            "&#39;",
            "issue a reconcile",
            "the issue date",
            "noqa: E501",
            "PRICE 12",
            "APR 5",
            "review the log",
            "a reviewer of the order",
            "branch of the switch",
            "https://github.com/rhysd/actionlint/releases/tag/v1.7.12",
            "https://example.com/page#12",
            "C#7",
            "x#2",
            "step 1",
        ):
            with self.subTest(text):
                self.assertEqual(comment_refs.references(text), [], text)


class LanguageTest(unittest.TestCase):
    def test_language_by_name(self):
        cases = {
            "a/b.go": "go",
            "a/b.py": "python",
            "a/b.sh": "shell",
            "Makefile": "shell",
            "deploy/mac-mini/Dockerfile": "shell",
            ".github/workflows/ci.yml": "shell",
            "deploy/systemd/ti.service": "shell",
            "deploy/systemd/ti.timer": "shell",
            "adapter/ruff.toml": "shell",
            "deploy/versions.env": "shell",
            "deploy/chrony.conf": "shell",
            "README.md": None,
            "a/b.json": None,
        }
        for path, want in cases.items():
            with self.subTest(path):
                self.assertEqual(comment_refs.language(path), want)

    def test_out_of_scope_paths(self):
        for path in (
            "docs/development.md",
            "docs/x.go",
            "research/history/qc-cloud/main.py",
            "scripts/comment-refs/testdata/refused.go",
            "a/README.md",
        ):
            with self.subTest(path):
                self.assertFalse(comment_refs.in_scope(path))
        for path in ("cmd/engine/main.go", "adapter/ibkr/orders.py", "Makefile"):
            with self.subTest(path):
                self.assertTrue(comment_refs.in_scope(path))


class MainTest(unittest.TestCase):
    def run_main(self, paths):
        out = io.StringIO()
        with redirect_stdout(out):
            code = comment_refs.main(paths)
        return code, out.getvalue()

    def test_a_violation_fails_and_names_file_and_line(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "x.go")
            with open(path, "w", encoding="utf-8") as f:
                f.write("package x\n\n// PR #1\nconst A = 1\n")
            code, out = self.run_main([path])
            self.assertEqual(code, 1)
            self.assertIn(path + ":3:", out)

    def test_removing_the_violation_passes(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "x.py")
            with open(path, "w", encoding="utf-8") as f:
                f.write("# see ADR 0026\nA = 1\n")
            code, out = self.run_main([path])
            self.assertEqual(code, 0, out)

    def test_a_reference_split_across_lines_is_reported_on_its_first_line(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "x.go")
            with open(path, "w", encoding="utf-8") as f:
                f.write("package x\n\n// fixed in PR\n// #12 and kept\nconst A = 1\n")
            self.assertEqual({f.line for f in comment_refs.check_file(path)}, {3})

    def test_an_explicit_file_of_unknown_type_fails_closed(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "x.rs")
            with open(path, "w", encoding="utf-8") as f:
                f.write("// PR #1\n")
            code, out = self.run_main([path])
            self.assertNotEqual(code, 0)
            self.assertIn(path, out)
            self.assertIn("not a file type", out)

    def test_an_unreadable_file_is_one_line_and_exit_1(self):
        with tempfile.TemporaryDirectory() as d:
            missing = os.path.join(d, "missing.go")
            bad = os.path.join(d, "bad.py")
            with open(bad, "w", encoding="utf-8") as f:
                f.write("def f(:\n")
            for path in (missing, bad):
                with self.subTest(path):
                    code, out = self.run_main([path])
                    self.assertEqual(code, 1)
                    self.assertIn(path, out)
                    self.assertNotIn("Traceback", out)
                    self.assertEqual(len(out.strip().splitlines()), 1, out)

    def test_the_repository_scan_runs_from_any_directory(self):
        # The make target runs it with no arguments from the repository root:
        # it lists tracked files with git and checks those in scope.
        root = subprocess.run(
            ["git", "rev-parse", "--show-toplevel"],
            cwd=HERE, capture_output=True, text=True, check=True,
        ).stdout.strip()
        paths = comment_refs.tracked_paths(root)
        self.assertIn("Makefile", paths)
        self.assertNotIn("scripts/comment-refs/testdata/refused.go", [
            p for p in paths if comment_refs.in_scope(p)])


if __name__ == "__main__":
    sys.exit(unittest.main())
