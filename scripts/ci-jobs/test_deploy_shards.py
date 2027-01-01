"""Each deploy test runs once across the make targets used by CI (docs/development.md, "What CI runs")."""
from pathlib import Path
import re
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
SHARD_IDS = ("1", "2", "3", "4", "5", "6", "7", "8", "9")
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


def read_makefile(root):
    """Reject higher-priority makefiles (docs/development.md, "What CI runs").

    On a case-insensitive Mac, only the directory entry distinguishes makefile from Makefile.
    """
    if (root / "GNUmakefile").exists():
        raise ValueError("Make would prefer GNUmakefile to Makefile")
    for path in root.iterdir():
        if path.name == "makefile":
            raise ValueError(f"Make would prefer {path.name} to Makefile")
    return (root / "Makefile").read_text()


def shard_rules(makefile):
    """Read literal, single-target rules only (docs/development.md, "What CI runs").

    A continued comment, a definition or a second rule can hide or replace a recipe.
    Refuse forms that require Make expansion to decide which commands belong to a shard.
    """
    if re.search(r"(?m)^[ \t]*(?:ifeq|ifneq|ifdef|ifndef)\b", makefile):
        raise ValueError("conditional directive in the Makefile")
    if re.search(r"(?m)^[ \t]*(?:[\w.-]+[ \t]+)*\.IGNORE[ \t]*:", makefile):
        raise ValueError(".IGNORE can suppress a shard failure")
    if re.search(r"\\\n(?!\t)|\$[({]\s*eval\b", makefile):
        raise ValueError("continued directive or eval in the Makefile")
    targets, phony, checks = [], set(), []
    recipe = None
    for line in makefile.splitlines():
        if line.startswith("\t"):
            if recipe is None:
                raise ValueError("tab outside a Makefile rule " + line)
            recipe.append(line)
            continue
        if line.endswith("\\"):
            raise ValueError("continued Makefile line " + line)
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        recipe = None
        variable = re.match(r"(?:export )?(\w+)\s*[:?+]?=", line)
        if variable:
            if variable[1] in {"MAKEFLAGS", "GNUMAKEFLAGS", "SHELL"}:
                raise ValueError("unsupported Makefile setting " + line)
            continue
        rule = re.fullmatch(r"(\.PHONY|[\w-]+):([^$]*)", line)
        if not rule:
            raise ValueError("unsupported Makefile directive or rule " + line)
        name, prerequisites = rule.groups()
        recipe = []
        if name == ".PHONY":
            names = prerequisites.partition("#")[0].split()
            if not all(re.fullmatch(r"[\w-]+", target) for target in names):
                raise ValueError("expected literal .PHONY targets " + line)
            phony.update(names)
        elif name == "deploy-shards-check":
            checks.append((prerequisites, recipe))
        elif name == "deploy-test" or name.startswith("deploy-test-"):
            targets.append((name, prerequisites, recipe))
        elif "=" in prerequisites:
            recipe = None
    if checks != [("", ["\tcd scripts/ci-jobs && python3 -m unittest test_deploy_shards"])]:
        raise ValueError("expected exactly one deploy-shards-check rule running the inventory")
    if not {"deploy-test", "deploy-shards-check", *SHARDS} <= phony:
        raise ValueError("deploy targets must be phony")
    if sorted(name for name, _, _ in targets) != sorted(("deploy-test", *SHARDS)):
        raise ValueError("unexpected or missing deploy-test target")
    return targets


