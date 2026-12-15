"""Each unit is handed only the secrets.env keys its program reads, and every
unit's files are closed to other users (docs/manual/server.md, "Where the
secrets live" and "Who can read what a unit writes"; ADR 0028).

Synthetic values only: no real secret or configuration appears here.
"""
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
    "ti-ntfy.service": "0077",
    "ti-reporter@.service": "0027",
    "ti-unit-failed@.service": "0027",
}


def directives(path):
    return [line.strip() for line in path.read_text().splitlines()
            if line.strip() and not line.lstrip().startswith("#")]


def literal_keys(folder, pattern):
    keys = set()
    for path in folder.rglob("*"):
        if path.is_file() and path.suffix in (".go", ".py") and not path.name.endswith("_test.go") \
                and "tests" not in path.parts:
            keys.update(re.findall(pattern, path.read_text()))
    return keys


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
        "reporter": ["TI_NTFY_TOPIC=synthetic-topic", "  TI_PUSHOVER_USER_KEY = synthetic-user",
                     "TI_HEARTBEAT_URL=https://heartbeat.invalid/synthetic", "TI_GITHUB_ISSUES_TOKEN=synthetic-gh"],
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
        self.assertEqual(views["reporter"], self.expected["reporter"] + ["TI_NTFY_SERVER=http://127.0.0.1:2586"])
        self.ok(self.command("cmd_lock"))
        self.assertEqual(list(self.run.iterdir()), [])

    def test_migrate_makes_the_views_from_an_unlocked_copy_without_a_passphrase(self):
        # A server unlocked before this ti-secrets was installed has
        # secrets.env in the tmpfs and no views: provision.sh services runs
        # migrate, which makes them, asking for nothing.
        (self.run / "secrets.env").write_text(self.content)
        self.ok(self.command("cmd_migrate"))
        self.assertEqual(self.views(), self.expected)

    def test_locked_secrets_make_no_views(self):
        self.ok(self.command("cmd_migrate"))
        self.assertEqual(list(self.run.iterdir()), [])

    def test_views_name_every_key_their_programs_read(self):
        keys = {}
        for view in ("data", "flex", "reporter"):
            result = self.ok(self.command('view_keys "$1"', view))
            keys[view] = set(result.stdout.split())
        self.assertEqual(keys["data"], {"MASSIVE_API_KEY"})
        flex = literal_keys(ROOT / "adapter/ibkr", r'"(TI_IBKR_FLEX_[A-Z_]+)"')
        self.assertEqual(keys["flex"], flex)
        # The reporter's secrets file is a fallback for every getenv it makes
        # (withSecretsFile), so every name it reads is in its view.
        reporter = literal_keys(ROOT / "cmd/reporter", r'"(TI_[A-Z0-9_]+)"')
        self.assertTrue(reporter <= keys["reporter"], sorted(reporter - keys["reporter"]))
        for view, names in keys.items():
            self.assertNotIn("MASSIVE_API_KEY", names - ({"MASSIVE_API_KEY"} if view == "data" else set()))
            self.assertFalse({n for n in names if n.startswith("IBKR_ACCOUNT_")}, view)


if __name__ == "__main__":
    unittest.main()
