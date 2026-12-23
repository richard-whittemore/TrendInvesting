"""CI's gating jobs together run all of make check, and the required check `go` fails unless each of them passed
(docs/development.md, "What CI runs"). Reads the Makefile and ci.yml as text, in the plain form both are written in;
a form it cannot read counts as a check no job runs, so it fails. Also the coverage floor, which only the Makefile
sets."""
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from test_deploy_shards import SHARD_IDS, SHARDS, read_makefile, shard_rules

ROOT = Path(__file__).resolve().parents[2]
# What make check must run (AGENTS.md, rule 2; docs/development.md, "What CI runs"): a check removed from the
# Makefile's lists fails here, and is removed from this one only on purpose.
CHECKS = ("deps", "fmt-check", "vet", "staticcheck", "golangci", "comment-refs", "shellcheck", "shellcheck-test",
          "test", "coverage", "vuln", "build", "adapter-lint", "ibkr-test", "marketdata-full-test",
          "research-test", "deploy-test", "deploy-shards-check", "mutation-test", "release-tag-test",
          "shadow-replay-test", "isolated-tmp-test", "parallel-tests-test", "ci-jobs-test")
RUN = re.compile(r"(?:\./scripts/isolated-tmp/run\.sh )?make ([a-z0-9-]+)")


def prerequisites(makefile, target):
    """The targets named on target's own rule line; a target-specific variable's line is not one."""
    found = re.findall(r"^{}:((?: [a-z0-9-]+)*)$".format(re.escape(target)), makefile, re.M)
    return [name for line in found for name in line.split()]


def checks(makefile, target):
    """target and every target it runs."""
    return {target}.union(*(checks(makefile, name) for name in prerequisites(makefile, target)))


def jobs(workflow, comments=False):
    """{job name: its lines}, comments left out unless comments is true."""
    lines = [line for line in workflow.split("\njobs:\n", 1)[1].splitlines()
             if comments or not line.lstrip().startswith("#")]
    found, name = {}, None
    for line in lines:
        heading = re.fullmatch(r"  ([a-z0-9-]+):", line)
        if heading:
            name = heading.group(1)
            found[name] = []
        elif name:
            found[name].append(line)
    return found


def needed(workflow):
    return re.search(r"^    needs: \[(.*)\]$", "\n".join(jobs(workflow)["go"]), re.M).group(1).split(", ")


def targets_run(job):
    """The make targets a job always runs, each as a step's whole command. A job or step with a condition, or one
    whose failure is ignored or could be hidden (by its shell, its container or make's own flags), runs none."""
    steps = re.split(r"(?m)^      - ", "\n".join(job))
    if re.search(r"(?m)^    (if|continue-on-error|defaults|container):", steps[0]) or "MAKEFLAGS" in "\n".join(job):
        return set()
    found = set()
    for step in steps[1:]:
        if re.search(r"(?m)^(?:        )?(if|continue-on-error|working-directory|shell):", step):
            continue
        command = re.search(r"(?m)^(?:        )?run: (.*)$", step)
        target = command and RUN.fullmatch(command.group(1))
        if target:
            found.add(target.group(1))
    return found


# The only keys a shard's job may hold, and its test step whole: a key spelled any other way, a condition among
# them, is then refused without having to be recognised.
SHARD_JOB_KEYS = ["name", "strategy", "concurrency", "runs-on", "steps"]
SHARD_TEST_STEP = """name: Run the deploy tests
        run: ./scripts/isolated-tmp/run.sh make deploy-test-${{ matrix.shard }}"""

DEPLOY_GATE = """    concurrency:
      group: ci-deploy-amd64-${{ github.event.action != 'reopened' && github.event.pull_request.number || github.run_id }}
      cancel-in-progress: ${{ github.event.action == 'synchronize' }}
    needs: [deploy-amd64-shard]
    if: always()
    runs-on: ubuntu-latest
    permissions:
      contents: read
      actions: read
    steps:
      - name: Check out repository
        uses: actions/checkout@11d5960a326750d5838078e36cf38b85af677262 # v4.4.0
        with:
          persist-credentials: false
      - name: List jobs for this attempt
        env:
          GH_TOKEN: ${{ github.token }}
        run: gh api --paginate --slurp "repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/attempts/$GITHUB_RUN_ATTEMPT/jobs" > "$RUNNER_TEMP/deploy-jobs.json"
      - name: Require every deploy shard
        env:
          SHARDS_RESULT: ${{ needs.deploy-amd64-shard.result }}
        run: python3 scripts/ci-jobs/check_deploy.py < "$RUNNER_TEMP/deploy-jobs.json"
"""


def deploy_targets(found):
    """Only count the matrix when its whole strategy and its always-running gate match the expected form."""
    gate = [line for line in found["deploy-amd64"] if line.strip()]
    job = [line for line in found["deploy-amd64-shard"] if line.strip()]
    if gate != DEPLOY_GATE.splitlines() or "    name: deploy-amd64-shard (${{ matrix.shard }})" not in job:
        return set()
    keys = [line[4:].split(":", 1)[0] for line in job if re.match(r"    \S", line)]
    if keys != SHARD_JOB_KEYS or SHARD_TEST_STEP.splitlines() not in [
            step.splitlines() for step in re.split(r"(?m)^      - ", "\n".join(job))]:
        return set()
    # Job keys start at four spaces. Keep every more deeply indented line, including unexpected matrix keys.
    strategy = re.findall(r"^    strategy:.*(?:\n {5}.*)*", "\n".join(job), re.M)
    if strategy != [
            "    strategy:\n      fail-fast: false\n      matrix:\n        shard: [" + ", ".join(SHARD_IDS) + "]"]:
        return set()
    return set().union(*(targets_run([line.replace("${{ matrix.shard }}", n) for line in job]) for n in SHARD_IDS))


def unrun(makefile, workflow):
    """make check's targets that no job `go` needs runs: all of them, if a setting of the whole workflow could hide a
    failure."""
    found = jobs(workflow)
    if re.search(r"(?m)^defaults:|MAKEFLAGS", workflow.split("\njobs:\n", 1)[0]):
        found = dict.fromkeys(found, [])
    run = set().union(*(targets_run(found[name]) for name in needed(workflow)))
    if "deploy-amd64" in needed(workflow):
        run.update(deploy_targets(found))
    covered = set().union(*(checks(makefile, target) for target in run))

    def missing(target):
        if target in covered:
            return set()
        below = prerequisites(makefile, target)
        # A target with a recipe of its own is not covered by its prerequisites alone.
        own = re.search(r"^{}:.*\n\t".format(re.escape(target)), makefile, re.M)
        return set().union(*(missing(name) for name in below)) if below and not own else {target}
    return missing("check-run")


# Each job the required check needs, and the variable its result is tested in.
RESULTS = {"go-amd64": "AMD64_RESULT", "go-arm64": "ARM64_RESULT", "marketdata-amd64": "MARKETDATA_RESULT",
           "deploy-amd64": "DEPLOY_RESULT", "workflow-and-shell-lint": "LINT_RESULT",
           "rule-surface-append-only": "RULE_SURFACE_RESULT"}