def assignments(makefile):
    """Read only direct shell invocations and the grouped unittest commands. Reject any other recipe."""
    for name, prerequisites, recipe in shard_rules(makefile):
        if name == "deploy-test":
            if tuple(prerequisites.split()) != SHARDS or recipe:
                raise ValueError("deploy-test must run exactly the shard targets")
            continue
        if prerequisites != " deploy-shards-check" or not recipe:
            raise ValueError("empty or unchecked shard " + name)
        for line in recipe:
            if re.match(r"\t[ \t@+]*-", line):
                raise ValueError("shard cannot ignore a failed command " + line)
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
    def test_make_cannot_select_another_makefile(self):
        for name in ("GNUmakefile", "makefile"):
            with self.subTest(name=name), tempfile.TemporaryDirectory() as folder:
                root = Path(folder)
                (root / name).write_text("include Makefile\n.IGNORE:\n")
                if not (root / "Makefile").exists():
                    (root / "Makefile").touch()
                with self.assertRaises(ValueError):
                    read_makefile(root)

    def test_mixed_case_gnu_makefile_follows_filesystem_lookup(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            (root / "Makefile").write_text("all:\n")
            (root / "GNUMakefile").write_text(".IGNORE:\n")
            if (root / "GNUmakefile").exists():
                with self.assertRaises(ValueError):
                    read_makefile(root)
            else:
                self.assertEqual(read_makefile(root), "all:\n")

    def test_tab_indented_directives_outside_rules_are_refused(self):
        makefile = (ROOT / "Makefile").read_text()
        for directive in ("\tMAKEFLAGS += -i", "\tinclude overrides.mk"):
            with self.subTest(directive=directive), self.assertRaises(ValueError):
                list(assignments(directive + "\n" + makefile))

    def test_inventory_check_has_one_exact_recipe(self):
        makefile = (ROOT / "Makefile").read_text()
        check = "deploy-shards-check:\n\tcd scripts/ci-jobs && python3 -m unittest test_deploy_shards\n"
        self.assertEqual(makefile.count(check), 1)
        for extra in ("deploy-shards-check:\n\ttrue\n", "\ttrue\n"):
            with self.subTest(extra=extra), self.assertRaises(ValueError):
                list(assignments(makefile.replace(check, check + extra)))

    def test_phony_inline_recipe_does_not_declare_targets(self):
        makefile = (ROOT / "Makefile").read_text()
        changed = makefile.replace(".PHONY: deploy-shards-check", ".PHONY: other ; deploy-shards-check")
        with self.assertRaises(ValueError):
            list(assignments(changed))

    def test_make_cannot_ignore_a_failed_shard(self):
        makefile = (ROOT / "Makefile").read_text()
        for directive in (".IGNORE:", "  .IGNORE : deploy-test-5", "other .IGNORE: deploy-test-1",
                          "\t.IGNORE: deploy-test-1"):
            with self.subTest(directive=directive), self.assertRaisesRegex(ValueError, r"\.IGNORE"):
                list(assignments(makefile + "\n" + directive + "\n"))

    def test_a_shard_recipe_cannot_ignore_a_failed_command(self):
        makefile = (ROOT / "Makefile").read_text()
        for command in ("./deploy/rehearsal/test-build.sh", "cd deploy/tailscale && python3 -m unittest"):
            self.assertIn("\t" + command, makefile)
            for prefix in ("-", "@-", " -"):
                with self.subTest(command=command, prefix=prefix), self.assertRaisesRegex(ValueError, "ignore"):
                    list(assignments(makefile.replace("\t" + command, "\t" + prefix + command)))

    def test_an_ignored_command_on_the_last_line_is_refused(self):
        makefile = (ROOT / "Makefile").read_text()
        tail = makefile.index(SHARDS[-1] + ": deploy-shards-check")
        end = makefile.index("\n\n", tail)
        with self.assertRaises(ValueError):
            list(assignments(makefile[:end] + "\n\t-./deploy/rehearsal/test-build.sh"))

    def test_each_shard_must_be_phony(self):
        makefile = (ROOT / "Makefile").read_text()
        start = ".PHONY: deploy-shards-check "
        self.assertIn(start + "deploy-test-1 ", makefile)
        for replacement in (start, start + "# deploy-test-1 "):
            with self.subTest(replacement=replacement), self.assertRaises(ValueError):
                list(assignments(makefile.replace(start + "deploy-test-1 ", replacement)))

    def test_inventory_refuses_hidden_or_overridden_recipes(self):
        makefile = (ROOT / "Makefile").read_text()
        rule = "deploy-test-5: deploy-shards-check\n\t./deploy/rehearsal/test-release.sh classes\n"
        self.assertEqual(makefile.count(rule), 1)
        for replacement in ("define unused\n" + rule + "endef\n",
                            rule.replace("\n\t", "\n# continued comment \\\n\t"),
                            rule + "deploy-test-5 :\n\ttrue\n",
                            rule + "other deploy-test-5:\n\ttrue\n",
                            rule + "include overrides.mk\n",
                            ".ONESHELL:\n" + rule,
                            ".RECIPEPREFIX := >\n" + rule,
                            "MAKEFLAGS += -i\n" + rule,
                            "MAKEFLAGS:= -i\n" + rule,
                            rule + "$(eval deploy-test-5: ; true)\n"):
            with self.subTest(replacement=replacement), self.assertRaises(ValueError):
                list(assignments(makefile.replace(rule, replacement)))

    def test_a_conditional_directive_in_the_makefile_is_refused(self):
        makefile = (ROOT / "Makefile").read_text()
        rule = "deploy-test-5: deploy-shards-check\n\t./deploy/rehearsal/test-release.sh classes\n"
        state = "\t./deploy/rehearsal/test-release.sh state\n"
        self.assertEqual((makefile.count(rule), makefile.count(rule.split("\n")[0])), (1, 1))
        for changed in (makefile.replace(rule, "ifndef CI\n" + rule + "endif\n"),
                        makefile.replace(rule, "  ifeq ($(CI),)\n" + rule + "  endif\n"),
                        makefile.replace(rule, rule + "ifdef CI\n" + state + "endif\n"),
                        makefile.replace(rule, rule + "\tifneq ($(CI),)\n" + state + "\tendif\n")):
            with self.subTest(changed=changed[changed.index("deploy-test-5:") - 30:][:200]):
                with self.assertRaisesRegex(ValueError, "conditional"):
                    list(assignments(changed))

    def test_slow_release_sections_have_separate_shards(self):
        sections = ("engine-snapshots", "engine-recovery", "durability-records", "durability-copies")
        tests = inventory(ROOT)
        for section in sections:
            self.assertIn(RELEASE + " " + section, tests)
        self.assertNotIn(RELEASE + " engine", tests)
        self.assertNotIn(RELEASE + " durability", tests)
        recipes = [recipe for _, _, recipe in shard_rules(read_makefile(ROOT))]
        for section in sections:
            self.assertIn(["\t./" + RELEASE + " " + section], recipes)

    def test_every_test_is_assigned_once(self):
        self.assertCountEqual(assignments(read_makefile(ROOT)), inventory(ROOT))
