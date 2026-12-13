"""Tests for next_tag.py: whether a merge to main gets a release tag, and
which (docs/manual/server.md, "Tagging a release")."""

import os
import subprocess
import tempfile
import unittest

from next_tag import StrayTag, cmd_dirs, decide, plan, program_dirs

PKGS = {"cmd/engine", "cmd/reporter", "internal/engine", "internal/buildinfo"}


def run(changed, tags=(), head_tags=(), containing=()):
    return decide(list(changed), list(tags), list(head_tags), list(containing), PKGS)


class Decide(unittest.TestCase):
    def test_docs_only_change_gives_no_tag(self):
        self.assertIsNone(run(["README.md", "docs/manual/server.md"], ["v0.1.0"]))

    def test_program_package_change_gives_next_patch(self):
        self.assertEqual(run(["internal/engine/run.go"], ["v0.1.0", "v0.1.4"]), ("create", "v0.1.5"))

    def test_empty_tag_history_gives_first_tag(self):
        self.assertEqual(run(["cmd/engine/main.go"]), ("create", "v0.1.0"))

    def test_go_mod_and_go_sum_tag(self):
        self.assertEqual(run(["go.mod"], ["v1.2.3"]), ("create", "v1.2.4"))
        self.assertEqual(run(["go.sum"], ["v1.2.3"]), ("create", "v1.2.4"))

    def test_python_and_go_tests_only_give_no_tag(self):
        changed = [
            "adapter/ibkr/sender.py",
            "internal/engine/run_test.go",
            "internal/engine/testdata/case.json",
            "scripts/release-tag/next_tag.py",
        ]
        self.assertIsNone(run(changed, ["v0.1.0"]))

    def test_go_file_outside_program_packages_gives_no_tag(self):
        self.assertIsNone(run(["internal/research/sim.go"], ["v0.1.0"]))

    def test_non_go_file_in_program_package_tags(self):
        # An embedded asset beside the package's source is part of the build.
        self.assertEqual(run(["cmd/reporter/page.html"], ["v0.1.0"]), ("create", "v0.1.1"))

    def test_malformed_and_non_semver_tags_are_ignored(self):
        tags = ["v9", "v1.2", "v01.2.3", "v1.2.3-rc1", "release-5", "v2.0.0x", "v0.3.0"]
        self.assertEqual(run(["go.mod"], tags), ("create", "v0.3.1"))

    def test_highest_version_is_numeric_not_lexical(self):
        self.assertEqual(run(["go.mod"], ["v0.1.9", "v0.1.10", "v0.2.0"]), ("create", "v0.2.1"))

    def test_commit_already_tagged_names_its_tag_for_the_release_check(self):
        # No second tag; the existing one is named so a re-run can still
        # start a release that was never started.
        self.assertEqual(
            run(["go.mod"], ["v0.1.0", "v0.1.1"], ["v0.1.1"], ["v0.1.1"]),
            ("existing", "v0.1.1"),
        )

    def test_already_tagged_commit_names_its_highest_version_tag(self):
        self.assertEqual(
            run([], ["v0.1.1", "v0.1.2"], ["v0.1.1", "v0.1.2", "nightly"], ["v0.1.1", "v0.1.2"]),
            ("existing", "v0.1.2"),
        )

    def test_commit_contained_in_a_newer_tag_gets_no_tag(self):
        # A late run for an older merge: a newer release already carries it.
        self.assertIsNone(run(["go.mod"], ["v0.1.4", "v0.1.5"], [], ["v0.1.5"]))

    def test_non_semver_tag_containing_commit_does_not_stop_a_tag(self):
        self.assertEqual(run(["go.mod"], ["v0.1.0"], ["nightly"], ["nightly"]), ("create", "v0.1.1"))


def sh(cwd, *args):
    return subprocess.run(args, cwd=cwd, check=True, capture_output=True, text=True).stdout.strip()


