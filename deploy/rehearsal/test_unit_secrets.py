"""Each unit is handed only the secrets.env keys its program reads, and every
unit's files are closed to other users (docs/manual/server.md, "Where the
secrets live" and "Who can read what a unit writes"; ADR 0028).

Synthetic values only: no real secret or configuration appears here.
"""
import ast
import os
from pathlib import Path
import re
import tempfile
import unittest

import test_roth

ROOT = Path(__file__).resolve().parents[2]
UNITS = ROOT / "deploy/systemd"
MAC_UNITS = ROOT / "deploy/mac-mini/systemd"
UNLOCKED = "/run/trend-investing/secrets"

# The view each unit loads as its "secrets" credential; None: it loads none.
VIEW_OF_UNIT = {
    "ti-engine@.service": None,
    "ti-data.service": "data",
    "ti-data@.service": "data",
    "ti-flex@.service": "flex",
    "ti-reporter@.service": "reporter",
    "ti-unit-failed@.service": "reporter",
}

# 0027 where the unit's group must read what it writes (the ti-trader units:
# the dashboard, the reporter and the data job read the engines' logs, and
# ti-operator is in that group); 0077 where nobody else reads.
UMASK_OF_UNIT = {
    "ti-adapter-boost.service": "0027",
    "ti-adapter@.service": "0027",
    "ti-clock-check.service": "0077",
    "ti-cpu-steal.service": "0027",
    "ti-dashboard.service": "0027",
    "ti-data.service": "0027",
    "ti-data@.service": "0027",
    "ti-engine@.service": "0027",
    "ti-flex@.service": "0027",
    "ti-gateway-guard.service": "0077",
    "ti-gateway-heal@.service": "0077",
    "ti-gateway.service": "0027",
    "ti-gateway@.service": "0027",
    "ti-memory.service": "0027",
    "ti-network-watchdog.service": "0077",
    "ti-ntfy.service": "0077",
    "ti-reporter@.service": "0027",
    "ti-unit-failed@.service": "0027",
}


def directives(path):
    return [line.strip() for line in path.read_text().splitlines()
            if line.strip() and not line.lstrip().startswith("#")]


# A setting's name as a whole string: upper case, with an underscore.
NAME = r"[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+"


def setting_names(*paths):
    """Every setting's name written out as a string in the programs' files,
    tests left out. A name built from parts is not seen."""
    names = set()
    for path in paths:
        for source in sorted(path.rglob("*")) if path.is_dir() else [path]:
            if source.suffix == ".py" and "tests" not in source.parts:
                names.update(node.value for node in ast.walk(ast.parse(source.read_text()))
                             if isinstance(node, ast.Constant) and isinstance(node.value, str)
                             and re.fullmatch(NAME, node.value))
            elif source.suffix == ".go" and not source.name.endswith("_test.go"):
                names.update(re.findall('["`](' + NAME + ')["`]', source.read_text()))
    return names


# The names above that are not read from the secrets file: systemd's own
# variables, the units' Environment= lines, and the prefix flex.py searches
# an account file for. A name in neither this table nor the view fails the
# test until it is put in one of them.
NOT_SECRETS_FILE = {
    "data": {"CREDENTIALS_DIRECTORY", "TI_DATA_DIR"},
    "flex": {"TI_IBKR_FLEX"},
    "reporter": {"INVOCATION_ID", "MONITOR_INVOCATION_ID", "MONITOR_UNIT"},
}