# The one job that runs only on a pull request: its result must be success there, and skipped on main.
ON_PULL_REQUESTS = "rule-surface-append-only"
GATE = """    if: always()
    needs: [{needs}]
    runs-on: ubuntu-latest
    steps:
      - name: Require every gating job
        env:
{env}
          EVENT_NAME: ${{{{ github.event_name }}}}
        run: |
          set -eu
{tests}
          if test "$EVENT_NAME" = pull_request; then
            test "${on_pull_requests}" = success
          else
            test "${on_pull_requests}" = skipped
          fi"""


def required_check(workflow):
    """The required check's lines, comments and blank lines left out."""
    return [line for line in jobs(workflow)["go"] if line.strip()]


def expected_check():
    """The lines required_check must give: the job that fails unless every job in RESULTS passed. Compare them whole,
    since a line added anywhere in the job could make it pass regardless."""
    return GATE.format(
        needs=", ".join(RESULTS),
        env="\n".join("          {}: ${{{{ needs.{}.result }}}}".format(var, job) for job, var in RESULTS.items()),
        tests="\n".join('          test "${}" = success'.format(var) for job, var in RESULTS.items()
                        if job != ON_PULL_REQUESTS),
        on_pull_requests=RESULTS[ON_PULL_REQUESTS]).splitlines()


# The folder and start folder of each suite adapter-test must run.
ADAPTER_SUITES = {("adapter/ibkr", "tests"), ("adapter", "marketdata/tests")}


def adapter_suites(makefile):
    """The suites adapter-test's targets run through the parallel runner."""
    found = set()
    for target in checks(makefile, "adapter-test"):
        for recipe in re.findall(r"(?m)^{}:.*\n((?:\t.*\n)+)".format(re.escape(target)), makefile):
            found.update(re.findall(r"(?m)^\tcd (\S+) && python3 \S+/parallel-tests/run\.py -s (\S+)", recipe))
    return found


