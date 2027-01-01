"""Check CI coverage, the required job and retried downloads (docs/development.md, "What CI runs" and
"Retried downloads"). Read the Makefile as text and job boundaries from the parsed workflows."""
import ast
import fnmatch
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch
import zipfile

from test_deploy_shards import SHARD_IDS, SHARDS, read_makefile, shard_rules

try:
    import ruamel.yaml
except ImportError as error:
    raise ImportError("ruamel.yaml is required. Run make ci-jobs-test") from error

requirements = Path(__file__).with_name("requirements.txt").read_text()
if re.findall(r"(?m)^ruamel\.yaml==([\d.]+)\s", requirements) != [ruamel.yaml.__version__]:
    raise ImportError("Expected the pinned ruamel.yaml. Run make ci-jobs-test")

ROOT = Path(__file__).resolve().parents[2]
# What make check must run (AGENTS.md, rule 2; docs/development.md, "What CI runs"): a check removed from the
# Makefile's lists fails here, and is removed from this one only on purpose.
CHECKS = ("deps", "fmt-check", "fmt-check-test", "vet", "staticcheck", "golangci", "comment-refs", "built-table", "shellcheck", "shellcheck-test",
          "test", "coverage", "vuln", "build", "adapter-lint", "ibkr-test", "marketdata-full-test",
          "research-test", "deploy-test", "deploy-shards-check", "mutation-test", "release-tag-test",
          "shadow-replay-test", "isolated-tmp-test", "parallel-tests-test",
          "go-test-shards-test", "ci-jobs-test")
RUN = re.compile(r"(?:\./scripts/isolated-tmp/run\.sh )?make ([a-z0-9-]+)")
GO_TOKEN = re.compile(r"""//[^\n]*|/\*.*?\*/|`[^`]*`|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'""", re.S)


def go_strings(source):
    """Yield Go string tokens and values (docs/development.md, "What CI runs").

    Python agrees with Go on ASCII byte escapes only. Callers must refuse
    ambiguous bytes before accepting a path and check its surrounding code.
    """
    for token in GO_TOKEN.finditer(source):
        if token[0][0] in '"`':
            interpreted = token[0].startswith('"') and "\\" in token[0]
            yield token, ast.literal_eval(token[0]) if interpreted else token[0][1:-1]


def go_code(source):
    """Mask literals and comments without moving call sites (docs/development.md, "What CI runs")."""
    return GO_TOKEN.sub(lambda m: (" " if m[0].startswith("/") else "@") * len(m[0]), source)


def go_function(code, offset):
    """Only exempt sites in named, gofmt-formatted functions (docs/development.md, "What CI runs")."""
    end = code.find("\n", offset)
    before = code[:end if end >= 0 else None].rsplit("\n}", 1)[-1]
    functions = re.findall(r'^func (?:\([^()]*\) )?(\w+)\(', before, re.M)
    return functions[-1] if functions else None


def prerequisites(makefile, target):
    """The targets named on target's own rule line; a target-specific variable's line is not one."""
    found = re.findall(r"^{}:((?: [a-z0-9-]+)*)$".format(re.escape(target)), makefile, re.M)
    return [name for line in found for name in line.split()]


def checks(makefile, target):
    """target and every target it runs."""
    return {target}.union(*(checks(makefile, name) for name in prerequisites(makefile, target)))


def jobs(workflow):
    """The workflow's jobs, keyed by their parsed IDs (docs/development.md, "What CI runs")."""
    return load_workflow(workflow, plain_keys=False)["jobs"]


def needed(workflow):
    """The required job's direct dependencies (docs/development.md, "What CI runs")."""
    return dependencies(jobs(workflow))


def dependencies(found):
    needs = found["go"]["needs"]
    if isinstance(needs, str):
        return [needs]
    if not isinstance(needs, list) or not all(isinstance(name, str) for name in needs):
        raise ValueError("go.needs must name a job or a list of jobs")
    return needs


def unsafe_make_scope(scope):
    """Require recognised key spellings and no inherited make flags (docs/development.md, "What CI runs")."""
    if not all(re.fullmatch(r"[a-z][a-z-]*", key) for key in scope):
        return True
    env = scope.get("env", {})
    return not isinstance(env, dict) or "MAKEFLAGS" in env


# The rule-surface job is skipped on main. A status function keeps that skip from
# skipping its dependents too (docs/development.md, "What CI runs").
FULL_SET = ("${{ cancelled() == false && (github.event_name == 'push' || github.event.pull_request.draft != true"
            " && needs.rule-surface-append-only.outputs.docs_only != 'true') }}")
FULL_SET_SUMMARY = FULL_SET.replace("cancelled() == false", "always()")
READY = "${{ cancelled() == false && (github.event_name == 'push' || github.event.pull_request.draft != true) }}"
READY_SUMMARY = READY.replace("cancelled() == false", "always()")
DEPLOY_JOBS = {"deploy-amd64-shard": READY, "deploy-amd64": READY_SUMMARY}
# The independent amd64 runner uploads rest.out on every ready run.
REST_UPLOAD = "${{ github.event_name == 'push' || github.event.pull_request.draft != true }}"
FULL_SET_JOBS = {"go-arm64": FULL_SET, "go-arm64-engine-shard": FULL_SET, "go-arm64-engine": FULL_SET_SUMMARY,
                 "marketdata-amd64": FULL_SET, "go-amd64-engine-shard": FULL_SET,
                 "go-amd64-coverage": FULL_SET_SUMMARY}
LIGHT_SET_JOBS = {"go-amd64": None, "workflow-and-shell-lint": None,
                  "rule-surface-append-only": "${{ github.event_name == 'pull_request' }}"}
# The most jobs a draft's run may start, `go` included (docs/development.md, "What CI runs").
DRAFT_JOB_LIMIT = 5
# A job's concurrency setting: one group per job and pull request, a reopened run's and a run on main's their
# own. A push or marking the pull request ready cancels only jobs both runs start in the same group.
CANCEL = "${{ github.event.action == 'synchronize' || github.event.action == 'ready_for_review' }}"
GROUP = "${{ github.event.action != 'reopened' && github.event.pull_request.number || github.run_id }}"


def make_steps(job, condition=FULL_SET):
    """Steps whose make failures reach the gate (docs/development.md, "What CI runs")."""
    if job.get("if", FULL_SET) != condition:
        return []
    if job.keys() & {"continue-on-error", "defaults", "container"} or unsafe_make_scope(job):
        return []
    steps = job.get("steps")
    if not isinstance(steps, list):
        return []
    for step in steps:
        if not isinstance(step, dict) or not isinstance(step.get("run", ""), str):
            return []
        if unsafe_make_scope(step) or "MAKEFLAGS" in step.get("run", ""):
            return []
    excluded = {"if", "continue-on-error", "working-directory", "shell", "uses"}
    return [step for step in steps if not step.keys() & excluded]


def targets_run(job):
    """Only count a make target when it is the whole command (docs/development.md, "What CI runs")."""
    found = set()
    for step in make_steps(job):
        target = RUN.fullmatch(step.get("run", ""))
        if target:
            found.add(target.group(1))
    return found


# The only keys a shard's job may hold, and its test step whole: a key spelled any other way, a condition among
# them, is then refused without having to be recognised.
SHARD_JOB_KEYS = ["name", "needs", "if", "strategy", "concurrency", "runs-on", "steps"]
# A deploy shard also carries its timeout (docs/development.md, "Deploy shards").
DEPLOY_SHARD_JOB_KEYS = ["name", "needs", "if", "strategy", "concurrency", "runs-on", "timeout-minutes", "steps"]
SHARD_TEST_STEP = """      - name: Run the deploy tests
        run: ./scripts/isolated-tmp/run.sh make deploy-test-${{ matrix.shard }}"""

DEPLOY_GATE = """    concurrency:
      group: ci-deploy-amd64-${{ github.event.action != 'reopened' && github.event.pull_request.number || github.run_id }}
      cancel-in-progress: ${{ github.event.action == 'synchronize' || github.event.action == 'ready_for_review' }}
    needs:
      - deploy-amd64-shard
      - rule-surface-append-only
    if: ${{ always() && (github.event_name == 'push' || github.event.pull_request.draft != true) }}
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
          python3 scripts/ci-jobs/check_shards.py deploy < "$RUNNER_TEMP/deploy-jobs.json"
"""


def expected_deploy_gate():
    return jobs("jobs:\n  deploy-amd64:\n" + DEPLOY_GATE)["deploy-amd64"]


def deploy_targets(found):
    """Count the matrix only with its complete test step and always-running gate (docs/development.md, "What CI runs")."""
    gate = found["deploy-amd64"]
    job = found["deploy-amd64-shard"]
    if gate != expected_deploy_gate():
        return set()
    if (list(job) != DEPLOY_SHARD_JOB_KEYS or job["name"] != "deploy-amd64-shard (${{ matrix.shard }})"
            or job["if"] != READY or job["timeout-minutes"] != "25"):
        return set()
    if job["strategy"] != {"fail-fast": "false", "matrix": {"shard": list(SHARD_IDS)}}:
        return set()
    test = jobs("jobs:\n  shard:\n    steps:\n" + SHARD_TEST_STEP)["shard"]["steps"][0]
    if test not in make_steps(job, READY):
        return set()
    return set(SHARDS)


PROFILE_PATH = "${{ runner.temp }}/profiles"


def artifact_step(step, action, inputs, condition=None):
    """Check the action and all its inputs, including the extraction layout (docs/development.md, "What CI runs")."""
    return (step.keys() <= {"name", "uses", "with", "if"}
            and re.fullmatch(f"actions/{action}-artifact@[0-9a-f]{{40}}", step.get("uses", ""))
            and step.get("if") == condition and step.get("with") == inputs)


def engine_coverage(found):
    """Count the split tests only with five runners and the current attempt's gate and floor."""
    shard = found["go-amd64-engine-shard"]
    gate = found["go-amd64-coverage"]
    if (list(shard) != SHARD_JOB_KEYS or shard["name"] != "go-amd64-engine-shard (${{ matrix.shard }})"
            or shard["if"] != FULL_SET or shard["runs-on"] != "ubuntu-24.04"
            or shard["strategy"] != {"fail-fast": "false", "matrix": {"shard": ["1", "2", "3", "4", "5"]}}
            or gate.get("needs") != ["go-amd64", "go-amd64-engine-shard", "rule-surface-append-only"]):
        return False
    test = "./scripts/isolated-tmp/run.sh make engine-shard-test SHARD=${{ matrix.shard }}"
    if [step.get("run") for step in make_steps(shard)] != ["./scripts/go-mod-download.sh", test]:
        return False
    prefix = "go-profile-${{ github.run_attempt }}-"
    engine = "engine-${{ matrix.shard }}"
    upload = {"if-no-files-found": "error", "retention-days": "1"}
    if not artifact_step(found["go-amd64"]["steps"][-1], "upload",
                         {**upload, "name": prefix + "rest", "path": "rest.out"}, REST_UPLOAD):
        return False
    if not artifact_step(shard["steps"][-1], "upload",
                         {**upload, "name": prefix + engine, "path": f"{engine}.out\n{engine}.json\n"}):
        return False
    fetch = {"name": "Download Go modules", "run": "./scripts/go-mod-download.sh"}
    listing = expected_deploy_gate()["steps"][-2].copy()
    listing["run"] = listing["run"].replace("deploy-jobs.json", "engine-jobs.json")
    require = {"name": "Require every engine shard",
               "env": {"REST_RESULT": "${{ needs.go-amd64.result }}",
                       "SHARDS_RESULT": "${{ needs.go-amd64-engine-shard.result }}"},
               "run": 'test "$REST_RESULT" = success\n'
                      'python3 scripts/ci-jobs/check_shards.py engine < "$RUNNER_TEMP/engine-jobs.json"\n'}
    merge = {"name": "Merge profiles and check the coverage floor",
             "run": "./scripts/isolated-tmp/run.sh make coverage-merge"}
    if make_steps(gate, FULL_SET_SUMMARY) != [fetch, listing, require, merge]:
        return False
    steps = gate["steps"]
    download = steps[steps.index(merge) - 1]
    return artifact_step(download, "download", {"pattern": prefix + "*", "path": PROFILE_PATH})


# Make's flag and makefile variables, and the file a step writes to set any variable for later steps, under
# its variable name or as the expression github.env, github['env'] (expressions ignore case). A name built at
# run time counts too: bash's ${!name} indirect expansion; the runner's file-commands folder and set_env_ file
# names; the runner temp folder that holds them, except the exact quoted "$RUNNER_TEMP", "$RUNNER_TEMP/bin",
# "$RUNNER_TEMP/deploy-jobs.json" and "$RUNNER_TEMP/engine-jobs.json" words when not assigned straight after =,
# its _temp name,
# RUNNER_WORKSPACE beside it, and runner.temp, runner.* or runner[...]; printenv and eval; and any github context indexed by anything but one quoted literal, or any fromJSON, toJSON or format
# call, which can spell github.env without naming it. The runner's other file commands sit beside that file, so
# GITHUB_OUTPUT, GITHUB_PATH, GITHUB_STATE and GITHUB_STEP_SUMMARY count too, except as the exact quoted word
# ("$GITHUB_PATH") followed by a space or the line end and not straight after =; and so does the github context
# used whole, before ), ], a comma, || or && ((github).env) (docs/development.md, "What CI runs").
MAKE_VARIABLE = re.compile(
    r"MAKE[A-Z_]|MFLAGS|GITHUB_ENV|\$\{!|_runner_file_commands|set_env_|_temp\b|RUNNER_WORKSPACE"
    r'|(?<!"\$)RUNNER_TEMP|RUNNER_TEMP(?!(?:/bin|/(?:deploy|engine)-jobs\.json)?"(?:\s|$))'
    r"|(?i:github\s*(?:\.\s*env|\[\s*['\"]env['\"]\s*\]|\[(?!\s*(?:'[^']*'|\"[^\"]*\")\s*\])|\.\s*\*)"
    r'|="\$RUNNER_TEMP|\bprintenv\b|\beval\b'
    r"|runner\s*(?:\.\s*(?:temp|\*)|\[)|\b(?:fromjson|tojson|format)\s*\()"
    r'|(?<!"\$)GITHUB_(?:OUTPUT|PATH|STATE|STEP_SUMMARY)|GITHUB_(?:OUTPUT|PATH|STATE|STEP_SUMMARY)(?!"(?:\s|$))'
    r'|="\$GITHUB_(?:OUTPUT|PATH|STATE|STEP_SUMMARY)|(?i:\bgithub\s*(?:[)\],]|\|\||&&))')
# A path part that is a glob holding something besides * ? [ ] ! counts when it could match the runner temp
# folder, its file-commands folder or any file in it (/home/runner/work/_te*/_r*/set_e*). Every bracket class is
# read as ?, which fails closed. A folder name is matched whole. A file is named by a prefix and a UUID, so a
# part counts when a leading piece of it matches the prefix and the rest holds no literal a UUID cannot (any
# ?, * or hex digit or hyphen can take part of some UUID). A part of only * names any file and is left to the
# patterns above (docs/development.md, "What CI runs").
ENV_FILE_FOLDERS = ("_temp", "_runner_file_commands")
ENV_FILE_PREFIXES = ("set_env_", "set_output_", "add_path_", "save_state_", "step_summary_")


def globs_env_file(text):
    """Whether any glob path part in text could match ENV_FILE_FOLDERS or a file named by ENV_FILE_PREFIXES.
    The shell joins quoted pieces and drops backslashes before it globs, and an expansion can hold anything, so
    every expansion, command substitution or $ is read as * before quotes and backslashes go: each ${...},
    $(...), $NAME and backquoted span (a lone backquote to the end of its word), then any other $ with one
    following special parameter or digit ($1, $@, the $ of $'...' and $"..."). No $ or backquote is left
    (se"t"_env_*, se${Z}t_env_*, se`true`t_env_*). An ANSI-C $'...' span and every brace span, nested ones
    included, read as * too, and so does any {, } or , left over (se$'\x74'_env_*, se{t,}_env_*)."""
    text = re.sub(r"\$'[^']*'?", "*", text)
    text = re.sub(r"\$\{[^}]*\}|\$\([^)]*\)|\$[A-Za-z_][A-Za-z0-9_]*", "*", text)
    text = re.sub(r"`[^`]*`|`\S*", "*", text)
    while re.search(r"\{[^{}]*\}", text):
        text = re.sub(r"\{[^{}]*\}", "*", text)
    text = re.sub(r"[{},]", "*", text)
    text = re.sub(r"\$[0-9@*#?$!-]?", "*", text)
    text = re.sub(r"[\"'\\]", "", text)
    for part in re.findall(r"[^\s/\"'`$(){};|&<>=,:]+", text):
        if not (re.search(r"[*?\[]", part) and re.search(r"[^*?\[\]!]", part)):
            continue
        relaxed = re.sub(r"\[[^\]]*\]", "?", part)
        if any(fnmatch.fnmatchcase(name, relaxed) for name in ENV_FILE_FOLDERS):
            return True
        if any(fnmatch.fnmatchcase(prefix, relaxed[:end]) and re.fullmatch(r"[0-9A-Fa-f?*-]*", relaxed[end:])
               for prefix in ENV_FILE_PREFIXES for end in range(len(relaxed) + 1)):
            return True
    return False


def names_make_variable(node):
    """Whether any parsed key or scalar, as decoded, matches MAKE_VARIABLE (docs/development.md, "What CI runs")."""
    if isinstance(node, dict):
        # Only the download input may use this exact runner.temp expression.
        if (str(node.get("uses", "")).startswith("actions/download-artifact@")
                and isinstance(node.get("with"), dict) and node["with"].get("path") == PROFILE_PATH):
            node = {**node, "with": {**node["with"], "path": ""}}
        return any(names_make_variable(key) or names_make_variable(value) for key, value in node.items())
    if isinstance(node, list):
        return any(names_make_variable(item) for item in node)
    return isinstance(node, str) and bool(MAKE_VARIABLE.search(node) or globs_env_file(node))


def unrun(makefile, workflow):
    """make check's targets that no job required by go runs (docs/development.md, "What CI runs")."""
    document = load_workflow(workflow, plain_keys=False)
    found = document["jobs"]
    required = dependencies(found)
    run = set()
    # Make reads its flags and extra makefiles from several variables, and a step can set any variable for
    # later steps through GITHUB_ENV; any of these names in the raw text or in a decoded value counts as no
    # check run (docs/development.md, "What CI runs").
    raw = workflow.replace("\n          path: " + PROFILE_PATH + "\n", "\n", 1)
    if ("defaults" not in document and not unsafe_make_scope(document)
            and not MAKE_VARIABLE.search(raw) and not globs_env_file(workflow)
            and not names_make_variable(document)):
        for name in required:
            run.update(targets_run(found[name]))
        if "deploy-amd64" in required:
            run.update(deploy_targets(found))
        if ({"go-amd64", "go-amd64-engine-shard", "go-amd64-coverage"} <= set(required)
                and "check-main-ci" in targets_run(found["go-amd64"])
                and "rest-test" in checks(makefile, "check-main-ci") and engine_coverage(found)):
            run.add("coverage")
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
RESULTS = {"go-amd64": "AMD64_RESULT", "go-amd64-engine-shard": "ENGINE_RESULT",
           "go-amd64-coverage": "COVERAGE_RESULT", "go-arm64": "ARM64_RESULT",
           "go-arm64-engine": "ARM64_ENGINE_RESULT", "marketdata-amd64": "MARKETDATA_RESULT",
           "deploy-amd64": "DEPLOY_RESULT", "workflow-and-shell-lint": "LINT_RESULT",
           "rule-surface-append-only": "RULE_SURFACE_RESULT"}
# These matrices feed go through their required summaries (docs/development.md, "What CI runs").
INDIRECT = {"deploy-amd64-shard": "deploy-amd64", "go-arm64-engine-shard": "go-arm64-engine"}
# The one job that runs only on a pull request: its result must be success there, and skipped on main.
ON_PULL_REQUESTS = "rule-surface-append-only"
# On a draft the check is named `go (draft)`, so no draft's run can supply the `go` the main-branch ruleset
# requires: not one that ran before the pull request was marked ready, nor a re-run of it, whose event still
# says draft (docs/development.md, "What CI runs").
GATE = """    name: ${{{{ github.event.pull_request.draft && 'go (draft)' || 'go' }}}}
    if: always()
    needs:
{needs}
    runs-on: ubuntu-latest
    steps:
      - name: Require every gating job
        env:
{env}
          EVENT_NAME: ${{{{ github.event_name }}}}
          DRAFT: ${{{{ github.event.pull_request.draft }}}}
          DOCS_ONLY: ${{{{ needs.rule-surface-append-only.outputs.docs_only }}}}
        run: |
          set -eu
{tests}
          if test "$EVENT_NAME" = pull_request; then
            test "${on_pull_requests}" = success
          else
            test "${on_pull_requests}" = skipped
          fi
          if test "$EVENT_NAME" = pull_request && test "$DRAFT" = true; then
            test "$DEPLOY_RESULT" = skipped
          else
            test "$DEPLOY_RESULT" = success
          fi
          if test "$EVENT_NAME" = pull_request && {{ test "$DRAFT" = true || test "$DOCS_ONLY" = true; }}; then
{skipped}
            echo "Full set skipped for a draft or docs-only pull request."
          else
{succeeded}
          fi"""


def required_check(workflow):
    """The actual required job, including every command (docs/development.md, "What CI runs")."""
    return jobs(workflow)["go"]


def expected_check():
    """The job that fails unless every job in RESULTS passed (docs/development.md, "What CI runs")."""
    return jobs("jobs:\n  go:\n" + expected_check_text() + "\n")["go"]


def expected_check_text():
    return GATE.format(
        needs="\n".join("      - " + job for job in RESULTS),
        env="\n".join("          {}: ${{{{ needs.{}.result }}}}".format(var, job) for job, var in RESULTS.items()),
        tests="\n".join('          test "${}" = success'.format(var) for job, var in RESULTS.items()
                        if job in LIGHT_SET_JOBS and job != ON_PULL_REQUESTS),
        on_pull_requests=RESULTS[ON_PULL_REQUESTS],
        skipped="\n".join('            test "${}" = skipped'.format(var) for job, var in RESULTS.items()
                          if job in FULL_SET_JOBS),
        succeeded="\n".join('            test "${}" = success'.format(var) for job, var in RESULTS.items()
                            if job in FULL_SET_JOBS))


# The expression syntax ci.yml's conditions, names and concurrency settings use, and its Python spelling, so a
# test can evaluate each for an event; any other token is refused, `!` among them, since GitHub binds it tighter
# than `==` and Python's `not` looser (docs/development.md, "What CI runs"; GitHub Docs, "Evaluate expressions in
# workflows and actions", "Operators").
EXPRESSION_TOKEN = re.compile(r"\s+|github\.event_name|github\.event\.action|github\.event\.pull_request\.draft"
                              r"|github\.event\.pull_request\.number|github\.run_id|github\.ref|matrix\.shard"
                              r"|needs\.rule-surface-append-only\.outputs\.docs_only|cancelled\(\)|always\(\)|true|false|'[a-z_ ()]*'|==|!=|&&|\|\||\(|\)")
PYTHON_SPELLING = {"github.event_name": "event_name", "github.event.action": "action",
                   "github.event.pull_request.draft": "draft", "github.event.pull_request.number": "number",
                   "github.run_id": "run_id", "github.ref": "ref", "matrix.shard": "shard", "always()": "True",
                   "needs.rule-surface-append-only.outputs.docs_only": "docs_only", "cancelled()": "false_",
                   "true": "true_", "false": "false_",
                   "&&": "and", "||": "or"}


class Operand:
    """A context value or boolean literal. GitHub coerces null and false both to 0 for == and !=, Python does
    not, so comparing null with a boolean is refused rather than mis-read (GitHub Docs, "Evaluate expressions
    in workflows and actions", "Operators")."""

    def __init__(self, value):
        self.value = value

    def compared(self, other):
        other = other.value if isinstance(other, Operand) else other
        if {type(self.value), type(other)} == {type(None), bool}:
            raise ValueError(f"null compared with a boolean: {self.value!r}, {other!r}")
        return other

    def __eq__(self, other):
        return self.value == self.compared(other)

    def __ne__(self, other):
        return self.value != self.compared(other)

    def __bool__(self):
        return bool(self.value)

    __hash__ = None


def evaluate(expression, event):
    """The value of one expression, with or without its ${{ }}, for event's context."""
    found = re.fullmatch(r"\$\{\{(.*)\}\}", expression.strip(), re.S)
    body, words, at = (found.group(1) if found else expression), [], 0
    while at < len(body):
        token = EXPRESSION_TOKEN.match(body, at)
        if not token:
            raise ValueError(f"unreadable expression: {expression!r}")
        at = token.end()
        if not token.group(0).isspace():
            words.append(PYTHON_SPELLING.get(token.group(0), token.group(0)))
    names = {name: Operand(value) for name, value in dict(event, true_=True, false_=False).items()}
    found = eval(" ".join(words), {"__builtins__": {}}, names)
    return found.value if isinstance(found, Operand) else found


