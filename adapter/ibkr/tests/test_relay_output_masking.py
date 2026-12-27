"""The relay's operator commands and the sender's account refusal print no account number.

Rule: ADR 0028 (the account numbers are secrets). What the relay's recovery
commands print is pasted into tickets and chats, so every line masks a token
shaped like an IBKR account number as <account>; the files they write keep the
full evidence (docs/manual/redelivery.md). The account numbers here are
synthetic and match the masking pattern.
"""
import ast
import contextlib
import io
import json
import os
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import relay as relay_module
from relay import EndedRunSettlement, ResolveRefused, main
from test_sender import limit_request, paper_harness, paper_sender

ACCOUNT = "DU1234567"
OTHER = "U7654321"


def run_main(argv):
    """main(argv)'s exit status, stdout and stderr."""
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        code = main(argv)
    return code, out.getvalue(), err.getvalue()


class RelayOutputMaskingTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.pending = os.path.join(self.dir.name, "pending.json")
        self.journal = os.path.join(self.dir.name, "engine.jsonl")

    def assert_masked(self, text):
        self.assertNotIn(ACCOUNT, text)
        self.assertNotIn(OTHER, text)
        self.assertIn("<account>", text)

    def test_a_refusal_naming_an_account_prints_it_masked_on_stderr(self):
        refusal = ResolveRefused("the order for account {} is not {}'s".format(ACCOUNT, OTHER))
        with mock.patch.object(relay_module, "resolve", side_effect=refusal):
            code, out, err = run_main(["resolve", self.pending, "tw-1", "--sent", "--reason", "IBKR shows it"])
        self.assertEqual(code, 1)
        self.assertEqual(out, "")
        self.assertTrue(err.startswith("refused: "))
        self.assert_masked(err)

    def test_settle_ended_run_prints_its_torn_line_and_whys_masked(self):
        done = EndedRunSettlement(settled=[], kept=[], sent=[],
                                  withdrawn=[("tw-1", "account {} no longer holds it".format(ACCOUNT))],
                                  refused=[("tw-2", "IBKR shows it in {}".format(OTHER))],
                                  torn='{"account_id": "%s", "client_order_' % ACCOUNT)
        with mock.patch.object(relay_module, "settle_ended_run", return_value=done):
            code, out, err = run_main(["settle-ended-run", self.pending, "--journal", self.journal, "--by", "owner",
                                       "--reason", "the run ended"])
        self.assertEqual(code, 0)
        self.assertEqual(err, "")
        for line in out.splitlines()[:3]:
            with self.subTest(line=line):
                self.assert_masked(line)

    def test_a_set_aside_notice_prints_masked(self):
        entry = json.dumps({"id": "out-1", "payload": {"client_order_id": "tw-1", "account_id": ACCOUNT}})
        with mock.patch.object(relay_module, "resolve_run_ended", return_value=[entry]):
            code, out, err = run_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                       self.journal, "--set-aside-malformed", "--reason", "the run ended"])
        self.assertEqual(code, 0)
        self.assertEqual(err, "")
        self.assert_masked(out.splitlines()[0])


class SenderAccountRefusalTests(unittest.TestCase):
    def test_a_request_for_another_account_is_refused_naming_no_account_number(self):
        h = paper_harness()
        sender = paper_sender(h, [])
        configured = h.conn.config.account_id
        with self.assertRaises(ValueError) as raised:
            sender.send(limit_request(account_id="DU0000002"))
        message = str(raised.exception)
        self.assertNotIn("DU0000002", message)
        self.assertNotIn(configured, message)
        self.assertIn("account", message)
        self.assertEqual(h.fake.placed, [])

    def test_main_prints_only_through_say_which_masks_account_numbers(self):
        tree = ast.parse(Path(relay_module.__file__).read_text())
        funcs = {n.name: n for n in ast.walk(tree) if isinstance(n, ast.FunctionDef)}

        def called_names(node):
            return [c.func.id for c in ast.walk(node) if isinstance(c, ast.Call) and isinstance(c.func, ast.Name)]

        main_calls = called_names(funcs["main"])
        self.assertNotIn("print", main_calls)
        self.assertIn("_say", main_calls)
        self.assertIn("mask_account_numbers", called_names(funcs["_say"]))


if __name__ == "__main__":
    unittest.main()
