"""CI's gating jobs together run all of make check, and the required check `go` fails unless each of them passed
(docs/development.md, "What CI runs"). Reads the Makefile and ci.yml as text, in the plain form both are written in;
a form it cannot read counts as a check no job runs, so it fails."""
from pathlib import Path
import re
import unittest

ROOT = Path(__file__).resolve().parents[2]
RUN = re.compile(r"(?:\./scripts/isolated-tmp/run\.sh )?make ([a-z0-9-]+)")


def prerequisites(makefile, target):
    """The targets named on target's own rule line; a target-specific variable's line is not one."""
    found = re.findall(r"^{}:((?: [a-z0-9-]+)*)$".format(re.escape(target)), makefile, re.M)
    return [name for line in found for name in line.split()]


def checks(makefile, target):
    """target and every target it runs."""
    return {target}.union(*(checks(makefile, name) for name in prerequisites(makefile, target)))


def jobs(workflow):
    """{job name: its lines}, comments left out."""
    lines = [line for line in workflow.split("\njobs:\n", 1)[1].splitlines() if not line.lstrip().startswith("#")]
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
    whose failure is ignored, runs none."""
    steps = re.split(r"(?m)^      - ", "\n".join(job))
    if re.search(r"(?m)^    (if|continue-on-error):", steps[0]):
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


def unrun(makefile, workflow):
    """make check's targets that no job `go` needs runs."""
    found = jobs(workflow)
    run = set().union(*(targets_run(found[name]) for name in needed(workflow)))
    covered = set().union(*(checks(makefile, target) for target in run))

    def missing(target):
        if target in covered:
            return set()
        below = prerequisites(makefile, target)
        # A target with a recipe of its own is not covered by its prerequisites alone.
        own = re.search(r"^{}:.*\n\t".format(re.escape(target)), makefile, re.M)
        return set().union(*(missing(name) for name in below)) if below and not own else {target}
    return missing("check-run")


def ungated(workflow):
    """Jobs in needs whose result the required check does not test for success."""
    gate = "\n".join(jobs(workflow)["go"])
    bad = set()
    for name in needed(workflow):
        variable = re.search(r"^          ([A-Z0-9_]+): \$\{\{ needs\." + name + r"\.result \}\}$", gate, re.M)
        if not variable or not re.search(r'^ +test "\${}" = success$'.format(variable.group(1)), gate, re.M):
            bad.add(name)
    return bad


class CIJobsTest(unittest.TestCase):
    def setUp(self):
        self.makefile = (ROOT / "Makefile").read_text()
        self.workflow = (ROOT / ".github/workflows/ci.yml").read_text()

    def changed(self, text, old, new):
        self.assertEqual(text.count(old), 1, old)
        return text.replace(old, new)

    def test_the_gating_jobs_run_every_check(self):
        self.assertIn("adapter-test", checks(self.makefile, "check-run"))
        self.assertIn("deploy-test", checks(self.makefile, "check-run"))
        self.assertEqual(unrun(self.makefile, self.workflow), set())

    def test_the_required_check_tests_every_job_it_needs(self):
        self.assertEqual(ungated(self.workflow), set())

    def test_every_job_is_needed_by_the_required_check(self):
        self.assertEqual(set(jobs(self.workflow)) - {"go"}, set(needed(self.workflow)))

    def test_a_check_no_job_runs_is_found(self):
        makefile = re.sub(r"(?m)^(check-run: check-main .*)$", r"\1 new-check", self.makefile)
        self.assertEqual(unrun(makefile, self.workflow), {"new-check"})

    def test_a_job_that_no_longer_runs_or_gates_its_checks_is_found(self):
        run = "        run: ./scripts/isolated-tmp/run.sh make deploy-test\n"
        for new in ("        run: ./scripts/isolated-tmp/run.sh make deploy-test || true\n",
                    "        if: false\n" + run, "        continue-on-error: true\n" + run, ""):
            with self.subTest(new=new):
                self.assertEqual(unrun(self.makefile, self.changed(self.workflow, run, new)), {"deploy-test"})
        self.assertEqual(unrun(self.makefile, self.changed(self.workflow, "go-arm64, deploy-amd64,", "go-arm64,")),
                         {"deploy-test"})

    def test_a_needed_job_whose_result_is_not_tested_is_found(self):
        workflow = self.changed(self.workflow, '          test "$DEPLOY_RESULT" = success\n', "")
        self.assertEqual(ungated(workflow), {"deploy-amd64"})


if __name__ == "__main__":
    unittest.main()