def interpolate(text, event):
    """A string with each ${{ }} replaced by its value. Python writes True and
    None where GitHub writes true and an empty string; no text this is used on
    depends on that difference."""
    return re.sub(r"\$\{\{.*?\}\}", lambda found: str(evaluate(found.group(0), event)), text)


def push_event(run_id=1):
    return {"event_name": "push", "action": None, "draft": None, "number": None, "run_id": run_id,
            "ref": "refs/heads/main"}


def pull_request_event(action, draft, run_id=1, number=7):
    return {"event_name": "pull_request", "action": action, "draft": draft, "number": number, "run_id": run_id,
            "docs_only": "false", "ref": f"refs/pull/{number}/merge"}


def runs(job, event):
    """Whether the job starts for the event, by its own condition alone."""
    return bool(evaluate(job.get("if", "true"), event)) if "if" in job else True


def started(found, event):
    """The jobs a run for the event starts, each matrix shard counted (docs/development.md, "What CI runs")."""
    return [name + (f" ({shard})" if "strategy" in job else "")
            for name, job in found.items() if runs(job, event)
            for shard in (job["strategy"]["matrix"]["shard"] if "strategy" in job else [None])]


def job_groups(found, event):
    """Each started job's concurrency group and whether it cancels the unfinished job it joins."""
    groups = {}
    for name, job in found.items():
        if "concurrency" not in job or not runs(job, event):
            continue
        for shard in (job["strategy"]["matrix"]["shard"] if "strategy" in job else [None]):
            context = dict(event, shard=shard)
            groups[(name, shard)] = (interpolate(job["concurrency"]["group"], context),
                                     bool(evaluate(job["concurrency"]["cancel-in-progress"], context)))
    return groups


def cancelled_by(found, earlier, later):
    """The jobs of the earlier run that the later run cancels: they share a group, and the later one cancels."""
    before, after = job_groups(found, earlier), job_groups(found, later)
    return {job for job, (group, _) in before.items()
            if job in after and after[job][0] == group and after[job][1]}


# The folder and start folder of each suite adapter-test must run.
ADAPTER_SUITES = {("adapter/ibkr", "tests"), ("adapter", "marketdata/tests")}


def adapter_suites(makefile):
    """The suites adapter-test's targets run through the parallel runner."""
    found = set()
    for target in checks(makefile, "adapter-test"):
        for recipe in re.findall(r"(?m)^{}:.*\n((?:\t.*\n)+)".format(re.escape(target)), makefile):
            found.update(re.findall(r"(?m)^\tcd (\S+) && python3 \S+/parallel-tests/run\.py -s (\S+)", recipe))
    return found


PR_BLOBS = ("a" * 40, "b" * 40)
MERGE_BLOBS = ("d" * 40, "e" * 40)


def raw_change(path, status=b"M", old=b"100644", new=b"100644", *, blobs=PR_BLOBS):
    """One git diff --raw --no-abbrev -z record (docs/development.md, "What CI runs")."""
    before = b"0" * 40 if old == b"000000" else blobs[0].encode("ascii")
    after = b"0" * 40 if new == b"000000" else blobs[1].encode("ascii")
    return b":" + b" ".join((old, new, before, after, status)) + b"\0" + path + b"\0"


