"""Tests for alert-failed-release.sh, the issue a failed release run opens or
adds to, and for the release workflow's limits and its alert job
(docs/manual/server.md, "When a release fails"). gh is a stand-in that keeps
its issues in a file: no test reaches GitHub."""

import json
import os
import re
import subprocess
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
ALERT = os.path.join(HERE, "alert-failed-release.sh")
WORKFLOW = os.path.join(ROOT, ".github", "workflows", "release.yml")
TITLE = "Release run failed"
REPLAY_TITLE = "Shadow replay FAIL: the release's engine is held back"
BOT = "app/github-actions"

# The three gh commands the alert uses; any other fails. The list's --jq is
# run by jq over the stored open issues, so the script's own filter decides.
GH = r'''#!/usr/bin/env python3
import json, os, subprocess, sys
args = sys.argv[1:]
store = os.environ["STORE"]
with open(store) as f:
    data = json.load(f)
data["calls"].append(args)
def opt(name):
    return args[args.index(name) + 1]
def body():
    with open(opt("--body-file")) as f:
        return f.read()
code = 0
if " ".join(args[:2]) in os.environ.get("FAIL", "").split(","):
    code = 1
elif args[:2] == ["issue", "list"]:
    assert opt("--state") == "open"
    rows = [{k: i[k] for k in opt("--json").split(",")} for i in data["issues"]]
    sys.stdout.write(subprocess.run(["jq", "-r", opt("--jq")], input=json.dumps(rows),
                                    text=True, check=True, capture_output=True).stdout)
elif args[:2] == ["issue", "comment"]:
    data["comments"].append([int(args[2]), body()])
elif args[:2] == ["issue", "create"]:
    data["issues"].append({"number": 100 + len(data["issues"]), "title": opt("--title"),
                           "author": {"login": "app/github-actions"}, "body": body()})
else:
    sys.exit("stand-in gh: unexpected " + repr(args))
with open(store, "w") as f:
    json.dump(data, f)
sys.exit(code)
'''


class Alert(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = tmp.name
        self.store = os.path.join(tmp.name, "store.json")
        gh = os.path.join(tmp.name, "gh")
        with open(gh, "w", encoding="utf-8") as f:
            f.write(GH)
        os.chmod(gh, 0o755)
        self.issues([])

    def issues(self, issues):
        with open(self.store, "w", encoding="utf-8") as f:
            json.dump({"issues": issues, "comments": [], "calls": []}, f)

    def data(self):
        with open(self.store, encoding="utf-8") as f:
            return json.load(f)

    def alert(self, **extra):
        env = {**os.environ, "PATH": self.dir + os.pathsep + os.environ["PATH"],
               "STORE": self.store, "GH_TOKEN": "unused", "GH_REPO": "example/example",
               "TAG": "v0.1.0", "RESULT": "failure",
               "RUN_URL": "https://example.invalid/runs/1", **extra}
        return subprocess.run([ALERT], env=env, cwd=self.dir, capture_output=True, text=True)

    def test_the_first_failure_opens_one_issue(self):
        result = self.alert()
        self.assertEqual(result.returncode, 0, result.stderr)
        issues = self.data()["issues"]
        self.assertEqual([i["title"] for i in issues], [TITLE])
        for want in ["v0.1.0", "failure", "https://example.invalid/runs/1", "When a release fails"]:
            self.assertIn(want, issues[0]["body"])

    def test_the_next_failure_comments_on_the_open_issue(self):
        self.alert()
        result = self.alert(TAG="v0.1.1", RESULT="cancelled")
        self.assertEqual(result.returncode, 0, result.stderr)
        data = self.data()
        self.assertEqual(len(data["issues"]), 1)
        self.assertEqual([n for n, _ in data["comments"]], [100])
        self.assertIn("v0.1.1", data["comments"][0][1])
        self.assertIn("cancelled", data["comments"][0][1])

    def test_only_the_workflows_own_issue_of_that_exact_title_is_used(self):
        # Anyone can open an issue here with the alert's title.
        self.issues([
            {"number": 7, "title": TITLE, "author": {"login": "stranger"}, "body": ""},
            {"number": 8, "title": TITLE + " twice", "author": {"login": BOT}, "body": ""},
        ])
        self.assertEqual(self.alert().returncode, 0)
        data = self.data()
        self.assertEqual(data["comments"], [])
        self.assertEqual(len(data["issues"]), 3)

    def test_an_unreadable_issue_list_still_alerts(self):
        result = self.alert(FAIL="issue list")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(self.data()["issues"]), 1)

    def test_an_alert_that_could_not_be_raised_fails(self):
        self.assertNotEqual(self.alert(FAIL="issue create").returncode, 0)
        self.alert()
        self.assertNotEqual(self.alert(FAIL="issue comment").returncode, 0)

    def test_a_replay_fail_opens_an_issue_of_its_own(self):
        self.alert()
        result = self.alert(TAG="v0.1.1", RESULT="success", REPLAY="FAIL")
        self.assertEqual(result.returncode, 0, result.stderr)
        data = self.data()
        self.assertEqual([i["title"] for i in data["issues"]], [TITLE, REPLAY_TITLE])
        self.assertEqual(data["comments"], [])
        body = data["issues"][1]["body"]
        for want in ["v0.1.1", "FAIL", "https://example.invalid/runs/1", "A shadow-replay FAIL holds back the engine"]:
            self.assertIn(want, body)
        self.assertNotIn("When a release fails", body)

    def test_the_next_replay_fail_comments_on_its_own_issue(self):
        self.alert(RESULT="success", REPLAY="FAIL")
        self.alert(TAG="v0.1.1", RESULT="success", REPLAY="FAIL")
        data = self.data()
        self.assertEqual(len(data["issues"]), 1)
        self.assertEqual([n for n, _ in data["comments"]], [100])
        self.assertIn("v0.1.1", data["comments"][0][1])

    def test_a_published_release_with_no_known_verdict_is_a_replay_alert(self):
        self.assertEqual(self.alert(RESULT="success", REPLAY="").returncode, 0)
        issue = self.data()["issues"][0]
        self.assertEqual(issue["title"], REPLAY_TITLE)
        self.assertIn("not recorded", issue["body"])

    def test_a_failed_run_is_a_failed_run_whatever_the_replay_said(self):
        for replay in ["PASS", "FAIL", ""]:
            with self.subTest(replay=replay):
                self.issues([])
                self.assertEqual(self.alert(REPLAY=replay).returncode, 0)
                self.assertEqual([i["title"] for i in self.data()["issues"]], [TITLE])

    def test_a_release_whose_replay_passed_raises_nothing(self):
        self.assertEqual(self.alert(RESULT="success", REPLAY="PASS").returncode, 0)
        self.assertEqual(self.data()["calls"], [])

    def test_a_tag_is_text_never_a_command(self):
        tag = "v1$(touch${IFS}pwned)`touch${IFS}pwned`"
        self.assertEqual(self.alert(TAG=tag).returncode, 0)
        self.assertIn(tag, self.data()["issues"][0]["body"])
        self.assertFalse(os.path.exists(os.path.join(self.dir, "pwned")))

    def test_missing_inputs_are_refused(self):
        for name in ["TAG", "RESULT", "RUN_URL"]:
            with self.subTest(name=name):
                self.assertNotEqual(self.alert(**{name: ""}).returncode, 0)
        self.assertEqual(self.data()["calls"], [])