class UnitFileTests(unittest.TestCase):

    def test_every_service_sets_its_umask(self):
        services = {p.name: p for folder in (UNITS, MAC_UNITS) for p in folder.glob("ti-*.service")}
        self.assertEqual(sorted(services), sorted(UMASK_OF_UNIT), "a new unit needs its UMask= decided here")
        for name, umask in UMASK_OF_UNIT.items():
            with self.subTest(unit=name):
                found = [d for d in directives(services[name]) if d.startswith("UMask=")]
                self.assertEqual(found, ["UMask=" + umask])

    def test_no_unit_loads_the_whole_secrets_file(self):
        for path in [*UNITS.rglob("*"), *MAC_UNITS.rglob("*")]:
            if path.is_file():
                for d in directives(path):
                    with self.subTest(unit=path.name, directive=d):
                        self.assertFalse(d.startswith(("LoadCredential=", "EnvironmentFile="))
                                         and d.endswith(UNLOCKED + "/secrets.env"))

    def test_no_command_hands_a_transient_unit_the_whole_secrets_file(self):
        whole = re.compile(r"LoadCredential=\w+:" + re.escape(UNLOCKED) + r"/secrets\.env\b")
        for path in [ROOT / "README.md", *(ROOT / "docs").rglob("*.md"), *(ROOT / "deploy").rglob("*.sh")]:
            for n, line in enumerate(path.read_text().splitlines(), 1):
                if whole.search(line):
                    with self.subTest(file=str(path.relative_to(ROOT)), line=n):
                        self.fail("hands the whole secrets file over; use the program's view")

    def test_each_unit_loads_and_asserts_only_its_view(self):
        for name, view in VIEW_OF_UNIT.items():
            with self.subTest(unit=name):
                ds = directives(UNITS / name)
                loads = [d for d in ds if d.startswith("LoadCredential=secrets:")]
                if view is None:
                    self.assertEqual(loads, [])
                    continue
                path = "{}/units/{}.env".format(UNLOCKED, view)
                self.assertEqual(loads, ["LoadCredential=secrets:" + path])
                self.assertIn("AssertPathExists=" + path, ds)
                self.assertNotIn("AssertPathExists={}/secrets.env".format(UNLOCKED), ds)


