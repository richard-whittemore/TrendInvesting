"""Tests for rule-surface-append-only.sh: it compares the rule-surface rows
against a base commit, and a Git failure must never read as "the base has no
such file". Each case is a scratch repository."""

import os
import subprocess
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "rule-surface-append-only.sh")
FILE = "internal/strategy/rules_version.go"
ROW = '\t"1": "%s",\n' % ("a" * 64)


def scratch_env():
    env = {k: v for k, v in os.environ.items() if not k.startswith(("GIT_", "GITHUB_"))}
    env.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1",
               GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@example.invalid",
               GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@example.invalid")
    return env


class RuleSurfaceAppendOnly(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = tmp.name
        self.repo = os.path.join(self.tmp, "repo")
        os.mkdir(self.repo)
        self.git("init", "-q", "-b", "main")

    def git(self, *args):
        return subprocess.run(["git", *args], cwd=self.repo, env=scratch_env(), check=True,
                              capture_output=True, text=True).stdout.strip()

    def write(self, text):
        path = os.path.join(self.repo, FILE)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w") as f:
            f.write(text)

    def commit(self, message):
        self.git("add", "-A")
        self.git("commit", "-q", "--allow-empty", "-m", message)

    def run_script(self, *args, cwd=None):
        return subprocess.run(["bash", SCRIPT, *args], cwd=cwd or self.repo, env=scratch_env(),
                              capture_output=True, text=True)

    def test_unchanged_rows_pass(self):
        self.write("var x = map[string]string{\n" + ROW + "}\n")
        self.commit("base")
        self.git("branch", "base")
        self.assertEqual(self.run_script("base").returncode, 0)

    def test_a_rewritten_row_fails(self):
        self.write("var x = map[string]string{\n" + ROW + "}\n")
        self.commit("base")
        self.git("branch", "base")
        self.write("var x = map[string]string{\n" + ROW.replace("a", "b") + "}\n")
        result = self.run_script("base")
        self.assertEqual(result.returncode, 1)
        self.assertIn("has been changed", result.stdout)

    def test_a_base_without_the_file_is_an_established_absence(self):
        self.commit("empty base")
        self.git("branch", "base")
        self.write("var x = map[string]string{\n" + ROW + "}\n")
        result = self.run_script("base")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("nothing to compare against", result.stdout)

    def test_a_base_commit_that_does_not_exist_fails(self):
        self.write("var x = 1\n")
        self.commit("head")
        result = self.run_script("origin/no-such-branch")
        self.assertEqual(result.returncode, 2)
        self.assertNotIn("nothing to compare against", result.stdout)

    def test_a_directory_that_is_no_repository_fails(self):
        plain = os.path.join(self.tmp, "plain")
        os.mkdir(plain)
        result = self.run_script("main", cwd=plain)
        self.assertEqual(result.returncode, 2)
        self.assertNotIn("nothing to compare against", result.stdout)

    def test_a_rewritten_row_fails_from_a_subdirectory_too(self):
        self.write("var x = map[string]string{\n" + ROW + "}\n")
        self.commit("base")
        self.git("branch", "base")
        self.write("var x = map[string]string{\n" + ROW.replace("a", "b") + "}\n")
        sub = os.path.join(self.repo, "internal", "strategy")
        result = self.run_script("base", cwd=sub)
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn("has been changed", result.stdout)

    def test_a_run_inside_the_git_directory_fails_with_a_stated_refusal(self):
        self.write("var x = map[string]string{\n" + ROW + "}\n")
        self.commit("base")
        self.git("branch", "base")
        result = self.run_script("base", cwd=os.path.join(self.repo, ".git"))
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertIn("cannot find the repository's top level", result.stderr)


if __name__ == "__main__":
    unittest.main()
