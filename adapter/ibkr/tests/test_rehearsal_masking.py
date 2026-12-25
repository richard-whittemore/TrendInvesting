"""The paper rehearsal's failure output prints no account number.

On a failure the rehearsal prints the failure's text, the adapter's log and
every captured engine .out file; the engine's diagnostics can name account
numbers (an approval that does not match names both). All of it passes
through the adapter's masking first (ADR 0028, the account numbers are
secrets; docs/manual/paper-trading.md, "your account number is never
printed").
"""
import io
import os
import sys
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import rehearse_paper

# Synthetic account-shaped numbers: the rehearsal's own and a second, as an
# approval mismatch names both.
CONFIGURED = rehearse_paper.SYNTHETIC_ACCOUNT
OTHER = "DU0000002"


def failing_rehearsal(message, files):
    """A stand-in for rehearse that writes files into its work folder, then fails with message."""
    def rehearse(work, account):
        for name, text in files.items():
            (Path(work) / name).write_text(text)
        raise rehearse_paper.RehearsalFailed(message)
    return rehearse


def crashing_rehearsal(error, files):
    """A stand-in for rehearse that writes files into its work folder, then raises an unexpected error."""
    def rehearse(work, account):
        for name, text in files.items():
            (Path(work) / name).write_text(text)
        raise error
    return rehearse


class RehearsalFailureMaskingTests(unittest.TestCase):
    def fail_with(self, message, files, account="", stand_in=None):
        out = io.StringIO()
        with mock.patch.dict(os.environ, {"TI_REHEARSAL_ACCOUNT": account}), \
                mock.patch.object(rehearse_paper, "rehearse", stand_in or failing_rehearsal(message, files)), \
                redirect_stdout(out):
            status = rehearse_paper.main()
        self.assertEqual(status, 1, out.getvalue())
        return out.getvalue()

    def test_an_approval_mismatch_at_the_engine_start_prints_no_account_number(self):
        diagnostic = "approval account {} does not match the configured account {}".format(OTHER, CONFIGURED)
        out = self.fail_with("the engine stopped at its start: " + diagnostic,
                             {"engine.out": diagnostic + "\n",
                              "adapter.log": "reconciling account {}\n".format(CONFIGURED)})
        self.assertIn("FAIL: the engine stopped at its start: approval account <account> does not match the "
                      "configured account <account>", out)
        self.assertIn("engine.out:\napproval account <account> does not match the configured account <account>",
                      out)
        self.assertIn("adapter log:\nreconciling account <account>", out)
        self.assertNotIn(CONFIGURED, out)
        self.assertNotIn(OTHER, out)

    def test_every_captured_engine_log_is_masked(self):
        out = self.fail_with("the adapter stopped", {"engine.out": "run on {}\n".format(CONFIGURED),
                                                     "engine-resumed.out": "run on {}\n".format(OTHER)})
        self.assertIn("engine.out:\nrun on <account>", out)
        self.assertIn("engine-resumed.out:\nrun on <account>", out)
        self.assertNotIn(CONFIGURED, out)
        self.assertNotIn(OTHER, out)

    def test_the_configured_account_is_masked_even_when_not_account_shaped(self):
        # A paper account the pattern does not catch is masked as the
        # configured one (masking.mask_accounts).
        account = "DUtest"
        out = self.fail_with("the engine stopped at its start: configured {}".format(account),
                             {"engine.out": "configured {}\n".format(account)}, account=account)
        self.assertNotIn(account, out)
        self.assertIn("FAIL: the engine stopped at its start: configured <account>", out)

    def test_an_unexpected_error_is_masked_and_its_logs_are_printed(self):
        # Any other error out of the rehearsal (a KeyError from a payload, a
        # ValueError reading a log) is still a failure whose text and logs are
        # masked before printing, never a raw traceback.
        error = KeyError("no fill for {} in the payload".format(OTHER))
        out = self.fail_with(None, None, stand_in=crashing_rehearsal(
            error, {"engine.out": "run on {}\n".format(CONFIGURED),
                    "adapter.log": "reconciling account {}\n".format(CONFIGURED)}))
        self.assertIn("FAIL: unexpected KeyError: 'no fill for <account> in the payload'", out)
        self.assertIn("adapter log:\nreconciling account <account>", out)
        self.assertIn("engine.out:\nrun on <account>", out)
        self.assertNotIn(CONFIGURED, out)
        self.assertNotIn(OTHER, out)


if __name__ == "__main__":
    unittest.main()