class ChangedPathsTest(unittest.TestCase):
    """Check the step output against a NUL-delimited Git diff (docs/development.md, "What CI runs")."""

    BASE, HEAD, MERGE = "a" * 40, "b" * 40, "c" * 40

    def check_output(self, expected, paths, event="pull_request", status=0, warning="",
                     before=b"old", after=b"new", merged=None, merge_sha=MERGE, history=None,
                     merged_before=b"base", merged_after=b"merged"):
        base, head, merge = self.BASE, self.HEAD, self.MERGE
        with tempfile.TemporaryDirectory() as folder:
            git = Path(folder, "git")
            git.write_text("""#!/bin/sh
if test "$1" = cat-file; then
    test "$2" = blob || exit 1
    exec cat "$3"
fi
if test "$1" = rev-list; then
    test "$*" = "rev-list -1 --parents HEAD" || exit 1
    exec cat history
fi
echo "$@" >> args
if test "$6" = "$BASE_SHA...$HEAD_SHA"; then
    cat paths
else
    cat merged
fi
printf '%s' "$WARNING" >&2
exit "$STATUS"
""")
            git.chmod(0o755)
            Path(folder, "paths").write_bytes(paths)
            Path(folder, "merged").write_bytes(paths if merged is None else merged)
            Path(folder, "history").write_text(f"{merge} {base} {head}\n" if history is None else history)
            for oid, blob in zip(PR_BLOBS + MERGE_BLOBS, (before, after, merged_before, merged_after)):
                if blob is not None:
                    Path(folder, oid).write_bytes(blob)
            env = dict(os.environ, PATH=folder + os.pathsep + os.environ["PATH"],
                       GITHUB_EVENT_NAME=event, BASE_SHA=base, HEAD_SHA=head,
                       STATUS=str(status), WARNING=warning)
            if merge_sha is None:
                env.pop("GITHUB_SHA", None)
            else:
                env["GITHUB_SHA"] = merge_sha
            run = subprocess.run([sys.executable, ROOT / "scripts/ci-jobs/changed_paths.py"],
                                 cwd=folder, env=env, capture_output=True, text=True)
            self.assertEqual(run.returncode, 0, run.stderr)
            self.assertEqual(run.stdout, f"docs_only={expected}\n")
            if event == "pull_request" and history is None and merge_sha == merge:
                diff = "diff --no-renames --raw --no-abbrev -z"
                calls = Path(folder, "args").read_text().splitlines()
                self.assertEqual(calls[0], f"{diff} {base}...{head} --")
                if expected == "true" or len(calls) > 1:
                    self.assertEqual(calls[1:], [f"{diff} {base} {merge} --"])

    def test_base_side_rename_or_mode_change_requires_the_full_set(self):
        edit = raw_change(b"docs/manual/old.md")
        for merged in (raw_change(b"docs/manual/engine.md"),
                       raw_change(b"docs/manual/old.md", old=b"100755", new=b"100755"), b""):
            with self.subTest(merged=merged):
                self.check_output("false", edit, merged=merged)
        self.check_output("false", raw_change(b"main.go"), merged=edit)

    def test_only_the_event_merge_with_exactly_the_event_parents_qualifies(self):
        edit = raw_change(b"README.md")
        base, head, merge = self.BASE, self.HEAD, self.MERGE
        for sha in (None, "", "HEAD", "d" * 40):
            with self.subTest(sha=sha):
                self.check_output("false", edit, merge_sha=sha)
        for history in ("", f"{merge} {base}", f"{merge} {head} {base}", f"{merge} {'d' * 40} {head}",
                        f"{merge} {base} {head} {merge}", f"{merge} {base} {merge}"):
            with self.subTest(history=history):
                self.check_output("false", edit, history=history + "\n")

    def test_documentation_paths(self):
        paths = (b"docs/manual/chart.svg", b"docs/a.png", b"docs/b.jpg", b"some/notes.md", b"README", b"sub/README.md")
        self.check_output("true", b"".join(raw_change(path) for path in paths))

    def test_prose_requires_readable_utf8_without_nul_on_each_existing_side(self):
        binary = (ROOT / "internal/maintenance/testdata/markers/closed-embedded-nul.json").read_bytes()
        self.assertIn(b"\0", binary)
        for blob in (binary, b"bad\xff", None):
            with self.subTest(blob=blob, side="before"):
                self.check_output("false", raw_change(b"README"), before=blob)
            with self.subTest(blob=blob, side="after"):
                self.check_output("false", raw_change(b"docs/notes.md"), after=blob)
        with self.subTest(status="delete"):
            self.check_output("false", raw_change(b"old.md", b"D", new=b"000000"), before=binary)
        with self.subTest(status="add"):
            self.check_output("false", raw_change(b"README", b"A", old=b"000000"), after=binary)
        self.check_output("true", raw_change(b"docs/image.png"), before=binary, after=binary)
        self.check_output("true", raw_change(b"notes.md", b"A", old=b"000000"), before=None, after="✓".encode())

    def test_bad_prose_in_either_diff_alone_requires_the_full_set(self):
        edit = raw_change(b"docs/notes.md")
        merged = raw_change(b"docs/notes.md", blobs=MERGE_BLOBS)
        self.check_output("true", edit, merged=merged)
        for blob in (b"bad\0", b"bad\xff", None):
            for side in ("before", "after", "merged_before", "merged_after"):
                with self.subTest(blob=blob, side=side):
                    self.check_output("false", edit, merged=merged, **{side: blob})

    def test_only_regular_non_executable_files_on_each_side_qualify(self):
        for mode in (b"100755", b"120000", b"160000"):
            for status, old, new in ((b"A", b"000000", mode), (b"D", mode, b"000000"),
                                     (b"M", mode, mode), (b"M", mode, b"100644"), (b"M", b"100644", mode)):
                with self.subTest(status=status, old=old, new=new):
                    self.check_output("false", raw_change(b"README.md", status, old, new))

    def test_program_inputs_and_readme_prefixes_require_the_full_set(self):
        for path in (b"cmd/triage/prompt.md", b"internal/pkg/spec.md", b"adapter/ibkr/README.md",
                     b"cmd/engine/README_arm64.s", b"README_arm64.s", b"sub/README.txt",
                     b"sub/README_extra.md", b"docs/README_old.md"):
            with self.subTest(path=path):
                self.check_output("false", raw_change(path))

    def test_engine_templates_and_executed_manual_commands_require_the_full_set(self):
        # Engine tests read every matching template, and adapter tests run the
        # manual's commands (docs/development.md, "What CI runs").
        for path in (b"deploy/etc/engines/boost.config.md", b"deploy/etc/engines/example.config/README",
                     b"deploy/etc/engines/notes.md", b"docs/manual/ibkr-adapter.md"):
            with self.subTest(path=path):
                self.check_output("false", raw_change(path))
        reader = (ROOT / "adapter/ibkr/tests/test_order_id_mark.py").read_text(encoding="utf-8")
        self.assertIn("ibkr-adapter.md", reader)

    def test_embed_directives_stay_in_trees_excluded_from_documentation(self):
        # Go embed patterns can select any descendant of their package directory
        # (docs/development.md, "What CI runs"). Check all build tags and test files.
        import changed_paths
        sources = subprocess.check_output(["git", "grep", "-lz", "//go:embed", "--", "*.go"], cwd=ROOT)
        for source in sources.rstrip(b"\0").split(b"\0"):
            with self.subTest(source=source):
                self.assertTrue(source.startswith(changed_paths.PROGRAM_TREES))

    def test_testdata_and_non_prose_under_docs_require_the_full_set(self):
        for path in (b"testdata/golden.md", b"docs/testdata/image.svg", b"some/testdata/README",
                     b"docs/a.json", b"docs/a.yaml", b"docs/a.csv", b"docs/script", b"docs/README"):
            with self.subTest(path=path):
                self.check_output("false", raw_change(path))

    def check_inline_reference(self, filename, text, code, token, name):
        """Only the existing shadow fixtures assemble declarations (docs/development.md, "What CI runs").

        Return true only for references to the temporary ADR tree. Refuse
        new bindings or uses instead of trying to follow transformations.
        """
        function = go_function(code, token.start())
        message = f"{filename}: unresolved documentation inline reference in {function}"
        prefix = text[:token.start()].rsplit("\n", 1)[-1].strip()
        suffix = text[token.end():].split("\n", 1)[0].strip()
        if filename == "shadow_test.go" and name in {
                "docs/adr/0026-test.md", "docs/adr/0099-absent.md", "docs/adr/../adr/0026-test.md"}:
            if function == "TestADeclarationMustCiteAnExistingSection":
                self.assertIn(prefix, ('"missing file":', '"missing section":', '"malformed":', '"climbs out":'), message)
                self.assertEqual(suffix, ",", message)
            else:
                self.assertIn(function, ("TestADeclaredDifferencePassesWithItsDeclarationShown",
                                         "TestShadowOlderRefusalConsumesNoDeclaration",
                                         "TestAChangedConfigurationHashCanNeverBeDeclared"), message)
                self.assertIn(prefix, ("repo, expected := writeDeclarations(t,", "repo, expected = writeDeclarations(t,"), message)
                self.assertEqual(suffix, "+", message)
            return True

        exact = "TestAnExactDeclarationCoversOneDifferenceAcrossTheLogs"
        shared = "TestADeclarationNamingALogSharedByTwoReplayedLogsIsRefused"
        stale = "TestACommittedDeclarationNoGatedLogUsesFailsTheReplay"
        uses = {
            ("shadow_test.go", exact): ("entry", [
                "declare(entry)", "declare(entry, entry)",
                'bound := func(log string) string {',
                'return strings.TrimSuffix(entry, "}") + `,"log":"` + log + `"}`',
                'declare(bound("run-1.log"), bound("run-1.log"))',
                'declare(bound("run-2.log"), bound("run-1.log"))']),
            ("shadow_test.go", shared): ("entry", [
                'declare(entry+`,"log":"run.log"}`, entry+`,"log":"run.log"}`)',
                'declare(entry+`}`, entry+`}`)']),
            ("shadow_fixtures_test.go", stale): ("stale", [
                'if err := narrowCommittedDeclarations(mustReadDeclarations(t, stale)); err != nil {',
                'if err := os.WriteFile(expected, []byte(stale), 0o644); err != nil {']),
        }
        self.assertIn((filename, function), uses, message)
        variable, expected = uses[filename, function]
        self.assertEqual((prefix, suffix), (variable + " :=", "+"), message)
        start = code.rfind("\nfunc ", 0, token.start())
        end = code.find("\n}", token.end())
        self.assertTrue(0 <= start < end, message)
        if variable == "entry":
            variable = "entry|entries|bound|declare"
            expected = [
                'declare := func(entries ...string) {',
                'if err := os.WriteFile(expected, []byte(`{"declarations":[`+strings.Join(entries, ",")+`]}`), 0o600); err != nil {',
                *expected,
            ]
        lines = [text[m.start():m.end()].strip() for m in
                 re.compile(rf'(?m)^.*\b(?:{variable})\b.*$').finditer(code, start, end)]
        self.assertEqual(lines, [prefix + " " + token[0] + " +", *expected], message)
        return False

    def check_prose_site(self, filename, text, code, token):
        """Exempt only standalone prose and known messages (docs/development.md, "What CI runs")."""
        before, after = text[:token.start()], text[token.end():]
        if not code[:token.start()].strip() and not code[token.end():].strip():
            return
        function = go_function(code, token.start())
        prefix = before.rsplit("\n", 1)[-1].strip()
        suffix = after.split("\n", 1)[0].strip()
        if not prefix:
            prefix = re.sub('@+', '@', code[:token.start()].rstrip().rsplit("\n", 1)[-1].strip())
        self.assertIn((filename, function, prefix, suffix), {
            ("durable.go", "refusalStop", "return fmt.Errorf(", ", input.Type, input.ID, e.ID, e.Ambiguity)"),
            ("durable.go", "refusalStop", "return fmt.Errorf(", ", input.Type, input.ID, reason)"),
            ("durable.go", "buildUpgradeRefusal", "return fmt.Errorf(@+", ","),
            ("messages_eng_test.go", "TestMissingJournalNamesTheDurableLogAndRecovery",
             'for _, offer := range []string{"resume", "treat it as a crash",', "} {"),
            ("processing_failed_test.go", "TestInvalidRefusalStopsResumeAndApproval", "const advice =", ""),
            ("processing_failed_test.go", "TestStandaloneRefusalCannotBeSkippedAsACutShortStart",
             'refuse(t, "resume before checking for a pending approval", opts,', ")"),
            ("processing_failed_test.go", "TestStandaloneRefusalCannotBeSkippedAsACutShortStart",
             "if err == nil || !strings.Contains(err.Error(),", ") {"),
            ("shadow_test.go", "TestADeclaredDifferencePassesWithItsDeclarationShown",
             '"declared difference: account joint, session " + session,', ","),
            ("state_failure_driver_test.go", "restart", "want := fmt.Sprintf(", ", in.Type, in.ID, reason)"),
        }, f"{filename}: unresolved documentation prose in {function}")

    def engine_doc_paths(self, filename, text, sources=None):
        """Pin standalone quoted paths and inline references (docs/development.md, "What CI runs")."""
        from changed_paths import IMAGE_SUFFIXES

        code = go_code(text)
        message = f"{filename}: unresolved documentation expression"

        # Only the approval refusal may use the runbook as message text
        # (docs/development.md, "What CI runs"). Check every engine file.
        runbook = list(re.finditer(r'\bfirstRunRunbook\b', code))
        if runbook:
            problem = f"{message}: unexpected firstRunRunbook site"
            self.assertEqual(filename, "approval.go", problem)
            self.assertEqual([go_function(code, m.start()) for m in runbook],
                             ["firstRunRunbook", "firstRunApproval"], problem)
            self.assertRegex(code, r'return nil, fmt\.Errorf\(@+,\s*dir, opts\.mode, '
                             r'firstRunApprovalCommand\(comp\.strategyID\), firstRunRunbook\(comp\.strategyID\)\)', problem)

        fixtures = list(re.finditer(r'\bwriteDeclarations\b', code))
        if fixtures:
            problem = f"{message}: unexpected writeDeclarations site"
            self.assertEqual(filename, "shadow_test.go", problem)
            self.assertEqual([go_function(code, m.start()) for m in fixtures], [
                "writeDeclarations", "TestADeclaredDifferencePassesWithItsDeclarationShown",
                "TestADeclaredDifferencePassesWithItsDeclarationShown", "TestShadowOlderRefusalConsumesNoDeclaration",
                "TestADeclarationMustCiteAnExistingSection", "TestAChangedConfigurationHashCanNeverBeDeclared",
            ], problem)

        def require_receiver(name, package):
            # Refuse aliases and shadowing instead of resolving identifiers
            # (docs/development.md, "What CI runs").
            problem = f"{filename}: unresolved documentation receiver {name}"
            self.assertNotRegex(code, rf'\.\s*{name}\b|\b{name}\b(?!\.)', problem)
            if re.search(r'^package ', code, re.M):
                self.assertRegex(text, rf'(?m)^(?:import |\t)"{package}"$', problem)

        def direct_read(before, after):
            if re.search(r'(?<![\w.])os\.(?:ReadFile|Open)\(\s*\Z', before) and re.match(r'\s*\)', after):
                require_receiver("os", "os")
                return True
            return False

        def check_expression(start, end):
            # Refuse earlier aliases and possible package uses without inferring
            # Go scopes (docs/development.md, "What CI runs").
            before, after = code[:start], code[end:]
            if (not before.strip() and not after.strip()) or direct_read(before, after):
                return
            binding = re.search(r'(?:\A|[;{\n])\s*(?:var\s+|const\s+)?(\w+)\s*:?=\s*\Z', before)
            if binding:
                self.assertRegex(after, r'^[ \t]*(?:[\n;}]|\Z)', message)
                name = re.compile(rf'\b{binding[1]}\b')
                self.assertNotRegex(before[:binding.start(1)], name, message)
                if ":=" not in binding[0]:
                    for other, source in (sources or {}).items():
                        if other != filename:
                            self.assertNotRegex(GO_TOKEN.sub(" ", source), name, f"{message} in {other}")
                uses = list(name.finditer(after))
                self.assertTrue(uses, message)
                for use in uses:
                    self.assertTrue(direct_read(after[:use.start()], after[use.end():]), message)
                return
            # firstRunRunbook supplies the approval refusal's wording, not a read
            # (docs/development.md, "What CI runs"). Pin just its runbook return.
            if (filename == "approval.go" and text[start:end] == '"docs/runbooks/first-paper-order.md"'
                    and before.endswith("\n\treturn ") and after.startswith("\n}")
                    and before.rsplit("\nfunc ", 1)[-1].startswith("firstRunRunbook(strategyID string) string {")):
                return
            if re.search(r'(?<![\w.])strings\.Contains\((?:[^(),]|\([^()]*\))*,\s*\Z', before):
                require_receiver("strings", "strings")
                self.assertRegex(after, r'^\s*\)', message)
                return

            # A composite can be indexed, sliced or passed on. Accept only a
            # range over literal strings with a single direct read in the body.
            loop = re.search(r'\bfor _, (\w+) := range \[(?:\d*|\.\.\.)\]string\{\s*(?:@+,\s*)*\Z', before)
            self.assertIsNotNone(loop, message)
            rest = r'^\s*(?:,\s*@+\s*)*'
            if re.match(rest + r',?\}\s*\{\s*os\.(?:ReadFile|Open)\(' + loop[1] + r'\)\s*\}', after):
                require_receiver("os", "os")
                return
            # These refusal tests compare runbook names in error messages
            # (docs/development.md, "What CI runs"). One also checks "-mode " + mode.
            self.assertIn(filename, ("cli_help_approval_test.go", "durable_test.go"), message)
            require_receiver("strings", "strings")
            self.assertEqual(loop[1], "want", message)
            self.assertRegex(after, rest + r'(?:, @+ \+ mode)?\} \{\s*if !strings\.Contains\(err\.Error\(\), want\) \{'
                             r'\s*t\.Errorf\(@+, (?:mode, )?err, want\)\s*\}\s*\}', message)

        # Check the context of whole paths. For inline declarations, record the
        # quoted reference and reject fragments continued by concatenation.
        whole = re.compile(r'(?:(?:\.\.?|<root>)/)*(docs(?:/[^#\n]*\.md|/[^#\s]*)?|[\w.-]+\.md(?=#))(?:#.*)?', re.S)
        embedded = re.compile(r'["`](docs/[^"`#\n]+\.md|docs/[^"`#\s]*|[\w.-]+\.md(?=#))(?=[#"`])')
        partial = re.compile(r'(?:^|["`/\s])(?:d|do|doc|docs(?:/[^"`#\n]*)?)\Z')
        fragment = re.compile(r'(?:^|["`/])(?:d|do|doc|docs/[^"`#\s]*)\Z')
        unfinished = re.compile(r'["`]docs(?:/[^"`\n]*)?\Z')
        # A suffix may be bound before concatenation. Refuse bare fragments
        # without trying to follow variables (docs/development.md, "What CI runs").
        extensions = (".md", *(suffix.decode() for suffix in IMAGE_SUFFIXES))
        tails = {ext[i:] for ext in extensions for i in range(1, len(ext))}
        unresolved = {}
        names = set()
        for token, value in go_strings(text):
            if token[0].startswith('"') and "\\" in token[0] and ("docs" in value or ".md" in value):
                # Go octal and hex escapes denote bytes. Python agrees for ASCII
                # only, so refuse ambiguous bytes and escaped Join components.
                self.assertNotRegex(token[0], r'\\(?:x[89a-fA-F]|[23][0-7]{2})', message)
                self.assertNotEqual(value, "docs", message)
                self.assertNotRegex(value, r'(?:^|["`])docs/[^#"`]*[\x00-\x20]', message)
            if value == "docs":
                continue
            if "\\" in value and ('"reference"' in value or '"declarations"' in value
                                  or re.search(r'":\s*"[^"]*\\(?:u|/)', value)):
                self.fail(f"{message}: JSON escape in inline declaration")
            path = whole.fullmatch(value)
            if path and "#" in value and (code[:token.start()].strip() or code[token.end():].strip()):
                self.fail(f"{message}: filesystem path contains #")
            # The selection test's missing case is a label, not a path prefix
            # (cmd/engine/state_crash_replay_test.go, TestStateCrashReplaySelections).
            if (value == "d" and filename == "state_crash_replay_test.go"
                    and go_function(code, token.start()) == "TestStateCrashReplaySelections"
                    and text[:token.start()].endswith('{"missing_case", map[string][]string{"One": {"a", "b", "c", ')):
                continue
            if (value in tails or unfinished.search(value) or (fragment.search(value) and ".md" not in value)
                    or (partial.search(value) and re.match(r'[\s)]*\+', code[token.end():]))):
                self.fail(f"{filename}: unresolved documentation fragment {token.group()}")
            if path and path.group(1) == "docs":
                self.fail(f"{filename}: unresolved documentation root {token.group()}")
            if path:
                check_expression(token.start(), token.end())
                names.add(path.group(1))
                continue
            # Only a separate "docs" component has a checked root (docs/development.md, "What CI runs").
            self.assertNotRegex(value, r'/docs(?:/|\Z)', f"{filename}: unresolved documentation root")
            # Leave only prose mentioning a docs path, checked message comparisons
            # and the final component of a verified Join (docs/development.md, "What CI runs").
            if (value.endswith(extensions) or ".md#" in value) and not embedded.search(value):
                if re.search(r'^[^/]*\sdocs/', value):
                    self.check_prose_site(filename, text, code, token)
                elif (filename == "processing_failed_test.go" and value in ("engine.md", "durable-log.md")
                        and code[:token.start()].endswith("strings.Contains(err.Error(), ")):
                    check_expression(token.start(), token.end())
                else:
                    unresolved[token.start()] = value
            for match in embedded.finditer(value):
                name = match[1]
                if code[:token.start()].strip() or code[token.end():].strip():
                    if self.check_inline_reference(filename, text, code, token, name):
                        continue
                names.add(name)
        # Match a simple Join first so a docs literal in any unsupported expression
        # (including a nested call) cannot disappear from the inventory.
        docs = r'"docs"|`docs`'
        for match in re.finditer(r'\bfilepath\.Join\(([^()]*)\)|' + docs, text):
            args = match.group(1)
            if args is None:
                line = text.count("\n", 0, match.start()) + 1
                self.fail(f"{filename}:{line}: unresolved documentation literal {match.group()}")
            tokens = [part.strip() for part in args.rstrip().rstrip(",").split(",")]
            start = next((i for i, token in enumerate(tokens) if token == "docs" or re.search(docs, token)), None)
            if start is None:
                continue
            for token in tokens[start:]:
                self.assertRegex(token, r'^(?:"[^"\\]*"|`[^`]*`)$', f"{filename}: unresolved documentation path")
            parts = [token[1:-1] for token in tokens[start:]]
            unresolved.pop(text.rfind(tokens[-1], match.start(), match.end()), None)
            prefix = tokens[:start]
            # writeDeclarations builds a temporary ADR tree, including deliberately
            # invalid references (cmd/engine/shadow_test.go, TestADeclarationMustCiteAnExistingSection).
            if filename == "shadow_test.go" and prefix == ["repo"]:
                self.assertEqual(go_function(code, match.start()), "writeDeclarations", message)
                before = text[:match.start()]
                if parts == ["docs", "adr"]:
                    self.assertTrue(before.endswith("\n\trepo = t.TempDir()\n\tif err := os.MkdirAll("), message)
                    self.assertTrue(text[match.end():].startswith(", 0o750); err != nil {"), message)
                else:
                    self.assertEqual(parts, ["docs", "adr", "0026-test.md"], message)
                    self.assertTrue(before.endswith(
                        '\n\trepo = t.TempDir()\n\tif err := os.MkdirAll(filepath.Join(repo, "docs", "adr"), 0o750); err != nil {'
                        '\n\t\tt.Fatal(err)\n\t}\n\tif err := os.WriteFile('), message)
                    self.assertTrue(text[match.end():].startswith(", []byte("), message)
                self.assertEqual(text.count('filepath.Join(repo, "docs", "adr"'), 2, message)
                continue
            self.assertEqual(prefix, ['".."', '".."'], f"{filename}: unresolved documentation root")
            require_receiver("filepath", "path/filepath")
            check_expression(match.start(), match.end())
            names.add("/".join(parts))
        self.assertFalse(unresolved, f"{filename}: unresolved documentation outside docs/: {list(unresolved.values())}")
        references = set()
        for name in names:
            paths = [ROOT / name] if name.startswith("docs/") else (ROOT / "docs").rglob(name)
            files = [path for path in paths if path.is_file()]
            self.assertTrue(files, f"{filename}: unresolved documentation path {name!r}")
            references.update(path.relative_to(ROOT).as_posix().encode() for path in files)
        return references

    def test_engine_doc_paths_include_relative_and_joined_paths_but_not_message_text(self):
        for text in ('"../../docs/manual/engine.md"', '`../../docs/manual/engine.md`',
                     '"<root>/docs/manual/engine.md"', 'filepath.Join("..", "..", "docs", "manual", "engine.md")',
                     '"engine.md#heading"',
                     'path := "../../docs/manual/engine.md"; os.ReadFile(path); os.Open(path)',
                     'path = "../../docs/manual/engine.md" // path\nos.Open(path)',
                     'os.ReadFile("../../docs/manual/engine.md")',
                     'path := filepath.Join("..", "..", "docs", "manual", "engine.md"); os.Open(path)',
                     'strings.Contains(err.Error(), "docs/manual/engine.md")',
                     'for _, p := range []string{"docs/manual/engine.md"} { os.ReadFile(p) }',
                     '`{"reference":"docs/manual/engine.md#heading"}`'):
            with self.subTest(text=text):
                self.assertEqual(self.engine_doc_paths("example.go", text), {b"docs/manual/engine.md"})
        self.assertEqual(self.engine_doc_paths("example.go", '"See docs/manual/restart.md"'), set())

    def test_prose_cannot_supply_a_documentation_read(self):
        prose = '"See docs/manual/restart.md"'
        for source in (f'os.ReadFile(filepath.Join("..", "..", strings.TrimPrefix({prose}, "See ")))',
                       f'os.Open({prose}[4:])', f'p := {prose}; os.ReadFile(p[4:])',
                       'os.Open(strings.TrimSuffix("See docs/manual/restart.md#heading", "#heading"))'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                self.engine_doc_paths("example.go", source)

    def test_engine_markdown_outside_docs_is_unresolved(self):
        for source in ('os.ReadFile("../../CONTEXT.md")', 'os.Open(`../../AGENTS.md`)',
                       'os.Open(filepath.Join("..", "..", "CONTEXT.md"))',
                       'os.ReadFile("../../notes/my notes.md")', 'os.Open("../../guide.md#title")',
                       'os.Open("engine.md")', 'filepath.Glob("../../*.md")'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                self.engine_doc_paths("example.go", source)
        with self.assertRaisesRegex(AssertionError, "unresolved documentation"):
            self.engine_doc_paths("processing_failed_test.go", 'os.Open("engine.md")')

    def test_concatenated_documentation_suffixes_are_unresolved(self):
        for source in ('os.ReadFile("../../CONTEXT." + "md")',
                       'os.Open("../../CONTEXT.m" + /* split */ (`d`))',
                       'path := prefix + "m" + "d"; os.ReadFile(path)',
                       'os.Open(filepath.Join(root, "plot.p" + "ng"))',
                       'const ext = "md"; os.Open("../../CONTEXT." + ext)',
                       'p := "../../CONTEXT."; p += "md"; os.Open(p)',
                       'os.Open(base + ".svg")', 'os.Open(base + "figure.jpg")'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                self.engine_doc_paths("example.go", source)

    def test_unresolved_engine_doc_paths_fail_the_inventory(self):
        for text in ('"docs/manual/missing.md"', '"docs/manual/missing chapter.md"',
                     '"docs/manual/%s.md"', '"docs/adr/*.md"', '"docs/manual"',
                     '"missing.md#heading"', 'filepath.Join("..", "docs", "manual", "missing.md")'):
            with self.subTest(text=text), self.assertRaises(AssertionError):
                self.engine_doc_paths("example.go", text)
        with self.assertRaises(AssertionError):
            self.engine_doc_paths("shadow_test.go", '"docs/adr"')

    def test_filesystem_paths_refuse_hashes(self):
        for source in ('os.ReadFile("../../docs/manual/engine.md#notes.md")',
                       'p := "../../docs/manual/engine.md#notes.md"; os.Open(p)',
                       'os.Open(filepath.Join("..", "..", "docs", "manual", "engine.md#notes.md"))'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "filesystem.*#"):
                self.engine_doc_paths("example.go", source)

    def test_indirect_documentation_fragments(self):
        for source in ('const base = "../../doc"; os.ReadFile(base + "s/manual/restart.md")',
                       'os.ReadFile(strings.Join([]string{"../../doc", "s/manual/restart.md"}, ""))',
                       'const start = "d"; os.Open(filepath.Join("..", "..", start + "ocs/manual/restart.md"))',
                       'const base = "../../docs/man"; os.Open(base + "ual/restart.md")',
                       'os.Open(fmt.Sprintf("%ss/manual/restart.md", "../../doc"))'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "documentation fragment"):
                self.engine_doc_paths("example.go", source)

    def test_inline_declarations_refuse_json_escapes(self):
        for source in (r'`{"reference":"\u0064ocs/manual/restart.md#the-rule"}`',
                       r'`{"reference":"docs\/manual\/restart.md#the-rule"}`',
                       r'`{"\u0072eference":"\u0064ocs/manual/restart.md#the-rule"}`',
                       r'"{\"reference\":\"\\u0064ocs/manual/restart.md#the-rule\"}"'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "JSON escape"):
                self.engine_doc_paths("example.go", source)

    def test_unverified_receivers_and_roots(self):
        for source in ('os := os.DirFS("../../archive"); os.Open("docs/manual/engine.md")',
                       'import os "other"; os.ReadFile("../../docs/manual/engine.md")',
                       'filepath := other; os.Open(filepath.Join("..", "..", "docs", "manual", "engine.md"))',
                       'root := "../../archive"; os.ReadFile(filepath.Join(root, "docs", "manual", "engine.md"))'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "documentation (receiver|root)"):
                self.engine_doc_paths("example.go", source)

    def test_message_check_requires_standard_strings(self):
        call = 'strings.Contains(err.Error(), "docs/manual/engine.md")'
        for source in ('strings := other; os.ReadFile(' + call + ')',
                       'os.ReadFile(other.' + call + ')',
                       'os.ReadFile(other.\n' + call + ')',
                       'package main\nimport strings "other"\nfunc read() { os.ReadFile(' + call + ') }'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                self.engine_doc_paths("example.go", source)

    def test_joined_engine_docs_require_a_known_repository_root(self):
        for prefix in ('root', '"..", "..", "archive"', 'root, "archive"', '".."', 'other'):
            with self.subTest(prefix=prefix), self.assertRaises(AssertionError):
                self.engine_doc_paths("example.go", f'filepath.Join({prefix}, "docs", "manual", "engine.md")')

    def test_docs_literals_outside_resolved_joins_fail_the_inventory(self):
        source = ('package engine\nimport "os"\nimport "path/filepath"\n'
                  'var known = filepath.Join("..", "..", "docs", "manual", "engine.md")\n'
                  'func read() { os.Open(known) }\n')
        self.assertEqual(self.engine_doc_paths("example.go", source), {b"docs/manual/engine.md"})
        for expr in ('filepath.Join("../../docs", "manual", "restart.md")',
                     'filepath.Join(root, "root/docs", "manual", "engine.md")',
                     '"./docs"', '`<root>/docs`',
                     'filepath.Join(repoRoot(t), "docs", "manual", "restart.md")',
                     'filepath.Join(filepath.Dir(filepath.Join("..", "..", "docs", "manual", "engine.md")), "restart.md")',
                     'filepath.Join(\n    "archive", /* ) */\n    filepath.Join("..", "..", "docs", "manual", "engine.md"),\n)',
                     'filepath.Join(root, "docs", manual, "restart.md")',
                     'filepath.Join("docs" + suffix, "docs", "manual", "engine.md")',
                     'other.Join(root, "docs", "manual", "restart.md")', '`docs`',
                     'root + "/docs/manual/restart.md"', 'filepath.Join(root, "/docs/manual", "restart.md")',
                     'filepath.Join(filepath.Dir("../../docs/manual/engine.md"), "restart.md")',
                     'filepath.Join("../../docs/manual/engine.md", "..", "restart.md")',
                     'os.ReadDir(filepath.Dir("../../docs/manual/engine.md"))',
                     'strings.Replace("../../docs/manual/engine.md", "engine", "restart", 1)'):
            with self.subTest(expr=expr), self.assertRaises(AssertionError):
                self.engine_doc_paths("example.go", source + "var path = " + expr)

    def test_bound_engine_doc_paths_must_go_straight_to_reads(self):
        for path in ('"../../docs/manual/engine.md"', 'filepath.Join("..", "..", "docs", "manual", "engine.md")'):
            for source in (f'p := {path}; os.ReadDir(filepath.Dir(p))',
                           f'p = {path}; os.Open(p); os.ReadFile(p + suffix)',
                           f'p := {path}; os.ReadFile(func() string {{ return p }}())',
                           f'func path() string {{ return {path} }}',
                           f'var p = {path}; os.ReadFile(p); mutate(&p)'):
                with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                    self.engine_doc_paths("example.go", source)

    def test_bound_paths_require_a_later_use(self):
        for path in ('var p = "../../docs/manual/engine.md"',
                     'p := filepath.Join("..", "..", "docs", "manual", "engine.md")'):
            with self.subTest(path=path), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                self.engine_doc_paths("example.go", path)

    def test_bound_paths_refuse_prior_uses(self):
        for source in ('var p string; q := &p; p = "../../docs/manual/engine.md"; os.ReadFile(p); os.Open(*q)',
                       'func f() { os.ReadDir(filepath.Dir(p)) }; const p = "../../docs/manual/engine.md"; os.Open(p)'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                self.engine_doc_paths("example.go", source)

    def engine_package_paths(self, sources):
        """Check bindings with all engine files in view (docs/development.md, "What CI runs")."""
        paths = set()
        for name, text in sources.items():
            paths.update(self.engine_doc_paths(name, text, sources))
        return paths

    def test_package_paths_refuse_cross_file_uses(self):
        for other in ("b.go", "b_test.go"):
            for kind in ("var", "const"):
                sources = {"a.go": kind + ' manual = "../../docs/manual/engine.md"; os.ReadFile(manual)',
                           other: 'func f() { os.ReadDir(filepath.Dir(manual)) }'}
                with self.subTest(other=other, kind=kind), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                    self.engine_package_paths(sources)

    def test_go_strings_documents_decoding(self):
        self.assertIn('docs/development.md, "What CI runs"', go_strings.__doc__)
        self.assertIn("ASCII", go_strings.__doc__)
        self.assertIn("byte escapes", go_strings.__doc__)

    def test_runbook_message_exception_does_not_cover_a_new_reader(self):
        source = (ROOT / "cmd/engine/approval.go").read_text()
        with self.assertRaisesRegex(AssertionError, "unresolved documentation"):
            self.engine_doc_paths("approval.go", source + '\nvar _ = filepath.Dir(firstRunRunbook("x"))')

    def test_runbook_call_sites_are_package_wide(self):
        approval = (ROOT / "cmd/engine/approval.go").read_text()
        caller = 'func read() { os.Open(filepath.Dir(firstRunRunbook("boost"))) }'
        for sources in ({"approval.go": approval, "other_test.go": caller},
                        {"approval.go": approval, "other.go": caller},
                        {"approval.go": approval.replace("func firstRunApproval(", "func other(")}):
            with self.subTest(files=list(sources)), self.assertRaisesRegex(AssertionError, "firstRunRunbook"):
                self.engine_package_paths(sources)

    def test_shadow_fixture_is_only_the_temporary_write(self):
        source = (ROOT / "cmd/engine/shadow_test.go").read_text()
        read = 'os.ReadFile(filepath.Join(repo, "docs", "adr") + "/0001-modular-monolith.md")'
        for changed in (source + '\nfunc read() { repo := "../.."; ' + read + ' }',
                        source.replace("repo = t.TempDir()", 'repo = "../.."'),
                        source.replace("repo = t.TempDir()", "repo = t.TempDir(); " + read),
                        source.replace("if err := os.WriteFile(filepath.Join(repo,", 'repo = "../.."\n\tif err := os.WriteFile(filepath.Join(repo,'),
                        source.replace("func writeDeclarations(", "func other("),
                        source + '\nfunc read() { os.Open("../../docs/adr/0026-test.md") }',
                        source + '\nfunc read() { writeDeclarations(t, `{"reference":"docs/adr/0026-test.md#x"}`) }'):
            with self.subTest(change=changed[-90:]), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                self.engine_doc_paths("shadow_test.go", changed)

    def test_shadow_fixture_callers_are_package_wide(self):
        shadow = (ROOT / "cmd/engine/shadow_test.go").read_text()
        for name in ("shadow_test.go", "new_test.go"):
            sources = {"shadow_test.go": shadow}
            sources[name] = sources.get(name, "") + '\nfunc read(t *testing.T) { writeDeclarations(t, input) }'
            with self.subTest(name=name), self.assertRaisesRegex(AssertionError, "writeDeclarations"):
                self.engine_package_paths(sources)

    def test_inline_reference_transformations(self):
        ref = '`{"reference":"docs/manual/engine.md#the-rule"}`'
        shadow = (ROOT / "cmd/engine/shadow_test.go").read_text()
        for source in (f'strings.ReplaceAll({ref}, "engine.md", "restart.md")',
                       f'{ref}[:n]', f'declaration := {ref}; change(declaration)',
                       shadow.replace('strings.Join(entries, ",")',
                                      'strings.ReplaceAll(strings.Join(entries, ","), "shadow-replay", "restart")'),
                       shadow.replace("declare(entry)", 'declare(strings.ReplaceAll(entry, "shadow-replay", "restart"))'),
                       shadow.replace("entry := `", "entry := strings.ToUpper(`", 1).replace('` +\n', '`) +\n', 1)):
            with self.subTest(expr=source[:70]), self.assertRaisesRegex(AssertionError, "inline reference"):
                self.engine_doc_paths("shadow_test.go", source)

    def test_declaration_writers_cannot_be_reassigned(self):
        shadow = (ROOT / "cmd/engine/shadow_test.go").read_text()
        wrapper = ('emit := declare\n\tdeclare = func(args ...string) {\n'
                   '\t\targs[0] = strings.ReplaceAll(args[0], "shadow-replay", "restart")\n'
                   '\t\temit(args...)\n\t}\n\t')
        for call in ("declare(entry)", "declare(entry+"):
            changed = shadow.replace(call, wrapper + call, 1)
            with self.subTest(call=call), self.assertRaisesRegex(AssertionError, "inline reference"):
                self.engine_doc_paths("shadow_test.go", changed)

    def test_bound_declaration_transformations(self):
        shadow = (ROOT / "cmd/engine/shadow_test.go").read_text()
        for log in ('bound("run-1.log")', 'bound("run-2.log")'):
            changed = shadow.replace(log, f'strings.ReplaceAll({log}, "shadow-replay", "restart")', 1)
            with self.subTest(log=log), self.assertRaisesRegex(AssertionError, "inline reference"):
                self.engine_doc_paths("shadow_test.go", changed)

    def test_composite_doc_paths_require_a_direct_range_read(self):
        for expr in ('filepath.Dir([]string{"docs/manual/engine.md"}[0])',
                     'os.ReadFile([]string{"docs/manual/engine.md"}[0] + suffix)',
                     'paths := []string{"docs/manual/engine.md"}; change(paths)',
                     'for _, p := range []string{"docs/manual/engine.md"} { os.Open(filepath.Dir(p)) }',
                     'for _, p := range []string{"docs/manual/engine.md"} { os.Open(p); change(p) }',
                     'for _, want := range []string{"docs/runbooks/durable-log.md"} { change(want) }'):
            with self.subTest(expr=expr), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                self.engine_doc_paths("durable_test.go", expr)

    def test_bound_inline_reference_fragments(self):
        reference = '{"reference":"docs/manual/restart.md#the-rule"}'
        for split in (reference.index("#"), reference.index("/")):
            source = f'const prefix = `{reference[:split]}`\nentry := prefix + `{reference[split:]}`'
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "documentation fragment"):
                self.engine_doc_paths("example.go", source)

    def test_split_inline_doc_paths_fail_the_inventory(self):
        for source in ('"prefix docs/man" + "ual/engine.md"',
                       '`{"reference":"docs/man` + `ual/engine.md#heading"}`',
                       '`{"reference":"do` + /* split */\n `cs/manual/engine.md#heading"}`',
                       'r := `{"reference":"docs/manual/` + file + `#heading"}`',
                       r'"{\"reference\":\"docs/man" + "ual/engine.md#heading\"}"'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                self.engine_doc_paths("example.go", source)

    def test_escaped_doc_paths_cannot_disappear(self):
        for source in (r'"\x64ocs/manual/engine.md"', r'"d\157cs/manual/engine.md"',
                       r'"\u0064ocs/manual/engine.md"', r'"\U00000064ocs/manual/engine.md"',
                       r'"docs\x2fmanual/engine.md"', r'"{\"reference\":\"docs/manual/engine.md#title\"}"'):
            with self.subTest(source=source):
                self.assertEqual(self.engine_doc_paths("example.go", source), {b"docs/manual/engine.md"})
        for source in (r'filepath.Join(root, "\x64ocs", "manual", "engine.md")',
                       r'"{\"reference\":\"\x64ocs/manual/missing.md#title\"}"',
                       r'"docs/manual/engine.md\\extra"', r'"docs/manual/engine.md\n"',
                       r'"docs/manual/engine.md\r"', r'"docs/manual/eng\x20ine"',
                       r'"{\"reference\":\"docs/man\nual/engine.md#title\"}"',
                       r'"docs/manual/engine.md\t"'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                self.engine_doc_paths("example.go", source)

    def test_docs_literals_after_commas_require_a_known_context(self):
        for call in ('filepath.Join(x, "../../docs/manual/engine.md")',
                     'strings.HasSuffix(s, "docs/manual/engine.md")'):
            with self.subTest(call=call), self.assertRaisesRegex(AssertionError, "unresolved documentation"):
                self.engine_doc_paths("example.go", call)

    def test_modified_engine_doc_paths_fail_the_inventory(self):
        for path in ('filepath.Join("..", "..", "docs", "manual", "engine.md")', '"../../docs/manual/engine.md"',
                     '"../../docs/manual/engine.md#intro"'):
            for expr in ("var path = " + path + " + suffix", "var path = prefix +\n    " + path,
                         "var path = " + path + "[:n]", "var path = " + path + " /* trim */ [n:]",
                         f"var path = prefix + ({path})", f"var path = ({path})[:n]", "path += " + path):
                with self.subTest(expr=expr), self.assertRaises(AssertionError):
                    self.engine_doc_paths("example.go", expr)

    def test_every_recorded_shadow_reference_requires_the_full_set(self):
        import changed_paths
        engine = ROOT / "cmd/engine"
        fixtures = engine / "testdata"
        files = list((fixtures / "shadow-replay-declared").glob("*.json"))
        self.assertTrue(files)
        expected = fixtures / "shadow-replay/expected.json"
        if expected.exists():
            files.append(expected)
        references = {entry["reference"].split("#", 1)[0].encode()
                      for file in files for entry in json.loads(file.read_text())["declarations"]}
        self.assertTrue(references)
        references.update(self.engine_package_paths({p.name: p.read_text() for p in engine.glob("*.go")}))
        for path in references:
            with self.subTest(path=path):
                self.assertIn(path, changed_paths.SHADOW_REFERENCES)
                self.check_output("false", raw_change(path))

    def test_skipped_job_outputs_require_the_full_set_at_the_root(self):
        for name in (b"arm64-manifests", b"engine-1.json", b"engine-1.out", b"engine-other.json",
                     b"engine-a\nb.out", b"coverage.out", b"coverage.txt"):
            with self.subTest(name=name):
                path = name + b"/README.md"
                self.check_output("false", raw_change(path))
                self.check_output("true", raw_change(b"examples/" + path))

    def test_any_code_or_workflow_requires_the_full_set(self):
        for path in (b"main.go", b"tools/a.py", b"run.sh", b"Makefile", b"go.mod",
                     b".github/workflows/ci.yml", b"docs-old/file", b"README-folder/file",
                     b"docs/example.go", b"README.sh", b"unknown"):
            with self.subTest(path=path):
                self.check_output("false", raw_change(b"CHANGELOG.md") + raw_change(path))

    def test_push_and_unknown_events_always_run_everything(self):
        for event in ("push", ""):
            self.check_output("false", raw_change(b"README.md"), event=event)

    def test_missing_or_ambiguous_diff_requires_the_full_set(self):
        record = raw_change(b"README.md")
        for data in (b"", b"\0", b"README.md\0", record[:-1], record + b"\0", raw_change(b""),
                     record + b"bad\0docs/a.md\0", raw_change(b"a.md", b"R100"), raw_change(b"a.md", b"T"),
                     raw_change(b"a.md", b"A"), raw_change(b"a.md", b"D"), raw_change(b"a.md", old=b"000000"),
                     record.replace(b"a" * 40, b"0" * 40), record.replace(b"b" * 40, b"xyz")):
            with self.subTest(data=data):
                self.check_output("false", data)
        self.check_output("false", record, status=1)
        self.check_output("false", record, warning="multiple merge bases")

    def test_rename_checks_both_paths_even_with_newlines(self):
        added = raw_change(b"docs/new\nname.md", b"A", old=b"000000")
        self.check_output("false", raw_change(b"src/old\nname.py", b"D", new=b"000000") + added)
        self.check_output("true", raw_change(b"old.md", b"D", new=b"000000") + added)


# Pin directory operations, helpers taking directory names and local roots
# (docs/development.md, "What CI runs"). Count duplicate lines separately.
DIRECTORY_OPERATIONS = r'\b(?:Walk|WalkDir|ReadDir|Glob|Readdirnames|Readdir|CopyFS|DirFS)\b'
DIRECTORY_HELPERS = r'\b(?:listing|listFolder|inboxFiles|listShadowFolder|committedLogsMatchSums)\b'
DIRECTORY_ROOTS = "dir|root|q|operatorDir|link|shadowLogsDir"
MARGIN_AUDIT = "internal/manualaudit/margin_alarm_test.go"
ENGINE_DIRECTORY_SITES = (
    ("adapter_identity_test.go", 'engineEvidence', 'dir := operatorNotesDir(opts.operatorDir)'),
    ("adapter_identity_test.go", 'engineEvidence', 'notes, err := os.ReadDir(dir)'),
    ("approval_listing_precedence_test.go", 'TestApprovalListingAndStopPrecedence', 'listing = "state.log cannot be read back: broker snapshot broker:partial may list order(s) joint-sale-1"'),
    ("approval_listing_precedence_test.go", 'TestApprovalListingAndStopPrecedence', '{name: "listed", partial: true, want: listing},'),
    ("approval_listing_precedence_test.go", 'TestApprovalListingAndStopPrecedence', '{name: "accepted", partial: true, retired: true, want: listing},'),
    ("approval_listing_precedence_test.go", 'TestApprovalListingAndStopPrecedence', 'dir := filepath.Dir(state)'),
    ("approval_listing_precedence_test.go", 'TestApprovalListingAndStopPrecedence', 'entries, err := os.ReadDir(dir)'),
    ("approval_moved_log_test.go", 'TestAFreshRunRefusesWhenTheApprovedCutShortLogLeavesTheFolder', 'dir := t.TempDir()'),
    ("approval_moved_log_test.go", 'TestAFreshRunRefusesWhenTheApprovedCutShortLogLeavesTheFolder', 'logs, err := filepath.Glob(filepath.Join(dir, "*.log"))'),
    ("boost_listing_test.go", 'TestAListingOfARetiredBoostOrderStopsTheRunAndBothStarts', 'dir := t.TempDir()'),
    ("boost_listing_test.go", 'TestAListingOfARetiredBoostOrderStopsTheRunAndBothStarts', 'listing := event.BrokerSnapshotPayload{'),
    ("boost_listing_test.go", 'TestAListingOfARetiredBoostOrderStopsTheRunAndBothStarts', 'if err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:listed", at, listing); err == nil ||'),
    ("boost_listing_test.go", 'TestAListingOfARetiredBoostOrderStopsTheRunAndBothStarts', 'later := listing'),
    ("durable_test.go", 'TestTheJournalAndTheDurableLogNeverNameTheInstanceLock', 'dir := t.TempDir()'),
    ("durable_test.go", 'TestTheJournalAndTheDurableLogNeverNameTheInstanceLock', 'entries, readErr := os.ReadDir(dir)'),
    ("log_suffix_test.go", 'TestLogSuffixALogNotNamedAsADurableLogIsRefusedBeforeAnythingIsCreated', 'dir := t.TempDir()'),
    ("log_suffix_test.go", 'TestLogSuffixALogNotNamedAsADurableLogIsRefusedBeforeAnythingIsCreated', 'before := listFolder(t, dir)'),
    ("log_suffix_test.go", 'TestLogSuffixALogNotNamedAsADurableLogIsRefusedBeforeAnythingIsCreated', 'if after := listFolder(t, dir); after != before {'),
    ("log_suffix_test.go", 'listFolder', 'func listFolder(t *testing.T, dir string) string {'),
    ("log_suffix_test.go", 'listFolder', 'entries, err := os.ReadDir(dir)'),
    ("log_suffix_test.go", 'TestLogSuffixAJournalNamedAsADurableLogIsRefused', 'dir := t.TempDir()'),
    ("log_suffix_test.go", 'TestLogSuffixAJournalNamedAsADurableLogIsRefused', 'before := listFolder(t, dir)'),
    ("log_suffix_test.go", 'TestLogSuffixAJournalNamedAsADurableLogIsRefused', 'if after := listFolder(t, dir); after != before {'),
    ("log_suffix_test.go", 'TestLogSuffixALogAtTheJournalPathIsRefusedForTheSuffix', 'dir := t.TempDir()'),
    ("log_suffix_test.go", 'TestLogSuffixALogAtTheJournalPathIsRefusedForTheSuffix', 'before := listFolder(t, dir)'),
    ("log_suffix_test.go", 'TestLogSuffixALogAtTheJournalPathIsRefusedForTheSuffix', 'if after := listFolder(t, dir); after != before {'),
    ("momentum_listing_test.go", 'testMomentumListingStop', 'dir := t.TempDir()'),
    ("momentum_listing_test.go", 'testMomentumListingStop', 'listing := event.BrokerSnapshotPayload{'),
    ("momentum_listing_test.go", 'testMomentumListingStop', 'if err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:listed", at.Add(time.Minute), listing); err == nil ||'),
    ("momentum_listing_test.go", 'testMomentumListingStop', 'later := listing'),
    ("momentum_test.go", None, 'id, listing, sector string'),
    ("momentum_test.go", 'momentumInputs', 'snap.Rows = append(snap.Rows, event.UniverseRow{InstrumentID: n.id, Type: n.listing, Close: prices[n.id], Volume: n.volume, Sector: n.sector, SectorSource: "ishares-iwv-gics"})'),
    ("momentum_test.go", 'TestEachShippedEngineTemplatePassesTheStartCheck', 'const dir = "../../deploy/etc/engines"'),
    ("momentum_test.go", 'TestEachShippedEngineTemplatePassesTheStartCheck', 'paths, err := filepath.Glob(filepath.Join(dir, "*.config*"))'),
    ("operator.go", 'pending', 'noted, err := os.ReadDir(b.notes)'),
    ("operator.go", 'pending', 'entries, err := os.ReadDir(b.dir)'),
    ("operator.go", 'checkInboxIdentity', 'entries, err := os.ReadDir(dir)'),
    ("operator_test.go", 'TestTheEngineWritesNothingIntoTheOperatorInbox', 'dir := t.TempDir()'),
    ("operator_test.go", 'TestTheEngineWritesNothingIntoTheOperatorInbox', 'entries, err := os.ReadDir(opts.operatorDir)'),
    ("previous_run_corpus_test.go", 'TestPreviousRunCorpusAcceptsEveryCommittedLog', 'paths, err := filepath.Glob(filepath.Join(shadowLogsDir, "*.log"))'),
    ("recording_failure_test.go", 'TestRecordingFailureDoesNotCountDelivery', 'if notes, err := os.ReadDir(inbox.notes); err != nil || len(notes) != min(i, 1) {'),
    ("recording_failure_test.go", 'pendingOperatorStaysPending', 'notes, err := os.ReadDir(inbox.notes)'),
    ("refused_observation_approval_test.go", 'TestAnIRAFreshRunIsRefusedPastARefusedObservation', 'dir := filepath.Dir(written)'),
    ("refused_observation_approval_test.go", 'TestAnIRAFreshRunIsRefusedPastARefusedObservation', 'logs, globErr := filepath.Glob(filepath.Join(dir, "*.log"))'),
    ("resume_quarantine_recovery_test.go", 'moveQuarantineOut', 'q := filepath.Join(s.dir, "quarantine")'),
    ("resume_quarantine_recovery_test.go", 'moveQuarantineOut', 'entries, err := os.ReadDir(q)'),
    ("resume_quarantine_test.go", 'refusedResume', 'dir := filepath.Dir(opts.logPath)'),
    ("resume_quarantine_test.go", 'refusedResume', 'before := listing(t, dir)'),
    ("resume_quarantine_test.go", 'refusedResume', 'if after := listing(t, dir); after != before {'),
    ("resume_quarantine_test.go", 'listing', 'func listing(t *testing.T, dir string) string {'),
    ("resume_quarantine_test.go", 'listing', 'err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {'),
    ("setaside_swap_test.go", 'TestASetAsideEntrySwappedAfterItsLstatIsRefusedUnread', 's := &swapSetAside{setAside: &setAside{dir: t.TempDir(), stopped: base.stopped, full: base.full, groups: base.groups, strategy: base.strategy}}'),
    ("setaside_swap_test.go", 'TestASetAsideEntrySwappedAfterItsLstatIsRefusedUnread', 'if after := listing(t, s.dir); after != s.swapped {'),
    ("setaside_swap_test.go", 'armSwap', 's.swapped = listing(t, s.dir)'),
    ("setaside_swap_test.go", 'armSwap', 's.swapped = listing(t, s.dir)'),
    ("shadow.go", 'visitShadowFolder', 'folder, entries, err := listShadowFolder(arg, info)'),
    ("shadow.go", 'listShadowFolder', 'func listShadowFolder(path string, named os.FileInfo) (*os.File, []os.DirEntry, error) {'),
    ("shadow.go", 'listShadowFolder', 'listing, err := openShadowFolder(path)'),
    ("shadow.go", 'listShadowFolder', 'defer func() { _ = listing.Close() }()'),
    ("shadow.go", 'listShadowFolder', 'listingInfo, err := listing.Stat()'),
    ("shadow.go", 'listShadowFolder', 'entries, err := listing.ReadDir(-1)'),
    ("shadow_fills_fixtures_test.go", 'TestAFillOrHaltDecidedDifferentlyFailsOnlyItsCommittedLog', 'entries, err := os.ReadDir(shadowLogsDir)'),
    ("shadow_fixtures_test.go", None, 'const shadowLogsDir = "testdata/shadow-replay"'),
    ("shadow_fixtures_test.go", 'TestEveryCommittedLogIsWholeAsRecorded', 'if err := committedLogsMatchSums(string(raw), shadowLogsDir); err != nil {'),
    ("shadow_fixtures_test.go", 'TestTheSumsCheckRefusesALogNotAsRecorded', 'dir := t.TempDir()'),
    ("shadow_fixtures_test.go", 'TestTheSumsCheckRefusesALogNotAsRecorded', 'err := committedLogsMatchSums(c.sums, dir)'),
    ("shadow_fixtures_test.go", 'committedLogsMatchSums', 'func committedLogsMatchSums(sums, dir string) error {'),
    ("shadow_fixtures_test.go", 'committedLogsMatchSums', 'logs, err := filepath.Glob(filepath.Join(dir, "*.log"))'),
    ("shadow_fixtures_test.go", 'committedLogsMatchSums', 'leftovers, err := filepath.Glob(filepath.Join(dir, ".adding-*"))'),
    ("shadow_folder_identity_test.go", 'TestAFolderReplacedBetweenItsArgumentStatAndItsOpenIsRefused', 'root := t.TempDir()'),
    ("shadow_folder_identity_test.go", 'TestAFolderReplacedBetweenItsArgumentStatAndItsOpenIsRefused', 'link := filepath.Join(root, "logs")'),
    ("shadow_folder_identity_test.go", 'TestAFolderReplacedBetweenItsArgumentStatAndItsOpenIsRefused', 'folder, entries, err := listShadowFolder(link, named)'),
    ("shadow_folder_listing_test.go", 'openDescriptors', 'entries, err := os.ReadDir("/dev/fd")'),
    ("shadow_folder_listing_test.go", 'TestAFolderReplacedByANamedPipeIsRefusedAtOnce', 'path := filepath.Join(t.TempDir(), "logs")'),
    ("shadow_folder_listing_test.go", 'TestAFolderReplacedByANamedPipeIsRefusedAtOnce', 'folder, _, err := listShadowFolder(path, named)'),
    ("shadow_folder_listing_test.go", 'TestAFolderReplacedWhileItIsListedLeavesNothingOpen', 'root := t.TempDir()'),
    ("shadow_folder_listing_test.go", 'TestAFolderReplacedWhileItIsListedLeavesNothingOpen', 'for _, dir := range []string{listed, other} {'),
    ("shadow_folder_listing_test.go", 'TestAFolderReplacedWhileItIsListedLeavesNothingOpen', 'link := filepath.Join(root, "logs")'),
    ("shadow_folder_listing_test.go", 'TestAFolderReplacedWhileItIsListedLeavesNothingOpen', 'folder, _, err := listShadowFolder(link, named)'),
    ("spent_listed_attempt_test.go", 'TestASpentListedWithholdIsCarriedIntoTheNextFreshRunsApproval', 'dir := t.TempDir()'),
    ("spent_listed_attempt_test.go", 'TestASpentListedWithholdIsCarriedIntoTheNextFreshRunsApproval', 'listing := []event.BrokerOrder{{BrokerOrderID: "ib-9", InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 1}}'),
    ("spent_listed_attempt_test.go", 'TestASpentListedWithholdIsCarriedIntoTheNextFreshRunsApproval', 'second := run(dir, "run-2", approvalPath, laterAsOf, 3, 15, listing)'),
    ("state_crash_replay_driver_test.go", 'crashFiles', 'for _, dir := range []string{o.operatorDir, operatorNotesDir(o.operatorDir)} {'),
    ("state_crash_replay_driver_test.go", 'crashFiles', 'names, err := os.ReadDir(dir)'),
    ("state_crash_replay_driver_test.go", 'checkNotes', 'dir := r.opts.operatorDir'),
    ("state_crash_replay_driver_test.go", 'checkNotes', 'files, err := os.ReadDir(operatorNotesDir(dir))'),
    ("state_divergence_test.go", 'divergenceFiles', 'for _, dir := range []string{o.operatorDir, operatorNotesDir(o.operatorDir), filepath.Dir(o.cashLedger)} {'),
    ("state_divergence_test.go", 'divergenceFiles', 'entries, err := os.ReadDir(dir)'),
    ("state_encoding_limits_test.go", 'socketLimits', 'names, err := os.ReadDir(filepath.Dir(o.outPath))'),
    ("state_log_io_driver_test.go", 'checkDelivery', 'files, err := os.ReadDir(operatorNotesDir(r.o.operatorDir))'),
    ("state_redelivery_driver_test.go", 'evidence', 'for _, dir := range []string{o.operatorDir, operatorNotesDir(o.operatorDir)} {'),
    ("state_redelivery_driver_test.go", 'evidence', 'files, err := os.ReadDir(dir)'),
    ("state_redelivery_test.go", 'checkResume', 'o.operatorDir = filepath.Join(t.TempDir(), "operator")'),
    ("state_redelivery_test.go", 'checkResume', 'r.opts.operatorDir = o.operatorDir'),
    ("state_redelivery_test.go", 'checkResume', 'firstInbox := inboxFiles(t, r.opts.operatorDir)'),
    ("state_redelivery_test.go", 'checkResume', 'if !maps.Equal(firstInbox, inboxFiles(t, r.opts.operatorDir)) {'),
    ("state_redelivery_test.go", 'inboxFiles', 'func inboxFiles(t *testing.T, dir string) map[string]string {'),
    ("state_redelivery_test.go", 'inboxFiles', 'for _, d := range []string{dir, operatorNotesDir(dir)} {'),
    ("state_redelivery_test.go", 'inboxFiles', 'entries, err := os.ReadDir(d)'),
    ("state_shutdown_sync_driver_test.go", 'noJournal', 'entries, err := os.ReadDir(filepath.Dir(r.o.outPath))'),
    ("write_journal_test.go", 'TestWriteJournalFlushesTheDirectoryThatHoldsTheJournal', 'root := t.TempDir()'),
    ("write_journal_test.go", 'TestWriteJournalFlushesTheDirectoryThatHoldsTheJournal', 'link := filepath.Join(root, "link")'),
    ("write_journal_test.go", 'TestWriteJournalFlushesTheDirectoryThatHoldsTheJournal', 'left, err := os.ReadDir(filepath.Join(root, "other"))'),
)


# Include methods and options-based readers, plus wrappers around the pinned
# helpers (docs/development.md, "What CI runs"). A new directory operation
# must bring its enclosing function into the caller check.
DIRECTORY_READERS = {function for _, function, line in ENGINE_DIRECTORY_SITES
                     if function and not function.startswith("Test") and re.search(DIRECTORY_OPERATIONS, go_code(line))}
DIRECTORY_READERS.update({"refusedResume", "armSwap", "visitShadowFolder", "checkResume"})
DIRECTORY_READER_NAME = re.compile(r'\b(?:' + '|'.join(sorted(DIRECTORY_READERS)) + r')\b')


class CIJobsTest(unittest.TestCase):
    def setUp(self):
        self.makefile = (ROOT / "Makefile").read_text()
        self.workflow = read_workflow(ROOT / ".github/workflows/ci.yml")

    def changed(self, text, old, new):
        self.assertEqual(text.count(old), 1, old)
        return text.replace(old, new)

    def test_the_gating_jobs_run_every_check(self):
        self.assertEqual(unrun(self.makefile, self.workflow), set())

    def test_the_required_check_is_exactly_the_one_expected(self):
        self.assertEqual(required_check(self.workflow), expected_check())

    def test_gating_job_layout(self):
        found = jobs(self.workflow)
        self.assertEqual(found["go"].lines, expected_check_text().splitlines())
        self.assertEqual(found["deploy-amd64"].lines, DEPLOY_GATE.splitlines())
        self.assertIn(SHARD_TEST_STEP.splitlines(), [step.lines for step in found["deploy-amd64-shard"]["steps"]])
        for step in found["go-amd64"]["steps"]:
            self.assertEqual(step.prefix, "      - ")

    def test_amd64_coverage_requires_rest_and_each_engine_shard(self):
        found = jobs(self.workflow)
        self.assertTrue({"go-amd64-engine-shard", "go-amd64-coverage"} <= set(dependencies(found)))
        for old in ("      - go-amd64-engine-shard\n", "      - go-amd64-coverage\n",
                    "        shard: [1, 2, 3, 4, 5]", " SHARD=${{ matrix.shard }}",
                    "    needs: [go-amd64, go-amd64-engine-shard, rule-surface-append-only]",
                    "          SHARDS_RESULT: ${{ needs.go-amd64-engine-shard.result }}",
                    "python3 scripts/ci-jobs/check_shards.py engine",
                    "        run: ./scripts/isolated-tmp/run.sh make coverage-merge"):
            with self.subTest(old=old):
                self.assertIn("coverage", unrun(self.makefile, self.changed(self.workflow, old, "")))

    def test_coverage_requires_attempt_scoped_artifacts(self):
        for job, action, fields in (
                ("go-amd64", "upload", ("name", "path", "if-no-files-found")),
                ("go-amd64-engine-shard", "upload", ("name", "path", "if-no-files-found")),
                ("go-amd64-coverage", "download", ("pattern", "path", "merge-multiple"))):
            for field in fields:
                with self.subTest(job=job, field=field):
                    found = jobs(self.workflow)
                    step = next(s for s in found[job]["steps"]
                                if s.get("uses", "").startswith(f"actions/{action}-artifact@"))
                    if field == "merge-multiple":
                        step["with"][field] = "true"
                    else:
                        del step["with"][field]
                    self.assertFalse(engine_coverage(found))

    def test_coverage_prefetches_modules_before_any_commands(self):
        found = jobs(self.workflow)
        gate = found["go-amd64-coverage"]
        self.assertEqual(gate["steps"][2], {"name": "Download Go modules", "run": "./scripts/go-mod-download.sh"})
        del gate["steps"][2]
        self.assertFalse(engine_coverage(found))

    def test_runner_temp_exception_is_only_for_the_profile_download_path(self):
        path = "${{ runner.temp }}/profiles"
        self.assertFalse(names_make_variable({"uses": "actions/download-artifact@" + "a" * 40,
                                              "with": {"path": path}}))
        self.assertTrue(names_make_variable({"run": "cd " + path}))
        self.assertTrue(names_make_variable({"with": {"path": path + "/.."}}))

    def test_only_success_passes_the_engine_summary(self):
        found = jobs(self.workflow)
        self.assertIn("go-amd64-coverage", found)
        gate = found["go-amd64-coverage"]
        step = next(step for step in gate["steps"] if step["name"] == "Require every engine shard")
        self.assertEqual(step["env"], {"REST_RESULT": "${{ needs.go-amd64.result }}",
                                       "SHARDS_RESULT": "${{ needs.go-amd64-engine-shard.result }}"})
        self.check_engine_summary(step, "go-amd64-engine-shard")

    def test_arm64_summary_checks_this_attempt_and_requires_every_engine_shard(self):
        found = jobs(self.workflow)
        self.assertIn("go-arm64-engine", dependencies(found))
        gate = found["go-arm64-engine"]
        expected = (DEPLOY_GATE.replace("deploy-amd64", "go-arm64-engine")
                    .replace(READY_SUMMARY, FULL_SET_SUMMARY)
                    .replace("deploy-jobs.json", "engine-jobs.json")
                    .replace("Require every deploy shard", "Require every engine shard")
                    .replace("check_shards.py deploy", "check_shards.py arm64-engine"))
        expected += """      - name: Create an empty manifest directory
        run: mkdir arm64-manifests
      - name: Download engine manifests
        uses: actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8.0.2
        with:
          pattern: go-arm64-manifest-${{ github.run_attempt }}-*
          path: arm64-manifests
      - name: Check engine partitions
        run: python3 scripts/go-test-shards/run.py --shards 5 --check-manifests arm64-manifests --attempt "$GITHUB_RUN_ATTEMPT"
"""
        self.assertEqual(gate.lines, expected.splitlines())
        self.assertEqual(gate, jobs("jobs:\n  go-arm64-engine:\n" + expected)["go-arm64-engine"])
        self.check_engine_summary(gate["steps"][2], "go-arm64-engine-shard")

    def check_engine_summary(self, step, prefix):
        shards = [{"name": f"{prefix} ({n})", "status": "completed", "conclusion": "success"}
                  for n in range(1, 6)]
        with tempfile.TemporaryDirectory() as folder:
            def passes(entries, rest="success", matrix="success"):
                Path(folder, "engine-jobs.json").write_text(json.dumps([{"total_count": len(entries), "jobs": entries}]))
                result = subprocess.run(["bash", "-ec", step["run"]], cwd=ROOT, capture_output=True,
                                        env=dict(os.environ, REST_RESULT=rest, SHARDS_RESULT=matrix, RUNNER_TEMP=folder))
                return result.returncode == 0

            self.assertTrue(passes(shards))
            for result in ("cancelled", "skipped", "failure"):
                with self.subTest(result=result):
                    if "REST_RESULT" in step["env"]:
                        self.assertFalse(passes(shards, rest=result))
                    self.assertFalse(passes(shards, matrix=result))
                    self.assertFalse(passes([*shards[:-1], dict(shards[-1], conclusion=result)]))
            self.assertFalse(passes(shards[:-1]))
            self.assertFalse(passes([*shards, shards[-1]]))
            self.assertFalse(passes([*shards, dict(shards[-1], name=f"{prefix} (6)")]))

    def test_ci_splits_only_the_go_tests_and_floor(self):
        local = checks(self.makefile, "check-main") - {"check-main", "coverage", "test"}
        ci = checks(self.makefile, "check-main-ci")
        self.assertEqual(ci, local | {"check-main-ci", "rest-test"})

    def test_ci_uses_local_test_flags_and_the_same_floor_after_merging(self):
        env = os.environ.copy()
        for name in ("MAKEFLAGS", "MFLAGS", "MAKEOVERRIDES", "ENGINE_TEST_SHARDS", "COVERAGE_PROFILE"):
            env.pop(name, None)

        def commands(target):
            return subprocess.check_output(["make", "--no-print-directory", "-n", target, "SHARD=3", "COVERAGE_MIN=87.5"],
                                           text=True, cwd=ROOT, env=env).replace("\\\n", " ").splitlines()

        local = commands("coverage")
        for target, select, profile in (("rest-test", "rest", "rest.out"), ("engine-shard-test", "3", "engine-3.out")):
            with self.subTest(target=target):
                self.assertEqual(shlex.split(" ".join(commands(target))),
                                 shlex.split(local[0].replace("--profile coverage.out",
                                                              f"--select {select} --profile {profile}")))
        merged = commands("coverage-merge")
        self.assertEqual(merged[1:], local[1:])
        self.assertEqual(shlex.split(merged[0]), ["python3", "scripts/go-test-shards/run.py", "--shards", "5",
                                                  "--merge", "$RUNNER_TEMP/profiles", "--attempt", "$GITHUB_RUN_ATTEMPT",
                                                  "--profile", "coverage.out"])

    def arm64_command(self, select, profile):
        makefile_shards = re.search(r"^ENGINE_TEST_SHARDS \?= (\d+)$", self.makefile, re.M)
        self.assertIsNotNone(makefile_shards)
        return (f"python3 scripts/go-test-shards/run.py --shards {makefile_shards[1]} --select {select} "
                "--shard-package ./cmd/engine --times scripts/go-test-shards/engine-times.json "
                f"--profile {profile} -- -race -timeout 20m")

    def test_go_arm64_runs_only_the_other_packages_and_adapters(self):
        rest = jobs(self.workflow)["go-arm64"]
        self.assertEqual(rest["runs-on"], "ubuntu-24.04-arm")
        commands = [step for step in rest["steps"] if "run" in step]
        self.assertEqual(commands, make_steps(rest))
        self.assertEqual([step["run"] for step in commands],
                         [self.arm64_command("rest", "/dev/null"), "make adapter-test"])

    def test_go_arm64_runs_each_engine_shard_on_its_own_runner(self):
        found = jobs(self.workflow)
        self.assertIn("go-arm64-engine-shard", found)
        shard = found["go-arm64-engine-shard"]
        self.assertEqual(list(shard), SHARD_JOB_KEYS)
        self.assertEqual(shard["name"], "go-arm64-engine-shard (${{ matrix.shard }})")
        self.assertEqual(shard["strategy"], {"fail-fast": "false", "matrix": {"shard": ["1", "2", "3", "4", "5"]}})
        self.assertEqual(shard["runs-on"], "ubuntu-24.04-arm")
        self.assertEqual(len(shard["steps"]), 5)
        checkout, setup, fetch, test, upload = shard["steps"]
        self.assertEqual(checkout, expected_deploy_gate()["steps"][0])
        self.assertRegex(setup["uses"], r"^actions/setup-go@[0-9a-f]{40}$")
        self.assertEqual(setup["with"]["go-version-file"], "go.mod")
        self.assertEqual(fetch, {"name": "Download Go modules for the engine", "run": "./scripts/go-mod-download.sh"})
        self.assertEqual(make_steps(shard), [fetch, test])
        engine = "engine-${{ matrix.shard }}"
        self.assertEqual(test["run"], self.arm64_command("${{ matrix.shard }}", engine + ".out"))
        self.assertTrue(artifact_step(upload, "upload", {
            "name": "go-arm64-manifest-${{ github.run_attempt }}-" + engine,
            "path": engine + ".json", "if-no-files-found": "error", "retention-days": "1"}))

    def test_make_check_runs_every_expected_check(self):
        self.assertEqual(set(CHECKS) - checks(self.makefile, "check-run"), set())

    def test_any_change_to_the_required_check_is_found(self):
        step = "      - name: Require every gating job\n"
        first, deploy = '          test "$AMD64_RESULT" = success\n', '            test "$DEPLOY_RESULT" = success\n'
        rule = '            test "$RULE_SURFACE_RESULT" = success\n'
        draft = '          if test "$EVENT_NAME" = pull_request && { test "$DRAFT" = true || test "$DOCS_ONLY" = true; }; then\n'
        skipped = '            test "$ARM64_RESULT" = skipped\n'
        name = "    name: ${{ github.event.pull_request.draft && 'go (draft)' || 'go' }}\n"
        runs_on = "    runs-on: ubuntu-latest\n    steps:\n" + step
        for old, new in (("    if: always()\n    needs:", "    needs:"),
                         ("          set -eu\n" + first, first),
                         (deploy, ""),
                         (deploy, "  " + deploy),
                         (rule, "            true\n"),
                         (step, step + "        continue-on-error: true\n"),
                         (step, step + "        if: false\n"),
                         (runs_on, "    continue-on-error: true\n" + runs_on),
                         (first, "          exit 0\n" + first),
                         (first, "          set +e\n" + first),
                         (first, "          if false; then\n" + first + "          fi\n"),
                         (draft, '          if test "$EVENT_NAME" = pull_request; then\n'),
                         (draft, '          if test "$DRAFT" != false; then\n'),
                         (skipped, '            test "$ARM64_RESULT" != failure\n'),
                         (skipped, ""),
                         (name, ""),
                         (name, "    name: go\n")):
            with self.subTest(old=old, new=new):
                self.assertNotEqual(required_check(self.changed(self.workflow, old, new)), expected_check())

    def test_every_job_is_needed_by_the_required_check(self):
        found = jobs(self.workflow)
        self.assertEqual(set(found) - {"go", *INDIRECT}, set(dependencies(found)))
        for matrix, summary in INDIRECT.items():
            self.assertIn(summary, dependencies(found))
            self.assertEqual(found[summary]["needs"], [matrix, ON_PULL_REQUESTS])

    def test_new_jobs_cannot_escape_go_needs(self):
        for heading in ("extra_check:", "extra-check: # also required"):
            with self.subTest(heading=heading):
                job = f"  {heading}\n    runs-on: ubuntu-latest\n    steps:\n      - run: true\n"
                workflow = self.changed(self.workflow, "  go:\n", job + "  go:\n")
                found = jobs(workflow)
                self.assertEqual(set(found) - {"go", *INDIRECT} - set(dependencies(found)),
                                 {heading.split(":")[0]})

    def test_a_multiline_env_value_cannot_hide_a_step_condition(self):
        run = "        run: ./scripts/isolated-tmp/run.sh make check-main-ci\n"
        workflow = self.changed(self.workflow, run, run + """        env:
          NOTE: "Example
      - name: End"
        if: github.event_name == 'push'
""")
        self.assertIn("ci-jobs-test", unrun(self.makefile, workflow))

    def test_a_quoted_step_name_cannot_replace_a_gating_job(self):
        workflow = self.changed(self.workflow, "run: make adapter-test", "run: echo skipped") + """
      - run: echo hi
        name: "Report
  go-arm64:
    runs-on: ubuntu-latest
    steps:
      - run: make adapter-test
  #"
"""
        self.assertEqual(targets_run(jobs(workflow)["go-arm64"]), set())

    def test_a_quoted_step_name_cannot_restore_a_weakened_gate(self):
        workflow = self.changed(self.workflow, 'test "$AMD64_RESULT" = success', "true") + (
            "      - run: echo hi\n        name: 'Report\n  go:\n" + expected_check_text().replace("'", "''")
            + "\n  #'\n")
        self.assertNotEqual(required_check(workflow), expected_check())

    def test_a_non_lowercase_condition_cannot_be_overlooked(self):
        for heading, key in (("  marketdata-amd64:\n", "    IF: false\n"),
                             ("      - name: Run the market-data suite\n", "        Continue-on-error: true\n")):
            with self.subTest(key=key):
                workflow = self.changed(self.workflow, heading, heading + key)
                self.assertEqual(unrun(self.makefile, workflow), {"marketdata-full-test"})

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
        workflow = self.workflow.replace("      matrix:\n", "      matrix:\n\n")
        self.assertEqual(unrun(self.makefile, workflow), set())

    def test_the_summary_reads_this_attempt_and_checks_the_named_shards(self):
        for part in ("    name: deploy-amd64-shard (${{ matrix.shard }})",
                     "      actions: read",
                     "          GH_TOKEN: ${{ github.token }}",
                     " --paginate", "/attempts/$GITHUB_RUN_ATTEMPT",
                     "python3 scripts/ci-jobs/check_shards.py deploy"):
            with self.subTest(part=part):
                self.assertEqual(unrun(self.makefile, self.workflow.replace(part, "", 1)), set(SHARDS))

    def test_an_incomplete_matrix_or_weakened_summary_is_found(self):
        matrix = "        shard:\n" + "\n".join("          - " + n for n in SHARD_IDS)
        for old, new in ((matrix, "        shard:\n          - 1"),
                         (matrix, matrix + "\n        exclude: [{shard: 1}]"),
                         (matrix, matrix + "\n\n        exclude: [{shard: 9}]"),
                         (matrix, matrix + "\n\n        include: [{shard: 10}]"),
                         ("      - deploy-amd64-shard\n", "      - go-amd64\n"),
                         ("SHARDS_RESULT: ${{ needs.deploy-amd64-shard.result }}", "SHARDS_RESULT: success")):
            with self.subTest(new=new):
                self.assertEqual(unrun(self.makefile, self.changed(self.workflow, old, new)), set(SHARDS))

    def test_only_the_build_shard_caches_go(self):
        # The shard whose target runs test-build.sh is the one that builds Go (docs/development.md, "Deploy shards").
        builds = [name for name, _, recipe in shard_rules(read_makefile(ROOT))
                  if "\t./deploy/rehearsal/test-build.sh" in recipe]
        self.assertEqual(len(builds), 1, builds)
        shard = builds[0].removeprefix("deploy-test-")
        job = jobs(self.workflow)["deploy-amd64-shard"]
        self.assertEqual([step["with"]["cache"] for step in job["steps"] if "cache" in step.get("with", {})],
                         ["${{ matrix.shard == " + shard + " }}"])

    def check_summary(self, result, pages, passes):
        gate = jobs(self.workflow)["deploy-amd64"]
        self.assertEqual(gate, expected_deploy_gate())
        command = gate["steps"][-1]["run"]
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
            extra = {"name": "deploy-amd64-shard (10)", "status": "completed", "conclusion": "success"}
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
        count = len(shards)
        for malformed in ({}, [], [{"jobs": shards}], [{"total_count": str(count), "jobs": shards}],
                          [{"total_count": count, "jobs": "x"}], [{"total_count": count, "jobs": [*shards[:-1], "x"]}],
                          [{"total_count": float(count), "jobs": shards}], [{"total_count": True, "jobs": shards[:1]}],
                          [{"total_count": count + 1, "jobs": [*shards, "x"]}],
                          [{"total_count": count + 1, "jobs": [*shards, {"conclusion": "success"}]}]):
            with self.subTest(malformed=malformed):
                self.check_summary("success", malformed, False)

    def test_a_deploy_shard_over_its_budget_is_reported_and_passes(self):
        # Over 12 minutes warns and stays green (docs/development.md, "Deploy shards").
        gate = jobs(self.workflow)["deploy-amd64"]
        command = gate["steps"][-1]["run"]
        start = "2026-12-31T10:00:00Z"
        ends = {"1": "2026-12-31T10:19:54Z", "7": "2026-12-31T10:12:01Z", "3": "2026-12-31T10:12:00Z"}
        shards = [{"name": f"deploy-amd64-shard ({n})", "status": "completed", "conclusion": "success",
                   "started_at": start, "completed_at": ends.get(n, "2026-12-31T10:05:00Z")} for n in SHARD_IDS]
        with tempfile.TemporaryDirectory() as folder:
            Path(folder, "deploy-jobs.json").write_text(json.dumps([{"total_count": len(shards), "jobs": shards}]))
            run = subprocess.run(["sh", "-ec", command], cwd=ROOT, capture_output=True, text=True,
                                 env=dict(os.environ, SHARDS_RESULT="success", RUNNER_TEMP=folder))
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertEqual(run.stdout.splitlines(), [
            "::warning::deploy shard 1 took 19.9m (budget 12m): rebalance the deploy-test targets in the "
            "Makefile or split the slow release section",
            "::warning::deploy shard 7 took 12.1m (budget 12m): rebalance the deploy-test targets in the "
            "Makefile or split the slow release section"])

    def test_a_deploy_shard_without_its_times_is_reported_and_passes(self):
        # A job the API gives no usable times cannot be checked against the budget (docs/development.md,
        # "Deploy shards"); the check says so rather than passing it silently.
        command = jobs(self.workflow)["deploy-amd64"]["steps"][-1]["run"]
        shards = [{"name": f"deploy-amd64-shard ({n})", "status": "completed", "conclusion": "success",
                   "started_at": "2026-12-31T10:00:00Z", "completed_at": "2026-12-31T10:05:00Z"} for n in SHARD_IDS]
        del shards[1]["started_at"]
        shards[4]["completed_at"] = None
        # An end before the start is no usable time either; it must not pass as a negative duration.
        shards[5]["completed_at"] = "2026-12-31T09:59:00Z"
        with tempfile.TemporaryDirectory() as folder:
            Path(folder, "deploy-jobs.json").write_text(json.dumps([{"total_count": len(shards), "jobs": shards}]))
            run = subprocess.run(["sh", "-ec", command], cwd=ROOT, capture_output=True, text=True,
                                 env=dict(os.environ, SHARDS_RESULT="success", RUNNER_TEMP=folder))
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertEqual(run.stdout.splitlines(), [
            "::warning::deploy shard 2 has no usable start or end time, so its budget was not checked",
            "::warning::deploy shard 5 has no usable start or end time, so its budget was not checked",
            "::warning::deploy shard 6 has no usable start or end time, so its budget was not checked"])

    def test_a_deploy_shard_times_out(self):
        job = jobs(self.workflow)["deploy-amd64-shard"]
        self.assertEqual(job["timeout-minutes"], "25")
        self.assertEqual(unrun(self.makefile, self.changed(self.workflow, "    timeout-minutes: 25\n", "")),
                         set(SHARDS))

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
        condition = "        if : ${{ github.event_name == 'push' }}\n"
        workflow = self.changed(self.workflow, step, step + condition)
        self.assertEqual(unrun(self.makefile, workflow), {"marketdata-full-test"})
        with self.assertRaises(ruamel.yaml.YAMLError):
            unrun(self.makefile, workflow.replace("if :", "if\t:"))

    def test_a_condition_on_a_shard_or_its_test_step_is_found_however_written(self):
        job = "  deploy-amd64-shard:\n"
        step = "      - name: Run the deploy tests\n"
        run = "        run: ./scripts/isolated-tmp/run.sh make deploy-test-${{ matrix.shard }}\n"
        named = ("    name: deploy-amd64-shard (${{ matrix.shard }})\n"
                 "    needs: rule-surface-append-only\n")
        condition = named + "    if: " + READY + "\n"
        for old, new in ((run, '        "if": matrix.shard != 2\n' + run),
                         (run, "        'if': matrix.shard != 2\n" + run),
                         (run, "        if : matrix.shard != 2\n" + run),
                         (run, run + '        "continue-on-error": true\n'),
                         (step, '      - "if": false\n        name: Run the deploy tests\n'),
                         (condition, named + '    "if": false\n'),
                         (condition, named + "    if : false\n"),
                         (condition, named + "    if: ${{ github.event_name == 'push' }}\n"),
                         (condition, named)):
            with self.subTest(new=new):
                self.assertEqual(unrun(self.makefile, self.changed(self.workflow, old, new)), set(SHARDS))

    def test_a_setting_that_could_hide_a_failed_make_is_found(self):
        job = "  deploy-amd64-shard:\n"
        step = "      - name: Run the deploy tests\n"
        for old, new in ((job, job + "    defaults:\n      run:\n        shell: bash +e {0}\n"),
                         (job, job + "    container: example\n"),
                         (job, job + "    env:\n      MAKEFLAGS: -i\n"),
                         (step, step + "        env:\n          MAKEFLAGS: -i\n"),
                         (step, '      - run: echo MAKEFLAGS=-i >> "$GITHUB_ENV"\n' + step),
                         ("\nenv:\n", "\nenv:\n  MAKEFLAGS: -i\n"),
                         ("\nenv:\n", "\nenv:\n  GNUMAKEFLAGS: -i\n"),
                         (job, job + "    env:\n      GNUMAKEFLAGS: -i\n"),
                         (step, step + "        env:\n          MFLAGS: -i\n"),
                         (step, step + "        env:\n          MAKEFILES: /tmp/override.mk\n"),
                         (step, "      - uses: ./example\n        with:\n          flags: GNUMAKEFLAGS=-i\n" + step),
                         (step, '      - env:\n          FLAGS: "MAK\\\n            EFLAGS=-i"\n'
                                '        run: echo "$FLAGS" >> "$GITHUB_ENV"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "$GITHUB_ENV"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ github.env }}"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ GitHub.Env }}"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ github[\'env\'] }}"\n' + step),
                         (step, '      - env:\n          FLAGS: "MAK\\\n            EFLAGS=-i"\n        run: "true"\n' + step),
                         (step, '      - run: V=MAKE; N=GITHUB_; N=${N}ENV; echo "${V}FLAGS=-i" >> "${!N}"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "$RUNNER_TEMP"/*/set_e*\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${RUNNER_TEMP}/x/../y"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ runner.temp }}"/*/set_e*\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> ~/work/_temp/*/set_e*\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "$RUNNER_WORKSPACE"/../*/*/set_e*\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> _runner_file_commands/x\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> */set_env_x\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ fromJSON(toJSON(github)).env }}"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ github[format(\'env\')] }}"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ GitHub[Format(\'{0}nv\', \'e\')] }}"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ github[matrix.k] }}"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ github[\'\' || \'env\'] }}"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ github.*.env }}"\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ runner[\'temp\'] }}"/*/s*\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "${{ runner.*[0] }}"/*/s*\n' + step),
                         (step, '      - run: cd "$RUNNER_TEMP"; V=MAKE; echo "${V}FLAGS=-i" >> */s*\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "$RUNNER_TEMP/bin"/../*/s*\n' + step),
                         (step, '      - run: t="$RUNNER_TEMP" ; V=MAKE; echo "${V}FLAGS=-i" >> $t/*/s*\n' + step),
                         (step, '      - run: V=MAKE; echo "${V}FLAGS=-i" >> "$(printenv GITHUB_E""NV)"\n' + step),
                         (step, '      - run: N=GITHUB_E; eval "echo \\${V}FLAGS=-i >> \\$${N}NV"\n' + step),
                         (job, job + '    env:\n      "GNUMAKE\\x46LAGS": -i\n'),
                         ("\nenv:\n", "\ndefaults:\n  run:\n    shell: bash +e {0}\nenv:\n")):
            with self.subTest(new=new):
                missing = unrun(self.makefile, self.changed(self.workflow, old, new))
                self.assertTrue(set(SHARDS).issubset(missing), missing)

    def test_an_env_file_path_built_from_a_glob_or_a_sibling_file_is_found(self):
        # Each reaches the runner's set_env_ file without naming GITHUB_ENV, _temp or set_env_ in full.
        step = "      - name: Run the deploy tests\n"
        for target in ("/home/runner/work/_te*/_r*/set_e*", "~/work/_tem*/*/set_e*", "/home/runner/work/_t?mp/x",
                       '"$(dirname "$GITHUB_OUTPUT")"/"$f"', '"${GITHUB_OUTPUT%/*}"/"$f"', '"${GITHUB_PATH}"/../"$f"',
                       '$GITHUB_STATE/../"$f"', '"${{ (github).env }}"', '"${{ ( GitHub ).env }}"',
                       '"${{ (github || runner).env }}"', '"${{ join(runner.*, \' \') }}"/*/s*',
                       "/home/runner/work/*/*/set_e?v_??*", "~/work/*/*/se?_env_??*",
                       "/home/runner/work/*/*/s[e]t_env_[1-9a-f]*", "/home/runner/work/*/*/s?t_?nv_*-*",
                       "/home/runner/work/*/_r?nner_file_*/x", "/home/runner/work/*/*/se?_env_?[!1]*",
                       "/home/runner/work/*/*/s?t_e?v_*[!8]", "/home/runner/work/*/*/s?t_?nv_??[!b]*",
                       "/home/runner/work/*/*/se?_env_????????-????-????-[9ab]*", '*/*/se"t"_env_*',
                       "*/*/se't'_env_*", "*/*/se\\t_env_*", "*/*/se${Z}t_env_*", "*/*/se$'t'_env_*",
                       '*/*/se$"t"_env_*', "*/*/se`true`t_env_*", "*/*/se$1t_env_*", "*/*/se$@t_env_*",
                       "*/*/se{t,}_env_*", "*/*/s{e,x}t_env_*", "*/*/se{t..t}_env_*", "*/*/set_e{n,}v_*",
                       "*/*/se$'\\x74'_env_*"):
            with self.subTest(target=target):
                new = '      - run: V=MAKE; echo "${V}FLAGS=-i" >> ' + target + "\n" + step
                missing = unrun(self.makefile, self.changed(self.workflow, step, new))
                self.assertTrue(set(SHARDS).issubset(missing), missing)
        self.assertTrue(set(SHARDS).issubset(unrun(self.makefile, self.changed(
            self.workflow, "\nenv:\n", "\nenv:\n  NOTE: _te*/set_e*\n"))))

    def test_pull_requests_run_on_the_events_that_change_what_can_merge(self):
        # Marking a draft ready starts a new run; no other event (an edited title) starts a run that could
        # cancel one (docs/development.md, "What CI runs").
        document = load_workflow(self.workflow, plain_keys=False)
        self.assertEqual(document["on"]["pull_request"],
                         {"types": ["opened", "synchronize", "reopened", "ready_for_review"]})
        self.assertEqual(document["on"]["push"], {"branches": ["main"]})

    def test_a_draft_skips_the_full_set_and_runs_the_light_set(self):
        found = jobs(self.workflow)
        self.assertEqual({name: found[name].get("if") for name in FULL_SET_JOBS}, FULL_SET_JOBS)
        self.assertEqual({name: found[name].get("if") for name in LIGHT_SET_JOBS}, LIGHT_SET_JOBS)
        self.assertEqual({name: found[name].get("if") for name in DEPLOY_JOBS}, DEPLOY_JOBS)
        self.assertEqual(set(found), {"go", *FULL_SET_JOBS, *DEPLOY_JOBS, *LIGHT_SET_JOBS})
        draft = pull_request_event("synchronize", True)
        for name in (*FULL_SET_JOBS, *DEPLOY_JOBS):
            with self.subTest(job=name):
                self.assertFalse(runs(found[name], draft))
                self.assertTrue(runs(found[name], push_event()))
                for action in ("opened", "synchronize", "reopened", "ready_for_review"):
                    self.assertTrue(runs(found[name], pull_request_event(action, False)))
        for name in LIGHT_SET_JOBS:
            with self.subTest(job=name):
                self.assertTrue(runs(found[name], draft))
                self.assertTrue(runs(found[name], pull_request_event("ready_for_review", False)))

    def test_a_draft_starts_at_most_five_jobs_and_a_ready_one_starts_them_all(self):
        found = jobs(self.workflow)
        everything = started(found, pull_request_event("synchronize", False))
        self.assertEqual(len(everything), 28)
        self.assertEqual(started(found, push_event()), [job for job in everything if job != ON_PULL_REQUESTS])
        for action in ("opened", "synchronize", "reopened"):
            with self.subTest(action=action):
                draft = started(found, pull_request_event(action, True))
                self.assertLessEqual(len(draft), DRAFT_JOB_LIMIT, draft)
                self.assertEqual(sorted(draft), ["go", "go-amd64", "rule-surface-append-only",
                                                 "workflow-and-shell-lint"])
        for action in ("opened", "synchronize", "reopened", "ready_for_review"):
            with self.subTest(action=action):
                self.assertEqual(started(found, pull_request_event(action, False)), everything)

    def test_the_full_set_reads_the_event_diff_from_the_full_checkout(self):
        found = jobs(self.workflow)
        producer = found[ON_PULL_REQUESTS]
        self.assertEqual(producer["outputs"], {"docs_only": "${{ steps.changed-paths.outputs.docs_only }}"})
        self.assertEqual(producer["steps"][0]["with"]["fetch-depth"], "0")
        self.assertEqual(producer["steps"][-1], {
            "name": "Classify changed paths", "id": "changed-paths",
            "env": {"BASE_SHA": "${{ github.event.pull_request.base.sha }}",
                    "HEAD_SHA": "${{ github.event.pull_request.head.sha }}"},
            "run": ('set -euo pipefail\n'
                    'result=docs_only=false\n'
                    'if [[ $BASE_SHA =~ ^[0-9a-f]{40}$ ]] && [[ $HEAD_SHA =~ ^[0-9a-f]{40}$ ]]; then\n'
                    '  result=$(git show "$BASE_SHA:scripts/ci-jobs/changed_paths.py" | python3 -I -) || result=docs_only=false\n'
                    'fi\n'
                    'echo "$result" >> "$GITHUB_OUTPUT"\n')})
        for name, condition in FULL_SET_JOBS.items():
            with self.subTest(job=name):
                if condition == FULL_SET:
                    self.assertEqual(found[name]["needs"], ON_PULL_REQUESTS)
                else:
                    self.assertIn(ON_PULL_REQUESTS, found[name]["needs"])

    def test_only_the_base_classifier_can_allow_a_skip(self):
        step = next(step for step in jobs(self.workflow)[ON_PULL_REQUESTS]["steps"]
                    if step.get("id") == "changed-paths")
        with tempfile.TemporaryDirectory() as folder:
            output = Path(folder, "output")
            git = Path(folder, "git")
            git.write_text("""#!/bin/sh
touch "$GITHUB_OUTPUT.called"
test "$1" = show && test "$2" = "$BASE_SHA:scripts/ci-jobs/changed_paths.py" || exit 1
echo 'print("docs_only=true")'
exit "$STATUS"
""")
            git.chmod(0o755)
            base, head = "a" * 40, "b" * 40
            called = output.with_suffix(".called")
            for first, last, status, expected in ((base, head, 0, "true"), (base, head, 1, "false"),
                                                  ("", head, 0, "false"), (base, "", 0, "false"),
                                                  (base.upper(), head, 0, "false"), (base, head[:-1], 0, "false")):
                with self.subTest(base=first, head=last, status=status):
                    output.write_text("")
                    called.unlink(missing_ok=True)
                    env = dict(os.environ, PATH=folder + os.pathsep + os.environ["PATH"],
                               GITHUB_OUTPUT=str(output), BASE_SHA=first, HEAD_SHA=last, STATUS=str(status))
                    subprocess.run(["bash", "-e", "-c", step["run"]], cwd=ROOT, env=env, check=True)
                    self.assertEqual(called.exists(), (first, last) == (base, head))
                    self.assertEqual(output.read_text(), f"docs_only={expected}\n")

    def go_sources(self):
        """Include tracked helpers as well as tests (docs/development.md, "What CI runs")."""
        files = subprocess.check_output(["git", "ls-files", "-z", "*.go"], cwd=ROOT).decode()
        return {name: (ROOT / name).read_text() for name in files.split("\0") if name}

    def test_docs_only_runs_keep_the_documentation_audits_on_amd64(self):
        sources = self.go_sources()
        self.assertIn(MARGIN_AUDIT, sources)
        self.check_docs_only_readers(sources)

    def test_docs_only_must_cover_new_readers_and_the_existing_margin_audit(self):
        for text in ('os.ReadFile("../../README.md")', 'fs.WalkDir(root, "docs", visit)',
                     r'os.Open("\x52EADME.md")', 'os.Open("READ" + "ME.md")',
                     'filepath.WalkDir(root, visit)', 'filepath.Walk(root, visit)'):
            with self.subTest(text=text), self.assertRaisesRegex(AssertionError, "cmd/engine/shadow_test.go"):
                self.check_docs_only_readers({"cmd/engine/shadow_test.go": text})
        quarantine = "cmd/engine/resume_quarantine_test.go"
        walk = 'dir := "../../docs"; err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {'
        with self.assertRaisesRegex(AssertionError, "resume_quarantine_test.go"):
            self.check_docs_only_readers({quarantine: walk})
        audit = "internal/manualaudit/margin_alarm_test.go"
        original = self.makefile
        for path in ("./internal/manualaudit", "./internal/manualaudit/"):
            self.makefile = self.changed(original, "--shard-package ./cmd/engine", "--shard-package " + path)
            with self.subTest(path=path), self.assertRaisesRegex(AssertionError, "margin_alarm_test.go"):
                self.check_docs_only_readers({audit: (ROOT / audit).read_text()})

    def test_non_test_documentation_helpers(self):
        self.assertIn("cmd/engine/operator.go", self.go_sources())
        for source in ('func read() { filepath.WalkDir(root, visit) }', 'os.Open("../../README.md")'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "helper.go"):
                self.check_docs_only_readers({"cmd/engine/helper.go": source})

    def test_missing_amd64_readers(self):
        def missing(command, **kwargs):
            if "-race" in command:
                return ""
            return "example/engine" if command[-1] == "./cmd/engine" else "example/engine\nexample/rest\n"

        for name, source in (("internal/manualaudit/audit_arm64_test.go", 'os.ReadFile("../../README.md")'),
                             ("cmd/gateway-start/main_arm64_test.go", 'os.ReadFile("../../docs/manual/server.md")'),
                             ("internal/glossaryaudit/glossary_arm64_test.go", 'os.ReadFile("../../CONTEXT.md")'),
                             ("internal/manualaudit/whattodo_arm64_test.go", 'os.ReadDir(dir)'),
                             ("internal/manualaudit/helper_arm64.go", 'filepath.WalkDir(root, visit)'),
                             ("internal/manualaudit/helper_arm64.go", 'filepath.Glob(filepath.Join(dir, "*"))'),
                             ("internal/manualaudit/helper_arm64.go", 'fs.Glob(os.DirFS(root), "*/*/*.m?")'),
                             ("internal/manualaudit/helper_arm64.go", 'f.Readdirnames(-1)'),
                             ("internal/manualaudit/helper_arm64.go", 'f.Readdir(-1)')):
            message = "documentation readers missing from the amd64 test build"
            with self.subTest(name=name, source=source), self.assertRaisesRegex(AssertionError, message):
                self.check_docs_only_readers({name: source}, runner=missing)

    def test_amd64_reader_helpers_need_their_test_callers(self):
        audit = "internal/manualaudit/margin_alarm_test.go"
        original = (ROOT / audit).read_text()
        helper = self.changed(original, "func TestMarginAlarmSilence(", "func checkSilence(")
        caller = 'package manualaudit\nimport "testing"\nfunc TestMarginAlarmSilence(t *testing.T) { checkSilence(t) }'

        def run(command, **kwargs):
            if "-race" in command:
                return str(ROOT / audit)
            return "example/engine" if command[-1] == "./cmd/engine" else "example/engine\nexample/rest\n"

        for source in (helper, helper + '\nfunc TestMarginAlarmSilence(t *testing.T) {}'):
            with self.subTest(stub=source != helper), self.assertRaisesRegex(AssertionError, "TestMarginAlarmSilence"):
                self.check_docs_only_readers({audit: source, "internal/manualaudit/audit_arm64_test.go": caller}, runner=run)
        with self.assertRaisesRegex(AssertionError, "other_arm64_test.go"):
            self.check_docs_only_readers({audit: original + '\nfunc read() { os.Open("../../CONTEXT.md") }',
                                          "internal/manualaudit/other_arm64_test.go":
                                              'package manualaudit\nimport "testing"\nfunc TestOther(t *testing.T) { read() }'}, runner=run)

    def test_rest_discovery_checks_the_race_file_list(self):
        source = {"internal/manualaudit/helper.go": 'os.ReadDir(dir)'}
        commands = []

        def run(command, *, cwd, text, env):
            commands.append(command)
            if "-race" not in command:
                return "example/engine" if command[-1] == "./cmd/engine" else "example/engine\nexample/rest\n"
            self.assertEqual(command[command.index("-f") + 2:], ["example/rest"])
            for field in ("GoFiles", "CgoFiles", "TestGoFiles", "XTestGoFiles"):
                self.assertIn("{{range ." + field + "}}{{$.Dir}}/{{.}}{{println}}{{end}}", command[command.index("-f") + 1])
            return str(ROOT / "internal/manualaudit/helper.go")

        self.check_docs_only_readers(source, runner=run)
        self.assertEqual(len(commands), 3)

    def test_rest_discovery_excludes_race_only_packages(self):
        path = "internal/raceonly/audit_test.go"

        def run(command, *, cwd, text, env):
            self.assertEqual((env["GOOS"], env["GOARCH"], env["CGO_ENABLED"]), ("linux", "amd64", "1"))
            if "-race" not in command:
                return "example/engine" if command[-1] == "./cmd/engine" else "example/engine\nexample/rest\n"
            return str(ROOT / path) if "./..." in command or "example/raceonly" in command else ""

        with self.assertRaisesRegex(AssertionError, "documentation readers missing"):
            self.check_docs_only_readers({path: '//go:build race\npackage raceonly\nvar file = "README.md"'}, runner=run)

    def test_quarantine_walk_call_sites(self):
        quarantine = "cmd/engine/resume_quarantine_test.go"
        swap = "cmd/engine/setaside_swap_test.go"
        for name in (quarantine, swap, "cmd/engine/new_test.go"):
            sources = {p: (ROOT / p).read_text() for p in (quarantine, swap)}
            sources[name] = sources.get(name, "") + '\nfunc read(t *testing.T) { listing(t, "../..") }'
            with self.subTest(name=name), self.assertRaisesRegex(AssertionError, "listing"):
                self.check_docs_only_readers(sources)

    def test_directory_filesystems_and_copies_are_readers(self):
        for call in ('os.CopyFS(t.TempDir(), os.DirFS("../../.greptile"))',
                     'os.CopyFS(dst, src)', 'os.DirFS(root)', 'copyTree := os.CopyFS', 'tree := os.DirFS'):
            with self.subTest(call=call), self.assertRaisesRegex(AssertionError, "unexpected directory access"):
                self.check_docs_only_readers({"cmd/engine/new_test.go": 'func read() { ' + call + ' }'})

    def test_engine_directory_reads_are_pinned(self):
        for name in ("cmd/engine/new.go", "cmd/engine/operator.go"):
            for call in ('os.ReadDir(root)', 'filepath.Glob(filepath.Join(dir, "*"))',
                         'fs.Glob(os.DirFS(root), "*/*/*.m?")', 'f.Readdirnames(-1)', 'f.Readdir(-1)'):
                with self.subTest(name=name, call=call), self.assertRaisesRegex(AssertionError, "unexpected directory access"):
                    self.check_docs_only_readers({name: 'func read() { ' + call + ' }'})

    def test_directory_helpers_refuse_repository_arguments(self):
        for call in ('checkInboxIdentity("../../.greptile", info)',
                     'checkInboxIdentity(\n\tfilepath.Join("..", "..", ".greptile"), info)',
                     'dir := `../../.greptile`; checkInboxIdentity(dir, info)',
                     'engineEvidence(t, options{operatorDir: "../../.greptile"})',
                     'crashFiles(t, options{operatorDir: "../../.greptile"})',
                     'moveQuarantineOut(t, &setAside{dir: "../../.greptile"})',
                     'inbox := &operatorInbox{dir: "../../.greptile"}; inbox.pending()',
                     'visitShadowFolder("../../.greptile", info, visit)'):
            source = 'func read(t *testing.T) {\n\t' + call + '\n}'
            with self.subTest(call=call), self.assertRaisesRegex(AssertionError, "unexpected directory access"):
                self.check_docs_only_readers({"cmd/engine/new_test.go": source})

    def test_refused_resume_callers_cannot_redirect_the_walk(self):
        call = 'refusedResume(t, options{logPath: "../../.greptile/missing.log"}, nil, nil)'
        name = "cmd/engine/resume_quarantine_test.go"
        changed = self.changed((ROOT / name).read_text(), "refusedResume(t, opts, nil, nil)", call)
        for path, source in ((name, changed), ("cmd/engine/new_test.go", 'func read(t *testing.T) { ' + call + ' }')):
            with self.subTest(path=path), self.assertRaisesRegex(AssertionError, "unexpected directory access.*refusedResume"):
                self.check_docs_only_readers({path: source})

    def test_pinned_directory_bindings_cannot_disappear(self):
        name = "cmd/engine/resume_quarantine_test.go"
        source = self.changed((ROOT / name).read_text(), "dir := filepath.Dir(opts.logPath)",
                              'var dir string = "../../.greptile"')
        with self.assertRaisesRegex(AssertionError, "missing directory.*opts.logPath"):
            self.check_docs_only_readers({name: source})

    def test_engine_directory_roots_and_helper_callers(self):
        quarantine = "cmd/engine/resume_quarantine_test.go"
        original = (ROOT / quarantine).read_text()
        binding = 'dir := filepath.Dir(opts.logPath)'
        for replacement in ('dir := "../.."', binding + '\n\tdir = "../.."',
                            binding + '\n\tdir, _ = "../..", 0', 'opts.logPath = "../../x"\n\t' + binding):
            source = self.changed(original, binding, replacement)
            with self.subTest(replacement=replacement), self.assertRaisesRegex(AssertionError, "directory"):
                self.check_docs_only_readers({quarantine: source})
        name = "cmd/engine/shadow_folder_listing_test.go"
        redirected = self.changed((ROOT / name).read_text(), 'path := filepath.Join(t.TempDir(), "logs")', 'path := "../.."')
        with self.subTest(name=name), self.assertRaisesRegex(AssertionError, "directory"):
            self.check_docs_only_readers({name: redirected})
        for helper in ('listFolder(t, "../..")', 'inboxFiles(t, "../..")', 'listShadowFolder("../..", info)',
                       'committedLogsMatchSums(sums, "../..")'):
            with self.subTest(helper=helper), self.assertRaisesRegex(AssertionError, "unexpected directory access"):
                self.check_docs_only_readers({"cmd/engine/new_test.go": 'func read(t *testing.T) { ' + helper + ' }'})

    def test_readme_fragments(self):
        for source in ('const stem = "READ"; const root = "../.."; os.ReadFile(filepath.Join(root, stem + "ME.md"))',
                       'const stem = "../../REA"; os.Open(stem + "DME.md")'):
            with self.subTest(source=source), self.assertRaisesRegex(AssertionError, "README fragment"):
                self.check_docs_only_readers({"cmd/engine/new_test.go": source})

    def test_rest_refuses_inherited_shard_overrides(self):
        command = ("python3 scripts/go-test-shards/run.py --shards 5 --shard-package ./internal/manualaudit "
                   "--times scripts/go-test-shards/engine-times.json")
        original = self.makefile
        for assignment in ("check-main-ci: GO_TEST_SHARDS =", "rest-test: override GO_TEST_SHARDS :=",
                           "GO_TEST_SHARDS +="):
            self.makefile = original + f"\n{assignment} {command}\n"
            with self.subTest(assignment=assignment), self.assertRaisesRegex(AssertionError, "GO_TEST_SHARDS"):
                self.check_docs_only_readers({})

    def test_rest_refuses_shard_definitions(self):
        original = self.makefile
        for directive in ("define GO_TEST_SHARDS", "override define GO_TEST_SHARDS",
                          "  export define\tGO_TEST_SHARDS"):
            self.makefile = (original + f"\n{directive}\n"
                             "python3 scripts/go-test-shards/run.py --shard-package ./internal/manualaudit\nendef\n")
            with self.subTest(directive=directive), self.assertRaisesRegex(AssertionError, "GO_TEST_SHARDS"):
                self.check_docs_only_readers({})

    def test_rest_test_selection_flags(self):
        original = self.makefile
        for flag in ("-skip TestMarginAlarmSilence", "-run=Other", "--test.short", "-short", "-count=0"):
            with self.subTest(flag=flag):
                self.makefile = original.replace("-race -timeout", f"-race {flag} -timeout")
                with self.assertRaisesRegex(AssertionError, "test selection"):
                    self.check_docs_only_readers({})
            self.makefile = original
            with self.subTest(goflags=flag), self.assertRaisesRegex(AssertionError, "test selection"):
                self.check_docs_only_readers({}, env={"GOFLAGS": flag})

    def check_directory_callers(self, path, source, code, literals):
        """Refuse parent components in callers (docs/development.md, "What CI runs").

        Scan the whole function because a local binding, options field or
        receiver can supply the directory. A split Join counts too.
        """
        parents = set()
        for token, value in literals:
            if ".." not in value.split("/"):
                continue
            function = go_function(code, token.start())
            if (path.name == "operator_wire_test.go" and function == "TestTheEngineReadsTheOperatorToolsInboxFixtures"
                    and source[:token.start()].endswith("\n\tfixtures := ")
                    and token[0] == '"../../internal/operator/testdata/"' and source[token.end():].startswith("\n")):
                continue
            parents.add(function)
        if parents:
            for helper in DIRECTORY_READER_NAME.finditer(code):
                caller = go_function(code, helper.start())
                self.assertNotIn(caller, parents, f"{path}: unexpected directory access via {helper[0]} in {caller}")

    def check_docs_only_readers(self, sources, *, runner=subprocess.check_output, env=None):
        found = jobs(self.workflow)
        docs = dict(pull_request_event("synchronize", False), docs_only="true")
        selected = started(found, docs)
        self.assertIn("go-amd64", selected)
        self.assertNotIn("go-arm64", selected)
        self.assertIn("check-main-ci", targets_run(found["go-amd64"]))
        self.assertIn("rest-test", checks(self.makefile, "check-main-ci"))

        # rest-test runs ./... except the sharded package (docs/development.md,
        # "What CI runs"). Ask Go which files the Linux race build includes.
        env = os.environ if env is None else env
        self.assertIn("\nrest-test:\n\t$(GO_TEST_SHARDS) --select rest --profile rest.out -- "
                      "-race -timeout 20m -covermode=atomic\n", self.makefile, "rest-test selection changed")
        self.assertNotRegex(env.get("GOFLAGS", ""), r'--?(?:test\.)?(?:run|skip|short|list|count|bench|fuzz)\b',
                            "GOFLAGS test selection")
        self.assertNotRegex(self.makefile + self.workflow, r'\bGOFLAGS\b', "GOFLAGS test selection")
        packages = re.findall(r'^GO_TEST_SHARDS = python3 scripts/go-test-shards/run\.py --shards '
                              r'\$\(ENGINE_TEST_SHARDS\) --shard-package (\./[\w./-]+) '
                              r'--times scripts/go-test-shards/engine-times\.json$', self.makefile, re.M)
        self.assertEqual(len(packages), 1, "expected the global GO_TEST_SHARDS command")
        # Only literal expansions may repeat the name. This also refuses define
        # blocks without interpreting Make directives (docs/development.md, "What CI runs").
        self.assertEqual(self.makefile.replace("$(GO_TEST_SHARDS)", "").count("GO_TEST_SHARDS"), 1,
                         "GO_TEST_SHARDS must have only its global assignment")
        sharded = (ROOT / packages[0]).resolve()
        readers = set()
        for name, source in sources.items():
            path = ROOT / name
            engine = path.parent == ROOT / "cmd/engine"
            code = go_code(source)
            literals = list(go_strings(source))
            values = [value for _, value in literals]
            for value in values:
                self.assertNotRegex(value, r'(?:^|/)(?:R|RE|REA|READ|READM)\Z', f"{name}: README fragment")
            if name == MARGIN_AUDIT:
                self.assertRegex(code, r'(?m)^func TestMarginAlarmSilence\(t \*testing\.T\) \{$')
                self.assertEqual([go_function(code, m.start()) for m in re.finditer(r'\bfs\.WalkDir\(', code)],
                                 ["TestMarginAlarmSilence"], "TestMarginAlarmSilence must walk the documentation")
            if engine:
                sites = [site for site in ENGINE_DIRECTORY_SITES if site[0] == path.name]
                pinned = {function for _, function, _ in sites}
                access = DIRECTORY_OPERATIONS + "|" + DIRECTORY_HELPERS
                roots = DIRECTORY_ROOTS + {
                    "resume_quarantine_test.go": "|logPath",
                    "shadow_folder_listing_test.go": "|path",
                    "shadow.go": "|arg",
                    "state_redelivery_test.go": "|d",
                }.get(path.name, "")
                binding = rf'\bdir: |\b(?:{roots})(?:,\s*[\w.]+)*\s*[:+]?=(?!=)'
                for match in re.finditer(rf'(?m)^.*(?:{access}|{binding}).*$', code):
                    function = go_function(code, match.start())
                    if not re.search(access, match[0]) and function not in pinned:
                        continue
                    site = (path.name, function, source[match.start():match.end()].strip())
                    self.assertTrue(site in sites, f"{name}: unexpected directory access {site}")
                    sites.remove(site)
                # Replacements need not match the binding pattern. Require all
                # pinned lines in this file (docs/development.md, "What CI runs").
                self.assertFalse(sites, f"{name}: missing directory sites: {sites}")

                self.check_directory_callers(path, source, code, literals)
            # The engine inventory separately checks recognized docs paths against
            # SHADOW_REFERENCES (docs/development.md, "What CI runs").
            readme = any("README" in value for value in values)
            document = any(value.endswith(".md") or re.search(r'(?:^|/)docs(?:/|$)', value) for value in values)
            directory = re.search(DIRECTORY_OPERATIONS, code)
            if name == MARGIN_AUDIT or readme or (not engine and (document or directory)):
                self.assertNotEqual(path.parent, sharded, name)
                readers.add(path)

        # A common helper can have an arm64-only caller. Require every test
        # file in a reader's package rather than inferring a Go call graph.
        packages_with_readers = {path.parent for path in readers}
        readers.update(ROOT / name for name in sources
                       if name.endswith("_test.go") and (ROOT / name).parent in packages_with_readers)

        def go_list(*args):
            return runner(["go", "list", "-buildvcs=false", *args], cwd=ROOT, text=True,
                          env=dict(env, GOOS="linux", GOARCH="amd64", CGO_ENABLED="1", GOPROXY="off"))

        # Match scripts/go-test-shards/run.py. A race-only package can be
        # absent from plain discovery even though a race glob would find it.
        discovered = go_list("./...").split()
        excluded = go_list(packages[0]).strip()
        self.assertIn(excluded, discovered)
        rest = [pkg for pkg in discovered if pkg != excluded]
        self.assertTrue(rest)
        listing = "".join("{{range ." + field + "}}{{$.Dir}}/{{.}}{{println}}{{end}}"
                          for field in ("GoFiles", "CgoFiles", "TestGoFiles", "XTestGoFiles"))
        files = go_list("-race", "-f", listing, *rest)
        included = set(files.splitlines())
        missing = {str(path) for path in readers} - included
        self.assertFalse(missing, f"documentation readers missing from the amd64 test build: {sorted(missing)}")

    def test_only_an_explicit_docs_only_output_allows_a_ready_skip(self):
        found = jobs(self.workflow)
        ready = pull_request_event("ready_for_review", False)
        docs = dict(ready, docs_only="true")
        deploy = [f"deploy-amd64-shard ({shard})" for shard in SHARD_IDS]
        self.assertEqual(sorted(started(found, docs)), sorted(["go", *LIGHT_SET_JOBS, *deploy, "deploy-amd64"]))
        self.assertEqual(started(found, dict(docs, draft=True)), started(found, pull_request_event("opened", True)))
        self.assertEqual(interpolate(found["go"]["name"], docs), "go")
        self.assertEqual(len(started(found, dict(push_event(), docs_only="true"))), 27)
        for output in ("", "false", "unknown"):
            self.assertEqual(len(started(found, dict(ready, docs_only=output))), 28)

    def test_the_required_check_is_named_go_only_where_it_can_merge(self):
        name = jobs(self.workflow)["go"]["name"]
        self.assertEqual(interpolate(name, push_event()), "go")
        self.assertEqual(interpolate(name, pull_request_event("ready_for_review", False)), "go")
        self.assertEqual(interpolate(name, pull_request_event("synchronize", False)), "go")
        for action in ("opened", "synchronize", "reopened"):
            with self.subTest(action=action):
                self.assertEqual(interpolate(name, pull_request_event(action, True)), "go (draft)")

    def gate_passes(self, event, results):
        step = required_check(self.workflow)["steps"][0]
        env = dict(os.environ, EVENT_NAME=event["event_name"], DOCS_ONLY=event.get("docs_only", ""),
                   DRAFT="" if event["draft"] is None else str(event["draft"]).lower())
        env.update({RESULTS[job]: result for job, result in results.items()})
        run = subprocess.run(["bash", "--noprofile", "--norc", "-e", "-c", step["run"]], capture_output=True,
                             text=True, env=env)
        return run.returncode == 0

    def test_the_required_check_passes_only_when_every_job_it_expects_succeeded(self):
        outcomes = ("success", "failure", "cancelled", "skipped")
        ready = pull_request_event("synchronize", False)
        draft = pull_request_event("synchronize", True)
        docs = dict(ready, docs_only="true")
        for event, label in ((push_event(), "push"), (ready, "ready"), (draft, "draft"), (docs, "docs-only"),
                             (dict(ready, docs_only=""), "missing output")):
            if event is draft or event is docs:
                good = {job: "skipped" if job in FULL_SET_JOBS else "success" for job in RESULTS}
                if event is draft:
                    good["deploy-amd64"] = "skipped"
            else:
                good = dict.fromkeys(RESULTS, "success")
                if event["event_name"] == "push":
                    good[ON_PULL_REQUESTS] = "skipped"
            with self.subTest(event=label):
                self.assertTrue(self.gate_passes(event, good))
            for job in RESULTS:
                for outcome in outcomes:
                    if outcome == good[job]:
                        continue
                    with self.subTest(event=label, job=job, outcome=outcome):
                        self.assertFalse(self.gate_passes(event, dict(good, **{job: outcome})))
        # A ready PR without a docs-only decision must pass the full set.
        skipped = {job: "skipped" if job in FULL_SET_JOBS else "success" for job in RESULTS}
        self.assertFalse(self.gate_passes(ready, skipped))
        self.assertFalse(self.gate_passes(dict(ready, draft=None), skipped))

    def test_only_a_newer_run_of_the_same_pull_request_cancels_a_job(self):
        found = jobs(self.workflow)
        gating = {name for name in found if name != "go"}
        for name in gating:
            with self.subTest(job=name):
                self.assertEqual(found[name]["concurrency"]["cancel-in-progress"], CANCEL)
                self.assertTrue(found[name]["concurrency"]["group"].endswith("-" + GROUP))
        self.assertNotIn("concurrency", found["go"])
        every = {(name, shard) for name in gating
                 for shard in (found[name]["strategy"]["matrix"]["shard"] if "strategy" in found[name] else [None])}
        light = {job for job in every if job[0] in LIGHT_SET_JOBS}
        with self.subTest(case="code to docs-only"):
            code = pull_request_event("synchronize", False, run_id=1)
            docs = dict(pull_request_event("synchronize", False, run_id=2), docs_only="true")
            self.assertEqual(cancelled_by(found, code, docs), light | {job for job in every if job[0] in DEPLOY_JOBS})
        actions = ("opened", "synchronize", "reopened", "ready_for_review")
        for earlier in actions:
            for draft in (True, False):
                before = pull_request_event(earlier, draft, run_id=1)
                ran = light if draft else every
                for later, cancels in (("synchronize", earlier != "reopened"),
                                       ("ready_for_review", earlier != "reopened"),
                                       ("opened", False), ("reopened", False)):
                    with self.subTest(earlier=earlier, draft=draft, later=later):
                        after = pull_request_event(later, later != "ready_for_review" and draft, run_id=2)
                        self.assertEqual(cancelled_by(found, before, after), ran if cancels else set())
                with self.subTest(earlier=earlier, case="another pull request"):
                    other = pull_request_event("synchronize", False, run_id=2, number=8)
                    self.assertEqual(cancelled_by(found, before, other), set())
                with self.subTest(earlier=earlier, case="a push to main"):
                    self.assertEqual(cancelled_by(found, before, push_event(run_id=2)), set())
        with self.subTest(case="main"):
            for later in (push_event(run_id=2), pull_request_event("synchronize", False, run_id=2)):
                self.assertEqual(cancelled_by(found, push_event(run_id=1), later), set())

    def test_runs_on_main_share_one_group_that_never_cancels_a_started_run(self):
        concurrency = load_workflow(self.workflow, plain_keys=False)["concurrency"]
        self.assertEqual(concurrency["cancel-in-progress"], "false")
        self.assertEqual(interpolate(concurrency["group"], push_event(run_id=1)),
                         interpolate(concurrency["group"], push_event(run_id=2)))
        self.assertNotEqual(interpolate(concurrency["group"], pull_request_event("synchronize", False, run_id=1)),
                            interpolate(concurrency["group"], pull_request_event("synchronize", False, run_id=2)))

    def test_every_action_is_pinned_to_a_commit(self):
        for path in workflow_paths():
            for line in read_workflow(path).splitlines():
                found = re.match(r"\s*(?:-\s+)?uses:\s*(\S+)", line)
                if found and not found.group(1).startswith("./"):
                    with self.subTest(workflow=path.name, uses=found.group(1)):
                        self.assertRegex(found.group(1), r"^[\w.-]+/[\w./-]+@[0-9a-f]{40}$")

    def test_the_expression_reader_refuses_what_it_does_not_know(self):
        for expression in ("${{ github.event.pull_request.title }}", "${{ contains(github.ref, 'x') }}",
                           "${{ success() }}", "${{ __import__('os') }}"):
            with self.subTest(expression=expression):
                with self.assertRaises(ValueError):
                    evaluate(expression, push_event())

    def test_the_expression_reader_refuses_what_python_would_read_differently_from_github(self):
        # GitHub's `!` binds tighter than `==`, Python's `not` looser; and GitHub coerces null and false both to
        # 0, so null == false there, never in Python. Refused rather than mis-read (GitHub Docs, "Evaluate
        # expressions in workflows and actions", "Operators").
        for expression, event in (("${{ !github.event.pull_request.draft }}", pull_request_event("opened", True)),
                                  ("${{ !github.event.action == 'opened' }}", pull_request_event("opened", True)),
                                  ("${{ github.event.pull_request.draft == false }}", push_event()),
                                  ("${{ github.event.pull_request.draft != true }}", push_event()),
                                  ("${{ false == github.event.pull_request.draft }}", push_event())):
            with self.subTest(expression=expression):
                with self.assertRaises(ValueError):
                    evaluate(expression, event)
        # A boolean compared with a boolean, and null with a string, mean the same in both.
        self.assertTrue(evaluate("${{ github.event.pull_request.draft != true }}",
                                 pull_request_event("opened", False)))
        self.assertFalse(evaluate("${{ github.event.action == 'opened' }}", push_event()))

    def test_re_running_an_older_run_of_the_pull_request_can_only_fail_the_newer_runs_go(self):
        # A re-run keeps its run's payload, so a re-run draft `synchronize` run, or one delivered after the
        # mark-ready run, joins the ready run's groups as a canceller (docs/development.md, "Local checks").
        found = jobs(self.workflow)
        light = {(name, None) for name in LIGHT_SET_JOBS}
        ready = pull_request_event("ready_for_review", False, run_id=2)
        for draft in (True, False):
            older = pull_request_event("synchronize", draft, run_id=1)
            with self.subTest(draft=draft):
                cancelled = cancelled_by(found, ready, older)
                self.assertEqual(cancelled, light if draft else set(job_groups(found, ready)))
                good = dict.fromkeys(RESULTS, "success")
                for job in sorted({name for name, _ in cancelled} & RESULTS.keys()):
                    with self.subTest(draft=draft, cancelled=job):
                        self.assertFalse(self.gate_passes(ready, dict(good, **{job: "cancelled"})))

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
DOWNLOAD_TOOL = re.compile(r"\b(?:curl|wget)\b")
DOWNLOAD = re.compile(r"(?m)^[ \t]*(?:run: )?(?:curl|wget)[ \t]")
PREFETCH_ENV = {"COVERAGE_MIN", "GOTOOLCHAIN", "SHELLCHECK_VERSION", "SHELLCHECK_SHA256"}
PREFETCH_INPUTS = {
    "actions/checkout": {"persist-credentials"},
    "actions/setup-go": {"go-version-file", "cache"},
    "actions/setup-python": {"python-version"},
}
# Match the entire uses value for a full commit SHA before the fetch (docs/development.md, "Retried downloads").
PINNED_ACTION = re.compile(r"([A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+)@[0-9a-fA-F]{40}")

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


# The whole-file refusal (docs/development.md, "Retried downloads") precedes YAML interpretation.
# A workflow that holds any of them fails the guard; nothing is parsed to decide whether it reaches a download.
REFUSED = {
    "directive": re.compile(r"(?m)^\ufeff?%"),
    "defaults": re.compile(r"defaults"),
    "escape": re.compile(r"\\[uxU]"),
    # At a key or value boundary even ! and && can start nodes. A shell case arm
    # has a command or ;; after its pattern, never an alias key's colon.
    "node property": re.compile(
        r'(?m)(?:^[ \t]*(?!\*(?:"[^"\n]*"\*)?\)[ \t]+(?:[a-z]+[ \t].*)?;;[ \t]*$)'
        r'|(?:[:?\[{,]|(?:^|\s)-|^---)[ \t]*)(?:!|[&*]\S)'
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


class WorkflowScalar(str):
    """Keep a scalar's spelling and layout for the literal checks (docs/development.md, "Retried downloads")."""

    def __new__(cls, node):
        value = super().__new__(cls, node.value)
        start = node.start_mark
        value.one_line = start.line == node.end_mark.line
        value.literal_block = node.style == "|" and start.buffer.startswith("|\n", start.index)
        value.line = start.line
        return value


class WorkflowMapping(dict):
    """Use the parser's source span for separate layout checks (docs/development.md, "What CI runs")."""

    def __init__(self, node, fields):
        super().__init__(fields)
        start = node.start_mark
        line = start.index - start.column
        self.prefix = start.buffer[line:start.index]
        self.lines = [s for s in start.buffer[line:node.end_mark.index].splitlines()
                      if s.strip() and not s.lstrip().startswith("#")]


class FlowMapping(WorkflowMapping):
    """Identify inline mappings where the guard requires a block step."""


class WorkflowConstructor(ruamel.yaml.constructor.SafeConstructor):
    """Retain scalar and mapping styles without losing the safe loader's duplicate-key check."""

    def construct_object(self, node, deep=False):
        if isinstance(node, ruamel.yaml.nodes.ScalarNode):
            # A run command such as true must stay shell text, not become a Python boolean.
            return WorkflowScalar(node)
        if isinstance(node, ruamel.yaml.nodes.MappingNode):
            mapping = FlowMapping if node.flow_style else WorkflowMapping
            return mapping(node, self.construct_mapping(node, deep=True))
        return super().construct_object(node, deep=deep)


class PlainKeyConstructor(WorkflowConstructor):
    """Enforce the additional key spelling rules in docs/development.md, "Retried downloads"."""

    def construct_mapping(self, node, deep=False):
        for key, _ in node.value:
            end = key.end_mark
            if (not isinstance(key, ruamel.yaml.nodes.ScalarNode) or key.style or key.value == "<<"
                    or "#" in key.value or end.buffer[end.index] != ":"):
                raise ruamel.yaml.YAMLError(f"line {key.start_mark.line + 1}: expected a plain key followed by ':'")
        return super().construct_mapping(node, deep=deep)


def load_workflow(workflow, *, plain_keys=True):
    """Load one document after the whole-file refusals (docs/development.md, "Retried downloads")."""
    yaml = ruamel.yaml.YAML(typ="safe", pure=True)
    yaml.Constructor = PlainKeyConstructor if plain_keys else WorkflowConstructor
    yaml.allow_duplicate_keys = False
    document = yaml.load(workflow)
    if not isinstance(document, dict) or not isinstance(document.get("jobs"), dict):
        raise ruamel.yaml.YAMLError("expected a jobs mapping")
    if not all(isinstance(job, dict) for job in document["jobs"].values()):
        raise ruamel.yaml.YAMLError("expected a mapping for each job")
    return document


def prefetch_document(workflow):
    """Apply the whole-file refusals before loading one workflow (docs/development.md, "Retried downloads")."""
    bad = refused(workflow)
    if bad or re.search(r"\b(?:BASH_ENV|ENV|shell)\s*:", workflow):
        raise ruamel.yaml.YAMLError("refused workflow setting: " + (", ".join(bad) or "shell or startup file"))
    return load_workflow(workflow)


def literal_settings(value, allowed):
    """Only named settings with simple one-line values (docs/development.md, "Retried downloads")."""
    return (isinstance(value, dict) and bool(value) and value.keys() <= allowed
            and all(isinstance(item, WorkflowScalar) and item.one_line and re.fullmatch(r"[A-Za-z0-9_.-]+", item)
                    for item in value.values()))


def setup_action(fields):
    """Only pinned setup actions with their own inputs may precede the fetch (docs/development.md, "Retried downloads")."""
    if not fields.keys() <= {"name", "id", "if", "uses", "with"}:
        return False
    if not isinstance(fields["uses"], WorkflowScalar) or not fields["uses"].one_line:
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
    if not command or not (command.one_line or command.literal_block):
        return False
    commands = tuple(line.strip() for line in command.splitlines()) if command.literal_block else (command,)
    if commands == SHELLCHECK_INSTALL:
        return command.literal_block
    if not commands:
        return False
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


def shell_words(line):
    """The words the shell runs from one command line, quotes and backslashes removed, or None when shlex
    cannot split it. Operators such as ; && | stand as words of their own."""
    lexer = shlex.shlex(line, posix=True, punctuation_chars=True)
    lexer.whitespace_split = True
    lexer.commenters = ""
    try:
        return list(lexer)
    except ValueError:
        return None


# An expansion inside a word: ${...}, $(...) or $NAME.
EXPANSION = re.compile(r"\$\{[^}]*\}|\$\([^)]*\)|\$[A-Za-z_][A-Za-z0-9_]*")
# More brace alternatives than this in one word fail closed.
BRACE_LIMIT = 64


def brace_alternatives(word):
    """The words bash's brace expansion makes of one word ({a,b} and single-character {x..y}, innermost first),
    or None past BRACE_LIMIT or for a stepped range {x..y..n}, which fails closed. A brace straight after $ is a
    parameter expansion and is left alone (docs/development.md, "Retried downloads")."""
    found, done = [word], []
    while found:
        current = found.pop()
        brace = re.search(r"(?<!\$)\{([^{}]*)\}", current)
        if brace and re.fullmatch(r"[^.]+\.\.[^.]+\.\..*", brace[1]):
            return None
        if brace and "," in brace[1]:
            parts = brace[1].split(",")
        elif brace and re.fullmatch(r"(.)\.\.(.)", brace[1]):
            first, last = sorted((ord(brace[1][0]), ord(brace[1][-1])))
            parts = [chr(code) for code in range(first, last + 1)]
        elif brace:
            # Braces that expand to nothing stay literal; hide them so the next search moves on.
            found.append(current[:brace.start()] + "\0" + brace[1] + "\1" + current[brace.end():])
            continue
        else:
            done.append(current)
            continue
        found.extend(current[:brace.start()] + part + current[brace.end():] for part in parts)
        if len(found) + len(done) > BRACE_LIMIT:
            return None
    return [word.replace("\0", "{").replace("\1", "}") for word in done]


def names_download_tool(word):
    """Whether one shell word runs curl or wget. Each brace alternative of the word (brace_alternatives) is read
    whole with every expansion dropped, and also cut at each expansion, since IFS splitting can make a command
    of the text before one (c''url${IFS}URL). A piece counts when it is the bare name or a path ending in it,
    after a leading $ is dropped, or a glob whose last part holds a letter, ? or [ and that the name would match."""
    alternatives = brace_alternatives(word)
    if alternatives is None:
        return True
    # The word whole, with only a leading $ and the braces of a ${NAME} dropped ($curl, ${curl}), as well as the
    # pieces above.
    return any(names_download_piece(piece) for alternative in alternatives
               for piece in [re.sub(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}", r"\1", alternative),
                             EXPANSION.sub("", alternative), *EXPANSION.split(alternative)])


def names_download_piece(word):
    name = re.sub(r"\$\{[^}]*\}|\$\([^)]*\)", "", word)
    name = re.sub(r"^\$", "", name).rsplit("/", 1)[-1]
    if name in ("curl", "wget"):
        return True
    # A glob whose last part is only * (*, dir/*, a case arm) names files, not a command, so a glob counts only
    # when that last part holds a letter, a ? or a [ class.
    glob = re.search(r"[*?\[]", name) and re.search(r"[a-z?\[]", name)
    return bool(glob) and any(fnmatch.fnmatchcase(tool, name) for tool in ("curl", "wget"))


def unresolved_shell(line, words):
    """Whether a line holds a form whose words the guard cannot read: eval, sh -c or bash -c, a backquote outside
    single quotes, or $'...' quoting. Each can build a command name from text the word test never sees."""
    if "$'" in line or "`" in re.sub(r"'[^']*'", "", line):
        return True
    for index, word in enumerate(words):
        if word == "eval":
            return True
        # Any later word on the line that is a short-flag group holding c counts (sh -e -c, sh -o pipefail -c),
        # failing closed rather than parsing which words are option arguments.
        if word.rsplit("/", 1)[-1] in ("sh", "bash") and any(
                re.fullmatch(r"-[A-Za-z]*c[A-Za-z]*", later) for later in words[index + 1:]):
            return True
    return False


# Words that end one command and start the next, reserved words a command may follow, and wrappers whose
# following words (after any options and NAME=value words) are a command too (docs/development.md, "Retried
# downloads").
COMMAND_SEPARATOR = re.compile(r"[;|&()]+")
RESERVED_WORDS = {"!", "{", "}", "if", "then", "elif", "else", "while", "until", "do", "time"}
COMMAND_WRAPPERS = {"command", "builtin", "exec", "env", "nohup", "nice"}


def expanded_command(words):
    """Whether any command on the line is named by an expansion: a word holding $ where the shell looks for a
    command, after any NAME=value prefixes, reserved words or wrappers. The shell runs whatever it spells
    (c=cu; ${c}rl), so the guard cannot read it (docs/development.md, "Retried downloads")."""
    start, wrapper = True, False
    for word in words:
        if COMMAND_SEPARATOR.fullmatch(word):
            start, wrapper = True, False
        elif not start or word in RESERVED_WORDS or re.match(r"[A-Za-z_][A-Za-z0-9_]*=", word):
            continue
        elif "$" in word:
            return True
        elif word in COMMAND_WRAPPERS:
            wrapper = True
        elif not (wrapper and word.startswith("-")):
            start = wrapper = False
    return False


def shell_spelled_downloads(command):
    """Problems with a run command's lines: any line shlex cannot split; any line holding eval, sh -c, bash -c,
    a backquote or $'...' quoting; any line running a command named by an expansion (expanded_command); and
    any line whose words name curl or wget (see names_download_tool) that is
    not a recognised download line. These are examples the guard refuses, not every spelling the shell accepts;
    any other built-up name is for review to refuse (docs/development.md, "Retried downloads")."""
    problems = []
    # The shell never continues a comment, so comment lines go before continuation lines are joined.
    kept = "\n".join(line for line in command.split("\n") if not line.lstrip().startswith("#"))
    for line in re.sub(r"\\\n", "", kept).split("\n"):
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        words = shell_words(line)
        if words is None:
            problems.append("run line the shell parser cannot split")
            continue
        if unresolved_shell(line, words):
            problems.append("run line builds a command the guard cannot read")
            continue
        if expanded_command(words):
            problems.append("run line runs a command named by an expansion")
            continue
        # Dropping ${...} and $(...) from the line first catches a name split by an empty expansion; a nested
        # expansion this cannot drop cleanly leaves only the words above to check.
        stripped = shell_words(re.sub(r"\$\{[^}]*\}|\$\([^)]*\)", "", line)) or []
        named = any(names_download_tool(word) for word in words + stripped)
        if named and not DOWNLOAD.match(line):
            problems.append("download tool spelled in a form the guard does not recognise")
    return problems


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
        raw = workflow.splitlines()
        unsafe = re.compile(r"continue-on-error|\bshell\s*:|\bset\b.*\+[A-Za-z]*e|\bset\b.*\+o\s+errexit|\bshopt\b.*\berrexit\b")
        bad = [line.strip() for line in raw if unsafe.search(line)]
        bad.extend(refused(workflow))
        count = len(DOWNLOAD.findall(workflow))
        if bad:
            return count, bad
        try:
            document = load_workflow(workflow)
        except ruamel.yaml.YAMLError as error:
            return count, [str(error)]
        found = 0
        for job in document["jobs"].values():
            if not isinstance(job.get("steps", []), list):
                return count, ["invalid job"]
            for step in job.get("steps", []):
                if not isinstance(step, dict) or not isinstance(step.get("run", ""), str):
                    return count, ["invalid step"]
                command = step.get("run")
                if command:
                    bad.extend(f"line {command.line + 1}: {problem}" for problem in shell_spelled_downloads(command))
                if not command or not DOWNLOAD_TOOL.search(command):
                    continue
                if DOWNLOAD_TOOL.search(DOWNLOAD.sub("", command)):
                    bad.append(f"line {command.line + 1}: unrecognised download command")
                if not command.literal_block or raw[command.line] not in ("        run: |", "      - run: |"):
                    bad.append(f"line {command.line + 1}: download outside run: |")
                found += self.check_download_block(command, bad)
        # Keep the raw count too. A quoted name could hold a convincing but never executed run block.
        if count != found:
            bad.append("download count differs from the literal run steps")
        return found, bad

    def check_download_block(self, command, bad):
        """Check the commands in a single parsed run block (docs/development.md, "Retried downloads")."""
        lines = [line.strip() for line in command.split("\n")]
        found = start = 0
        errexit = False
        for number, line in enumerate(lines):
            if line == "set -euo pipefail":
                errexit = True
            if not DOWNLOAD.match(line):
                continue
            found += 1
            # The URL must end the command. A shell list can return success before sha256sum runs.
            fetch = re.fullmatch(r"curl --retry 3 --retry-delay 5 --retry-all-errors "
                                 r"--connect-timeout 30 --max-time 300 -fsSLo (([a-z]+)\.tar\.[a-z]+) "
                                 r'"https://(?:[\w./-]|\$\{[A-Z_]+\})+"', line)
            check = fetch and 'echo "${{{}_SHA256}}  {}" | sha256sum -c -'.format(fetch[2].upper(), fetch[1])
            # A conditional or here-document could otherwise hide the whole fetch/check pair.
            before = {cmd for cmd in lines[start:number] if cmd and not cmd.startswith("#")}
            verified = fetch and number + 1 < len(lines) and lines[number + 1] == check
            if not errexit or before - DOWNLOAD_SETUP or not verified:
                bad.append(line)
            start = number + 2
        return found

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
        self.assertTrue(self.downloads(workflow + '          "wget" https://example.org/file\n')[1])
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

    def test_unrecognised_download_commands_are_refused(self):
        for tool in ("curl", "wget"):
            for command in (rf'"{tool}\thttps://example.org/file"', f"\"'{tool}' https://example.org/file\"",
                            f"echo done && {tool} https://example.org/file"):
                with self.subTest(command=command):
                    workflow = self.TOOLS + f"      - run: {command}\n"
                    self.assertTrue(self.downloads(workflow)[1])

    def test_shell_spellings_of_a_download_tool_are_refused(self):
        # The shell removes quotes and backslashes before it runs a word, so each of these runs the tool.
        for tool in ("curl", "wget"):
            for spelling in (f"{tool[0]}''{tool[1:]}", f"{tool[:2]}\\{tool[2:]}", f'"{tool[:2]}"{tool[2:]}',
                             f"'{tool}'", f"\\{tool}", f"command {tool}", f"env {tool}", f"/usr/bin/{tool}",
                             f"$'{tool}'", f"exec {tool[0]}''{tool[1:]}", f"true; {tool[0]}\"\"{tool[1:]}",
                             f"$'\\{ord(tool[0]):o}{tool[1:]}'", f"/usr/bin/{tool[:3]}?", f"/usr/bin/[{tool[0]}]{tool[1:]}",
                             f"eval {tool[0]}\\\\{tool[1:]}", f"bash -c \"{tool[0]}''{tool[1:]}\"", f"sh -c '{tool[0]}\"\"{tool[1:]}'",
                             f"`{tool[0]}''{tool[1:]}", f"{tool[:2]}${{Z}}{tool[2:]}", f"{tool[:2]}$(){tool[2:]}"):
                with self.subTest(spelling=spelling):
                    workflow = self.TOOLS + f"      - run: |\n          {spelling} https://example.org/file\n"
                    self.assertTrue(self.downloads(workflow)[1])

    def test_a_comment_ending_in_a_backslash_does_not_hide_the_next_line(self):
        # The shell never continues a comment, so the second line runs the tool.
        workflow = self.TOOLS + "      - run: |\n          # note \\\n          c''url https://example.org/file\n"
        self.assertTrue(self.downloads(workflow)[1])

    def test_a_letter_free_glob_that_matches_a_download_tool_is_refused(self):
        for line in ("/usr/bin/???? https://example.org/file", '"$d"/???? https://example.org/file'):
            with self.subTest(line=line):
                workflow = self.TOOLS + f"      - run: |\n          {line}\n"
                self.assertTrue(self.downloads(workflow)[1])

    def test_ordinary_globs_are_not_taken_for_a_download_tool(self):
        # A folder glob names files, not a command, so it must not read as a disguised curl or wget.
        for line in ("cp build/* dest/", "sha256sum dist/*", 'rm -rf "$tmp"/*', "for f in dist/*; do true; done"):
            with self.subTest(line=line):
                workflow = self.TOOLS + f"      - run: |\n          {line}\n"
                self.assertEqual(self.downloads(workflow)[1], [])

    def test_a_shell_c_flag_after_other_flags_is_refused(self):
        for line in ("bash -e -c \"c''url https://example.org/file\"", "sh -eu -xc 'c\"\"url https://example.org/file'",
                     "bash -o pipefail -c \"c''url https://example.org/file\"",
                     "sh -O extglob -c 'c\"\"url https://example.org/file'"):
            with self.subTest(line=line):
                workflow = self.TOOLS + f"      - run: |\n          {line}\n"
                self.assertTrue(self.downloads(workflow)[1])

    def test_a_command_named_by_an_expansion_is_refused(self):
        # The shell runs whatever an expansion in command position spells, after any NAME=value prefixes.
        for line in ("c=cu; ${c}rl https://example.org/file", "c=cu; X=1 ${c}rl https://example.org/file",
                     "X=1 c''url https://example.org/file", 'c=cu; "${c}rl" https://example.org/file',
                     "$(printf cu)rl https://example.org/file", "if true; then $c https://example.org/file; fi",
                     "env X=1 $c https://example.org/file", "true && $c https://example.org/file"):
            with self.subTest(line=line):
                workflow = self.TOOLS + f"      - run: |\n          {line}\n"
                self.assertTrue(self.downloads(workflow)[1])

    def test_a_variable_named_after_a_download_tool_is_refused_wherever_it_stands(self):
        # A wrapper's option arguments end the command-position scan, so the word itself must still be read.
        for line in ("timeout 10 $curl https://example.org/file", "sudo $curl https://example.org/file",
                     "xargs $wget < f", "timeout 10 ${curl} https://example.org/file"):
            with self.subTest(line=line):
                # The word check on its own, apart from the raw-text count that also sees these names.
                self.assertTrue(shell_spelled_downloads(line))

    def test_a_brace_expansion_that_names_a_download_tool_is_refused(self):
        for line in ("{c''url,https://example.org/file}", "{cu,}rl https://example.org/file",
                     "c{u,x}rl https://example.org/file", "{c..c}url https://example.org/file",
                     "{c{u,}rl,x} https://example.org/file", "{w''get,https://example.org/file}",
                     "{c..c..1}url https://example.org/file", "{a..z..2}url https://example.org/file"):
            with self.subTest(line=line):
                workflow = self.TOOLS + f"      - run: |\n          {line}\n"
                self.assertTrue(self.downloads(workflow)[1])

    def test_a_word_split_by_an_expansion_that_names_a_download_tool_is_refused(self):
        # IFS splitting turns one word into a command and its arguments.
        for line in ("c''url${IFS}https://example.org/file", "c''url$IFS'https://example.org/file'",
                     "w''get${IFS}https://example.org/file"):
            with self.subTest(line=line):
                workflow = self.TOOLS + f"      - run: |\n          {line}\n"
                self.assertTrue(self.downloads(workflow)[1])

    def test_ordinary_braces_and_expansions_are_not_taken_for_a_download_tool(self):
        for line in ("mv a.{txt,bak} dest/", "cp f{,.orig} dest/", 'echo "${HOME}/x" > "$tmp/y"',
                     'X=1 make lint', 'test "$EVENT_NAME" = push', "echo ${{ matrix.shard }}"):
            with self.subTest(line=line):
                workflow = self.TOOLS + f"      - run: |\n          {line}\n"
                self.assertEqual(self.downloads(workflow)[1], [])

    def test_a_run_line_the_shell_parser_cannot_split_is_refused(self):
        for line in ("echo 'unterminated", 'echo "unterminated'):
            with self.subTest(line=line):
                workflow = self.TOOLS + f"      - run: |\n          {line}\n"
                self.assertTrue(self.downloads(workflow)[1])

    def test_a_download_must_belong_to_a_literal_run_step(self):
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
        header = "      - name: Install pinned shellcheck\n"
        self.assertEqual(workflow.count(header), 1)
        for step in ("      - run: 'curl https://example.com'\n", '      - run: "wget https://example.com"\n',
                     "      - run: >-\n          curl https://example.com\n"):
            with self.subTest(step=step):
                self.assertTrue(self.downloads(workflow.replace(header, step + header))[1])
        # The same indented commands in a step name are not a download.
        fake = workflow.replace(header, "      - name: 'Install pinned shellcheck\n").replace(
            "      - name: Download Go modules and pinned tools\n",
            "          done'\n        run: true\n      - name: Download Go modules and pinned tools\n")
        self.assertTrue(self.downloads(fake)[1])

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
        # A wider step dash leaves the literal run header in place.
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

    def test_every_pip_download_and_install_retries_and_requires_hashes(self):
        for path, pattern in (("scripts/ruff/ruff.sh", r"-m pip install"),
                              ("scripts/ci-jobs/run.sh", r"-m pip download"),
                              ("scripts/ci-jobs/run.sh", r"-m pip install"),
                              ("scripts/mutation/run.py", r'"pip", "install"')):
            with self.subTest(path=path, pattern=pattern):
                text = (ROOT / path).read_text()
                self.assertRegex(text, pattern)
                start = re.search(pattern, text).start()
                command = text[start:start + 250]
                self.assertRegex(command, r'--retries(", "| )5\b')
                self.assertIn("--require-hashes", command)

    def test_a_tampered_cache_is_refused_even_at_the_pinned_version(self):
        version = ruamel.yaml.__version__
        key = subprocess.check_output(["cksum"], input=requirements, text=True).split()[0]
        with tempfile.TemporaryDirectory() as folder:
            runner = Path(folder, "run.sh")
            runner.write_bytes(Path(__file__).with_name("run.sh").read_bytes())
            Path(folder, "requirements.txt").write_text(requirements)
            Path(folder, "test_ci_jobs.py").write_text(
                "import unittest\nclass Example(unittest.TestCase):\n    def test_example(self): pass\n")
            cache = Path(folder, f"ruamel-yaml-{version}-{key}")
            (cache / "ruamel").mkdir(parents=True)
            (cache / "ruamel/yaml.py").write_text(f"__version__ = '{version}'\n")
            (cache / f"ruamel_yaml-{version}-py3-none-any.whl").write_bytes(b"tampered")
            run = subprocess.run(["sh", runner], env=dict(os.environ, TI_TOOLS_CACHE=folder,
                                 PIP_NO_INDEX="1", PIP_FIND_LINKS=""), capture_output=True, text=True)
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("SHA-256 mismatch", run.stderr)

    def test_an_oversized_cached_wheel_is_refused_before_it_is_read(self):
        version = ruamel.yaml.__version__
        key = subprocess.check_output(["cksum"], input=requirements, text=True).split()[0]
        with tempfile.TemporaryDirectory() as folder:
            runner = Path(folder, "run.sh")
            runner.write_bytes(Path(__file__).with_name("run.sh").read_bytes())
            Path(folder, "requirements.txt").write_text(requirements)
            Path(folder, "test_ci_jobs.py").write_text(
                "import unittest\nclass Example(unittest.TestCase):\n    def test_example(self): pass\n")
            cache = Path(folder, f"ruamel-yaml-{version}-{key}")
            cache.mkdir()
            with open(cache / f"ruamel_yaml-{version}-py3-none-any.whl", "wb") as wheel:
                wheel.truncate(1024 * 1024 + 1)
            run = subprocess.run(["sh", runner], env=dict(os.environ, TI_TOOLS_CACHE=folder,
                                 PIP_NO_INDEX="1", PIP_FIND_LINKS=""), capture_output=True, text=True)
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("larger than 1048576 bytes", run.stderr)
            self.assertNotIn("SHA-256 mismatch", run.stderr)

    def test_a_cached_wheel_that_is_a_device_is_refused_before_it_is_read(self):
        # /dev/zero reports size 0 and never ends; it is a device, so it is refused before any read.
        version = ruamel.yaml.__version__
        key = subprocess.check_output(["cksum"], input=requirements, text=True).split()[0]
        with tempfile.TemporaryDirectory() as folder:
            runner = Path(folder, "run.sh")
            runner.write_bytes(Path(__file__).with_name("run.sh").read_bytes())
            Path(folder, "requirements.txt").write_text(requirements)
            Path(folder, "test_ci_jobs.py").write_text(
                "import unittest\nclass Example(unittest.TestCase):\n    def test_example(self): pass\n")
            cache = Path(folder, f"ruamel-yaml-{version}-{key}")
            cache.mkdir()
            (cache / f"ruamel_yaml-{version}-py3-none-any.whl").symlink_to("/dev/zero")
            run = subprocess.run(["sh", runner], env=dict(os.environ, TI_TOOLS_CACHE=folder,
                                 PIP_NO_INDEX="1", PIP_FIND_LINKS=""), capture_output=True, text=True)
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("is not a regular file", run.stderr)
            self.assertNotIn("SHA-256 mismatch", run.stderr)

    def test_a_cached_wheel_that_reads_longer_than_its_size_is_refused(self):
        # A file can grow after its size is checked, so the read itself is bounded. The check runs run.sh's own
        # wheel-reading code with fstat reporting the size it had before growing.
        script = Path(__file__).with_name("run.sh").read_text()
        code = re.search(r"(?s)\$tmp\" <<'PY'\n(.*?)\nPY\n", script)[1]
        harness = ("import os, sys\nreal = os.fstat\n"
                   "def fstat(fd):\n    found = real(fd)\n"
                   "    return os.stat_result((found.st_mode, *found[1:6], 0, *found[7:]))\n"
                   "os.fstat = fstat\nexec(compile(sys.stdin.read(), 'run.sh', 'exec'))\n")
        with tempfile.TemporaryDirectory() as folder:
            wheel = Path(folder, "ruamel_yaml-0-py3-none-any.whl")
            with open(wheel, "wb") as file:
                file.truncate(1024 * 1024 + 1)
            run = subprocess.run([sys.executable, "-I", "-S", "-c", harness, str(wheel), "0" * 64, folder],
                                 input=code, capture_output=True, text=True)
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("larger than 1048576 bytes", run.stderr)
            self.assertNotIn("SHA-256 mismatch", run.stderr)

    def test_a_cached_wheel_that_is_not_a_regular_file_is_refused_without_waiting_on_it(self):
        # Opening a FIFO for reading blocks until a writer comes, with no deadline.
        version = ruamel.yaml.__version__
        key = subprocess.check_output(["cksum"], input=requirements, text=True).split()[0]
        with tempfile.TemporaryDirectory() as folder:
            runner = Path(folder, "run.sh")
            runner.write_bytes(Path(__file__).with_name("run.sh").read_bytes())
            Path(folder, "requirements.txt").write_text(requirements)
            Path(folder, "test_ci_jobs.py").write_text(
                "import unittest\nclass Example(unittest.TestCase):\n    def test_example(self): pass\n")
            cache = Path(folder, f"ruamel-yaml-{version}-{key}")
            cache.mkdir()
            fifo = cache / f"ruamel_yaml-{version}-py3-none-any.whl"
            os.mkfifo(fifo)
            run = subprocess.Popen(["sh", runner], env=dict(os.environ, TI_TOOLS_CACHE=folder, PIP_NO_INDEX="1",
                                   PIP_FIND_LINKS=""), stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            try:
                _, stderr = run.communicate(timeout=60)
            except subprocess.TimeoutExpired:
                # Release the blocked reader with an empty write end so nothing is left running.
                os.close(os.open(fifo, os.O_WRONLY | os.O_NONBLOCK))
                run.communicate()
                self.fail("run.sh blocked opening a FIFO at the cached wheel path")
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("is not a regular file", stderr)

    def test_a_cold_cache_installs_from_the_wheel_folder_without_a_network(self):
        # TI_WHEEL_DIR (docs/development.md, "Retried downloads"): a synthetic
        # wheel and pin, the real pip, and an index URL nothing answers.
        with tempfile.TemporaryDirectory() as folder:
            runner = Path(folder, "run.sh")
            runner.write_bytes(Path(__file__).with_name("run.sh").read_bytes())
            Path(folder, "test_ci_jobs.py").write_text(
                "import unittest\nclass Example(unittest.TestCase):\n    def test_example(self): pass\n")
            wheels, empty = Path(folder, "wheels"), Path(folder, "empty")
            wheels.mkdir()
            empty.mkdir()
            wheel = wheels / "ruamel_yaml-0.0.1-py3-none-any.whl"
            info = "ruamel_yaml-0.0.1.dist-info"
            with zipfile.ZipFile(wheel, "w") as z:
                z.writestr("ruamel/yaml/__init__.py", "__version__ = '0.0.1'\n")
                z.writestr(f"{info}/METADATA", "Metadata-Version: 2.1\nName: ruamel.yaml\nVersion: 0.0.1\n")
                z.writestr(f"{info}/WHEEL", "Wheel-Version: 1.0\nRoot-Is-Purelib: true\nTag: py3-none-any\n")
                z.writestr(f"{info}/RECORD", "")
            digest = hashlib.sha256(wheel.read_bytes()).hexdigest()
            Path(folder, "requirements.txt").write_text(f"ruamel.yaml==0.0.1 \\\n    --hash=sha256:{digest}\n")

            def run(cache, source):
                return subprocess.run(["sh", runner], capture_output=True, text=True, env=dict(
                    os.environ, PIP_CONFIG_FILE=os.devnull, PIP_INDEX_URL="http://127.0.0.1:9/simple",
                    PIP_RETRIES="0", PIP_NO_INDEX="0", TI_TOOLS_CACHE=str(Path(folder, cache)),
                    TI_WHEEL_DIR=str(source)))

            done = run("cache", wheels)
            self.assertEqual(done.returncode, 0, done.stderr)
            # pip only warns about an index it cannot reach: none was asked.
            for trace in ("127.0.0.1", "Retrying", "/simple/"):
                self.assertNotIn(trace, done.stderr)
            relative = run("cache-relative", "wheels")
            self.assertNotEqual(relative.returncode, 0)
            self.assertIn("TI_WHEEL_DIR must be an absolute path", relative.stderr)
            refused = run("cache-empty", empty)
            self.assertNotEqual(refused.returncode, 0)
            self.assertIn("holds no ruamel.yaml 0.0.1 wheel", refused.stderr)

    def test_ci_jobs_requires_the_pinned_parser_even_when_run_directly(self):
        with tempfile.TemporaryDirectory() as folder:
            for version in (None, "0.0.0"):
                with self.subTest(version=version):
                    if version:
                        package = Path(folder, "ruamel")
                        package.mkdir()
                        (package / "yaml.py").write_text(f"__version__ = '{version}'\n")
                    run = subprocess.run([sys.executable, "-S", "-c", "import test_ci_jobs"],
                                         cwd=Path(__file__).parent, env=dict(os.environ, PYTHONPATH=folder),
                                         capture_output=True, text=True)
                    self.assertNotEqual(run.returncode, 0)
                    self.assertIn("make ci-jobs-test", run.stderr)

    def has_go_prefetch(self, workflow, job, first_use):
        """Require an unconditional download before first use (docs/development.md, "Retried downloads")."""
        try:
            document = prefetch_document(workflow)
        except ruamel.yaml.YAMLError:
            return False
        return self.prefetch_before_use(document, job, first_use)

    def prefetch_before_use(self, document, job, first_use):
        """Check the selected job's inherited settings and ordered steps (docs/development.md, "Retried downloads")."""
        job_fields = document["jobs"].get(job)
        if job_fields is None or "container" in job_fields:
            return False
        for scope in (document, job_fields):
            if not all(re.fullmatch(r"[a-z][a-z-]*", key) for key in scope):
                return False
            if "env" in scope and not literal_settings(scope["env"], PREFETCH_ENV):
                return False
        steps = job_fields.get("steps")
        if not isinstance(steps, list):
            return False
        fetched = False
        for fields in steps:
            if not isinstance(fields, dict) or isinstance(fields, FlowMapping):
                return False
            if len(fields.keys() & {"run", "uses"}) != 1:
                return False
            if "uses" in fields:
                if not fetched and not setup_action(fields):
                    return False
                continue
            command = fields["run"]
            if not isinstance(command, WorkflowScalar):
                return False
            if not fetched:
                if command == "./scripts/go-mod-download.sh" and fields.keys() <= {"name", "run"}:
                    fetched = True
                elif not fields.keys() <= {"name", "run", "id", "if"} or not go_setup(command):
                    return False
                continue
            target = RUN.fullmatch(command.strip())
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
                self.assertFalse(self.has_go_prefetch(changed, "go-amd64", "make check-main-ci"))
        redirect = self.TOOLS.replace("    steps:\n", "    steps:\n      - run: |\n" + path)
        self.assertFalse(self.has_go_prefetch(redirect, "tools", "make mutation"))

    def test_go_prefetch_requires_the_literal_shellcheck_header(self):
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
        for header in ("|-", "| # install", "|2"):
            with self.subTest(header=header):
                changed = workflow.replace("run: |\n", f"run: {header}\n")
                self.assertFalse(self.has_go_prefetch(changed, "go-amd64", "make check-main-ci"))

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
        for step in ("-  run: make check-main-ci", "-  name: Early\n         run: make check-main-ci"):
            with self.subTest(step=step):
                early = workflow.replace("- run: {early}", step).format(name="Run checks", late="make check-main-ci")
                self.assertFalse(self.has_go_prefetch(early, "tools", "make check-main-ci"))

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
                        "|\n          echo \"ready\n          # x\" ; make check-main-ci",
                        "|\n          echo a\\\n          #x; make check-main-ci"):
            with self.subTest(command=command):
                early = workflow.replace(fetch, f"      - run: {command}\n" + fetch)
                self.assertFalse(self.has_go_prefetch(early, "go-amd64", "make check-main-ci"))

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
                    self.assertFalse(self.has_go_prefetch(early, "go-amd64", "make check-main-ci"))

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

    def test_go_prefetch_reads_yaml_values_in_their_own_step(self):
        run = "      - run: ./scripts/go-mod-download.sh"
        for name in ('"Download modules"', "it's ready", "Report\n          with \"quotes\" [here]",
                     "\n          >-\n            Download modules", "${{ format('Report {0}', github.run_id) }}",
                     '"Report\n          run: make mutation\n          done"'):
            with self.subTest(name=name):
                changed = self.TOOLS.replace(run, f"      - name: {name}\n        run: ./scripts/go-mod-download.sh")
                self.assertTrue(self.has_go_prefetch(changed, "tools", "make mutation"))
        for replacement in ("'./scripts/go-mod-download.sh'", '"./scripts/go-mod-download.sh"'):
            with self.subTest(command=replacement):
                changed = self.TOOLS.replace("./scripts/go-mod-download.sh", replacement)
                self.assertTrue(self.has_go_prefetch(changed, "tools", "make mutation"))

    def test_go_prefetch_reads_flow_settings_and_lists(self):
        workflow = self.TOOLS.replace("    steps:", """    needs: [build, lint]
    env: {GOTOOLCHAIN: "local", COVERAGE_MIN: 80.0}
    steps:
      - uses: actions/checkout@11d5960a326750d5838078e36cf38b85af677262
        with: {persist-credentials: false}""")
        self.assertTrue(self.has_go_prefetch(workflow, "tools", "make mutation"))
        for old, new in (("GOTOOLCHAIN", "PATH"), ("persist-credentials", "path")):
            with self.subTest(key=new):
                self.assertFalse(self.has_go_prefetch(workflow.replace(old, new), "tools", "make mutation"))

    def test_go_prefetch_reads_literal_inputs_and_ignores_trailing_yaml_comments(self):
        workflow = self.TOOLS.replace("    steps:", """    env:
      GOTOOLCHAIN: 'local' # toolchain
    steps:
      - uses: "actions/setup-python@6d4fd22b20465ccc0f7354476588e8df7c9ca0e0"
        with:
          python-version: "3.10" # keep the zero""")
        self.assertTrue(self.has_go_prefetch(workflow, "tools", "make mutation"))
        self.assertFalse(self.has_go_prefetch(workflow.replace("3.10", "${{ vars.VERSION }}"), "tools", "make mutation"))

    def test_the_workflow_cannot_switch_the_parser_to_yaml_1_1(self):
        workflow = "on: push\n" + self.TOOLS
        self.assertIn("on", prefetch_document(workflow))
        self.assertFalse(self.has_go_prefetch("%YAML 1.1\n---\n" + workflow, "tools", "make mutation"))

    def test_go_prefetch_reads_jobs_regardless_of_position_and_indentation(self):
        for workflow in (self.TOOLS.removeprefix("name: Tools\n"), "---\n" + self.TOOLS + "...\n",
                         self.TOOLS.replace("jobs:", "jobs: # real") + "run-name: Tools\n",
                         self.TOOLS.replace("  tools:", "   tools:"),
                         self.TOOLS + "  other_job:\n    steps:\n      - run: echo 'hello'\n",
                         self.TOOLS + "    strategy:\n      matrix:\n        label:\n          - |\n            it's [a] {b}\n"):
            with self.subTest(workflow=workflow):
                self.assertTrue(self.has_go_prefetch(workflow, "tools", "make mutation"))

    def test_go_prefetch_rejects_duplicate_keys_and_document_streams(self):
        for extra in ("  other:\n    name: first\n    name: last\n",
                      "  other:\n    steps:\n      - run: true\n        run: false\n",
                      "    env: {GOTOOLCHAIN: local, GOTOOLCHAIN: auto}\n",
                      "---\nname: second\n", "---\n", "jobs: {}\n"):
            with self.subTest(extra=extra):
                self.assertFalse(self.has_go_prefetch(self.TOOLS + extra, "tools", "make mutation"))

    def test_go_prefetch_refuses_shell_anywhere_and_malformed_yaml(self):
        for extra in ("      # shell: bash\n", "      - run: echo done\n        shell : bash\n",
                      "  other:\n    name: [\n", "  other:\n    name: \"unfinished\n"):
            with self.subTest(extra=extra):
                self.assertFalse(self.has_go_prefetch(self.TOOLS + extra, "tools", "make mutation"))

    def test_go_prefetch_refuses_a_hash_in_a_key(self):
        for key in ("A#B", "A${{ 'B#C' }}"):
            with self.subTest(key=key):
                changed = self.TOOLS + f"      - run: echo done\n        env:\n          {key}: ready\n"
                self.assertFalse(self.has_go_prefetch(changed, "tools", "make mutation"))

    def test_a_block_scalar_on_a_list_items_first_key_ends_at_its_sibling_key(self):
        step = '    steps:\n      - name: |\n          Report\n        run: echo "ready"'
        changed = self.TOOLS.replace("    steps:", step)
        self.assertTrue(self.has_go_prefetch(changed, "tools", "make mutation"))
        self.assertFalse(self.has_go_prefetch(changed.replace('echo "ready"', 'make mutation'), "tools", "make mutation"))

    def test_the_gating_needs_list_can_be_a_flow_sequence(self):
        workflow = "jobs:\n  go:\n    needs: [build, 'test']\n"
        self.assertEqual(needed(workflow), ["build", "test"])
        self.assertEqual(needed(workflow.replace("[build, 'test']", "build")), ["build"])
        with self.assertRaises(ValueError):
            needed(workflow.replace("[build, 'test']", "{build: test}"))

    def test_the_gating_needs_list_reads_past_blank_lines(self):
        workflow = read_workflow(ROOT / ".github/workflows/ci.yml")
        expected = needed(workflow)
        self.assertEqual(set(expected), set(jobs(workflow)) - {"go", *INDIRECT})
        first = re.search(r"(?m)^      - [a-z0-9-]+\n", workflow[workflow.index("\n    needs:\n"):])
        start = workflow.index("\n    needs:\n") + first.end()
        for gap in ("\n", "      \n", "      # the rest\n"):
            with self.subTest(gap=gap):
                self.assertEqual(needed(workflow[:start] + gap + workflow[start:]), expected)
        with self.assertRaises(ruamel.yaml.YAMLError):
            needed(workflow[:start] + "\t\n" + workflow[start:])

    def test_a_quoted_jobs_line_cannot_supply_the_prefetch(self):
        fake = self.TOOLS.replace("jobs:", "jobs: # real").replace("./scripts/go-mod-download.sh", "true") + (
            '    name: "Report\njobs:\n  tools:\n    steps:\n      - run: ./scripts/go-mod-download.sh\n'
            '      - run: make mutation\n      - name: End"\n')
        self.assertFalse(self.has_go_prefetch(fake, "tools", "make mutation"))

    def test_quotes_and_brackets_in_block_scalars_comments_and_expressions_are_read_as_text(self):
        for added in ("      # it's {a} [b]\n", "      - run: echo done # it's [b]\n",
                      "      - run: echo a#b\n", "      - run: echo ${{ github.run_id }}\n",
                      "      - if: ${{ github.event_name == 'push' }}\n        run: echo ready\n",
                      "      - run: |\n          echo \"{it's}\" [b]\n"):
            with self.subTest(added=added):
                self.assertTrue(self.has_go_prefetch(self.TOOLS + added, "tools", "make mutation"))

    def test_go_prefetch_checks_quoted_values_across_all_jobs(self):
        workflow = read_workflow(ROOT / ".github/workflows/mutation.yml")
        for value, accepted in ((r'name: "Report\"', True), ("- 'it''", False),
                                ('"name": "Report', False), ("'Report", False)):
            with self.subTest(value=value):
                changed = workflow + f"  other:\n    {value}\n      done{value[-1]}\n"
                self.assertEqual(self.has_go_prefetch(changed, "mutation", "make mutation"), accepted)

    def test_a_standalone_block_header_cannot_hide_a_plain_continuation(self):
        for header in ("|", ">", "|2-", "- |", "- >"):
            with self.subTest(header=header):
                step = f"""    steps:
      - name: Report
          {header}
            "hidden" [array] {{here}}
        run: echo done"""
                changed = self.TOOLS.replace("    steps:", step)
                self.assertTrue(self.has_go_prefetch(changed, "tools", "make mutation"))
                self.assertFalse(self.has_go_prefetch(changed.replace("echo done", "make mutation"),
                                                       "tools", "make mutation"))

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
        for workflow, job, first_use in (("ci.yml", "go-amd64", "make check-main-ci"),
                                         ("mutation.yml", "mutation", "make mutation")):
            with self.subTest(workflow=workflow):
                text = read_workflow(ROOT / ".github/workflows" / workflow)
                try:
                    document = prefetch_document(text)
                except ruamel.yaml.YAMLError as error:
                    self.fail(str(error))
                self.assertTrue(self.prefetch_before_use(document, job, first_use),
                                f"{job} must fetch Go modules before {first_use}")

    def test_the_go_prefetch_workflow_failure_names_the_refused_line(self):
        read = read_workflow
        workflow = read(ROOT / ".github/workflows/mutation.yml")
        changed = workflow + "    steps: []\n"
        line = workflow.count("\n") + 1
        with patch.dict(globals(), read_workflow=lambda path: changed if path.name == "mutation.yml" else read(path)):
            with self.assertRaisesRegex(AssertionError, f"line {line}, column"):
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
