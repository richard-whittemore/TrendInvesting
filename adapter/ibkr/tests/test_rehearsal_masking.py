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

    def test_an_unexpected_error_shows_its_traceback_masked(self):
        # The location of an unexpected error is the owner's main diagnostic:
        # its traceback is printed, masked like the rest.
        error = KeyError("no fill for {} in the payload".format(OTHER))
        out = self.fail_with(None, None, stand_in=crashing_rehearsal(error, {}))
        self.assertIn("Traceback (most recent call last):", out)
        self.assertIn("in rehearse", out)
        self.assertIn("KeyError: 'no fill for <account> in the payload'", out)
        self.assertNotIn(OTHER, out)

    def test_a_log_that_is_not_utf8_is_still_printed_masked(self):
        # A captured engine log holding a byte that is not UTF-8 must not
        # turn the failure report into a crash whose traceback carries the
        # unmasked failure text.
        def rehearse(work, account):
            (Path(work) / "engine.out").write_bytes(b"run on " + OTHER.encode() + b" \xff\n")
            raise rehearse_paper.RehearsalFailed("approval account {} does not match".format(OTHER))
        out = self.fail_with(None, None, stand_in=rehearse)
        self.assertIn("FAIL: approval account <account> does not match", out)
        self.assertIn("engine.out:\nrun on <account>", out)
        self.assertNotIn(OTHER, out)

    def test_an_error_while_printing_carries_no_unmasked_context(self):
        # If printing the report itself fails, the error that escapes must
        # not chain the original failure, whose text names the account.
        failure = rehearse_paper.RehearsalFailed("approval account {} does not match".format(OTHER))
        broken = mock.patch.object(rehearse_paper, "_print_failure", side_effect=BrokenPipeError("stdout closed"))
        with mock.patch.dict(os.environ, {"TI_REHEARSAL_ACCOUNT": ""}), \
                mock.patch.object(rehearse_paper, "rehearse", failing_rehearsal(str(failure), {})), broken, \
                self.assertRaises(BrokenPipeError) as raised:
            rehearse_paper.main()
        self.assertIsNone(raised.exception.__context__)

    def test_an_interrupt_whose_context_names_the_account_is_masked(self):
        # Ctrl-C while a failing rehearsal waits in its clean-up leaves the
        # failure as the interrupt's context; nothing of it is printed
        # unmasked, and the run still fails.
        def rehearse(work, account):
            try:
                raise rehearse_paper.RehearsalFailed("approval account {} does not match".format(OTHER))
            finally:
                raise KeyboardInterrupt()
        out = io.StringIO()
        with mock.patch.dict(os.environ, {"TI_REHEARSAL_ACCOUNT": ""}), \
                mock.patch.object(rehearse_paper, "rehearse", rehearse), redirect_stdout(out):
            status = rehearse_paper.main()
        self.assertEqual(status, 130, out.getvalue())
        self.assertIn("FAIL: interrupted", out.getvalue())
        self.assertIn("approval account <account> does not match", out.getvalue())
        self.assertNotIn(OTHER, out.getvalue())


if __name__ == "__main__":
    unittest.main()