class Plan(unittest.TestCase):
    """plan() against a real repository: what is diffed, and against what."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.repo = self.tmp.name
        sh(self.repo, "git", "init", "-q", "-b", "main")
        sh(self.repo, "git", "config", "user.name", "t")
        sh(self.repo, "git", "config", "user.email", "t@example.com")
        sh(self.repo, "git", "config", "commit.gpgsign", "false")
        sh(self.repo, "git", "config", "tag.gpgsign", "false")
        self.root = self.commit("README.md")

    def tearDown(self):
        self.tmp.cleanup()

    def commit(self, path):
        full = os.path.join(self.repo, path)
        os.makedirs(os.path.dirname(full), exist_ok=True)
        with open(full, "a") as f:
            f.write("x\n")
        sh(self.repo, "git", "add", "-A")
        sh(self.repo, "git", "commit", "-q", "-m", path)
        return sh(self.repo, "git", "rev-parse", "HEAD")

    def tag(self, name, commit):
        sh(self.repo, "git", "tag", "-a", name, "-m", name, commit)

    def plan(self, before, after):
        return plan(before, after, PKGS, cwd=self.repo, main="refs/heads/main")

    def test_missed_program_merge_is_covered_by_the_next_merge(self):
        # A merge whose own run was cancelled, failed or never started is
        # still seen: the diff starts at the last version tag, not BEFORE.
        self.tag("v0.1.0", self.root)
        missed = self.commit("internal/engine/run.go")
        docs = self.commit("docs/x.md")
        self.assertEqual(self.plan(missed, docs), ("create", "v0.1.1"))

    def test_docs_since_the_last_tag_give_no_tag(self):
        self.tag("v0.1.0", self.root)
        a = self.commit("docs/a.md")
        b = self.commit("docs/b.md")
        self.assertIsNone(self.plan(a, b))

    def test_diff_starts_at_the_highest_tag_on_the_history(self):
        prog = self.commit("internal/engine/run.go")
        self.tag("v0.1.0", self.root)
        self.tag("v0.1.1", prog)
        a = self.commit("docs/a.md")
        self.assertIsNone(self.plan(prog, a))

    def test_with_no_version_tag_a_docs_merge_after_a_program_merge_is_tagged(self):
        # No version tag yet: the first release does not depend on which
        # merge changed a program, so a dropped first run is not lost.
        self.commit("internal/engine/run.go")
        docs = self.commit("docs/a.md")
        before = sh(self.repo, "git", "rev-parse", "HEAD~1")
        self.assertEqual(self.plan(before, docs), ("create", "v0.1.0"))

    def test_with_no_version_tag_a_docs_only_history_is_still_tagged(self):
        docs = self.commit("docs/a.md")
        self.assertEqual(self.plan(self.root, docs), ("create", "v0.1.0"))

    def test_with_no_version_tag_and_no_release_package_it_is_an_error(self):
        docs = self.commit("docs/a.md")
        with self.assertRaises(ValueError):
            plan(self.root, docs, set(), cwd=self.repo, main="refs/heads/main")

    def test_with_no_version_tag_and_no_previous_commit_it_still_tags(self):
        self.assertEqual(self.plan("0" * 40, self.root), ("create", "v0.1.0"))

    def test_version_tag_off_this_history_does_not_stop_the_first_tag(self):
        side = self.commit("docs/side.md")
        sh(self.repo, "git", "checkout", "-q", "-b", "other", self.root)
        other = self.commit("docs/b.md")
        self.tag("v0.1.0", side)
        self.assertEqual(self.plan(self.root, other), ("create", "v0.1.1"))

    def test_older_merge_rerun_after_a_newer_tag_gets_no_tag(self):
        self.tag("v0.1.0", self.root)
        older = self.commit("internal/engine/run.go")
        newer = self.commit("cmd/engine/main.go")
        self.tag("v0.1.1", newer)
        self.assertIsNone(self.plan(self.root, older))

    def test_rerun_on_a_tagged_commit_names_the_tag(self):
        self.tag("v0.1.0", self.root)
        prog = self.commit("internal/engine/run.go")
        self.tag("v0.1.1", prog)
        self.assertEqual(self.plan(self.root, prog), ("existing", "v0.1.1"))

    def assert_stray(self, tag, before, after):
        with self.assertRaises(StrayTag) as caught:
            self.plan(before, after)
        message = str(caught.exception)
        self.assertIn(tag, message)
        self.assertIn("owner", message)

    def test_version_tag_off_main_stops_the_run_naming_the_tag(self):
        # A v9.0.0 on a branch commit would make every later tag v9.0.x: the
        # run fails instead of using it, and the owner deletes it.
        self.tag("v0.1.0", self.root)
        sh(self.repo, "git", "checkout", "-q", "-b", "stray", self.root)
        branch = self.commit("docs/branch.md")
        self.tag("v9.0.0", branch)
        sh(self.repo, "git", "checkout", "-q", "main")
        prog = self.commit("internal/engine/run.go")
        self.assert_stray("v9.0.0", self.root, prog)

    def test_lightweight_version_tag_on_main_stops_the_run_naming_the_tag(self):
        # A lightweight tag on a merge would read as "existing", which the
        # release workflow refuses, and later docs merges would tag nothing.
        self.tag("v0.1.0", self.root)
        prog = self.commit("internal/engine/run.go")
        sh(self.repo, "git", "tag", "v0.1.1", prog)
        self.assert_stray("v0.1.1", self.root, prog)

    def test_lightweight_version_tag_elsewhere_on_main_stops_the_run(self):
        self.tag("v0.1.0", self.root)
        sh(self.repo, "git", "tag", "v0.2.0", self.root)
        prog = self.commit("internal/engine/run.go")
        self.assert_stray("v0.2.0", self.root, prog)

    def test_non_version_tags_off_main_or_lightweight_do_not_stop_the_run(self):
        # Only vMAJOR.MINOR.PATCH tags steer the next tag; others are ignored.
        self.tag("v0.1.0", self.root)
        sh(self.repo, "git", "checkout", "-q", "-b", "side", self.root)
        side = self.commit("docs/side.md")
        sh(self.repo, "git", "tag", "v1.2.3-rc1", side)
        sh(self.repo, "git", "tag", "-a", "v9", "-m", "v9", side)
        sh(self.repo, "git", "checkout", "-q", "main")
        prog = self.commit("internal/engine/run.go")
        sh(self.repo, "git", "tag", "nightly", prog)
        self.assertEqual(self.plan(self.root, prog), ("create", "v0.1.1"))

    def test_main_that_cannot_be_read_is_an_error(self):
        self.tag("v0.1.0", self.root)
        prog = self.commit("internal/engine/run.go")
        with self.assertRaises(subprocess.CalledProcessError):
            plan(self.root, prog, PKGS, cwd=self.repo, main="refs/remotes/origin/main")

    def test_unreadable_commit_is_an_error_not_no_change(self):
        self.tag("v0.1.0", self.root)
        with self.assertRaises(subprocess.CalledProcessError):
            self.plan(self.root, "f" * 40)


class ProgramList(unittest.TestCase):
    def test_cmd_dirs_from_release_list(self):
        listing = "ti-engine engine\nti-reporter auto\noperator auto\nti-gateway-heal weekend\n"
        self.assertEqual(
            cmd_dirs(listing),
            ["./cmd/engine", "./cmd/reporter", "./cmd/operator", "./cmd/gateway-heal"],
        )

    def test_empty_release_list_is_refused(self):
        with self.assertRaises(ValueError):
            cmd_dirs("\n")

    def test_program_dirs_keep_only_this_repository(self):
        listing = "/repo/cmd/engine\n/repo/internal/engine\n/home/go/pkg/mod/x/y\n/repo\n"
        self.assertEqual(program_dirs(listing, "/repo"), {"cmd/engine", "internal/engine", ""})


if __name__ == "__main__":
    unittest.main()