class CIJobsTest(unittest.TestCase):
    def setUp(self):
        self.makefile = (ROOT / "Makefile").read_text()
        self.workflow = (ROOT / ".github/workflows/ci.yml").read_text()

    def changed(self, text, old, new):
        self.assertEqual(text.count(old), 1, old)
        return text.replace(old, new)

    def test_the_gating_jobs_run_every_check(self):
        self.assertEqual(unrun(self.makefile, self.workflow), set())

    def test_the_required_check_is_exactly_the_one_expected(self):
        self.assertEqual(required_check(self.workflow), expected_check())

    def test_make_check_runs_every_expected_check(self):
        self.assertEqual(set(CHECKS) - checks(self.makefile, "check-run"), set())

    def test_any_change_to_the_required_check_is_found(self):
        step = "      - name: Require every gating job\n"
        first, deploy = '          test "$AMD64_RESULT" = success\n', '          test "$DEPLOY_RESULT" = success\n'
        rule = '            test "$RULE_SURFACE_RESULT" = success\n'
        runs_on = "rule-surface-append-only]\n"
        for old, new in (("    if: always()\n    needs:", "    needs:"),
                         ("          set -eu\n" + first, first),
                         (deploy, ""),
                         (deploy, "  " + deploy),
                         (rule, "            true\n"),
                         (step, step + "        continue-on-error: true\n"),
                         (step, step + "        if: false\n"),
                         (runs_on, runs_on + "    continue-on-error: true\n"),
                         (first, "          exit 0\n" + first),
                         (first, "          set +e\n" + first),
                         (first, "          if false; then\n" + first + "          fi\n")):
            with self.subTest(old=old, new=new):
                self.assertNotEqual(required_check(self.changed(self.workflow, old, new)), expected_check())

    def test_every_job_is_needed_by_the_required_check(self):
        self.assertEqual(set(jobs(self.workflow)) - {"go", "deploy-amd64-shard"}, set(needed(self.workflow)))

    def test_a_check_no_job_runs_is_found(self):
        makefile = re.sub(r"(?m)^(check-run: check-main .*)$", r"\1 new-check", self.makefile)
        self.assertEqual(unrun(makefile, self.workflow), {"new-check"})

    def test_a_job_that_no_longer_runs_or_gates_its_checks_is_found(self):
        run = "        run: ./scripts/isolated-tmp/run.sh make deploy-test-${{ matrix.shard }}\n"
        for new in (run.rstrip() + " || true\n",
                    "        if: false\n" + run, "        continue-on-error: true\n" + run, ""):
            with self.subTest(new=new):
                self.assertEqual(unrun(self.makefile, self.changed(self.workflow, run, new)), set(SHARDS))
        self.assertEqual(unrun(self.makefile, self.changed(self.workflow, "marketdata-amd64, deploy-amd64,",
                                                           "marketdata-amd64,")), set(SHARDS))

    def test_the_deploy_inventory_check_runs(self):
        self.assertTrue(shard_rules(read_makefile(ROOT)))

    def test_blank_lines_inside_the_strategy_are_ignored(self):
        workflow = self.changed(self.workflow, "      matrix:\n", "      matrix:\n\n")
        self.assertEqual(unrun(self.makefile, workflow), set())

    def test_the_summary_reads_this_attempt_and_checks_the_named_shards(self):
        for part in ("    name: deploy-amd64-shard (${{ matrix.shard }})",
                     "      actions: read",
                     "          GH_TOKEN: ${{ github.token }}",
                     " --paginate", "/attempts/$GITHUB_RUN_ATTEMPT",
                     "python3 scripts/ci-jobs/check_deploy.py"):
            with self.subTest(part=part):
                self.assertEqual(unrun(self.makefile, self.changed(self.workflow, part, "")), set(SHARDS))

    def test_an_incomplete_matrix_or_weakened_summary_is_found(self):
        matrix = "        shard: [" + ", ".join(SHARD_IDS) + "]"
        for old, new in ((matrix, "        shard: [1]"),
                         (matrix, matrix + "\n        exclude: [{shard: 1}]"),
                         (matrix, matrix + "\n\n        exclude: [{shard: 7}]"),
                         (matrix, matrix + "\n\n        include: [{shard: 8}]"),
                         ("    needs: [deploy-amd64-shard]", "    needs: []"),
                         ("SHARDS_RESULT: ${{ needs.deploy-amd64-shard.result }}", "SHARDS_RESULT: success")):
            with self.subTest(new=new):
                self.assertEqual(unrun(self.makefile, self.changed(self.workflow, old, new)), set(SHARDS))

    def test_only_the_build_shard_caches_go(self):
        job = jobs(self.workflow)["deploy-amd64-shard"]
        self.assertEqual([line.strip() for line in job if line.strip().startswith("cache:")],
                         ["cache: ${{ matrix.shard == 1 }}"])

    def check_summary(self, result, pages, passes):
        gate = [line for line in jobs(self.workflow)["deploy-amd64"] if line.strip()]
        self.assertEqual(gate, DEPLOY_GATE.splitlines())
        command = gate[-1].split("run: ", 1)[1]
        with tempfile.TemporaryDirectory() as folder:
            Path(folder, "deploy-jobs.json").write_text(json.dumps(pages))
            run = subprocess.run(["sh", "-ec", command], cwd=ROOT, capture_output=True, text=True,
                                 env=dict(os.environ, SHARDS_RESULT=result, RUNNER_TEMP=folder))
            self.assertEqual(run.returncode == 0, passes, run.stderr)

    def test_only_success_passes_the_deploy_summary(self):
        shards = [{"name": f"deploy-amd64-shard ({n})", "status": "completed", "conclusion": "success"}
                  for n in SHARD_IDS]
        go = {"name": "go", "status": "in_progress", "conclusion": None}

        def pages(*lists):
            total = sum(len(jobs) for jobs in lists)
            return [{"total_count": total, "jobs": list(jobs)} for jobs in lists]

        for result in ("success", "failure", "cancelled", "skipped", ""):
            with self.subTest(result=result):
                self.check_summary(result, pages([go, *shards[:3]], shards[3:]), result == "success")
        for conclusion in ("cancelled", "failure", "skipped", None):
            with self.subTest(conclusion=conclusion):
                last = dict(shards[-1], conclusion=conclusion)
                self.check_summary("success", pages([*shards[:-1], last]), False)
        for status in ("in_progress", "queued", None, "missing"):
            with self.subTest(status=status):
                last = dict(shards[-1], status=status)
                if status == "missing":
                    del last["status"]
                self.check_summary("success", pages([*shards[:-1], last]), False)
        with self.subTest(case="missing"):
            self.check_summary("success", pages(shards[:-1]), False)
        with self.subTest(case="duplicate across pages"):
            self.check_summary("success", pages([go, *shards[:3]], shards[2:]), False)
        with self.subTest(case="unexpected shard"):
            extra = {"name": "deploy-amd64-shard (8)", "status": "completed", "conclusion": "success"}
            self.check_summary("success", pages([*shards, extra]), False)
        with self.subTest(case="a page is missing"):
            whole = pages([go, *shards[:3]], shards[3:])
            whole[0]["total_count"] += 5
            whole[1]["total_count"] += 5
            self.check_summary("success", whole, False)
        with self.subTest(case="pages disagree on the total"):
            whole = pages([go, *shards[:3]], shards[3:])
            whole[1]["total_count"] += 1
            self.check_summary("success", whole, False)
        for malformed in ({}, [], [{"jobs": shards}], [{"total_count": "8", "jobs": shards}],
                          [{"total_count": 7, "jobs": "x"}], [{"total_count": 7, "jobs": [*shards[:-1], "x"]}],
                          [{"total_count": 7.0, "jobs": shards}], [{"total_count": True, "jobs": shards[:1]}],
                          [{"total_count": 8, "jobs": [*shards, "x"]}],
                          [{"total_count": 8, "jobs": [*shards, {"conclusion": "success"}]}]):
            with self.subTest(malformed=malformed):
                self.check_summary("success", malformed, False)

    def test_the_fourteen_month_run_is_not_taken_for_the_two_year_one(self):
        # go-arm64 runs the same suite on the shorter fixture.
        self.assertEqual(unrun(self.makefile, self.changed(self.workflow, "marketdata-amd64, deploy-amd64,",
                                                           "deploy-amd64,")), {"marketdata-full-test"})
        self.assertIn("\nmarketdata-full-test: export TI_MOMENTUM_MEMORY_FULL = 1\n"
                      "marketdata-full-test:\n\t$(MAKE) marketdata-test\n", self.makefile)

    def test_a_condition_on_a_shard_or_its_test_step_is_found_however_written(self):
        job = "  deploy-amd64-shard:\n"
        step = "      - name: Run the deploy tests\n"
        run = "        run: ./scripts/isolated-tmp/run.sh make deploy-test-${{ matrix.shard }}\n"
        for old, new in ((run, '        "if": matrix.shard != 2\n' + run),
                         (run, "        'if': matrix.shard != 2\n" + run),
                         (run, "        if : matrix.shard != 2\n" + run),
                         (run, run + '        "continue-on-error": true\n'),
                         (step, '      - "if": false\n        name: Run the deploy tests\n'),
                         (job, job + '    "if": false\n'),
                         (job, job + "    if : false\n")):
            with self.subTest(new=new):
                self.assertEqual(unrun(self.makefile, self.changed(self.workflow, old, new)), set(SHARDS))

    def test_a_setting_that_could_hide_a_failed_make_is_found(self):
        job = "  deploy-amd64-shard:\n"
        step = "      - name: Run the deploy tests\n"
        for old, new in ((job, job + "    defaults:\n      run:\n        shell: bash +e {0}\n"),
                         (job, job + "    container: example\n"),
                         (job, job + "    env:\n      MAKEFLAGS: -i\n"),
                         (step, step + "        env:\n          MAKEFLAGS: -i\n"),
                         ("\nenv:\n", "\nenv:\n  MAKEFLAGS: -i\n"),
                         ("\nenv:\n", "\ndefaults:\n  run:\n    shell: bash +e {0}\nenv:\n")):
            with self.subTest(new=new):
                missing = unrun(self.makefile, self.changed(self.workflow, old, new))
                self.assertTrue(set(SHARDS).issubset(missing), missing)

    def test_adapter_test_runs_both_adapter_suites(self):
        self.assertEqual(adapter_suites(self.makefile), ADAPTER_SUITES)
        for folder in ("adapter/ibkr", "adapter"):
            with self.subTest(folder=folder):
                makefile = re.sub(r"(?m)^\tcd {} && .*\\\n.*\n".format(folder), "", self.makefile, count=1)
                self.assertNotEqual(makefile, self.makefile)
                self.assertNotEqual(adapter_suites(makefile), ADAPTER_SUITES)


