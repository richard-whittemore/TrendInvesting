"""Tests for check-release-tag.sh, the release workflow's check of the tag it
runs on (docs/manual/server.md, "Tagging a release"). Each case is a scratch
origin and a scratch runner checkout made with the git commands
actions/checkout runs for a tag with fetch-depth 0, the last of which
overwrites the local tag with the run's bare commit."""

import os
import re
import subprocess
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
CHECK = os.path.join(HERE, "check-release-tag.sh")
STAMP = os.path.join(ROOT, "scripts", "build-stamp.sh")
WORKFLOW = os.path.join(ROOT, ".github", "workflows", "release.yml")
TAG = "v0.1.0"


def scratch_env(**extra):
    """The environment without the caller's GIT_* variables or git
    configuration, so git reads only the scratch repositories."""
    env = {k: v for k, v in os.environ.items() if not k.startswith(("GIT_", "GITHUB_"))}
    env.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1", GIT_TERMINAL_PROMPT="0",
               GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@example.invalid",
               GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@example.invalid", **extra)
    return env


class CheckReleaseTag(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.origin = os.path.join(tmp.name, "origin.git")
        self.author = os.path.join(tmp.name, "author")
        self.runner = os.path.join(tmp.name, "runner")
        self.git(tmp.name, "init", "-q", "--bare", "-b", "main", self.origin)
        self.git(tmp.name, "init", "-q", "-b", "main", self.author)
        self.git(self.author, "remote", "add", "origin", self.origin)
        self.first = self.commit("first")
        self.second = self.commit("second")
        self.git(self.author, "push", "-q", "origin", "main")

    def git(self, cwd, *args):
        return subprocess.run(["git", *args], cwd=cwd, env=scratch_env(), check=True,
                              capture_output=True, text=True).stdout.strip()

    def commit(self, message):
        self.git(self.author, "commit", "-q", "--allow-empty", "-m", message)
        return self.git(self.author, "rev-parse", "HEAD")

    def push_tag(self, commit, name=TAG, annotated=True):
        """Create the tag on origin, replacing one that exists."""
        kind = ["-a", "-m", name] if annotated else []
        self.git(self.author, "tag", "-f", *kind, name, commit)
        self.git(self.author, "push", "-q", "--force", "origin", f"refs/tags/{name}")

    def checkout(self, sha, name=TAG):
        """The checkout of a run on tag NAME at commit SHA, as
        actions/checkout makes it."""
        os.mkdir(self.runner)
        self.git(self.runner, "init", "-q")
        self.git(self.runner, "remote", "add", "origin", self.origin)
        self.git(self.runner, "fetch", "-q", "--prune", "--no-recurse-submodules", "origin",
                 "+refs/heads/*:refs/remotes/origin/*", "+refs/tags/*:refs/tags/*")
        self.git(self.runner, "fetch", "-q", "--no-tags", "--prune", "--no-recurse-submodules",
                 "origin", f"+{sha}:refs/tags/{name}")
        self.git(self.runner, "checkout", "-q", "--force", f"refs/tags/{name}")
        self.assertEqual(self.git(self.runner, "cat-file", "-t", f"refs/tags/{name}"), "commit")

    def check(self, sha, ref=f"refs/tags/{TAG}"):
        return subprocess.run([CHECK], cwd=self.runner, capture_output=True, text=True,
                              env=scratch_env(GITHUB_REF=ref, GITHUB_SHA=sha))

    def assert_refused(self, result, reason):
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn(reason, result.stderr)

    def test_annotated_tag_the_checkout_overwrote_is_accepted(self):
        self.push_tag(self.second)
        self.checkout(self.second)
        result = self.check(self.second)
        self.assertEqual(result.returncode, 0, result.stderr)
        # The build step's own condition: the stamp is exactly the tag.
        stamp = subprocess.run([STAMP], cwd=self.runner, env=scratch_env(), check=True,
                               capture_output=True, text=True).stdout.strip()
        self.assertEqual(stamp, TAG)

    def test_annotated_tag_on_an_older_main_commit_is_accepted(self):
        self.push_tag(self.first)
        self.checkout(self.first)
        result = self.check(self.first)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_lightweight_tag_is_refused(self):
        self.push_tag(self.second, annotated=False)
        self.checkout(self.second)
        self.assert_refused(self.check(self.second), "lightweight tag")

    def test_tag_moved_since_the_run_started_is_refused(self):
        self.push_tag(self.first)
        self.checkout(self.first)
        self.push_tag(self.second)
        self.assert_refused(self.check(self.first), "moved")

    def test_tag_deleted_since_the_run_started_is_refused(self):
        self.push_tag(self.second)
        self.checkout(self.second)
        self.git(self.author, "push", "-q", "origin", f":refs/tags/{TAG}")
        self.assert_refused(self.check(self.second), "could not be read from origin")

    def test_annotated_tag_on_no_commit_is_refused(self):
        self.push_tag(self.second)
        self.checkout(self.second)
        self.push_tag(f"{self.second}^{{tree}}")
        self.assert_refused(self.check(self.second), "does not name a commit")

    def test_tag_not_on_main_is_refused(self):
        self.git(self.author, "switch", "-q", "-c", "side")
        side = self.commit("unreviewed")
        self.push_tag(side)
        self.checkout(side)
        self.assert_refused(self.check(side), "not on main")

    def test_a_tag_called_main_does_not_stand_in_for_the_branch(self):
        self.git(self.author, "switch", "-q", "-c", "side")
        side = self.commit("unreviewed")
        self.push_tag(side)
        self.push_tag(side, name="main")
        self.checkout(side)
        self.assert_refused(self.check(side), "not on main")

    def test_a_missing_main_is_refused(self):
        self.push_tag(self.second)
        self.checkout(self.second)
        self.git(self.origin, "update-ref", "-d", "refs/heads/main")
        self.assert_refused(self.check(self.second), "main could not be read from origin")

    def test_a_tag_named_like_the_full_ref_does_not_stand_in_for_a_missing_main(self):
        # With no branch of that exact name, git's short-name lookup would
        # read refs/tags/refs/heads/main.
        self.git(self.author, "switch", "-q", "-c", "side")
        side = self.commit("unreviewed")
        self.push_tag(side)
        self.push_tag(side, name="refs/heads/main")
        self.checkout(side)
        self.git(self.origin, "update-ref", "-d", "refs/heads/main")
        self.assert_refused(self.check(side), "main could not be read from origin")

    def test_a_ref_that_is_not_a_version_tag_is_refused(self):
        self.push_tag(self.second)
        self.checkout(self.second)
        for ref in ["refs/heads/main", "refs/heads/v0.1.0", "refs/tags/turtle-final"]:
            with self.subTest(ref=ref):
                self.assert_refused(self.check(self.second, ref), "is not a v* tag")

    def test_missing_run_variables_are_refused(self):
        self.push_tag(self.second)
        self.checkout(self.second)
        for ref, sha in [("", self.second), (f"refs/tags/{TAG}", "")]:
            with self.subTest(ref=ref, sha=sha):
                self.assertNotEqual(self.check(sha, ref).returncode, 0)


class Workflow(unittest.TestCase):
    def test_the_check_is_the_whole_step_straight_after_the_checkout(self):
        with open(WORKFLOW, encoding="utf-8") as f:
            text = f.read()
        steps = re.split(r"(?m)^      - ", text[text.index("    steps:\n"):])[1:]
        self.assertIn("uses: actions/checkout@", steps[0])
        self.assertIn("persist-credentials: false", steps[0])
        code = [line.strip() for line in steps[1].splitlines()
                if line.strip() and not line.strip().startswith("#")]
        # Nothing else in the step: no if:, continue-on-error, || true,
        # token or other command.
        self.assertEqual(code, ["name: Refuse a tag that is not an annotated tag on main",
                                "run: scripts/release-tag/check-release-tag.sh"])


if __name__ == "__main__":
    unittest.main()
