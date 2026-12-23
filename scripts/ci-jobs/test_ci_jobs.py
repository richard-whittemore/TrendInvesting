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
    # Blank lines inside the list do not end it, as in YAML; jobs() has already dropped comment lines.
    block = re.search(r"^    needs:\n((?:(?:      - [a-z0-9-]+|[ \t]*)(?:\n|$))+)",
                      "\n".join(jobs(workflow)["go"]), re.M).group(1)
    return re.findall(r"- ([a-z0-9-]+)", block)


def targets_run(job):
    """The make targets a job always runs, each as a step's whole command. A job or step with a condition, or one
    whose failure is ignored or could be hidden (by its shell, its container or make's own flags), runs none."""
    job_fields = mapping_fields((line for line in job if line.strip()), "    ")
    if not job_fields or job_fields.keys() & {"if", "continue-on-error", "defaults", "container"}:
        return set()
    # Only split the steps sequence. Block scalar contents stay with their key (docs/development.md, "What CI runs").
    steps = job_fields.get("steps", "")
    if not steps.startswith("\n  - ") or "MAKEFLAGS" in "\n".join(job):
        return set()
    found = set()
    for step in re.split(r"(?m)(?=^  - )", steps)[1:]:
        fields = step_fields(step)
        if not fields or fields.keys() & {"if", "continue-on-error", "working-directory", "shell"}:
            continue
        target = RUN.fullmatch(fields.get("run", ""))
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
    needs: deploy-amd64-shard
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
        run: |
          gh api --paginate --slurp "repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/attempts/$GITHUB_RUN_ATTEMPT/jobs" > "$RUNNER_TEMP/deploy-jobs.json"
      - name: Require every deploy shard
        env:
          SHARDS_RESULT: ${{ needs.deploy-amd64-shard.result }}
        run: |
          python3 scripts/ci-jobs/check_deploy.py < "$RUNNER_TEMP/deploy-jobs.json"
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
            "    strategy:\n      fail-fast: false\n      matrix:\n        shard:\n" + "\n".join(
                "          - " + n for n in SHARD_IDS)]:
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
    needs:
{needs}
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
        needs="\n".join("      - " + job for job in RESULTS),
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
        runs_on = "      - rule-surface-append-only\n"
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
        self.assertEqual(unrun(self.makefile, self.changed(self.workflow, "      - deploy-amd64\n", "")),
                         set(SHARDS))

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
        matrix = "        shard:\n" + "\n".join("          - " + n for n in SHARD_IDS)
        for old, new in ((matrix, "        shard:\n          - 1"),
                         (matrix, matrix + "\n        exclude: [{shard: 1}]"),
                         (matrix, matrix + "\n\n        exclude: [{shard: 7}]"),
                         (matrix, matrix + "\n\n        include: [{shard: 8}]"),
                         ("    needs: deploy-amd64-shard", "    needs: go-amd64"),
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
        self.assertEqual(gate[-2].strip(), "run: |")
        command = gate[-1].strip()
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
        self.assertEqual(unrun(self.makefile, self.changed(self.workflow, "      - marketdata-amd64\n", "")),
                         {"marketdata-full-test"})
        self.assertIn("\nmarketdata-full-test: export TI_MOMENTUM_MEMORY_FULL = 1\n"
                      "marketdata-full-test:\n\t$(MAKE) marketdata-test\n", self.makefile)

    def test_a_run_in_the_job_name_is_not_a_market_data_step(self):
        run = "run: ./scripts/isolated-tmp/run.sh make marketdata-full-test"
        step = "      - name: Run the market-data suite\n        " + run
        workflow = self.changed(self.workflow, step, "    name: |\n      - " + run)
        self.assertEqual(unrun(self.makefile, workflow), {"marketdata-full-test"})

    def test_whitespace_before_the_colon_on_a_market_data_condition_is_refused(self):
        step = "      - name: Run the market-data suite\n"
        line = self.workflow[:self.workflow.index(step)].count("\n") + 2
        for gap in (" ", "\t"):
            with self.subTest(gap=gap):
                condition = "        if" + gap + ": ${{ github.event_name == 'push' }}\n"
                workflow = self.changed(self.workflow, step, step + condition)
                self.assertEqual(plain_form_refusal(workflow),
                                 f"line {line}: a key in jobs: may not have whitespace before its colon")
                self.assertEqual(unrun(self.makefile, workflow), {"marketdata-full-test"})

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


# Download commands and the settings allowed before the Go fetch (docs/development.md, "Retried downloads").
DOWNLOAD = re.compile(r"(?m)^[ \t]*(?:run: )?(?:curl|wget) ")
GO_PREFETCH = re.compile(r"(?m)^[ \t]*(?:- )?run: \./scripts/go-mod-download\.sh")
PREFETCH_ENV = {"COVERAGE_MIN", "GOTOOLCHAIN", "SHELLCHECK_VERSION", "SHELLCHECK_SHA256"}
PREFETCH_INPUTS = {
    "actions/checkout": {"persist-credentials"},
    "actions/setup-go": {"go-version-file", "cache"},
    "actions/setup-python": {"python-version"},
}
# Match the entire uses value for a full commit SHA before the fetch (docs/development.md, "Retried downloads").
PINNED_ACTION = re.compile(r"([A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+)@[0-9a-fA-F]{40}(?:[ \t]+#.*)?")

# Setup and extraction commands in the pinned linter installs (docs/development.md, "Retried downloads").
INSTALL_SETUP = ("set -euo pipefail", 'mkdir -p "$RUNNER_TEMP/bin"', 'cd "$RUNNER_TEMP"')
SHELLCHECK_EXTRACT = ("tar -xJf shellcheck.tar.xz", 'mv "shellcheck-v${SHELLCHECK_VERSION}/shellcheck" bin/')
DOWNLOAD_SETUP = set(INSTALL_SETUP + SHELLCHECK_EXTRACT)
# Before the Go fetch, compare the entire install block in this order (docs/development.md, "Retried downloads").
SHELLCHECK_INSTALL = (
    *INSTALL_SETUP,
    'curl --retry 3 --retry-delay 5 --retry-all-errors --connect-timeout 30 --max-time 300 -fsSLo shellcheck.tar.xz '
    '"https://github.com/koalaman/shellcheck/releases/download/v${SHELLCHECK_VERSION}/'
    'shellcheck-v${SHELLCHECK_VERSION}.linux.x86_64.tar.xz"',
    'echo "${SHELLCHECK_SHA256}  shellcheck.tar.xz" | sha256sum -c -',
    *SHELLCHECK_EXTRACT,
    'echo "$RUNNER_TEMP/bin" >> "$GITHUB_PATH"',
)


# The whole-file refusal (docs/development.md, "Retried downloads"): forms a line scanner cannot read safely.
# A workflow that holds any of them fails the guard; nothing is parsed to decide whether it reaches a download.
REFUSED = {
    "defaults": re.compile(r"defaults"),
    "escape": re.compile(r"\\[uxU]"),
    # At a key or value boundary even ! and && can start nodes. A shell case arm
    # has a command or ;; after its pattern, never an alias key's colon.
    "node property": re.compile(
        r'(?m)(?:^[ \t]*(?!\*(?:"[^"\n]*"\*)?\)[ \t]+(?:[a-z]+[ \t].*)?;;[ \t]*$)'
        r'|(?:[:?\[{,]|(?:^|\s)-)[ \t]*)(?:!|[&*]\S)'
        # Elsewhere allow shell "if !", "!=", "&&", case patterns and the final star of a quoted cron schedule.
        r'|\s(?:![^\s=]|&[^\s&]|\*[^\s")])'),
    "explicit key": re.compile(r"(?m)(?:^|[\s\[{,])\?(?:\s|$|[\[\]{},])"),
    "quoted key": re.compile(r"""(?m)(?:^[ \t]*(?:-[ \t]+)?|[{,][ \t]*)(?:'[^'\n]*'|"(?:[^"\n]|\\\n)*")[ \t]*:"""),
    # YAML also breaks lines at these, which the line patterns above never see.
    "line break": re.compile("[\r\u0085\u2028\u2029]"),
    # YAML separates tokens only with space and tab; Python's strip() also removes these, so a key could pass as
    # a comment or padding.
    "unicode space": re.compile("[^\\S \t\n\r\u0085\u2028\u2029]"),
}


def workflow_paths(directory=ROOT / ".github/workflows"):
    """Workflows covered by the whole-file and download checks (docs/development.md, "Retried downloads")."""
    return sorted([*directory.glob("*.yml"), *directory.glob("*.yaml")])


def read_workflow(path):
    """A workflow's text with its line endings untranslated, so a carriage return reaches the refusals."""
    with open(path, encoding="utf-8", newline="") as file:
        return file.read()


def refused(workflow):
    """The refusals the workflow's text trips (docs/development.md, "Retried downloads")."""
    return [name for name, pattern in REFUSED.items() if pattern.search(workflow)]


def step_fields(step):
    """Read one plain block mapping step (docs/development.md, "Retried downloads"), or None for any other layout.

    Deeper lines belong to the value, even when they look like run keys.
    """
    marker = re.match(r" +- +(?=\S)", step)
    if not marker:
        return None
    indent = " " * marker.end()
    return mapping_fields((indent + step[marker.end():]).splitlines(), indent)


def mapping_fields(lines, indent):
    """Read direct keys at indent (docs/development.md, "Retried downloads").

    Deeper lines and sequence items aligned with the key belong to its value.
    """
    fields = {}
    key = None
    for line in lines:
        # A comment no deeper than the keys cannot be part of a value; a deeper one stays with its value.
        if line.lstrip().startswith("#") and len(line) - len(line.lstrip()) <= len(indent):
            continue
        if not line.startswith(indent):
            return None
        text = line[len(indent):]
        if key and text.startswith((" ", "- ")):
            fields[key] += "\n" + text
            continue
        field = re.fullmatch(r"([a-z][a-z-]*):(?:[ \t]+(.*))?", text)
        if not field:
            return None
        key = field[1]
        if key in fields:
            return None
        fields[key] = field[2] or ""
    return fields


# A GitHub expression is text inside the plain scalar that holds it (docs/development.md, "Retried downloads").
EXPRESSION = re.compile(r"\$\{\{[^{}]*\}\}")


def plain_form_refusal(workflow):
    """The first line of jobs: that is not in the plain form, as a message, or None (docs/development.md,
    "Retried downloads").

    Outside block scalars, comments and ${{ }} expressions, a quote, '{' or '[' anywhere refuses the whole file:
    quoted and flow values are the forms a line scanner could misread as job or step boundaries. An expression
    holding a brace, a key separator, a comment start or an unbalanced quote, or followed directly by #, refuses
    it too. A key cannot contain # and a block header must be a key's value on the same line.
    """
    # The jobs section must start at its one plain key, or quoted text could hold a second jobs: line.
    if re.findall(r"(?m)^jobs\b.*$", workflow) != ["jobs:"] or re.search(r"(?m)^(?:[{\[]|---|\.\.\.)", workflow):
        return ("only one plain 'jobs:' line and no top-level flow or document marker may start the jobs "
                "section")
    # A leading newline lets a jobs: on the first line be found like any other.
    head, _, section = ("\n" + workflow).partition("\njobs:\n")
    first = head.count("\n") + 2
    block_indent = None
    for number, line in enumerate(section.split("\n"), first):
        text = line.lstrip()
        indent = len(line) - len(text)
        if not text or (block_indent is not None and indent > block_indent):
            continue
        block_indent = None
        if text.startswith("#"):
            continue
        # YAML starts a comment only at a # after whitespace; strip it before reading expressions.
        text = re.sub(r"[ \t]#.*$", "", text)
        expressions = EXPRESSION.findall(text)
        # A key is read before expressions are replaced, so a # inside one cannot hide in a key.
        key = re.match(r"(?:-[ \t]+)*(.*?):(?:[ \t]+|$)", text)
        hidden = "}}#" in text or any(re.search(r":[ \t]", e) or e.count("'") % 2 or e.count('"') % 2
                                      for e in expressions)
        # A placeholder keeps the expression's place, so text around it is read as it stands.
        text = EXPRESSION.sub("x", text)
        if hidden or re.search(r"""['"{\[]""", text):
            return f"line {number}: a quote, '{{' or '[' outside a block scalar in jobs: refuses the file"
        if key and "#" in key[1]:
            return f"line {number}: a key in jobs: may not contain '#'"
        if key and key[1].endswith((" ", "\t")):
            return f"line {number}: a key in jobs: may not have whitespace before its colon"
        item = re.match(r"(?:-[ \t]+)+", text)
        if item:
            text = text[item.end():]
            indent += item.end()
        field = re.match(r".*?:(?:[ \t]+|$)", text)
        if field:
            if "#" in field[0]:
                return f"line {number}: a key in jobs: may not contain '#'"
            text = text[field.end():]
        if re.fullmatch(r"[|>](?:[+-]?[1-9]?|[1-9][+-])", text.rstrip()):
            # A header on its own, or after a bare dash, could be a continuation of a plain value.
            if not field:
                return f"line {number}: a block scalar must be the value of a key on the same line"
            block_indent = indent
    return None


def literal_settings(value, allowed):
    """Only named settings with simple one-line values (docs/development.md, "Retried downloads")."""
    value = "\n".join(line for line in value.split("\n") if not line.lstrip().startswith("#"))
    if value.startswith("{") and value.endswith("}") and "\n" not in value:
        entries = value[1:-1].split(",")
    elif value.startswith("\n"):
        entries = value.splitlines()[1:]
    else:
        return False
    seen = set()
    for entry in entries:
        setting = re.fullmatch(r"""([A-Za-z0-9_-]+):[ \t]+(['"]?)[A-Za-z0-9_.-]+\2""", entry.strip())
        if not setting or setting[1] not in allowed or setting[1] in seen:
            return False
        seen.add(setting[1])
    return bool(seen)


def setup_action(fields):
    """Only pinned setup actions with their own inputs may precede the fetch (docs/development.md, "Retried downloads")."""
    if not fields.keys() <= {"name", "id", "if", "uses", "with"}:
        return False
    action = PINNED_ACTION.fullmatch(fields["uses"])
    if not action or action[1] not in PREFETCH_INPUTS:
        return False
    return "with" not in fields or literal_settings(fields["with"], PREFETCH_INPUTS[action[1]])


def go_setup(command):
    """Only literal setup commands may run before the retried fetch (docs/development.md, "Retried downloads").

    Refuse printf -v after quote removal and lines with an open quote or an unescaped trailing backslash.
    Accept the shellcheck install only as one complete block in the specified order.
    """
    lines = command.splitlines()[1:] if command.startswith("|\n") else [command]
    commands = tuple(line.strip() for line in lines)
    if commands == SHELLCHECK_INSTALL:
        return True
    for line in commands:
        try:
            words = shlex.split(line)
        except ValueError:
            return False
        if len(words) > 1 and words[0] == "printf" and words[1].startswith("-v"):
            return False
        if line == "true":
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
        unsafe = re.compile(r"continue-on-error|\bshell\s*:|\bset\b.*\+[A-Za-z]*e|\bset\b.*\+o\s+errexit|\bshopt\b.*\berrexit\b")
        bad = [line for line in lines if unsafe.search(line)]
        bad.extend(refused(workflow))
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

    def test_the_guard_reads_both_workflow_extensions(self):
        with tempfile.TemporaryDirectory() as folder:
            directory = Path(folder)
            for name in ("ci.yml", "tools.yaml", "notes.txt"):
                (directory / name).touch()
            self.assertEqual(workflow_paths(directory), [directory / "ci.yml", directory / "tools.yaml"])

    def test_every_workflow_download_retries_and_is_checksummed(self):
        found = 0
        for path in workflow_paths():
            count, bad = self.downloads(read_workflow(path))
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
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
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

    def test_a_bare_tag_cannot_hide_the_linter_shell(self):
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
        step = "      - name: Install pinned linters\n"
        self.assertEqual(workflow.count(step), 1)
        changed = workflow.replace(step, step + "        ! 'shell': bash -n {0}\n")
        self.assertEqual(self.downloads(changed), (3, ["node property"]))

    def test_a_unicode_line_break_cannot_hide_the_linter_shell(self):
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
        step = "      - name: Install pinned linters\n"
        self.assertEqual(workflow.count(step), 1)
        for separator in ("\u0085", "\u2028", "\u2029", "\r"):
            with self.subTest(separator=repr(separator)):
                changed = workflow.replace(step, step + "        # install" + separator + "        'shell': bash -n {0}\n")
                self.assertIn("line break", refused(changed))
                self.assertTrue(self.downloads(changed)[1])

    def test_a_carriage_return_in_a_workflow_file_is_refused(self):
        with tempfile.TemporaryDirectory() as folder:
            for ending in ("\r\n", "\r"):
                with self.subTest(ending=repr(ending)):
                    path = Path(folder, "tools.yml")
                    path.write_bytes(("name: Tools" + ending + "jobs: {}" + ending).encode())
                    self.assertIn("line break", refused(read_workflow(path)))

    def test_shell_negation_in_a_run_block_is_allowed(self):
        self.assertEqual(refused("      - run: |\n          if ! cmd; then exit 1; fi\n"), [])

    def test_a_punctuation_alias_cannot_supply_the_linter_shell_key(self):
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
        step = "      - name: Install pinned linters\n"
        self.assertEqual(workflow.count(step), 1)
        changed = workflow.replace(step, "      - name: &.s shell\n        *.s : bash -n {0}\n")
        self.assertEqual(self.downloads(changed), (3, ["node property"]))

    def test_a_wider_step_layout_cannot_hide_a_shell_override(self):
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
        start = workflow.index("  workflow-and-shell-lint:\n")
        end = re.compile(r"(?m)^  [a-z]").search(workflow, start + 1).start()
        lint = workflow[start:end]
        self.assertIn("      - name: Install pinned linters\n", lint)
        wide = lint.replace("      - ", "     -  ")
        hidden = wide.replace("     -  name: Install pinned linters\n",
                              "     -  name: Install pinned linters\n        \"sh\\u0065ll\": bash -n {0}\n")
        # Step layout is not read: a wider layout passes, and only a shell override could change the download.
        self.assertEqual(self.downloads(workflow[:start] + wide + workflow[end:]), (3, []))
        self.assertTrue(self.downloads(workflow[:start] + hidden + workflow[end:])[1])

    # Each form the whole-file refusal must catch, by the refusal that alone catches it.
    REPROS = {
        "defaults": ["jobs: # x\n  lint:\n    defaults: {run: {shell: 'bash -n {0}'}}\n",
                     "    steps: # x\n      - run: echo ready\n    defaults: {}\n",
                     "jobs:\n  lint:\n      runs-on: ubuntu-latest\n      defaults :\n        run: {}\n",
                     "defaults: {run: {working-directory: .}}\n"],
        "escape": ['        name: "b\\u0061sh -n {0}"\n', '        name: "\\x41"\n', '        name: "\\U00000041"\n'],
        "node property": ["    env: &d {}\n", "    env: *d\n", "    name: !!str y\n", "        &a shell: bash\n",
                          "        !!str shell: bash\n", "    env: !!map {}\n",
                          "        ! 'shell': bash -n {0}\n", "    name: ! tools\n",
                          "    env: {key: ! value}\n", "    names: [! value]\n",
                          "      - ! 'run': echo ready\n", "    name: !=tag tools\n",
                          "    name: &.s shell\n", "        *.s : bash -n {0}\n",
                          "    name: &/s shell\n", "    env: {*/s : bash}\n",
                          "    name: && shell\n", "        *) : bash -n {0}\n"],
        "explicit key": ["        ? shell\n        : bash -n {0}\n", "      - ? run\n        : make mutation\n",
                         "      - {? run: echo ready}\n", "      - {? 'shell': 'bash -n {0}', run: echo ready}\n",
                         "    steps: [? run: echo ready]\n", "      - {name: lint,? run: echo ready}\n",
                         '    env: { ? "defau\\\n      lts": {}}\n'],
        "quoted key": ["        'shell': bash\n", '      - "run": echo ready\n', "    env: {'id': x}\n",
                       '    env: {"B\\\n      ASH_ENV": scripts/setup.sh}\n',
                       '"defaults": {}\n'.replace("defaults", "jobs")],
    }

    def test_the_whole_file_refusal_catches_each_form_by_its_own_rule(self):
        for name, repros in self.REPROS.items():
            for repro in repros:
                with self.subTest(name=name, repro=repro):
                    self.assertEqual(refused(repro), [name])

    def test_every_workflow_is_refused_for_any_unreadable_form(self):
        ci = read_workflow(ROOT / ".github/workflows/ci.yml")
        mutation = read_workflow(ROOT / ".github/workflows/mutation.yml")
        for path in workflow_paths():
            with self.subTest(file=path.name):
                self.assertEqual(refused(read_workflow(path)), [])
        for name, repros in self.REPROS.items():
            for repro in repros:
                with self.subTest(name=name, repro=repro):
                    self.assertTrue(self.downloads(ci.replace("jobs:\n", "jobs:\n" + repro, 1))[1])
                    self.assertTrue(self.downloads(ci + repro)[1])
                    changed = mutation.replace("  mutation:\n", "  mutation:\n" + repro, 1)
                    self.assertFalse(self.has_go_prefetch(changed, "mutation", "make mutation"))

    def test_quoted_values_outside_download_settings_are_accepted(self):
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
        for old, new in (("branches: [main]", "branches: [main, \"release/*\"]"),
                         ("branches: [main]", "branches:\n      - 'main'"),
                         ("  GOTOOLCHAIN: local\n", "  GOTOOLCHAIN: \"local\"\n")):
            with self.subTest(new=new):
                self.assertEqual(workflow.count(old), 1)
                self.assertEqual(self.downloads(workflow.replace(old, new)), (3, []))
        mutation = read_workflow(ROOT / ".github/workflows/mutation.yml")
        quoted = mutation.replace("  GOTOOLCHAIN: local\n", "  GOTOOLCHAIN: \"local\"\n")
        self.assertEqual(self.downloads(quoted), (0, []))
        self.assertTrue(self.has_go_prefetch(quoted, "mutation", "make mutation"))

    def test_the_go_prefetch_job_cannot_inherit_a_shell_override(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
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
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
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
        if refused(workflow) or re.search(r"\b(?:BASH_ENV|ENV)\s*:", workflow):
            return False
        if plain_form_refusal(workflow):
            return False
        header, section = workflow.split("\njobs:\n", 1)
        section = section.splitlines()
        # Comment-looking lines stay: inside a run block they are commands (step_fields drops the real comments).
        lines = [line for line in jobs(workflow, comments=True)[job] if line.strip()]
        # At four spaces steps must be a direct job key, outside any scalar (docs/development.md, "Retried downloads").
        job_fields = mapping_fields(lines, "    ")
        if not job_fields or "steps" not in job_fields or lines.count("    steps:") != 1:
            return False
        # A container can set PATH before the fetch (docs/development.md, "Retried downloads").
        if "container" in job_fields:
            return False
        workflow_fields = mapping_fields([line for line in header.splitlines() if line.strip()], "")
        for scope in (workflow_fields, job_fields):
            if scope is None or ("env" in scope and not literal_settings(scope["env"], PREFETCH_ENV)):
                return False
        # jobs must be the last top-level key, or a later key's text could stand for this job's steps.
        if any(line[:1] not in ("", " ", "#") for line in section):
            return False
        # Every job must be one the guard can split out, or a later job's steps could stand for this one's.
        if any(re.match(r"  \S", line) and not re.fullmatch(r"  ([a-z0-9-]+):", line)
               and not line.lstrip().startswith("#") for line in section):
            return False
        body = "\n".join(lines[lines.index("    steps:") + 1:])
        marker = re.search(r"(?m)^ {4,}-", body)
        if not marker or any(not line.lstrip().startswith("#") for line in body[:marker.start()].splitlines()):
            return False
        fetched = False
        for step in re.split(r"(?m)(?=^" + marker[0] + ")", body)[1:]:
            fields = step_fields(step)
            if not fields or len(fields.keys() & {"run", "uses"}) != 1:
                return False
            if "uses" in fields:
                if not fetched and not setup_action(fields):
                    return False
                continue
            command = fields["run"]
            if not fetched:
                if command == "./scripts/go-mod-download.sh" and fields.keys() <= {"name", "run"}:
                    fetched = True
                elif not fields.keys() <= {"name", "run", "id", "if"} or not go_setup(command):
                    return False
                continue
            command = re.sub(r"[ \t]+#.*$", "", command).strip()
            target = RUN.fullmatch(command)
            if target and "make " + target[1] == first_use:
                return True
            if not target and re.search(r"\bmake\b", command):
                return False
        return False

    def test_a_job_heading_the_guard_cannot_read_refuses_the_prefetch(self):
        workflow = """name: Tools
jobs:
  tools:
    steps: # tools
      - run: go tool staticcheck ./...
  other_job:
    steps:
      - run: ./scripts/go-mod-download.sh
      - run: make mutation
"""
        self.assertFalse(self.has_go_prefetch(workflow, "tools", "make mutation"))

    def test_a_multiline_job_name_cannot_supply_the_prefetch(self):
        workflow = """name: Tools
jobs:
  mutation:
   runs-on: ubuntu-24.04
   steps:
     - uses: actions/checkout@11d5960a326750d5838078e36cf38b85af677262
     - run: make mutation
   name: |
    steps:
      - run: ./scripts/go-mod-download.sh
      - run: make mutation
"""
        self.assertFalse(self.has_go_prefetch(workflow, "mutation", "make mutation"))

    def test_a_key_after_the_jobs_cannot_supply_the_prefetch(self):
        workflow = """name: Tools
jobs:
  tools:
    steps: # real
      - run: go tool staticcheck ./...
run-name: |
  tools:
    steps:
      - run: ./scripts/go-mod-download.sh
      - run: make mutation
"""
        self.assertFalse(self.has_go_prefetch(workflow, "tools", "make mutation"))

    TOOLS = """name: Tools
jobs:
  tools:
    steps:
      - run: ./scripts/go-mod-download.sh
      - run: make mutation
"""

    def test_go_prefetch_refuses_crlf_in_a_workflow_file(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder, "tools.yml")
            path.write_bytes(self.TOOLS.replace("\n", "\r\n").encode())
            self.assertFalse(self.has_go_prefetch(read_workflow(path), "tools", "make mutation"))

    def test_go_prefetch_refuses_shell_startup_keys(self):
        # The whole-file startup check covers even comments (docs/development.md, "Retried downloads").
        for key in ("BASH_ENV", "ENV"):
            for setting in (f"env:\n          {key}: scripts/setup.sh", f"env:\n          {key} : scripts/setup.sh",
                            f"# {key}: scripts/setup.sh", f"# {key} : scripts/setup.sh"):
                with self.subTest(setting=setting):
                    changed = self.TOOLS + "        " + setting + "\n"
                    self.assertEqual(refused(changed), [])
                    control = changed.replace(key, "READY")
                    self.assertEqual(self.has_go_prefetch(control, "tools", "make mutation"),
                                     setting.startswith("#") or " :" not in setting)
                    self.assertFalse(self.has_go_prefetch(changed, "tools", "make mutation"))

    def test_go_prefetch_refuses_a_job_container(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        job = "  mutation:\n"
        self.assertEqual(workflow.count(job), 1)
        for container in ("    container:\n      image: ubuntu:24.04\n      env:\n        PATH: ./bin:/usr/bin:/bin\n",
                          "    container: {image: ubuntu:24.04, env: {PATH: ./bin}}\n"):
            with self.subTest(container=container):
                changed = workflow.replace(job, job + container)
                self.assertEqual(refused(changed), [])
                self.assertFalse(self.has_go_prefetch(changed, "mutation", "make mutation"))

    def test_go_prefetch_allows_only_literal_inherited_settings(self):
        workflow = self.TOOLS.replace("    steps:", "    steps:\n      - run: true")
        for entry in ("${{ 'BASH_ENV' }}: scripts/setup.sh", "PATH: bin", "PATH: './bin:/usr/bin:/bin'",
                      "BASH_FUNC_true%%: () { ./scripts/setup.sh; }", "SHELLOPTS: xtrace",
                      "PS4: debug", "PS4: $(./scripts/setup.sh)", "RUNNER_TEMP: .", "OTHER_VERSION: 1",
                      "GOTOOLCHAIN: ${{ vars.TOOLCHAIN }}"):
            for heading, indent in (("name: Tools", ""), ("  tools:", "    ")):
                for env in ("env: {COVERAGE_MIN: 80.0, " + entry + "}",
                            "env:\n  COVERAGE_MIN: 80.0\n  " + entry):
                    with self.subTest(heading=heading, env=env):
                        setting = indent + env.replace("\n", "\n" + indent)
                        changed = workflow.replace(heading, heading + "\n" + setting)
                        self.assertEqual(refused(changed), [])
                        self.assertFalse(self.has_go_prefetch(changed, "tools", "make mutation"))

    def test_go_prefetch_accepts_literal_inherited_settings(self):
        workflow = self.TOOLS.replace("jobs:", "env: {GOTOOLCHAIN: local, COVERAGE_MIN: '80.0'}\njobs:")
        workflow = workflow.replace("  tools:", "  tools:\n    env:\n      SHELLCHECK_VERSION: 0.11.0")
        self.assertTrue(self.has_go_prefetch(workflow, "tools", "make mutation"))

    def test_go_prefetch_ignores_whole_line_comments_in_settings(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        for old, new in (("    steps:", "    env:\n      # note\n      GOTOOLCHAIN: local\n    steps:"),
                         ("        with:\n          persist-credentials: false",
                          "        with:\n          # note\n          persist-credentials: false"),
                         ("env:\n  GOTOOLCHAIN: local", "env:\n  # note\n  GOTOOLCHAIN: local")):
            with self.subTest(new=new):
                self.assertEqual(workflow.count(old), 1)
                changed = workflow.replace(old, new)
                self.assertTrue(self.has_go_prefetch(changed, "mutation", "make mutation"))

    def test_go_prefetch_refuses_dynamic_env_mappings(self):
        for env in ("env: ${{ fromJSON(vars.SETTINGS) }}", "env : {PATH: ./bin}",
                    "${{ 'env' }}: {PATH: ./bin}"):
            for heading, indent in (("name: Tools", ""), ("  tools:", "    ")):
                with self.subTest(heading=heading, env=env):
                    changed = self.TOOLS.replace(heading, heading + "\n" + indent + env)
                    self.assertFalse(self.has_go_prefetch(changed, "tools", "make mutation"))

    def test_go_prefetch_limits_setup_run_keys(self):
        setup = "    steps:\n      - name: Ready\n        id: ready\n        if: success()\n        run: true"
        self.assertTrue(self.has_go_prefetch(self.TOOLS.replace("    steps:", setup), "tools", "make mutation"))
        for key in ("env: {READY: yes}", "working-directory: scripts", "shell: bash", "continue-on-error: true"):
            with self.subTest(key=key):
                changed = self.TOOLS.replace("    steps:", setup + "\n        " + key)
                self.assertFalse(self.has_go_prefetch(changed, "tools", "make mutation"))

    def test_go_prefetch_requires_pinned_remote_actions(self):
        sha = "0123456789abcdefABCD" * 2
        pinned = "actions/checkout@" + sha
        workflow = self.TOOLS.replace("    steps:", "    steps:\n      - uses: ACTION")
        self.assertTrue(self.has_go_prefetch(workflow.replace("ACTION", pinned + " # v1"), "tools", "make mutation"))
        for action in ("./.github/actions/setup", "./setup@" + sha, "../setup@" + sha, "docker://tools",
                       "actions/checkout", "actions/checkout@v1", "actions/checkout/subdir@" + sha, pinned[:-1],
                       pinned + "0", pinned[:-1] + "g", pinned + " # v1\n          more"):
            with self.subTest(action=action):
                self.assertFalse(self.has_go_prefetch(workflow.replace("ACTION", action), "tools", "make mutation"))

    def test_go_prefetch_limits_setup_actions_and_inputs(self):
        workflow = self.TOOLS.replace("    steps:", "    steps:\n      - uses: ACTION")
        checkout = "actions/checkout@11d5960a326750d5838078e36cf38b85af677262"
        script = "actions/github-script@60a0d83039c74a4aee543508d2ffcb1c3799cdea"
        for action in (script, script + "\n        with:\n          script: require('./scripts/setup.js')()",
                       checkout + "\n        with:\n          path: scripts",
                       checkout + "\n        with: {persist-credentials: false, cache: true}",
                       checkout + "\n        with: ${{ fromJSON(vars.INPUTS) }}",
                       checkout + "\n        env: {GOTOOLCHAIN: local}",
                       checkout + "\n        continue-on-error: true"):
            with self.subTest(action=action):
                changed = workflow.replace("ACTION", action)
                self.assertEqual(refused(changed), [])
                self.assertFalse(self.has_go_prefetch(changed, "tools", "make mutation"))

    def test_setup_python_version_before_the_fetch_must_be_a_one_line_literal(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        for value, accepted in (("3.12.8", True), (">-\n            3.10", False), ("${{ '3.10' }}", False)):
            with self.subTest(value=value):
                changed, count = re.subn(r"(?m)^          python-version: .*",
                                         f"          python-version: {value}", workflow)
                self.assertEqual(count, 1)
                self.assertEqual(self.has_go_prefetch(changed, "mutation", "make mutation"), accepted)

    def test_go_prefetch_requires_plain_steps_through_first_use(self):
        flow = "      - {name: Ready, run: echo ready}\n"
        use = "      - run: make mutation\n"
        self.assertTrue(self.has_go_prefetch(self.TOOLS + "      - name: Ready\n        run: echo ready\n", "tools",
                                             "make mutation"))
        for step in (flow, flow + use, "      - {run: make mutation}\n",
                     "      - uses: ./setup\n        run: make mutation\n"):
            with self.subTest(step=step):
                self.assertFalse(self.has_go_prefetch(self.TOOLS.replace(use, step), "tools", "make mutation"))

    def test_go_prefetch_refuses_printf_assignments(self):
        workflow = self.TOOLS.replace("    steps:", "    steps:\n      - run: COMMAND")
        for command in ("printf -v RUNNER_TEMP .", "printf '-v' NAME ready", r"printf -\v NAME ready",
                        "printf -vNAME ready", "|\n          printf -v RUNNER_TEMP .\n"
                        '          echo "$RUNNER_TEMP/bin" >> "$GITHUB_PATH"'):
            with self.subTest(command=command):
                self.assertFalse(self.has_go_prefetch(workflow.replace("COMMAND", command), "tools", "make mutation"))

    def test_go_prefetch_requires_one_ordered_shellcheck_block(self):
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
        move = '          mv "shellcheck-v${SHELLCHECK_VERSION}/shellcheck" bin/\n'
        path = '          echo "$RUNNER_TEMP/bin" >> "$GITHUB_PATH"\n'
        self.assertEqual(workflow.count(move + path), 1)
        for replacement in (path + move, move, move + "          echo ready\n" + path,
                            move + "      - run: |\n" + path, move + path + path):
            with self.subTest(replacement=replacement):
                changed = workflow.replace(move + path, replacement)
                self.assertFalse(self.has_go_prefetch(changed, "go-amd64", "make check-main"))
        redirect = self.TOOLS.replace("    steps:\n", "    steps:\n      - run: |\n" + path)
        self.assertFalse(self.has_go_prefetch(redirect, "tools", "make mutation"))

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
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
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
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        fetch = "      - name: Download Go modules and pinned tools\n"
        self.assertEqual(workflow.count(fetch), 1)
        for step in ("- {run: make staticcheck}", "- {run: go tool staticcheck ./...}",
                     "- {name: Early, run: make check}", "- ? run\n        : make mutation",
                     r'- "r\u0075n": make mutation', "- 'name': Early\n        run: true",
                     "- run: &early echo setup", "- run: *early", "-  name: Early\n         run: go build",
                     "-\n        run: make check", "- run: python3 scripts/mutation/run.py --only go",
                     "- run: |\n          echo \"ready\n          # x\" ; make mutation",
                     "- run: |\n          echo a\\\n          #x; make mutation",
                     "- run: |\n          echo 'starting\n          #'; go version",
                     "- run: |\n          echo \"ready\n          echo done\"",
                     "-  name: Early\n         env:\n           run: make mutation\n         run: echo setup"):
            with self.subTest(step=step):
                early = workflow.replace(fetch, f"      {step}\n" + fetch)
                self.assertFalse(self.has_go_prefetch(early, "mutation", "make mutation"))
        for step in ("- run: echo ready", "- run: printf %s ready", "- run: true",
                     "- run: |\n          echo setup\n          printf '%s' ready",
                     "-  name: Early\n         run: echo setup"):
            with self.subTest(step=step):
                early = workflow.replace(fetch, f"      {step}\n" + fetch)
                self.assertTrue(self.has_go_prefetch(early, "mutation", "make mutation"))

    def test_no_make_rule_can_run_before_the_go_prefetch(self):
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
        fetch = "      - name: Download Go modules and pinned tools\n"
        self.assertEqual(workflow.count(fetch), 1)
        early = workflow.replace(fetch, "      - run: make fast\n" + fetch)
        for rule in ("fast: staticcheck # fast lint", "fast:  staticcheck", "fast:\n\tgo tool staticcheck ./...",
                     "fast:\n\t$(MAKE) staticcheck"):
            with self.subTest(rule=rule), tempfile.TemporaryDirectory() as folder:
                root = Path(folder)
                (root / "Makefile").write_text(rule + "\n")
                with patch.dict(globals(), ROOT=root):
                    self.assertFalse(self.has_go_prefetch(early, "go-amd64", "make check-main"))

    def test_go_prefetch_reads_step_dashes_aligned_with_steps(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        head, steps, body = workflow.partition("    steps:\n")
        self.assertTrue(steps)
        aligned = head + steps + re.sub(r"(?m)^  ", "", body)
        self.assertTrue(self.has_go_prefetch(aligned, "mutation", "make mutation"))
        self.assertFalse(self.has_go_prefetch("- run: true\n" + aligned, "mutation", "make mutation"))
        early = aligned.replace(steps, steps + "    - run: make mutation\n")
        self.assertFalse(self.has_go_prefetch(early, "mutation", "make mutation"))

    def test_a_quoted_step_name_cannot_supply_the_go_prefetch(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        head, steps, body = workflow.partition("    steps:\n")
        checkout = body.split("      - name: Set up Go\n", 1)[0]
        fake = """      - name: "Download
        run: ./scripts/go-mod-download.sh
      - name: Actual"
        run: make mutation
"""
        for layout in (checkout + fake, re.sub(r"(?m)^  ", "", checkout + fake)):
            with self.subTest(layout=layout):
                self.assertFalse(self.has_go_prefetch(head + steps + layout, "mutation", "make mutation"))

    def test_a_quoted_step_name_cannot_hide_job_settings_after_first_use(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        for quote in ('"', "'"):
            for setting in ("container: {image: ubuntu, env: {PATH: ./bin}}", "env: {PATH: ./bin}"):
                with self.subTest(quote=quote, setting=setting):
                    changed = workflow + f"""      - name: {quote}Report
  summary:
      done{quote}
        run: echo done
    {setting}
"""
                    self.assertEqual(refused(changed), [])
                    self.assertFalse(self.has_go_prefetch(changed, "mutation", "make mutation"))

    def test_a_quote_or_flow_opener_in_jobs_refuses_the_file_naming_the_line(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        self.assertIsNone(plain_form_refusal(workflow))
        lines = workflow.count("\n")
        for added, offset in (('      - name: "Download modules"\n        run: echo done\n', 1),
                              ("      - name: it's done\n        run: echo done\n", 1),
                              ("      - run: echo done # it's\n        env: {PATH: ./bin}\n", 2),
                              ("    container: {image: ubuntu, env: {PATH: ./bin}}\n", 1),
                              ("    needs: [build]\n", 1),
                              # A quoted job name, quoted braces, an apostrophe before # in a key and a one-line
                              # flow map.
                              ('  "other":\n    steps:\n      - run: ./scripts/go-mod-download.sh\n', 1),
                              ('      - name: done\n        env:\n          NOTE: "{"\n', 3),
                              ("      - name: done\n        env:\n          it's#C: done\n", 3),
                              ("      - {name: done, run: make mutation}\n", 1),
                              # Each expression restriction must also hold on its own.
                              ("      - run: ${{ github.run_id }}#text\n", 1),
                              ("      - run: ${{ x: y }}\n", 1),
                              ("      - run: ${{ github.ref == 'main }}\n", 1),
                              ('      - run: ${{ github.ref == "main }}\n', 1),
                              ("      - run: ${{ x # text }}\n", 1),
                              ("      - name: ${{ format('Report {0}', github.run_id) }}\n        run: echo done\n", 1),
                              ("      - name: ${{ 'a{b' }}\n        run: echo done\n", 1),
                              ("      - name: ${{ 'a}b' }}\n        run: echo done\n", 1),
                              ('      - name: done\n        env:\n          NOTE ${{ github.run_id }}#: "y\n', 3),
                              ('      - run: ${{ x: "y }}\n', 1)):
            with self.subTest(added=added):
                changed = workflow + added
                self.assertEqual(plain_form_refusal(changed), f"line {lines + offset}: a quote, '{{' or '[' outside "
                                 "a block scalar in jobs: refuses the file")
                self.assertFalse(self.has_go_prefetch(changed, "mutation", "make mutation"))

    def test_a_hash_in_a_plain_key_refuses_the_file_naming_the_key_line(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        line = workflow.count("\n") + 3
        for value in (" done", " |\n            it's fine", "\n            nested: value"):
            with self.subTest(value=value):
                changed = workflow + f"      - run: echo done\n        env:\n          A#B:{value}\n"
                self.assertEqual(plain_form_refusal(changed), f"line {line}: a key in jobs: may not contain '#'")
                self.assertFalse(self.has_go_prefetch(changed, "mutation", "make mutation"))

    def test_a_block_scalar_as_a_bare_list_item_refuses_the_file(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        line = workflow.count("\n") + 2
        changed = workflow + "      - run: echo done\n        args:\n          - |\n            it's [a] {b}\n"
        self.assertEqual(plain_form_refusal(changed),
                         f"line {line + 1}: a block scalar must be the value of a key on the same line")

    def test_a_hash_inside_an_expression_in_a_key_refuses_the_file(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        line = workflow.count("\n") + 3
        changed = workflow + "      - run: echo done\n        env:\n          A${{ 'B#C' }}: ready\n"
        self.assertEqual(plain_form_refusal(changed), f"line {line}: a key in jobs: may not contain '#'")
        self.assertFalse(self.has_go_prefetch(changed, "mutation", "make mutation"))
        # The same expression in a value is read as text.
        self.assertIsNone(plain_form_refusal(workflow + "      - run: echo done\n        env:\n"
                                             "          A: ${{ 'B#C' }}\n"))

    def test_a_block_scalar_on_a_list_items_first_key_ends_at_its_sibling_key(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        line = workflow.count("\n") + 3
        changed = workflow + '      - name: |\n          Report\n        run: echo "ready"\n'
        self.assertEqual(plain_form_refusal(changed), f"line {line}: a quote, '{{' or '[' outside "
                         "a block scalar in jobs: refuses the file")

    def test_the_gating_needs_list_reads_past_blank_lines(self):
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
        expected = needed(workflow)
        self.assertEqual(set(expected), set(jobs(workflow)) - {"go", "deploy-amd64-shard"})
        first = re.search(r"(?m)^      - [a-z0-9-]+\n", workflow[workflow.index("\n    needs:\n"):])
        start = workflow.index("\n    needs:\n") + first.end()
        for gap in ("\n", "      \n", "\t\n", "      # the rest\n"):
            with self.subTest(gap=gap):
                self.assertEqual(needed(workflow[:start] + gap + workflow[start:]), expected)

    def test_a_jobs_line_at_the_top_of_the_file_is_still_scanned(self):
        for value in ('"echo ok"', "{a: b}"):
            with self.subTest(value=value):
                workflow = f"jobs:\n  build:\n    steps:\n      - run: {value}\n"
                self.assertEqual(plain_form_refusal(workflow), "line 4: a quote, '{' or '[' outside a block "
                                 "scalar in jobs: refuses the file")

    def test_only_one_plain_jobs_line_can_start_the_jobs_section(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        self.assertEqual(workflow.count("\njobs:\n"), 1)
        # A quoted job name holding a second jobs: line, with the real key written jobs: # real.
        fake = workflow.replace("\njobs:\n", "\njobs: # real\n") + (
            '    name: "Report\njobs:\n  mutation:\n    steps:\n      - run: ./scripts/go-mod-download.sh\n'
            '      - run: make mutation\n      - name: End"\n')
        for changed in (fake, "{name: Tools, jobs: {}}\n" + workflow, "---\n" + workflow):
            with self.subTest(changed=changed[:40]):
                self.assertEqual(plain_form_refusal(changed),
                                 "only one plain 'jobs:' line and no top-level flow or document marker may start "
                                 "the jobs section")
                self.assertFalse(self.has_go_prefetch(changed, "mutation", "make mutation"))

    def test_quotes_and_brackets_in_block_scalars_comments_and_expressions_are_read_as_text(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        for added in ("      # it's {a} [b]\n",
                      "      - run: echo done # it's [b]\n",
                      "      - run: echo a#b\n",
                      "      - run: echo ${{ github.run_id }}\n",
                      "      - run: |\n          echo \"{it's}\" [b]\n"):
            with self.subTest(added=added):
                self.assertIsNone(plain_form_refusal(workflow + added))
        self.assertIsNone(plain_form_refusal(workflow + "      - if: ${{ github.event_name == 'push' }}\n"))
        last = workflow.count("\n") + 1
        self.assertEqual(plain_form_refusal(workflow + "      - run: echo ${{ a }} {b: c}\n"),
                         f"line {last}: a quote, '{{' or '[' outside a block scalar in jobs: refuses the file")

    def test_go_prefetch_checks_quoted_values_across_all_jobs(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        for value in (r'name: "Report\"', "- 'it''", '"name": "Report', "'Report"):
            with self.subTest(value=value):
                changed = workflow + f"  other:\n    {value}\n      done{value[-1]}\n"
                self.assertFalse(self.has_go_prefetch(changed, "mutation", "make mutation"))

    def test_a_standalone_block_header_cannot_hide_a_plain_continuation(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        line = workflow.count("\n") + 2
        for header in ("|", ">", "|2-", ">+2 # folded", "- |", "- >"):
            with self.subTest(header=header):
                changed = workflow + f"""      - name: Report
          {header}
            "hidden" [array] {{here}}
        run: echo done
"""
                self.assertEqual(plain_form_refusal(changed),
                                 f"line {line}: a block scalar must be the value of a key on the same line")
                self.assertFalse(self.has_go_prefetch(changed, "mutation", "make mutation"))

    def test_go_prefetch_ignores_quotes_inside_block_scalars_and_comments(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        for header in ("- run: |", "- run: >+ # folded", "- name: Report\n        run: |-", "- run: |2"):
            with self.subTest(header=header):
                changed = workflow + f"""      # name: "Report
      {header}
          name: "Report
          - 'text
"""
                self.assertTrue(self.has_go_prefetch(changed, "mutation", "make mutation"))

    def test_go_prefetch_reads_commands_at_the_steps_key_column(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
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
                text = read_workflow(ROOT / ".github/workflows" / workflow)
                if not self.has_go_prefetch(text, job, first_use):
                    self.fail(plain_form_refusal(text) or f"{job} must fetch Go modules before {first_use}")

    def test_the_go_prefetch_workflow_failure_names_the_refused_line(self):
        read = read_workflow
        workflow = read(ROOT / ".github/workflows/mutation.yml")
        changed = workflow + '      - name: "Report"\n        run: echo done\n'
        line = workflow.count("\n") + 1
        with patch.dict(globals(), read_workflow=lambda path: changed if path.name == "mutation.yml" else read(path)):
            with self.assertRaisesRegex(AssertionError, f"line {line}: a quote"):
                DownloadRetryTest().test_the_jobs_that_run_go_tools_fetch_them_first_with_retries()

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