class CoverageFloorTest(unittest.TestCase):
    """The Makefile alone sets the coverage floor (docs/development.md, "What CI runs"), and scripts/check-coverage.sh
    fails a run below it."""

    def environment(self, **extra):
        # Without an outer make's flags, which would carry its own command-line variables into this one.
        kept = {k: v for k, v in os.environ.items() if k not in ("COVERAGE_MIN", "MAKEFLAGS", "MFLAGS", "MAKEOVERRIDES")}
        return dict(kept, **extra)

    def floor(self, *arguments, **extra):
        """The floor `make coverage` hands the script."""
        run = subprocess.run(["make", "-n", "coverage", *arguments], cwd=ROOT, env=self.environment(**extra),
                             capture_output=True, text=True, check=True)
        return re.search(r"(?m)^COVERAGE_MIN=(\S*) \./scripts/check-coverage\.sh ", run.stdout).group(1)

    def check(self, covered, **extra):
        """check-coverage.sh over a package of 1000 statements, covered of them run."""
        with tempfile.TemporaryDirectory() as folder:
            Path(folder, "go.mod").write_text("module example.com/floor\n\ngo 1.20\n")
            Path(folder, "floor.go").write_text("package floor\n\nfunc F() {\n\tprintln()\n\tprintln()\n}\n")
            Path(folder, "coverage.out").write_text(
                "mode: atomic\nexample.com/floor/floor.go:4.2,4.11 {} 1\nexample.com/floor/floor.go:5.2,5.11 {} 0\n"
                .format(covered, 1000 - covered))
            return subprocess.run([ROOT / "scripts/check-coverage.sh", "coverage.out"], cwd=folder,
                                  env=self.environment(**extra), capture_output=True, text=True)

    def test_the_floor_is_the_makefiles_whatever_the_environment_says(self):
        self.assertEqual(self.floor(), "80.0")
        self.assertEqual(self.floor(COVERAGE_MIN="1.0"), "80.0")

    def test_a_floor_given_on_makes_command_line_is_used(self):
        self.assertEqual(self.floor("COVERAGE_MIN=95.0"), "95.0")

    def test_a_run_below_the_floor_fails(self):
        floor = self.floor()
        below, at = self.check(799, COVERAGE_MIN=floor), self.check(800, COVERAGE_MIN=floor)
        self.assertEqual((below.returncode, below.stderr), (1, "coverage 79.9% is below required 80.0%\n"))
        self.assertEqual((at.returncode, at.stderr), (0, ""))

    def test_the_script_has_no_floor_of_its_own(self):
        for extra in ({}, {"COVERAGE_MIN": ""}):
            with self.subTest(extra=extra):
                run = self.check(1000, **extra)
                self.assertNotEqual(run.returncode, 0)
                self.assertIn("COVERAGE_MIN", run.stderr)

    def test_a_floor_that_is_not_a_plain_number_fails(self):
        # awk reads such a floor as 0, which every run passes.
        for floor in ("abc", " ", "nan", "-5", "80.0.0", ".", "8o"):
            with self.subTest(floor=floor):
                run = self.check(1000, COVERAGE_MIN=floor)
                self.assertNotEqual(run.returncode, 0)
                self.assertIn("not a plain number", run.stderr)


# Setup and extraction commands in the pinned linter installs (docs/development.md, "Retried downloads").
DOWNLOAD = re.compile(r"(?m)^[ \t]*(?:run: )?(?:curl|wget) ")
GO_PREFETCH = re.compile(r"(?m)^[ \t]*(?:- )?run: \./scripts/go-mod-download\.sh")
QUOTED_KEY = re.compile(r"""(?:^(?:-\s+)?|[{,]\s*)(?:'[^']*'|"[^"]*")\s*:""")
DOWNLOAD_SETUP = {"set -euo pipefail", 'mkdir -p "$RUNNER_TEMP/bin"', 'cd "$RUNNER_TEMP"',
                  "tar -xJf shellcheck.tar.xz", 'mv "shellcheck-v${SHELLCHECK_VERSION}/shellcheck" bin/'}
SHELLCHECK_INSTALL = DOWNLOAD_SETUP | {
    'curl --retry 3 --retry-delay 5 --retry-all-errors --connect-timeout 30 --max-time 300 -fsSLo shellcheck.tar.xz '
    '"https://github.com/koalaman/shellcheck/releases/download/v${SHELLCHECK_VERSION}/'
    'shellcheck-v${SHELLCHECK_VERSION}.linux.x86_64.tar.xz"',
    'echo "${SHELLCHECK_SHA256}  shellcheck.tar.xz" | sha256sum -c -',
    'echo "$RUNNER_TEMP/bin" >> "$GITHUB_PATH"',
}


def download_settings(workflow):
    """Defaults that can reach a download, and the download steps (docs/development.md, "Retried downloads").

    Comment lines never start a section, job or step, so a comment cannot separate a setting from its download.
    A section or job setting with a key that is not plain is read too, since it could be a hidden `defaults`.
    """
    for section in re.split(r"(?m)(?=^[^\s#])", workflow):
        if not re.match(r"[a-z]", section) or section.startswith("defaults:"):
            yield section
        if not section.startswith("jobs:"):
            continue
        for job in re.split(r"(?m)(?=^  [^\s#])", section):
            if not DOWNLOAD.search(job) and not GO_PREFETCH.search(job):
                continue
            for block in re.split(r"(?m)(?=^    [^\s#]|^      -)", job):
                if block.startswith("      -"):
                    if DOWNLOAD.search(block):
                        yield block
                elif not re.match(r"    [a-z]", block) or block.startswith("    defaults:"):
                    yield block


def unreadable_layout(workflow):
    """Lines laid out other than the scanner reads them (docs/development.md, "Retried downloads").

    Workflow keys, and the keys of each job with a download or the Go fetch, must be plain names followed directly
    by a colon, and those jobs' steps must start with `      - ` and keep their keys from column 8. Anything else is
    refused, not parsed.
    """
    for line in workflow.splitlines():
        if re.match(r"[^\s#]", line) and not re.match(r"[a-z][a-z-]*:(?:\s|$)", line):
            yield line
    for job in re.split(r"(?m)(?=^  [^\s#])", workflow.partition("\njobs:\n")[2]):
        if not DOWNLOAD.search(job) and not GO_PREFETCH.search(job):
            continue
        steps = False
        for line in job.splitlines()[1:]:
            if not line.strip() or line.lstrip().startswith("#"):
                continue
            if re.match(r"    \S", line):
                if not re.match(r"    [a-z][a-z-]*:(?:\s|$)", line):
                    yield line
                steps = line == "    steps:"
            elif not re.match(r"      - \S|        " if steps else "      ", line):
                yield line


def unreadable_settings(block):
    """Lines of a download setting this line scanner cannot read safely (docs/development.md, "Retried downloads").

    Fails closed instead of decoding YAML: explicit keys, anchors, aliases and tags (`?`, `&`, `*`, `!`), quoted
    keys, and comments inside a defaults mapping (whole-line or inline) or shallower than a download step's keys
    are all refused.
    """
    defaults = not block.startswith("      -")
    for line in block.splitlines():
        text = line.strip()
        if defaults and "#" in text:
            yield text
        elif text.startswith("#"):
            if defaults or len(line) - len(line.lstrip()) < 8:
                yield text
        elif re.search(r"[?&*!]", text) or QUOTED_KEY.search(text):
            yield text


def step_fields(step):
    """Read one plain block mapping step (docs/development.md, "Retried downloads"), or None for any other layout.

    Deeper lines belong to the value, even when they look like run keys.
    """
    marker = re.match(r" +- +(?=\S)", step)
    if not marker:
        return None
    indent = " " * marker.end()
    fields = {}
    key = None
    for line in (indent + step[marker.end():]).splitlines():
        # A comment no deeper than the keys cannot be part of a value; a deeper one stays with its value.
        if line.lstrip().startswith("#") and len(line) - len(line.lstrip()) <= len(indent):
            continue
        if not line.startswith(indent):
            return None
        text = line[len(indent):]
        if key and text.startswith(" "):
            fields[key] += "\n" + text
            continue
        field = re.fullmatch(r"""([a-z][a-z-]*|'run'|"run") *:(?:[ \t]+(.*))?""", text)
        if not field:
            return None
        key = field[1].strip("'\"")
        if key in fields:
            return None
        fields[key] = field[2] or ""
    return fields