class ViewTests(unittest.TestCase):
    """The views ti-secrets writes into the tmpfs, with the real functions."""

    phrase = "synthetic view passphrase"
    content = ("# a comment naming TI_NTFY_TOPIC=commented\n"
               "MASSIVE_API_KEY=synthetic-massive\n"
               "TI_NTFY_TOPIC=synthetic-topic\n"
               "  TI_PUSHOVER_USER_KEY = synthetic-user\n"
               "TI_HEARTBEAT_URL=https://heartbeat.invalid/synthetic\n"
               "TI_GITHUB_ISSUES_TOKEN=synthetic-gh\n"
               "TI_IBKR_FLEX_TOKEN=synthetic-flex\n"
               "TI_IBKR_FLEX_QUERY_ID=111\n"
               "TI_IBKR_FLEX_TRADES_QUERY_ID=222\n"
               "IBKR_ACCOUNT_TRAD_IRA=U0000001\n"
               "IBKR_ACCOUNT_ROTH_IRA=U0000002\n"
               "TI_UNKNOWN_KEY=synthetic-unknown\n")
    expected = {
        "data": ["MASSIVE_API_KEY=synthetic-massive"],
        "flex": ["TI_IBKR_FLEX_TOKEN=synthetic-flex", "TI_IBKR_FLEX_QUERY_ID=111",
                 "TI_IBKR_FLEX_TRADES_QUERY_ID=222"],
        # The reporter's view keeps each line's number: a line it is not
        # handed is blank.
        "reporter": ["", "", "TI_NTFY_TOPIC=synthetic-topic", "  TI_PUSHOVER_USER_KEY = synthetic-user",
                     "TI_HEARTBEAT_URL=https://heartbeat.invalid/synthetic", "TI_GITHUB_ISSUES_TOKEN=synthetic-gh",
                     "", "", "", "", "", ""],
    }

    command = test_roth.IRAFirstEditTests.command
    ok = test_roth.IRAFirstEditTests.ok

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.folder = Path(self.temp.name)
        self.run = self.folder / "run"
        self.run.mkdir()
        self.plain = self.folder / "plain"
        self.plain.write_text(self.content)
        self.editor = self.folder / "editor"
        # The edit: the owner removes the Massive key and adds a reporter key.
        self.editor.write_text("#!/bin/sh\nsed -i.bak '/^MASSIVE_API_KEY=/d' \"$1\" && rm -f \"$1.bak\"\n"
                               "printf 'TI_NTFY_SERVER=http://127.0.0.1:2586\\n' >>\"$1\"\n")
        self.editor.chmod(0o700)
        self.ok(self.command('''new_work stage
read_secret phrase test
encrypt_checked tmp "$phrase" "$1" secrets.env
commit "$tmp" secrets.env''', str(self.plain), phrases=(self.phrase,)))

    def views(self):
        folder = self.run / "units"
        return {p.name[:-len(".env")]: p.read_text().splitlines()
                for p in folder.iterdir()} if folder.is_dir() else {}

    def test_unlock_writes_each_view_with_only_its_keys(self):
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        self.assertEqual((self.run / "secrets.env").read_text(), self.content)
        self.assertEqual(self.views(), self.expected)
        self.assertEqual((self.run / "units").stat().st_mode & 0o777, 0o700)
        for view in self.expected:
            self.assertEqual((self.run / "units" / (view + ".env")).stat().st_mode & 0o777, 0o600)
        # A second unlock keeps them: the sweep of unlocked copies whose
        # encrypted file is gone does not take the views.
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        self.assertEqual(self.views(), self.expected)

    def test_edit_of_secrets_remakes_the_views_and_lock_removes_them(self):
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        self.ok(self.command('cmd_edit secrets.env', phrases=(self.phrase,)))
        views = self.views()
        self.assertEqual(views["data"], [])
        self.assertEqual(views["reporter"], self.expected["reporter"][1:] + ["TI_NTFY_SERVER=http://127.0.0.1:2586"])
        self.ok(self.command("cmd_lock"))
        self.assertEqual(list(self.run.iterdir()), [])

    def unlocked_state(self):
        """Every encrypted file and every unlocked file, by its bytes."""
        return {str(p.relative_to(self.folder)): p.read_bytes()
                for p in self.folder.rglob("*")
                if p.is_file() and (p.suffix == ".gpg" or self.run in p.parents)}

    # A stand-in awk that fails while the reporter's view is made, the other
    # views and every other awk run as before: a view that cannot be made.
    failing_view = ('awk() { case " $* " in *" view=reporter "*) return 1 ;; esac; command awk "$@"; }\n')

    def test_an_unchanged_edit_repairs_a_missing_and_a_damaged_view(self):
        # An edit that leaves secrets.env as it was still makes every view
        # again from it (docs/manual/server.md, "Where the secrets live"), so
        # a view removed or changed since the unlock is repaired.
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        (self.run / "units/data.env").unlink()
        (self.run / "units/flex.env").write_text("TI_IBKR_FLEX_TOKEN=tampered\n")
        gpg = (self.folder / "secrets.env.gpg").read_bytes()
        self.editor.write_text("#!/bin/sh\n:\n")
        result = self.ok(self.command("cmd_edit secrets.env", phrases=(self.phrase,)))
        self.assertEqual(self.views(), self.expected)
        self.assertEqual((self.run / "secrets.env").read_text(), self.content)
        self.assertEqual((self.folder / "secrets.env.gpg").read_bytes(), gpg)
        self.assertIn("unchanged", result.stdout)

    def test_an_edit_whose_view_cannot_be_made_publishes_nothing(self):
        # Every view is made into a temporary file first; one that fails
        # stops the edit before the encrypted file, the unlocked copy or any
        # view is replaced, and it says nothing changed.
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        before = self.unlocked_state()
        result = self.command(self.failing_view + "cmd_edit secrets.env", phrases=(self.phrase,))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("nothing changed", result.stderr)
        self.assertIn("reporter", result.stderr)
        self.assertEqual(self.unlocked_state(), before)
        self.assertEqual(sorted(p.name for p in self.run.rglob(".*")), [])

    def test_an_unchanged_edit_whose_view_cannot_be_made_publishes_nothing(self):
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        (self.run / "units/flex.env").write_text("TI_IBKR_FLEX_TOKEN=tampered\n")
        before = self.unlocked_state()
        self.editor.write_text("#!/bin/sh\n:\n")
        result = self.command(self.failing_view + "cmd_edit secrets.env", phrases=(self.phrase,))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("nothing changed", result.stderr)
        self.assertEqual(self.unlocked_state(), before)

    def test_an_unlock_whose_view_cannot_be_made_unlocks_nothing(self):
        result = self.command(self.failing_view + "cmd_unlock", phrases=(self.phrase,))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("nothing changed", result.stderr)
        self.assertEqual([p for p in self.run.rglob("*") if not p.is_dir()], [])

    def test_migrate_whose_view_cannot_be_made_replaces_no_view(self):
        (self.run / "secrets.env").write_text(self.content)
        self.ok(self.command("cmd_migrate"))
        (self.run / "units/data.env").unlink()
        before = self.unlocked_state()
        result = self.command(self.failing_view + "cmd_migrate")
        self.assertNotEqual(result.returncode, 0)
        # The login rename runs before the views, so migrate claims only
        # that no view was replaced, not that nothing changed.
        self.assertIn("no view was replaced", result.stderr)
        self.assertNotIn("nothing changed", result.stderr)
        self.assertEqual(self.unlocked_state(), before)

    def test_an_edit_cut_short_after_its_commit_leaves_no_old_view(self):
        # The views are never older than the encrypted file: a changed edit
        # removes them before the new encrypted file is renamed in, so one
        # stopped after that rename (here its check that the new file
        # decrypts to what was written) leaves no view at all.
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        failing_check = 'cmp() { case " $* " in *.after*) return 1 ;; esac; command cmp "$@"; }\n'
        result = self.command(failing_check + "cmd_edit secrets.env", phrases=(self.phrase,))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("run sudo ti-unlock", result.stderr)
        self.assertEqual(self.views(), {})
        self.assertFalse((self.run / "secrets.env").exists())

    def test_an_edit_removes_the_old_views_before_its_commit(self):
        # The same rule from the other side: when the new encrypted file is
        # renamed in, the unlocked copy and every old view are already gone.
        # A stand-in for commit looks first, then runs the real one.
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        looking = ('eval "real_$(declare -f commit)"\n'
                   'commit() {\n'
                   '  if test -e "$run/secrets.env" || compgen -G "$run/units/*.env" >/dev/null; then\n'
                   '    echo "OLD-COPY-AT-COMMIT" >&2; return 1\n'
                   '  fi\n'
                   '  echo "COMMIT-STAND-IN-RAN" >&2\n'
                   '  real_commit "$@"\n'
                   '}\n')
        result = self.command(looking + "cmd_edit secrets.env", phrases=(self.phrase,))
        self.assertIn("COMMIT-STAND-IN-RAN", result.stderr)
        self.assertNotIn("OLD-COPY-AT-COMMIT", result.stderr)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.views()["data"], [])

    def test_views_are_renamed_in_before_the_unlocked_secrets(self):
        # publish renames the views first and the unlocked secrets.env last
        # (docs/manual/server.md, "Where the secrets live"): a rename of
        # secrets.env that fails leaves every view already new.
        failing_rename = 'mv() { case "${*: -1}" in */run/secrets.env) return 1 ;; esac; command mv "$@"; }\n'
        result = self.command(failing_rename + "cmd_unlock", phrases=(self.phrase,))
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.views(), self.expected)
        self.assertFalse((self.run / "secrets.env").exists())

    def test_migrate_makes_the_views_from_an_unlocked_copy_without_a_passphrase(self):
        # A server unlocked before this ti-secrets was installed has
        # secrets.env in the tmpfs and no views: provision.sh services runs
        # migrate, which makes them, asking for nothing.
        (self.run / "secrets.env").write_text(self.content)
        self.ok(self.command("cmd_migrate"))
        self.assertEqual(self.views(), self.expected)

    def test_a_malformed_line_reaches_the_reporter_by_number_and_never_by_text(self):
        # The reporter reports "the secrets file's line N is not KEY=VALUE"
        # (cmd/reporter/notify.go, withSecretsFile), so its view holds a
        # line of that kind at N, with none of the owner's text.
        lines = ["# a comment with no equals sign", "MASSIVE_API_KEY=synthetic-massive",
                 "TI_NTFY_SERVER http://hidden.invalid:2586", "",
                 "TI_PUSHOVER_URL: https://hidden.invalid/?a=b", "=hidden-value", "export TI_HEARTBEAT_URL=hidden",
                 "TI_IBKR_FLEX_TOKEN=synthetic-flex", "TI_NTFY_TOPIC=synthetic-topic\r", "\r"]
        (self.run / "secrets.env").write_bytes(("\n".join(lines) + "\n").encode())
        result = self.ok(self.command("cmd_migrate"))
        reporter = (self.run / "units/reporter.env").read_bytes().decode().split("\n")
        self.assertEqual(reporter, ["", "", "malformed", "", "malformed", "malformed", "malformed", "",
                                    "TI_NTFY_TOPIC=synthetic-topic\r", "", ""])
        # The other programs run as before: a typo in one line stops neither.
        self.assertEqual(self.views()["data"], ["MASSIVE_API_KEY=synthetic-massive"])
        self.assertEqual(self.views()["flex"], ["TI_IBKR_FLEX_TOKEN=synthetic-flex"])
        for text in (result.stdout, result.stderr, *(p.read_text() for p in (self.run / "units").iterdir())):
            self.assertNotIn("hidden", text)

    def test_locked_secrets_make_no_views(self):
        self.ok(self.command("cmd_migrate"))
        self.assertEqual(list(self.run.iterdir()), [])

    # The plain-text files a command stages in the tmpfs before publishing
    # them, under the fixed names stage_file and stage_views give them, as a
    # command killed outright (SIGKILL, OOM) before its cleanup leaves them.
    staged_leftovers = (".secrets.env.new.KILLED", "accounts/.boost.env.new.KILLED",
                        "units/.data.env.new.KILLED")

    def test_the_sweep_removes_plain_text_staging_left_by_a_killed_command(self):
        # Every command sweeps, under the lock, what one cut short left in
        # the tmpfs (docs/manual/server.md, "Where the secrets live"),
        # naming each file and never printing what it held.
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        (self.run / "accounts").mkdir()
        for name in self.staged_leftovers:
            (self.run / name).write_text("SYNTHETIC_LEFTOVER=synthetic-value\n")
        result = self.ok(self.command("sweep_stale_temps"))
        for name in self.staged_leftovers:
            self.assertFalse((self.run / name).exists(), name)
            self.assertIn(str(self.run / name), result.stderr)
        self.assertNotIn("synthetic-value", result.stderr + result.stdout)
        # A passphrase change refuses on encrypted leftovers only.
        (self.run / self.staged_leftovers[0]).write_text("x\n")
        self.ok(self.command("refuse_stale_temps"))

    def test_the_sweep_keeps_every_other_file_in_the_tmpfs(self):
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        outside = self.folder / "outside"
        outside.write_text("kept\n")
        others = (".secrets.env.keep", "units/.data.new.KEEP", "units/data.env.new.KEEP",
                  "secrets.env.new.KEEP")
        for name in others:
            (self.run / name).write_text("kept\n")
        before = self.unlocked_state()
        (self.run / ".secrets.env.new.LINK").symlink_to(outside)
        self.ok(self.command("sweep_stale_temps"))
        # The link is removed itself, never followed out of the tmpfs.
        self.assertFalse((self.run / ".secrets.env.new.LINK").is_symlink())
        self.assertEqual(outside.read_text(), "kept\n")
        self.assertEqual(self.unlocked_state(), before)

    def test_the_sweep_removes_a_work_folder_left_by_a_killed_command(self):
        # A killed unlock or edit leaves its new_work folder in the tmpfs,
        # holding decrypted text (docs/manual/server.md, "Where the secrets
        # live"): the sweep removes it, naming it and never what it held.
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        before = self.unlocked_state()
        work = self.run / ".work.KILLED"
        (work / "inner").mkdir(parents=True)
        (work / "inner" / "secrets.env").write_text("SYNTHETIC_LEFTOVER=synthetic-value\n")
        outside = self.folder / "outside"
        outside.mkdir()
        (outside / "kept").write_text("kept\n")
        (self.run / ".work.LINK").symlink_to(outside)
        result = self.ok(self.command("sweep_stale_temps"))
        self.assertFalse(work.exists())
        self.assertIn(str(work), result.stderr)
        self.assertNotIn("synthetic-value", result.stderr + result.stdout)
        # A link of that name is removed itself, never followed.
        self.assertFalse((self.run / ".work.LINK").is_symlink())
        self.assertEqual((outside / "kept").read_text(), "kept\n")
        self.assertEqual(self.unlocked_state(), before)

    def test_the_sweep_skips_a_tmpfs_folder_that_is_a_link(self):
        # Fail closed: a units/ that is a link is not swept through, so
        # nothing outside the tmpfs is removed.
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        outside = self.folder / "outside"
        outside.mkdir()
        (outside / ".data.env.new.X").write_text("kept\n")
        units = self.run / "units"
        for p in units.iterdir():
            p.unlink()
        units.rmdir()
        units.symlink_to(outside)
        (self.run / ".secrets.env.new.KILLED").write_text("x\n")
        result = self.ok(self.command("sweep_stale_temps"))
        self.assertEqual((outside / ".data.env.new.X").read_text(), "kept\n")
        self.assertIn(str(units) + " is a link", result.stderr)
        # The rest of the tmpfs is still swept.
        self.assertFalse((self.run / ".secrets.env.new.KILLED").exists())

    def test_the_sweep_skips_an_accounts_folder_that_is_a_link(self):
        # Fail closed: an accounts/ that is a link is not swept through.
        self.ok(self.command("cmd_unlock", phrases=(self.phrase,)))
        outside = self.folder / "outside-accounts"
        outside.mkdir()
        (outside / ".boost.env.new.X").write_text("kept\n")
        accounts = self.run / "accounts"
        if accounts.is_dir() and not accounts.is_symlink():
            for p in accounts.iterdir():
                p.unlink()
            accounts.rmdir()
        accounts.symlink_to(outside)
        (self.run / ".secrets.env.new.KILLED").write_text("x\n")
        result = self.ok(self.command("sweep_stale_temps"))
        self.assertEqual((outside / ".boost.env.new.X").read_text(), "kept\n")
        self.assertIn(str(accounts) + " is a link", result.stderr)
        self.assertFalse((self.run / ".secrets.env.new.KILLED").exists())

    def test_the_sweep_skips_everything_when_the_tmpfs_is_a_link(self):
        outside = self.folder / "outside"
        (outside / "units").mkdir(parents=True)
        (outside / ".work.X").mkdir()
        (outside / ".work.X" / "kept").write_text("kept\n")
        (outside / ".secrets.env.new.X").write_text("kept\n")
        (outside / "units" / ".data.env.new.X").write_text("kept\n")
        self.assertEqual(list(self.run.iterdir()), [])
        self.run.rmdir()
        self.run.symlink_to(outside)
        result = self.ok(self.command("sweep_stale_temps"))
        for name in (".work.X/kept", ".secrets.env.new.X", "units/.data.env.new.X"):
            self.assertEqual((outside / name).read_text(), "kept\n", name)
        self.assertIn(str(self.run) + " is a link", result.stderr)

    def test_views_name_every_key_their_programs_read(self):
        keys = {}
        for view in ("data", "flex", "reporter"):
            result = self.ok(self.command('view_keys "$1"', view))
            keys[view] = set(result.stdout.split())
        # Flex reads its secrets file in flex.py alone; the reporter's file is
        # a fallback for every getenv it makes (withSecretsFile).
        programs = {"data": ROOT / "adapter/marketdata", "flex": ROOT / "adapter/ibkr/flex.py",
                    "reporter": ROOT / "cmd/reporter"}
        for view, program in programs.items():
            with self.subTest(view=view):
                self.assertEqual(setting_names(program) - NOT_SECRETS_FILE[view], keys[view])
        for view, names in keys.items():
            self.assertNotIn("MASSIVE_API_KEY", names - ({"MASSIVE_API_KEY"} if view == "data" else set()))
            self.assertFalse({n for n in names if n.startswith("IBKR_ACCOUNT_")}, view)


if __name__ == "__main__":
    unittest.main()