def code(text):
    """The lines of TEXT that are neither blank nor comments."""
    return [line for line in text.splitlines()
            if line.strip() and not line.strip().startswith("#")]


class Workflow(unittest.TestCase):
    def setUp(self):
        with open(WORKFLOW, encoding="utf-8") as f:
            self.text = f.read()
        parts = re.split(r"(?m)^  ([\w-]+):\n", self.text[self.text.index("\njobs:\n"):])
        # Every name in order, repeats kept: the shadow-replay test leaves out
        # each job named alert, so a second one would be checked by nothing.
        self.names = parts[1::2]
        self.jobs = {name: code(body) for name, body in zip(parts[1::2], parts[2::2])}

    def test_there_is_one_release_job_and_one_alert_job(self):
        self.assertEqual(self.names, ["release", "alert"])

    def test_each_job_has_a_time_limit_above_its_steps_limits(self):
        for name, lines in self.jobs.items():
            with self.subTest(job=name):
                limit = [int(m[1]) for m in (re.match(r"    timeout-minutes: (\d+)$", x) for x in lines) if m]
                steps = [int(m[1]) for m in (re.match(r"        timeout-minutes: (\d+)$", x) for x in lines) if m]
                self.assertEqual(len(limit), 1)
                self.assertGreater(limit[0], sum(steps))
                self.assertLessEqual(limit[0], 60)

    def test_runs_are_serialised_for_each_tag_and_never_cancelled(self):
        # One group for all tags would keep only the newest waiting run and
        # drop the release of the tag before it.
        block = re.search(r"(?m)^concurrency:\n((?:  .*\n)+)", self.text)
        self.assertIsNotNone(block)
        self.assertEqual(code(block[1]), ["  group: release-${{ github.ref }}",
                                          "  cancel-in-progress: false"])

    def test_the_release_job_gains_no_permission(self):
        lines = self.jobs["release"]
        start = lines.index("    permissions:")
        self.assertEqual(lines[start + 1:lines.index("    steps:")],
                         ["      contents: write", "      id-token: write", "      attestations: write"])

    def test_the_release_job_hands_on_the_recorded_verdict(self):
        lines = self.jobs["release"]
        start = lines.index("    outputs:")
        self.assertEqual(lines[start + 1], "      replay: ${{ steps.replay.outputs.verdict }}")
        self.assertIn("        id: replay", lines)
        self.assertIn('          verdict=$(tail -n 1 "$RUNNER_TEMP/release/shadow-replay.txt")', lines)
        self.assertIn("""          printf 'verdict=%s\\n' "$verdict" >>"$GITHUB_OUTPUT\"""", lines)

    def test_the_alert_job_is_exactly_the_alert(self):
        # Pinned whole: it runs after a failed release, so it must hold no
        # permission or step that could publish one.
        lines = [re.sub(r"@[0-9a-f]{40} # v[\d.]+$", "@PINNED", x) for x in self.jobs["alert"]]
        self.assertEqual(lines, """\
    needs: release
    if: always() && (needs.release.result != 'success' || needs.release.outputs.replay != 'PASS')
    runs-on: ubuntu-24.04
    timeout-minutes: 5
    permissions:
      contents: read
      issues: write
    steps:
      - name: Check out the alert script
        uses: actions/checkout@PINNED
        with:
          persist-credentials: false
      - name: Open or update the failed-release or replay-FAIL issue
        env:
          GH_TOKEN: ${{ github.token }}
          GH_REPO: ${{ github.repository }}
          TAG: ${{ github.ref_name }}
          RESULT: ${{ needs.release.result }}
          REPLAY: ${{ needs.release.outputs.replay }}
          RUN_URL: ${{ github.server_url }}/${{ github.repository }}/actions/runs/${{ github.run_id }}/attempts/${{ github.run_attempt }}
        run: scripts/release-tag/alert-failed-release.sh""".splitlines())


if __name__ == "__main__":
    unittest.main()
