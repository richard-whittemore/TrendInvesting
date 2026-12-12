"""Tests for next_tag.py: whether a merge to main gets a release tag, and
which (docs/manual/server.md, "Tagging a release")."""

import unittest

from next_tag import cmd_dirs, decide, program_dirs

PKGS = {"cmd/engine", "cmd/reporter", "internal/engine", "internal/buildinfo"}


def run(changed, tags=(), head_tags=()):
    return decide(list(changed), list(tags), list(head_tags), PKGS)


class Decide(unittest.TestCase):
    def test_docs_only_change_gives_no_tag(self):
        self.assertIsNone(run(["README.md", "docs/manual/server.md"], ["v0.1.0"]))

    def test_program_package_change_gives_next_patch(self):
        self.assertEqual(run(["internal/engine/run.go"], ["v0.1.0", "v0.1.4"]), "v0.1.5")

    def test_empty_tag_history_gives_first_tag(self):
        self.assertEqual(run(["cmd/engine/main.go"]), "v0.1.0")

    def test_go_mod_and_go_sum_tag(self):
        self.assertEqual(run(["go.mod"], ["v1.2.3"]), "v1.2.4")
        self.assertEqual(run(["go.sum"], ["v1.2.3"]), "v1.2.4")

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
        self.assertEqual(run(["cmd/reporter/page.html"], ["v0.1.0"]), "v0.1.1")

    def test_malformed_and_non_semver_tags_are_ignored(self):
        tags = ["v9", "v1.2", "v01.2.3", "v1.2.3-rc1", "release-5", "v2.0.0x", "v0.3.0"]
        self.assertEqual(run(["go.mod"], tags), "v0.3.1")

    def test_highest_version_is_numeric_not_lexical(self):
        self.assertEqual(run(["go.mod"], ["v0.1.9", "v0.1.10", "v0.2.0"]), "v0.2.1")

    def test_commit_already_tagged_gets_no_second_tag(self):
        self.assertIsNone(run(["go.mod"], ["v0.1.0", "v0.1.1"], ["v0.1.1"]))

    def test_non_semver_tag_on_commit_does_not_stop_a_tag(self):
        self.assertEqual(run(["go.mod"], ["v0.1.0"], ["nightly"]), "v0.1.1")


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
