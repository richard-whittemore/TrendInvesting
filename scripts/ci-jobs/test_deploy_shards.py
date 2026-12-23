"""Each deploy test runs once across the make targets used by CI (docs/development.md, "What CI runs")."""
from pathlib import Path
import re
import unittest

ROOT = Path(__file__).resolve().parents[2]
SHARD_IDS = ("1", "2", "3", "4", "5", "6", "7")
SHARDS = tuple("deploy-test-" + i for i in SHARD_IDS)
RELEASE = "deploy/rehearsal/test-release.sh"


def inventory(root):
    # The Mac mini's systemd container needs Docker Desktop and the network (docs/manual/mac-mini.md).
    files = {p.relative_to(root).as_posix() for p in (root / "deploy").rglob("test*")
             if p.suffix in {".sh", ".py"} and p.is_file()}
    files.remove("deploy/mac-mini/test-container.sh")
    files.remove(RELEASE)
    release = (root / RELEASE).read_text()
    sections = re.findall(r"^if section ([\w-]+); then$", release, re.M)
    if not sections or "all" in sections or len(set(sections)) != release.count("if section "):
        raise ValueError("missing, repeated or malformed release section")
    return files | {RELEASE + " " + section for section in sections}


def assignments(makefile):
    """Read only direct shell invocations and the grouped unittest commands. Reject any other recipe."""
    makefile = re.sub(r"(?m)^(?: *#.*|[ \t]*)\n", "", makefile)
    targets = re.findall(r"^(deploy-test(?:-[\w-]+)?):(.*)\n((?:\t.*\n)*)", makefile, re.M)
    if sorted(name for name, _, _ in targets) != sorted(("deploy-test", *SHARDS)):
        raise ValueError("unexpected or missing deploy-test target")
    for name, prerequisites, recipe in targets:
        if name == "deploy-test":
            if tuple(prerequisites.split()) != SHARDS or recipe:
                raise ValueError("deploy-test must run exactly the shard targets")
            continue
        if prerequisites != " deploy-shards-check" or not recipe:
            raise ValueError("empty or unchecked shard " + name)
        for line in recipe.splitlines():
            shell = re.fullmatch(r"\t\./(deploy/[\w./-]+\.sh(?: [\w-]+)?)", line)
            python = re.fullmatch(r"\tcd (deploy/[\w/-]+) && python3 -m unittest((?: test_\w+)+)", line)
            if shell:
                yield shell[1]
            elif python:
                for module in python[2].split():
                    yield python[1] + "/" + module + ".py"
            else:
                raise ValueError("unknown deploy test command " + line)


class DeployShardsTest(unittest.TestCase):
    def test_every_test_is_assigned_once(self):
        self.assertCountEqual(assignments((ROOT / "Makefile").read_text()), inventory(ROOT))
