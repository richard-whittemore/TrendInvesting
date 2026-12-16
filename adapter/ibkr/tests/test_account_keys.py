"""Balance-key diagnostics follow the manual's read-only and L12 privacy rules."""
import contextlib
import io
import json
from pathlib import Path
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))

from fake_tws import ACCOUNT, OTHER_ACCOUNT, FakeTWS
from test_connection import Clock, config
from test_account_shape import captured_fractional
from account_keys import escape_text, value_shape
from cli import main
from connection import ACCOUNT_VALUES_ASKED, Connection
from tws import Inbox


class AccountKeysTests(unittest.TestCase):
    def setUp(self):
        self.folder = tempfile.TemporaryDirectory()
        self.addCleanup(self.folder.cleanup)
        self.path = Path(self.folder.name) / "adapter.json"
        self.cfg = config(account_snapshot_version=6)
        values = self.cfg._asdict()
        values["con_ids"] = dict(values["con_ids"])
        self.path.write_text(json.dumps(values))
        self.fake = self.scripted_fake()
        self.out = io.StringIO()
        self.err = io.StringIO()
        self.seen_config = None
        self.clock = Clock()

    def scripted_fake(self):
        fake = FakeTWS()
        fake.ledger_rows = False
        fake.summary = [(ACCOUNT, key, "987654.321", "USD") for key in
                        ("TotalCashValue", "SettledCash", "NetLiquidation", "ExcessLiquidity")]
        return fake

    def run_command(self, *extra):
        """Run the command with its deadlines on self.clock, which only a test moves.

        FakeTWS queues its answers before the adapter waits for them, so no
        queued answer can be late however slow the machine; a wait with
        nothing queued still ends, after its own few hundredths of a second.
        """
        def factory(cfg):
            self.seen_config = cfg
            return self.fake

        class ClockedConnection(Connection):
            def __init__(conn, *args, **kwargs):
                super().__init__(*args, monotonic=self.clock, **kwargs)

        with patch("account_keys.Connection", ClockedConnection):
            status = main(["account-keys", "--config", str(self.path), "--client-id", "19",
                           "--timeout", "0.01", *extra], api_factory=factory, out=self.out, err=self.err,
                          engine_connect=lambda *args: self.fail("diagnostic connected to engine"))
        self.assertLessEqual({call[0] for call in self.fake.calls},
                             {"connect", "req_account_updates", "req_account_summary",
                              "cancel_account_summary", "disconnect"})
        return status, self.out.getvalue() + self.err.getvalue()

    def test_sorted_distinct_pairs_without_amounts_or_accounts_and_read_only_requests(self):
        self.fake.summary += [(ACCOUNT, "CashBalance", "987654.321", "BASE"),
                              (ACCOUNT, "CashBalance", "987654.321", "USD"),
                              (ACCOUNT, "CashBalance", "987654.321", "USD"),
                              (OTHER_ACCOUNT, "WrongAccount", "987654.321", "USD")]
        status, output = self.run_command()
        self.assertEqual(status, 0, output)
        pairs = [line for line in output.splitlines() if line.startswith("account-keys: key=")]
        self.assertEqual(pairs, ["account-keys: key=CashBalance currency=BASE",
                                "account-keys: key=CashBalance currency=USD",
                                "account-keys: key=ExcessLiquidity currency=USD",
                                "account-keys: key=NetLiquidation currency=USD",
                                "account-keys: key=SettledCash currency=USD",
                                "account-keys: key=TotalCashValue currency=USD"])
        for secret in (ACCOUNT, OTHER_ACCOUNT, "987654.321", "WrongAccount"):
            self.assertNotIn(secret, output)
        self.assertIn("account-keys: download ended", output)
        for key in ("NetLiquidation", "TotalCashValue", "ExcessLiquidity", "SettledCash"):
            self.assertIn(f"account-keys: needed {key} present", output)
        self.assertEqual(self.fake.called("connect"), [("connect", self.cfg.host, self.cfg.port, 19)])
        self.assertEqual(self.fake.called("req_account_updates"),
                         [("req_account_updates", True, ACCOUNT), ("req_account_updates", False, ACCOUNT)])
        self.assertFalse(self.seen_config.paper_sending_enabled)
        self.assertFalse(self.fake.connected)

    def test_segment_settled_key_does_not_replace_missing_total(self):
        self.fake.summary = [(a, "SettledCash-S" if k == "SettledCash" else k, v, c)
                             for a, k, v, c in self.fake.summary]
        self.fake.summary.append((ACCOUNT, "unSETTLED", "987654.321", "USD"))
        status, output = self.run_command()
        self.assertEqual(status, 1)
        self.assertIn("account-keys: needed SettledCash MISSING", output)
        self.assertIn("account-keys: Settled key=SettledCash-S currency=USD", output)
        self.assertIn("account-keys: Settled key=unSETTLED currency=USD", output)

    def test_download_never_ends(self):
        self.fake.end_summary = False
        status, output = self.run_command()
        self.assertEqual(status, 1)
        self.assertIn("account-keys: download did NOT end within 0.01s", output)
        self.assertEqual(self.fake.called("req_account_updates")[-1], ("req_account_updates", False, ACCOUNT))
        self.assertFalse(self.fake.connected)

    def test_connection_failure_has_reason_and_exits_two(self):
        self.fake.connect_behaviours = ["socket-error"]
        status, output = self.run_command()
        self.assertEqual(status, 2)
        self.assertIn("connection failed", output)
        self.assertIn("synthetic connection refused", output)
        self.assertFalse(self.fake.connected)

    def test_disconnect_during_download_fails_closed(self):
        self.fake.drop_during_summary = True
        status, output = self.run_command()
        self.assertEqual(status, 2)
        self.assertIn("connection failed", output)
        self.assertFalse(self.fake.connected)

    def test_account_update_error_fails_closed_and_masks_accounts(self):
        self.fake.summary_error = 2101
        self.fake.summary_error_message = "refused " + ACCOUNT + " " + OTHER_ACCOUNT
        status, output = self.run_command()
        self.assertEqual(status, 1)
        self.assertIn("2101", output)
        self.assertNotIn(ACCOUNT, output)
        self.assertNotIn(OTHER_ACCOUNT, output)
        self.assertFalse(self.fake.connected)

    def during_wait_for(self, name, act):
        """Run act as soon as the adapter takes the callback called name, so act falls inside the wait that took it."""
        take = Inbox.get

        def get(inbox, timeout):
            event = take(inbox, timeout)
            if event is not None and event.name == name:
                act()
            return event
        return patch.object(Inbox, "get", get)

    def test_a_slow_machine_does_not_change_the_answer(self):
        """Real time lost inside a wait whose answer is already queued must not run that wait out."""
        slow = 2 * self.cfg.connect_timeout
        for wait, name, refused, expected, said in (
                ("handshake", "managed_accounts", True, 1, "2101"),
                ("download", ACCOUNT_VALUES_ASKED, True, 1, "2101"),
                ("summary", "account_summary", False, 0, "account-keys: summary ended")):
            lost = []

            def lose_time():
                time.sleep(slow)
                lost.append(wait)

            with self.subTest(wait=wait), self.during_wait_for(name, lose_time):
                self.fake = self.scripted_fake()
                self.fake.summary_error = 2101 if refused else None
                self.out, self.err = io.StringIO(), io.StringIO()
                status, output = self.run_command()
                self.assertEqual(status, expected, output)
                self.assertIn(said, output)
                self.assertTrue(lost, "no time was lost inside the " + wait + " wait")

    def test_only_the_handshake_wait_turns_a_refused_download_into_two(self):
        """Run each wait ahead of the refusal out: the handshake's gives 2, the download's own gives 1.

        Rule: docs/manual/ibkr-adapter.md, "Listing the account's balance
        keys": 2 for a connection failure, 1 for an unfinished or refused
        download. A handshake past connect_timeout never asked for the
        download, so 2 is its right answer. The one other wait, for the open
        orders Gateway may volunteer, runs out in every run here, unanswered,
        and leaves the status alone.
        """
        self.fake.summary_error = 2101
        for wait, name, expected, said, asked in (
                ("handshake", "managed_accounts", 2, "no handshake within connect_timeout", False),
                ("download", ACCOUNT_VALUES_ASKED, 1, "download did NOT end within 0.01s", True)):
            def run_out():
                self.clock.now += self.cfg.connect_timeout + 1

            with self.subTest(wait=wait), self.during_wait_for(name, run_out):
                self.fake.calls.clear()
                self.out, self.err = io.StringIO(), io.StringIO()
                status, output = self.run_command()
                self.assertEqual(status, expected, output)
                self.assertIn(said, output)
                self.assertNotIn("2101", output)
                self.assertEqual(bool(self.fake.called("req_account_updates")), asked)

    def test_masks_accounts_even_in_key_and_currency_fields(self):
        self.fake.summary.append((ACCOUNT, "key " + ACCOUNT, "987654.321", OTHER_ACCOUNT))
        status, output = self.run_command()
        self.assertEqual(status, 0)
        self.assertNotIn(ACCOUNT, output)
        self.assertNotIn(OTHER_ACCOUNT, output)

    def test_refuses_adapters_own_client_id_before_connecting(self):
        status, output = self.run_command("--client-id", str(self.cfg.client_id))
        self.assertEqual(status, 1)
        self.assertIn("unused", output)
        self.assertEqual(self.fake.calls, [])

    def test_secret_file_configuration_uses_same_loader(self):
        values = json.loads(self.path.read_text())
        del values["account_id"]
        self.path.write_text(json.dumps(values))
        secret = Path(self.folder.name) / "account.env"
        secret.write_text("IBKR_ACCOUNT_TRAD_IRA=" + ACCOUNT + "\n")
        status, output = self.run_command("--secrets", str(secret), "--account-key", "IBKR_ACCOUNT_TRAD_IRA")
        self.assertEqual(status, 0, output)
        self.assertNotIn(ACCOUNT, output)

    def test_required_unused_positive_client_id_and_finite_positive_timeout(self):
        for extra in (("--client-id", "0"), ("--client-id", "-1"),
                      ("--timeout", "0"), ("--timeout", "nan"), ("--timeout", "inf")):
            with self.subTest(extra=extra):
                status, output = self.run_command(*extra)
                self.assertEqual(status, 1)
                self.assertEqual(self.fake.calls, [])
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as caught:
            main(["account-keys", "--config", str(self.path)])
        self.assertEqual(caught.exception.code, 2)

    def test_help_states_read_only_scope_and_default_timeout(self):
        output = io.StringIO()
        with contextlib.redirect_stdout(output), self.assertRaises(SystemExit) as caught:
            main(["account-keys", "--help"])
        self.assertEqual(caught.exception.code, 0)
        text = output.getvalue()
        for phrase in ("read-only", "orders", "positions", "engine", "60", "unused"):
            self.assertIn(phrase, text)

    def test_only_this_downloads_rows_and_its_own_end_count(self):
        connect = self.fake.connect
        subscribe = self.fake.req_account_updates

        def with_earlier_rows(*args):
            connect(*args)
            self.fake.callbacks.account_value("Earlier", "987654.321", "USD", ACCOUNT)
            self.fake.callbacks.account_download_end(ACCOUNT)

        def with_later_rows(enabled, account):
            if enabled:
                self.fake.callbacks.account_download_end(OTHER_ACCOUNT)
            subscribe(enabled, account)
            if enabled:
                self.fake.callbacks.account_value("Later", "987654.321", "USD", ACCOUNT)

        with patch.object(self.fake, "connect", side_effect=with_earlier_rows), \
                patch.object(self.fake, "req_account_updates", side_effect=with_later_rows):
            status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assertNotIn("Earlier", output)
        self.assertNotIn("Later", output)

    def test_unsubscribe_failure_still_disconnects_and_returns_two(self):
        subscribe = self.fake.req_account_updates

        def fail_unsubscribe(enabled, account):
            if not enabled:
                raise OSError("unsubscribe failed for " + ACCOUNT)
            subscribe(enabled, account)

        with patch.object(self.fake, "req_account_updates", side_effect=fail_unsubscribe):
            status, output = self.run_command()
        self.assertEqual(status, 2)
        self.assertIn("unsubscribe failed", output)
        self.assertNotIn(ACCOUNT, output)
        self.assertFalse(self.fake.connected)

    def test_download_and_cleanup_failures_are_all_masked_with_primary_first(self):
        subscribe = self.fake.req_account_updates

        def fail_unsubscribe(enabled, account):
            if not enabled:
                raise OSError("unsubscribe failed for " + ACCOUNT)
            subscribe(enabled, account)

        download_failure = patch("account_keys.Connection.events",
                                 side_effect=RuntimeError("download failed for " + ACCOUNT))
        for primary, events in (("download failed", download_failure), ("2101", contextlib.nullcontext())):
            with self.subTest(primary=primary):
                self.fake.summary_error = 2101
                self.out = io.StringIO()
                self.err = io.StringIO()
                with events, \
                        patch.object(self.fake, "req_account_updates", side_effect=fail_unsubscribe), \
                        patch.object(self.fake, "disconnect", side_effect=OSError("disconnect failed for " + OTHER_ACCOUNT)):
                    status, output = self.run_command()
                self.assertEqual(status, 2)
                reasons = self.err.getvalue().splitlines()
                self.assertEqual(len(reasons), 3, output)
                self.assertIn(primary, reasons[0])
                self.assertIn("unsubscribe failed", reasons[1])
                self.assertIn("disconnect failed", reasons[2])
                self.assertNotIn(ACCOUNT, output)
                self.assertNotIn(OTHER_ACCOUNT, output)


    def summary_reply(self, rows=(), end=True, error=None):
        def reply(req_id, group, tags):
            self.fake.calls.append(("req_account_summary", req_id, group, tags))
            for row in rows:
                self.fake.callbacks.account_summary(req_id, *row)
            if error is not None:
                self.fake.callbacks.error(req_id, error, "PRIVATE ERROR " + ACCOUNT)
            if end:
                self.fake.callbacks.account_summary_end(req_id)
        return patch.object(self.fake, "req_account_summary", side_effect=reply)

    def assert_summary_cancelled_once(self):
        requests = self.fake.called("req_account_summary")
        self.assertEqual(len(requests), 1)
        _, req_id, group, tags = requests[0]
        self.assertEqual((group, tags), ("All", "SettledCash"))
        self.assertEqual(self.fake.called("cancel_account_summary"), [("cancel_account_summary", req_id)])
        unsubscribe = ("req_account_updates", False, ACCOUNT)
        self.assertLess(self.fake.calls.index(unsubscribe), self.fake.calls.index(requests[0]))
        self.assertLess(self.fake.calls.index(("cancel_account_summary", req_id)),
                        self.fake.calls.index(("disconnect",)))

    def test_settled_shapes_mask_digits_accounts_truncate_and_keep_last_value(self):
        cases = [("SettledCashByDate", "20261113:12345.67,20261114:890.12", "9:9.9,9:9.9"),
                 ("SettledEmpty", "", "(empty)"),
                 ("SettledMultiline", "1\naccount-keys: summary ended", r"9\naccount-keys: summary ended"),
                 ("SettledLong", "x" * 81, "x" * 80 + "…"),
                 ("SettledExact", "x" * 80, "x" * 80),
                 ("SettledAccount", ACCOUNT + " " + OTHER_ACCOUNT + " DUX0000000", "<account> <account> <account>"),
                 ("unSETTLED", "1234567890", "9")]
        self.fake.summary.append((ACCOUNT, "SettledCashByDate", "earlier", "USD"))
        cases.append(("SettledDigits", "1234567890" * 20, "9"))
        self.fake.summary += [(ACCOUNT, key, value, "USD") for key, value, _ in cases]
        status, output = self.run_command()
        self.assertEqual(status, 0, output)
        for key, value, shape in cases:
            self.assertIn(f"account-keys: Settled key={key} currency=USD shape={shape}", output.splitlines())
        self.assertNotIn("earlier", output)
        self.assertEqual(output.count("account-keys: Settled key=SettledCashByDate"), 1)
        for secret in (ACCOUNT, OTHER_ACCOUNT, "DUX0000000", "12345.67"):
            self.assertNotIn(secret, output)

    def test_summary_filters_accounts_request_ids_tags_and_classifies_finite_numbers(self):
        rows = [(OTHER_ACCOUNT, "SettledCash", "other secret", "OTHER")]
        values = [("123456.78", "yes", "9.9"), ("-1.5e3", "yes", "-9.9e9"),
                  ("1\naccount-keys: summary ended", "no", r"9\naccount-keys: summary ended"),
                  ("nan", "no", "nan"), ("inf", "no", "inf"), ("1e9999", "no", "9e9"),
                  ("", "no", "(empty)"), (ACCOUNT, "no", "<account>"),
                  ("x" * 81, "no", "x" * 80 + "…")]
        rows += [(ACCOUNT, "SettledCash", value, "USD") for value, _, _ in values]
        rows += [(ACCOUNT, "NetLiquidation", "wrong tag", "USD")]
        with self.summary_reply(rows):
            status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assertIn(f"account-keys: summary SettledCash rows={len(values)}", output)
        for _, number, shape in values:
            self.assertIn(f"account-keys: summary SettledCash currency=USD number={number} shape={shape}",
                          output.splitlines())
        for secret in (OTHER_ACCOUNT, ACCOUNT, "other secret", "OTHER", "123456.78", "wrong tag"):
            self.assertNotIn(secret, output)
        self.assertIn("account-keys: summary ended", output)
        self.assert_summary_cancelled_once()

    def test_summary_success_error_and_timeout_leave_download_exit_code_unchanged(self):
        for missing in (False, True):
            for result in ("success", "error", "timeout"):
                with self.subTest(missing=missing, result=result):
                    self.fake = self.scripted_fake()
                    self.out = io.StringIO()
                    self.err = io.StringIO()
                    if missing:
                        self.fake.summary = [row for row in self.fake.summary if row[1] != "SettledCash"]
                    with self.summary_reply(end=result == "success", error=322 if result == "error" else None):
                        status, output = self.run_command()
                    self.assertEqual(status, 1 if missing else 0, output)
                    self.assert_summary_cancelled_once()
                    self.assertIn("account-keys: summary SettledCash rows=0", output)
                    if result == "success":
                        self.assertIn("account-keys: summary ended", output)
                    elif result == "timeout":
                        self.assertIn("summary did NOT end within 0.01s", output)
                    else:
                        self.assertNotIn("summary did NOT end", output)
                    if result == "error":
                        self.assertIn("summary refused by IBKR code 322", output)
                    self.assertNotIn("PRIVATE ERROR", output)
                    self.assertNotIn(ACCOUNT, output)

    def test_summary_request_exception_is_informational_and_cancelled(self):
        with patch.object(self.fake, "req_account_summary", side_effect=RuntimeError("PRIVATE ERROR " + ACCOUNT)) as request:
            status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assertIn("summary failed: RuntimeError", output)
        self.assertIn("summary SettledCash rows=0", output)
        self.assertNotIn("summary did NOT end", output)
        self.assertEqual(request.call_count, 1)
        req_id = request.call_args.args[0]
        self.assertEqual(self.fake.called("cancel_account_summary"), [("cancel_account_summary", req_id)])
        self.assertNotIn("PRIVATE ERROR", output)
        self.assertNotIn(ACCOUNT, output)
        self.assertFalse(self.fake.connected)

    def test_summary_cancel_failure_returns_two_and_still_disconnects(self):
        with self.summary_reply(), patch.object(self.fake, "cancel_account_summary", side_effect=OSError("PRIVATE ERROR " + ACCOUNT)):
            status, output = self.run_command()
        self.assertEqual(status, 2, output)
        self.assertIn("cleanup failed", output)
        self.assertNotIn("PRIVATE ERROR", output)
        self.assertFalse(self.fake.connected)

    def test_summary_is_skipped_until_download_ends_and_unsubscribes(self):
        self.fake.end_summary = False
        status, output = self.run_command()
        self.assertEqual(status, 1, output)
        self.assertEqual(self.fake.called("req_account_summary"), [])


    def test_summary_ignores_other_request_rows_errors_and_end_markers(self):
        def reply(req_id, group, tags):
            self.fake.calls.append(("req_account_summary", req_id, group, tags))
            self.fake.callbacks.account_summary(req_id + 1, ACCOUNT, "SettledCash", "wrong request", "USD")
            self.fake.callbacks.error(req_id + 1, 322, "PRIVATE ERROR")
            self.fake.callbacks.account_summary_end(req_id + 1)
            self.fake.callbacks.account_summary(req_id, ACCOUNT, "SettledCash", "123.45", "USD")
            self.fake.callbacks.account_summary_end(req_id)
        with patch.object(self.fake, "req_account_summary", side_effect=reply):
            status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assertIn("summary SettledCash rows=1", output)
        self.assertIn("summary ended", output)
        self.assertNotIn("wrong request", output)
        self.assertNotIn("refused", output)
        self.assertNotIn("PRIVATE ERROR", output)
        self.assert_summary_cancelled_once()

    def test_summary_disconnect_is_informational_and_still_cancelled(self):
        def drop(req_id, group, tags):
            self.fake.calls.append(("req_account_summary", req_id, group, tags))
            self.fake.drop()
        with patch.object(self.fake, "req_account_summary", side_effect=drop):
            status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assertIn("summary failed: NotConnected", output)
        self.assertIn("summary SettledCash rows=0", output)
        self.assertNotIn("summary did NOT end", output)
        self.assert_summary_cancelled_once()

    def test_value_shape_escapes_controls_after_masking_and_digits_before_cutting(self):
        for code in (*range(0x20), 0x7f, *range(0x80, 0xa0)):
            with self.subTest(code=code):
                expected = {10: r"\n", 13: r"\r", 9: r"\t"}.get(code, f"\\x{code:02x}")
                self.assertEqual(value_shape(ACCOUNT + " 123" + chr(code), ACCOUNT),
                                 "<account> 9" + expected)
        self.assertEqual(value_shape("x" * 79 + "\n", ACCOUNT), "x" * 79 + "\\" + "…")
        self.assertEqual(value_shape("é\u00a0", ACCOUNT), "é\u00a0")

    def test_escape_text_covers_every_printed_code_point_and_backslash(self):
        cases = [(chr(c), f"\\x{c:02x}") for c in (*range(0x20), 0x7f, *range(0x80, 0xa0))
                 if c not in (9, 10, 13)]
        cases += [("\n", r"\n"), ("\r", r"\r"), ("\t", r"\t")]
        cases += [(chr(c), f"\\u{c:04x}") for c in (0x2028, 0x2029, *range(0x202a, 0x202f), *range(0x2066, 0x206a))]
        for char, expected in cases:
            with self.subTest(code=ord(char)):
                self.assertEqual(escape_text("a" + char + "b"), "a" + expected + "b")
        self.assertEqual(escape_text("a\\nb"), "a\\\\nb")
        self.assertNotEqual(escape_text("a\\nb"), escape_text("a\nb"))
        self.assertEqual(escape_text("é "), "é ")

    def test_value_shape_escapes_backslash_and_separators(self):
        self.assertEqual(value_shape("1\\n ‮", ACCOUNT), "9\\\\n\\u2028\\u202e")

    FAKE_LINE = "x\naccount-keys: summary ended"
    FAKE_ESCAPED = r"x\naccount-keys: summary ended"

    def masked_control_fields(self):
        for control, escaped in (("\t", r"\t"), ("\x1b", r"\x1b"), ("\u2028", r"\u2028")):
            for account in ("U7654321", "DU999999", "DUX999999", "DF999999"):
                yield control + account, escaped + "<account>", account

    def assert_masked_control_fields(self, output, prefix, suffix):
        for field, masked, account in self.masked_control_fields():
            with self.subTest(field=field):
                self.assertNotIn(account, output)
                self.assertIn(prefix + masked + suffix, output.splitlines())

    def test_download_key_masks_raw_accounts_before_escaping(self):
        self.fake.summary += [(ACCOUNT, field, "1", "USD")
                              for field, _, _ in self.masked_control_fields()]
        status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assert_masked_control_fields(output, "account-keys: key=", " currency=USD")

    def test_download_currency_masks_raw_accounts_before_escaping(self):
        self.fake.summary += [(ACCOUNT, "CashBalance", "1", field)
                              for field, _, _ in self.masked_control_fields()]
        status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assert_masked_control_fields(output, "account-keys: key=CashBalance currency=", "")

    def test_settled_key_masks_raw_accounts_before_escaping(self):
        self.fake.summary += [(ACCOUNT, "Settled" + field, "1", "USD")
                              for field, _, _ in self.masked_control_fields()]
        status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assert_masked_control_fields(output, "account-keys: Settled key=Settled", " currency=USD shape=9")

    def test_settled_currency_masks_raw_accounts_before_escaping(self):
        self.fake.summary += [(ACCOUNT, "SettledCash", "1", field)
                              for field, _, _ in self.masked_control_fields()]
        status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assert_masked_control_fields(output, "account-keys: Settled key=SettledCash currency=", " shape=9")

    def test_summary_currency_masks_raw_accounts_before_escaping(self):
        rows = [(ACCOUNT, "SettledCash", "1", field)
                for field, _, _ in self.masked_control_fields()]
        with self.summary_reply(rows):
            status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assert_masked_control_fields(output, "account-keys: summary SettledCash currency=", " number=yes shape=9")

    def test_download_key_and_currency_are_escaped(self):
        self.fake.summary += [(ACCOUNT, "Key" + self.FAKE_LINE, "1", "USD"),
                              (ACCOUNT, "CashBalance", "1", "U S\\n")]
        status, output = self.run_command()
        self.assertEqual(status, 0, output)
        lines = output.splitlines()
        self.assertIn("account-keys: key=Key" + self.FAKE_ESCAPED + " currency=USD", lines)
        self.assertIn("account-keys: key=CashBalance currency=U\\u2028S\\\\n", lines)
        self.assertEqual(output.splitlines().count("account-keys: summary ended"), 1)

    def test_summary_currency_is_escaped(self):
        rows = [(ACCOUNT, "SettledCash", "1", "U" + self.FAKE_LINE)]
        with self.summary_reply(rows):
            status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assertIn("account-keys: summary SettledCash currency=U" + self.FAKE_ESCAPED
                      + " number=yes shape=9", output.splitlines())
        self.assertEqual(output.splitlines().count("account-keys: summary ended"), 1)

    def test_settled_line_key_and_currency_are_escaped(self):
        self.fake.summary.append((ACCOUNT, "Settled\x1b[2J", "1", "U‮D"))
        status, output = self.run_command()
        self.assertEqual(status, 0, output)
        self.assertIn("account-keys: Settled key=Settled\\x1b[2J currency=U\\u202eD shape=9",
                      output.splitlines())

    def test_summary_counts_captured_ibapi_callback_in_wrapper_argument_order(self):
        for protocol in ("protobuf", "text"):
            with self.subTest(protocol=protocol):
                row = captured_fractional("account_summary", protocol)
                end = captured_fractional("account_summary_end", protocol)
                self.out = io.StringIO()
                self.err = io.StringIO()

                def reply(req_id, group, tags):
                    self.fake.calls.append(("req_account_summary", req_id, group, tags))
                    self.fake.callbacks.account_summary(row.reqId, row.account, row.tag, row.value, row.currency)
                    self.fake.callbacks.account_summary_end(end.reqId)

                with patch("account_keys.Connection.new_req_id", return_value=row.reqId), \
                        patch.object(self.fake, "req_account_summary", side_effect=reply):
                    status, output = self.run_command()
                self.assertEqual(status, 0, output)
                self.assertIn("account-keys: summary SettledCash rows=1", output)
                self.assertIn("account-keys: summary SettledCash currency=USD number=yes shape=9.9", output)
                self.assertIn("account-keys: summary ended", output)