def go_setup(command):
    """Only literal setup commands may run before the retried fetch (docs/development.md, "Retried downloads").

    A line the shell would join to the next one (an open quote, a trailing backslash) is refused.
    """
    commands = command.splitlines()[1:] if command.startswith("|\n") else [command]
    for line in commands:
        line = line.strip()
        try:
            shlex.split(line)
        except ValueError:
            return False
        if line == "true" or line in SHELLCHECK_INSTALL:
            continue
        if not re.fullmatch(r"""(?:echo|printf)(?: +[A-Za-z0-9_.,% '"\\-]+)?""", line):
            return False
    return True


class DownloadRetryTest(unittest.TestCase):
    """Every fetch of a pinned linter or tool is tried again after a failure, and a checksum mismatch still fails
    (docs/development.md, "Retried downloads")."""

    def commands(self, path, pattern):
        """The lines of path that match pattern, comments left out, continuation lines joined."""
        text = re.sub(r"\\\n\s*", "", (ROOT / path).read_text())
        return [line.strip() for line in text.splitlines()
                if re.search(pattern, line) and not line.lstrip().startswith("#")]

    def downloads(self, workflow):
        """Count fetches and flag missing retries or verification (docs/development.md, "Retried downloads")."""
        found = 0
        raw = workflow.splitlines()
        lines = [line.strip() for line in raw]
        unsafe = re.compile(r"""continue-on-error|(?:^(?:-\s+)?|[{,]\s*)['"]?shell['"]?\s*:|\bset\b.*\+[A-Za-z]*e"""
                            r"|\bset\b.*\+o\s+errexit|\bshopt\b.*\berrexit\b")
        bad = [line for line in lines if unsafe.search(line)]
        bad.extend(unreadable_layout(workflow))
        bad.extend(line for block in download_settings(workflow) for line in unreadable_settings(block))
        # Only the workflow's setup and extraction commands may precede a fetch.
        # A conditional or here-document could otherwise hide the whole fetch/check pair.
        start = None
        errexit = False
        for number, line in enumerate(lines):
            if line and not raw[number].startswith(" " * 9):
                header = raw[number] in ("        run: |", "      - run: |")
                start = number + 1 if header else None
                errexit = False
            if line == "set -euo pipefail" and start is not None:
                errexit = True
            if DOWNLOAD.match(line):
                found += 1
                # The URL must end the command. A shell list can return success before sha256sum runs.
                fetch = re.fullmatch(r"curl --retry 3 --retry-delay 5 --retry-all-errors "
                                     r"--connect-timeout 30 --max-time 300 -fsSLo (([a-z]+)\.tar\.[a-z]+) "
                                     r'"https://(?:[\w./-]|\$\{[A-Z_]+\})+"', line)
                check = fetch and 'echo "${{{}_SHA256}}  {}" | sha256sum -c -'.format(fetch[2].upper(), fetch[1])
                before = {cmd for cmd in lines[start:number] if cmd and not cmd.startswith("#")}
                verified = fetch and number + 1 < len(lines) and lines[number + 1] == check
                if not errexit or before - DOWNLOAD_SETUP or not verified:
                    bad.append(line)
                start = number + 2
        return found, bad

    def test_every_workflow_download_retries_and_is_checksummed(self):
        found = 0
        for path in sorted((ROOT / ".github/workflows").glob("*.yml")):
            count, bad = self.downloads(path.read_text())
            found += count
            with self.subTest(file=path.name):
                self.assertEqual(bad, [])
        self.assertEqual(found, 3)

    def test_a_download_cannot_succeed_before_verification(self):
        fetch = ('curl --retry 3 --retry-delay 5 --retry-all-errors --connect-timeout 30 --max-time 300 '
                 '-fsSLo example.tar.gz "https://example.com/example.tar.gz"')
        workflow = """jobs:
  lint:
    steps:
      - name: Install
        run: |
          set -euo pipefail
          %s
          echo "${EXAMPLE_SHA256}  example.tar.gz" | sha256sum -c -
""" % fetch
        self.assertEqual(self.downloads(workflow), (1, []))
        for changed in (fetch + " && exit 0", fetch + " || true", fetch + "; exit 0",
                        "exit 0\n          " + fetch):
            with self.subTest(changed=changed):
                self.assertTrue(self.downloads(workflow.replace(fetch, changed))[1])
        for before, after in (("if false; then", "fi"), ("cat <<EOF", "EOF"),
                              ("cat <<EOF\n          run: |\n          set -euo pipefail", "EOF")):
            with self.subTest(before=before):
                hidden = workflow.replace(fetch, before + "\n          " + fetch) + "          " + after + "\n"
                self.assertTrue(self.downloads(hidden)[1])
        self.assertTrue(self.downloads(workflow.replace("run: |", "run: >"))[1])

    def test_each_download_block_requires_errexit_and_the_default_shell(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        step = "      - name: Install pinned shellcheck\n"
        setup = "        run: |\n          set -euo pipefail\n"
        self.assertIn(step, workflow)
        for key in ("shell :", "'shell':", '"shell" :'):
            with self.subTest(key=key):
                changed = workflow.replace(step, step + f"        {key} bash {{0}}\n")
                self.assertTrue(self.downloads(changed)[1])
        defaults = "defaults: {run: {shell: 'bash -n {0}'}}\n"
        lint = "  workflow-and-shell-lint:\n"
        for heading, replacement in (("jobs:\n", defaults + "jobs:\n"), (lint, lint + "    " + defaults)):
            with self.subTest(heading=heading):
                self.assertEqual(workflow.count(heading), 1)
                self.assertTrue(self.downloads(workflow.replace(heading, replacement))[1])
        self.assertTrue(self.downloads(workflow.replace(setup, "        run: |\n"))[1])

    def test_download_settings_require_plain_keys(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        step = "      - name: Install pinned shellcheck\n"
        lint = "  workflow-and-shell-lint:\n"
        self.assertEqual(workflow.count(step), 1)
        for key in ("? shell\n        ", r'"sh\u0065ll"', "'id'"):
            with self.subTest(step_key=key):
                value = "install" if key == "'id'" else "'bash -n {0}'"
                changed = workflow.replace(step, step + f"        {key}: {value}\n")
                self.assertTrue(self.downloads(changed)[1])
        for key in ("? shell", r'"sh\u0065ll"', '"working-directory"'):
            defaults = "defaults: {run: {" + key + ": 'bash -n {0}'}}\n"
            for heading, replacement in (("jobs:\n", defaults + "jobs:\n"), (lint, lint + "    " + defaults)):
                with self.subTest(heading=heading, defaults_key=key):
                    self.assertEqual(workflow.count(heading), 1)
                    self.assertTrue(self.downloads(workflow.replace(heading, replacement))[1])
        # A space before the colon still makes a `defaults` key.
        for defaults in ("defaults : {run: {\"sh\\u0065ll\": 'bash -n {0}'}}\n",
                         "defaults :\n  run:\n    \"sh\\u0065ll\": bash -n {0}\n"):
            for heading, replacement in (("jobs:\n", defaults + "jobs:\n"),
                                         (lint, lint + "".join("    " + line for line in defaults.splitlines(True)))):
                with self.subTest(heading=heading, spaced=defaults):
                    self.assertTrue(self.downloads(workflow.replace(heading, replacement))[1])

    def test_download_jobs_must_use_the_standard_step_indentation(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        start = workflow.index("  workflow-and-shell-lint:\n")
        end = re.compile(r"(?m)^  [a-z]").search(workflow, start + 1).start()
        lint = workflow[start:end]
        self.assertIn("      - name: Install pinned linters\n", lint)
        wide = lint.replace("      - ", "     -  ")
        hidden = wide.replace("     -  name: Install pinned linters\n",
                              "     -  name: Install pinned linters\n        \"sh\\u0065ll\": bash -n {0}\n")
        for changed in (wide, hidden):
            with self.subTest(changed=changed):
                self.assertTrue(self.downloads(workflow[:start] + changed + workflow[end:])[1])

    def test_comments_inside_defaults_are_refused(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        lint = "  workflow-and-shell-lint:\n"
        for comment in (" # note", ""):
            defaults = "defaults:\n  run:" + comment + "\n    working-directory: .\n"
            for heading, replacement in (("jobs:\n", defaults + "jobs:\n"),
                                         (lint, lint + "".join("    " + line for line in defaults.splitlines(True)))):
                with self.subTest(heading=heading, comment=comment):
                    found = self.downloads(workflow.replace(heading, replacement))
                    if comment:
                        self.assertTrue(found[1])
                    else:
                        self.assertEqual(found, (3, []))

    def test_unrelated_keys_do_not_change_the_download_shell(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        job = "  go-arm64:\n"
        step = "      - name: Install pinned shellcheck\n"
        for heading, replacement in ((job, job + "    defaults: {run: {'working-directory': '.'}}\n"),
                                     (step, "      - 'run': echo ready\n" + step)):
            with self.subTest(heading=heading):
                self.assertEqual(workflow.count(heading), 1)
                self.assertEqual(self.downloads(workflow.replace(heading, replacement)), (3, []))

    def test_comments_do_not_separate_a_shell_override_from_its_download(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        lint = "  workflow-and-shell-lint:\n"
        step = "      - name: Install pinned shellcheck\n"
        for heading, replacement in (
                (lint, lint + "    defaults: {run: {\"sh\\u0065ll\": 'bash -n {0}'}}\n  # note\n"),
                (lint, lint + "    defaults: {run: {\"sh\\u0065ll\": 'bash -n {0}'}}\n# note\n"),
                (step, step + "        \"sh\\u0065ll\": bash -n {0}\n    # note\n"),
                (step, step + "        \"sh\\u0065ll\": bash -n {0}\n      # note\n"),
                (lint, lint + "    defaults:\n      run:\n        # note\n        working-directory: .\n")):
            with self.subTest(replacement=replacement):
                self.assertEqual(workflow.count(heading), 1)
                self.assertTrue(self.downloads(workflow.replace(heading, replacement))[1])
        # A comment alone: shallower than the step's keys is refused, at their column it is not.
        self.assertEqual(workflow.count(step), 1)
        for comment, refused in (("    # note\n", True), ("      # note\n", True), ("        # note\n", False)):
            with self.subTest(comment=comment):
                found = self.downloads(workflow.replace(step, step + comment))
                if refused:
                    self.assertTrue(found[1])
                else:
                    self.assertEqual(found, (3, []))

    def test_anchors_aliases_and_tags_are_refused_where_they_reach_a_download(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        step = "      - name: Install pinned linters\n"
        lint = "  workflow-and-shell-lint:\n"
        arm = "  go-arm64:\n"
        self.assertEqual(workflow.count(step), 1)
        for key in ("&a shell: bash -n {0}", "!!str shell: bash -n {0}", "!!str \"sh\\u0065ll\": 'bash -n {0}'",
                    "*k : bash -n {0}"):
            with self.subTest(step_key=key):
                self.assertTrue(self.downloads(workflow.replace(step, step + "        " + key + "\n"))[1])
        for defaults in ("defaults: {run: {&a shell: 'bash -n {0}'}}", "defaults: *d", "defaults: !!map {}"):
            with self.subTest(defaults=defaults):
                anchored = workflow.replace(arm, arm + "    defaults: &d {run: {\"sh\\u0065ll\": 'bash -n {0}'}}\n")
                self.assertTrue(self.downloads(anchored.replace(lint, lint + "    " + defaults + "\n"))[1])

    def test_quoted_values_outside_download_settings_are_accepted(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        for old, new in (("branches: [main]", "branches: [main, \"release/*\"]"),
                         ("branches: [main]", "branches:\n      - 'main'"),
                         ("  GOTOOLCHAIN: local\n", "  GOTOOLCHAIN: \"local\"\n")):
            with self.subTest(new=new):
                self.assertEqual(workflow.count(old), 1)
                self.assertEqual(self.downloads(workflow.replace(old, new)), (3, []))
        mutation = (ROOT / ".github/workflows/mutation.yml").read_text()
        quoted = mutation.replace("  GOTOOLCHAIN: local\n", "  GOTOOLCHAIN: \"local\"\n")
        self.assertEqual(self.downloads(quoted), (0, []))
        self.assertTrue(self.has_go_prefetch(quoted, "mutation", "make mutation"))

    def test_the_go_prefetch_job_cannot_inherit_a_shell_override(self):
        workflow = (ROOT / ".github/workflows/mutation.yml").read_text()
        job = "  mutation:\n"
        self.assertEqual(workflow.count(job), 1)
        for defaults in ("defaults: {run: {\"sh\\u0065ll\": 'bash -n {0}'}}", "defaults: {run: {? shell : 'bash -n {0}'}}",
                         "\"defaults\": {run: {shell: 'bash -n {0}'}}"):
            for heading, replacement in ((job, job + "    " + defaults + "\n"), ("jobs:\n", defaults + "\njobs:\n")):
                with self.subTest(heading=heading, defaults=defaults):
                    changed = workflow.replace(heading, replacement)
                    self.assertFalse(self.has_go_prefetch(changed, "mutation", "make mutation"))
                    self.assertTrue(self.downloads(changed)[1])
        # Any defaults at all: the guard does not decide which defaults a Go command could inherit.
        for heading, replacement in ((job, job + "    defaults: {run: {working-directory: .}}\n"),
                                     ("jobs:\n", "defaults: {run: {working-directory: .}}\njobs:\n")):
            with self.subTest(heading=heading, defaults="working-directory"):
                self.assertFalse(self.has_go_prefetch(workflow.replace(heading, replacement), "mutation", "make mutation"))

    def test_an_ignored_checksum_failure_is_found(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        check = 'echo "${ACTIONLINT_SHA256}  actionlint.tar.gz" | sha256sum -c -\n'
        self.assertEqual(workflow.count(check), 1)
        step = "      - name: Install pinned shellcheck\n"
        for old, new in ((check, check.rstrip() + " || true\n"),
                         (check, check.rstrip() + "; true\n"),
                         (check, check.replace("ACTIONLINT_SHA256", "OTHER_SHA256")),
                         (check, check.replace("actionlint.tar.gz", "other.tar.gz")),
                         (check, "set +e\n          " + check),
                         (check, "set +o errexit\n          " + check),
                         (check, "set +eu\n          " + check),
                         (check, "set +ex\n          " + check),
                         (check, "set -u +e\n          " + check),
                         (check, "set +Ee\n          " + check),
                         (check, "set +o  errexit\n          " + check),
                         (check, "shopt -u -o errexit\n          " + check),
                         (step, step.replace("- name:", "- shell: bash {0}\n        name:")),
                         (step, step + "        shell: bash {0}\n"),
                         (step, step + "        continue-on-error: true\n")):
            with self.subTest(new=new):
                self.assertIn(old, workflow)
                self.assertNotEqual(self.downloads(workflow.replace(old, new))[1], [])

    def test_every_pip_install_retries_and_requires_hashes(self):
        for path, pattern in (("scripts/ruff/ruff.sh", r"-m pip install"),
                              ("scripts/mutation/run.py", r'"pip", "install"')):
            with self.subTest(path=path):
                text = (ROOT / path).read_text()
                start = re.search(pattern, text).start()
                command = text[start:start + 250]
                self.assertRegex(command, r'--retries(", "| )5\b')
                self.assertIn("--require-hashes", command)

    def has_go_prefetch(self, workflow, job, first_use):
        """Require an unconditional download before first use (docs/development.md, "Retried downloads")."""
        # Comment-looking lines stay: inside a run block they are commands (step_fields drops the real comments).
        lines = [line for line in jobs(workflow, comments=True)[job] if line.strip()]
        if lines.count("    steps:") != 1:
            return False
        # No defaults, and only plain keys that could not be a hidden `defaults`, at workflow or job level.
        settings = [line for line in workflow.splitlines() if re.match(r"[^\s#]", line)]
        settings += [line for line in lines[:lines.index("    steps:")] if re.match(r"    [^\s#]", line)]
        if any(not re.match(r" *[a-z][a-z-]*:", line) or line.strip().startswith("defaults:") for line in settings):
            return False
        body = "\n".join(lines[lines.index("    steps:") + 1:])
        marker = re.search(r"(?m)^ {4,}-", body)
        if not marker or any(not line.lstrip().startswith("#") for line in body[:marker.start()].splitlines()):
            return False
        fetched = False
        for step in re.split(r"(?m)(?=^" + marker[0] + ")", body)[1:]:
            fields = step_fields(step)
            if not fields:
                return False
            if "run" not in fields:
                if "uses" not in fields:
                    return False
                continue
            command = fields["run"]
            if not fetched:
                if command == "./scripts/go-mod-download.sh" and fields.keys() <= {"name", "run"}:
                    fetched = True
                elif not go_setup(command):
                    return False
                continue
            command = re.sub(r"[ \t]+#.*$", "", command).strip()
            target = RUN.fullmatch(command)
            if target and "make " + target[1] == first_use:
                return True
            if not target and re.search(r"\bmake\b", command):
                return False
        return False

    def test_a_conditional_go_prefetch_does_not_count(self):
        workflow = """name: Tools
jobs:
  tools:
    steps:
      - name: Fetch modules
        run: ./scripts/go-mod-download.sh
      - name: Run tools
        run: make mutation
"""
        self.assertTrue(self.has_go_prefetch(workflow, "tools", "make mutation"))
        run = "        run: ./scripts/go-mod-download.sh\n"
        for condition in ("if: false", "if: ${{ false }}", '"if": false', "if : false"):
            for step in ("        " + condition + "\n" + run, run + "        " + condition + "\n"):
                with self.subTest(step=step):
                    self.assertFalse(self.has_go_prefetch(workflow.replace(run, step), "tools", "make mutation"))

    def test_go_prefetch_precedes_the_first_command_regardless_of_step_names(self):
        workflow = """name: Tools
jobs:
  tools:
    steps:
      - run: {early}
      - run: ./scripts/go-mod-download.sh
      - name: {name}
        run: {late}
"""
        for early, late in (("make mutation # run tools", "true"), ("true", "true"),
                            ("./scripts/isolated-tmp/run.sh make mutation # tools", "make mutation"),
                            ("make mutation && true", "make mutation"),
                            ("|\n          set -e\n\n          make mutation", "make mutation")):
            with self.subTest(early=early, late=late):
                changed = workflow.format(early=early, name="Later make mutation", late=late)
                self.assertFalse(self.has_go_prefetch(changed, "tools", "make mutation"))
        ordered = workflow.format(early="true", name="Run tools", late="make mutation # run tools")
        self.assertTrue(self.has_go_prefetch(ordered, "tools", "make mutation"))
        for step in ("-  run: make check-main", "-  name: Early\n         run: make check-main"):
            with self.subTest(step=step):
                early = workflow.replace("- run: {early}", step).format(name="Run checks", late="make check-main")
                self.assertFalse(self.has_go_prefetch(early, "tools", "make check-main"))

    def test_go_prefetch_precedes_other_uses_of_pinned_tools(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        fetch = "      - name: Download Go modules and pinned tools\n"
        self.assertEqual(workflow.count(fetch), 1)
        for command in ("make staticcheck", "go tool staticcheck ./...", "make golangci", "make vuln",
                        "make mutation", "make check", "./scripts/isolated-tmp/run.sh make lint",
                        "go tool golangci-lint run ./...", "go tool govulncheck ./...", "go tool gremlins unleash",
                        "go tool honnef.co/go/tools/cmd/staticcheck ./...", "go tool -C . staticcheck ./...",
                        "go tool -modfile=tools.mod golangci-lint run", "go mod download", "go mod tidy -diff",
                        "go build ./...", "make deps", "python3 scripts/mutation/run.py", "./scripts/other.sh",
                        "echo $(go version)", "printf ready; make build", "unknown-command",
                        "|\n          set -euo pipefail\n          go build ./...",
                        "|\n          echo \"ready\n          # x\" ; make check-main",
                        "|\n          echo a\\\n          #x; make check-main"):
            with self.subTest(command=command):
                early = workflow.replace(fetch, f"      - run: {command}\n" + fetch)
                self.assertFalse(self.has_go_prefetch(early, "go-amd64", "make check-main"))

    def test_only_plain_setup_steps_may_precede_the_go_prefetch(self):
        workflow = (ROOT / ".github/workflows/mutation.yml").read_text()
        fetch = "      - name: Download Go modules and pinned tools\n"
        self.assertEqual(workflow.count(fetch), 1)
        for step in ("- {run: make staticcheck}", "- {run: go tool staticcheck ./...}",
                     "- {name: Early, run: make check}", "- ? run\n        : make mutation",
                     r'- "r\u0075n": make mutation', "- 'name': Early\n        run: true",
                     "- run: &early echo setup", "- run: *early", "-  name: Early\n         run: go build",
                     "-\n        run: make check", "- run: python3 scripts/mutation/run.py --only go",
                     "- run: |\n          echo \"ready\n          # x\" ; make mutation",
                     "- run: |\n          echo a\\\n          #x; make mutation",
                     "- run: |\n          echo 'starting\n          #'; go version"):
            with self.subTest(step=step):
                early = workflow.replace(fetch, f"      {step}\n" + fetch)
                self.assertFalse(self.has_go_prefetch(early, "mutation", "make mutation"))
        for step in ("- run: echo ready", "- 'run': printf '%s' ready", '- "run": true',
                     "- run: |\n          echo setup\n          printf '%s' ready",
                     "-  name: Early\n         env:\n           run: make mutation\n         run: echo setup"):
            with self.subTest(step=step):
                early = workflow.replace(fetch, f"      {step}\n" + fetch)
                self.assertTrue(self.has_go_prefetch(early, "mutation", "make mutation"))

    def test_no_make_rule_can_run_before_the_go_prefetch(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        fetch = "      - name: Download Go modules and pinned tools\n"
        self.assertEqual(workflow.count(fetch), 1)
        early = workflow.replace(fetch, "      - run: make fast\n" + fetch)
        for rule in ("fast: staticcheck # fast lint", "fast:  staticcheck", "fast:\n\tgo tool staticcheck ./...",
                     "fast:\n\t$(MAKE) staticcheck"):
            with self.subTest(rule=rule), tempfile.TemporaryDirectory() as folder:
                root = Path(folder)
                (root / "Makefile").write_text(rule + "\n")
                with patch(__name__ + ".ROOT", root):
                    self.assertFalse(self.has_go_prefetch(early, "go-amd64", "make check-main"))

    def test_go_prefetch_reads_commands_at_the_steps_key_column(self):
        workflow = (ROOT / ".github/workflows/mutation.yml").read_text()
        fetch = "- name: Download Go modules and pinned tools\n        run:"
        self.assertEqual(workflow.count(fetch), 1)
        for spaces in (2, 4):
            with self.subTest(spaces=spaces):
                wide = "-" + " " * spaces + "name: Download Go modules and pinned tools\n" + " " * (7 + spaces) + "run:"
                self.assertTrue(self.has_go_prefetch(workflow.replace(fetch, wide), "mutation", "make mutation"))
        command = "        run: make mutation"
        self.assertEqual(workflow.count(command), 1)
        for key in ("run", "'run'", '"run"'):
            with self.subTest(env_key=key):
                skipped = workflow.replace(command, f"          {key}: make mutation\n        run: echo skipped")
                self.assertFalse(self.has_go_prefetch(skipped, "mutation", "make mutation"))

    def test_the_jobs_that_run_go_tools_fetch_them_first_with_retries(self):
        for workflow, job, first_use in (("ci.yml", "go-amd64", "make check-main"),
                                         ("mutation.yml", "mutation", "make mutation")):
            with self.subTest(workflow=workflow):
                text = (ROOT / ".github/workflows" / workflow).read_text()
                self.assertTrue(self.has_go_prefetch(text, job, first_use))

    def download(self, failures, message="dial tcp: i/o timeout", stalls=0, stall_status=124):
        """go-mod-download.sh with a stand-in go that fails the first `failures` times: (exit status, tries, waits)."""
        with tempfile.TemporaryDirectory() as folder:
            for name, body in (("go", 'echo "$*" >> "$LOG/go.log"\n'
                                      'test "$(wc -l < "$LOG/go.log")" -gt "$FAILURES" && exit 0\n'
                                      'echo "$MESSAGE" >&2\nexit 1\n'),
                               ("sleep", 'echo "$1" >> "$LOG/sleep.log"\n'),
                               # Ends the first STALLS attempts as timeout(1) ends a command past its deadline.
                               ("timeout", 'echo "$*" >> "$LOG/timeout.log"\n'
                                           'if test "$1" = -k; then shift 2; fi\nshift\n'
                                           'test "$(wc -l < "$LOG/timeout.log")" -le "$STALLS" && exit "$STALL_STATUS"\n'
                                           'exec "$@"\n')):
                Path(folder, name).write_text("#!/bin/sh\n" + body)
                Path(folder, name).chmod(0o755)
            run = subprocess.run([ROOT / "scripts/go-mod-download.sh"], capture_output=True, text=True,
                                 env=dict(os.environ, PATH=folder + os.pathsep + os.environ["PATH"], LOG=folder,
                                          FAILURES=str(failures), MESSAGE=message, STALLS=str(stalls),
                                          STALL_STATUS=str(stall_status)))
            read = lambda name: Path(folder, name).read_text().split("\n")[:-1] if Path(folder, name).exists() else []
            self.assertLessEqual(set(read("go.log")), {"mod download"}, run.stderr)
            self.deadlines = read("timeout.log")
            self.stderr = run.stderr
            return run.returncode, len(read("go.log")), read("sleep.log")

    def test_a_download_that_fails_is_tried_three_times_with_backoff(self):
        self.assertEqual(self.download(0), (0, 1, []))
        self.assertEqual(self.download(2), (0, 3, ["5", "10"]))
        self.assertEqual(self.download(3), (1, 3, ["5", "10"]))

    def test_no_integrity_failure_is_tried_again(self):
        for message in ("checksum mismatch", "zip: checksum error", "SECURITY ERROR",
                        "verifying github.com/x/y@v1.0.0: checksum mismatch",
                        "verifying module: SECURITY ERROR", "missing go.sum entry for module",
                        "malformed go.sum:\ngo.sum:1: wrong number of fields 2"):
            with self.subTest(message=message):
                self.assertEqual(self.download(1, message), (1, 1, []))

    def test_verification_fetch_errors_are_retried(self):
        for message in ("verifying module: dial tcp: i/o timeout",
                        "verifying go.mod: reading https://sum.golang.org/lookup/example.com/m@v1.0.0: 502",
                        "read /work/go.sum: i/o timeout"):
            with self.subTest(message=message):
                self.assertEqual(self.download(1, message), (0, 2, ["5"]))

    def test_every_attempt_has_a_deadline_and_a_stalled_one_is_tried_again(self):
        command = "-k 10 300 go mod download"
        self.assertEqual(self.download(0, stalls=1), (0, 1, ["5"]))
        self.assertEqual(self.deadlines, [command] * 2)
        self.assertEqual(self.download(0, stalls=3), (1, 0, ["5", "10"]))
        self.assertEqual(self.deadlines, [command] * 3)

    def test_a_killed_attempt_reports_its_status_before_retrying(self):
        self.assertEqual(self.download(0, stalls=1, stall_status=137), (0, 1, ["5"]))
        self.assertIn("try 1 killed (status 137)", self.stderr)

    def test_only_stalled_attempts_report_the_deadline(self):
        self.download(1, stalls=2)
        self.assertEqual(self.stderr.splitlines(), [
            "go mod download: try 1 timed out after 300 s",
            "go mod download: try 2 timed out after 300 s",
            "dial tcp: i/o timeout",
        ])

    def test_a_checksum_mismatch_is_not_tried_again(self):
        self.assertEqual(self.download(1, "verifying module: checksum mismatch\nSECURITY ERROR"), (1, 1, []))


if __name__ == "__main__":
    unittest.main()
