"""The send-verdict record: create-if-absent, strict append-only writer, strict reader, attribution.

Rule: ADR 0026, amendment of 2026-12-24, decision 8 (run both checks side by
side on paper) and docs/live-trading/adapter-hard-limits-proposal.md,
"Migration", step 2 (record both results; preserve existing logs and
refusals); AGENTS.md rules 5 and 6 (fail closed, preserve evidence); ADR 0028
(account numbers are secrets). Synthetic IDs, quantities and clocks only.
"""
import json
import os
import stat
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

ibkr_dir = Path(__file__).resolve().parent.parent
if str(ibkr_dir) not in sys.path:
    sys.path.insert(0, str(ibkr_dir))

import verdict_record  # noqa: E402
from verdict_record import (  # noqa: E402
    Ambiguous,
    Attributed,
    NoPassingVerdict,
    VerdictFileExists,
    VerdictLog,
    VerdictRecordInvalid,
    VerdictUnrecorded,
    create_verdict_file,
    find_unrecorded,
    mark_unrecorded,
    read_verdicts,
)

ACCOUNT = "DU0000001"
# A configured account that the generic account-number pattern does not catch: only the configured value masks it.
ODD_ACCOUNT = "QQ12AB"
HASH = "sha256:" + "a" * 64


def entry(**over):
    e = {
        "at": "2026-01-05T14:30:00Z",
        "mode": "paper",
        "run": "run-a",
        "input_id": "in-1",
        "input_sequence": 7,
        "input_event_time": "2026-01-05T14:29:59Z",
        "client_order_id": "co-1",
        "instrument_id": "SYN",
        "side": "buy",
        "quantity": "10",
        "risk_reducing": False,
        "configuration_hash": HASH,
        "read_time": "2026-01-05T14:00:00Z",
        "read_time_fresh": True,
        "read_time_source": "engine-journal-snapshot",
        "mirror": {"outcome": "passed", "limit": None, "detail": None},
        "reservations": {"mirror": [], "mirror_applied": True},
        "attempt_kind": "first",
    }
    e.update(over)
    return e


class Base(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = os.path.join(self.dir.name, "pending.json.verdicts")

    def log(self):
        return VerdictLog(self.path, ACCOUNT)

    def raw(self):
        with open(self.path, "rb") as f:
            return f.read()

    def put(self, data):
        with open(self.path, "wb") as f:
            f.write(data)


class CreateTest(Base):
    def test_creates_an_empty_file(self):
        create_verdict_file(self.path)
        self.assertEqual(self.raw(), b"")
        self.assertEqual(os.stat(self.path).st_mode & 0o777, 0o640)
        self.assertEqual(read_verdicts(self.path).lines, [])

    def test_refuses_an_existing_populated_file_and_leaves_it_byte_identical(self):
        create_verdict_file(self.path)
        self.log().append(entry())
        before = self.raw()
        with self.assertRaises(VerdictFileExists):
            create_verdict_file(self.path)
        self.assertEqual(self.raw(), before)

    def test_refuses_an_existing_empty_file(self):
        create_verdict_file(self.path)
        with self.assertRaises(VerdictFileExists):
            create_verdict_file(self.path)

    def test_refuses_a_dangling_symlink_and_creates_no_target(self):
        target = os.path.join(self.dir.name, "elsewhere")
        os.symlink(target, self.path)
        with self.assertRaises(VerdictFileExists):
            create_verdict_file(self.path)
        self.assertFalse(os.path.exists(target))

    def test_fsyncs_the_file_and_its_directory(self):
        kinds = []
        real = os.fsync

        def spy(fd):
            kinds.append(stat.S_IFMT(os.fstat(fd).st_mode))
            real(fd)

        with mock.patch.object(verdict_record.os, "fsync", side_effect=spy):
            create_verdict_file(self.path)
        self.assertEqual(kinds, [stat.S_IFREG, stat.S_IFDIR])

    def test_a_failing_directory_fsync_is_unrecorded(self):
        with mock.patch.object(verdict_record, "_fsync_dir", side_effect=OSError(5, "io")):
            with self.assertRaises(VerdictUnrecorded):
                create_verdict_file(self.path)

    def test_a_failing_file_fsync_is_unrecorded_unchained_and_keeps_the_file(self):
        real = os.fsync

        def failing(fd):
            if stat.S_ISREG(os.fstat(fd).st_mode):
                raise OSError(5, "io")
            real(fd)

        with mock.patch.object(verdict_record.os, "fsync", side_effect=failing):
            with self.assertRaises(VerdictUnrecorded) as cm:
                create_verdict_file(self.path)
        self.assertIn("cannot sync", str(cm.exception))
        self.assertIn("the file is kept", str(cm.exception))
        self.assertNotIn("directory", str(cm.exception))
        self.assertIsNone(cm.exception.__cause__)
        self.assertTrue(cm.exception.__suppress_context__)
        self.assertEqual(self.raw(), b"")

    def test_a_directory_sync_error_naming_the_account_directory_is_masked_and_unchained(self):
        acct_dir = os.path.join(self.dir.name, "DU7654321")
        os.mkdir(acct_dir)
        path = os.path.join(acct_dir, "pending.json.verdicts")
        real = os.fsync

        def failing(fd):
            if stat.S_ISDIR(os.fstat(fd).st_mode):
                raise OSError(5, "io", acct_dir)
            real(fd)

        with mock.patch.object(verdict_record.os, "fsync", side_effect=failing):
            with self.assertRaises(VerdictUnrecorded) as cm:
                create_verdict_file(path)
        self.assertIn("directory", str(cm.exception))
        self.assertNotIn("DU7654321", str(cm.exception))
        self.assertIsNone(cm.exception.__cause__)
        self.assertTrue(cm.exception.__suppress_context__)
        self.assertEqual(Path(path).read_bytes(), b"")

    def test_exists_message_masks_the_path(self):
        acct_dir = os.path.join(self.dir.name, "DU7654321")
        os.mkdir(acct_dir)
        path = os.path.join(acct_dir, "pending.json.verdicts")
        create_verdict_file(path)
        with self.assertRaises(VerdictFileExists) as cm:
            create_verdict_file(path)
        self.assertNotIn("DU7654321", str(cm.exception))
        self.assertIsNone(cm.exception.__cause__)
        self.assertTrue(cm.exception.__suppress_context__)

    def test_a_close_failure_is_unrecorded_and_keeps_the_file(self):
        real = os.close

        def failing(fd):
            real(fd)
            raise OSError(5, "io")

        with mock.patch.object(verdict_record.os, "close", side_effect=failing):
            with self.assertRaises(VerdictUnrecorded) as cm:
                create_verdict_file(self.path)
        self.assertIn("close", str(cm.exception))
        self.assertIsNone(cm.exception.__cause__)
        self.assertTrue(cm.exception.__suppress_context__)
        self.assertEqual(self.raw(), b"")

    def test_missing_directory_is_unrecorded(self):
        with self.assertRaises(VerdictUnrecorded):
            create_verdict_file(os.path.join(self.dir.name, "no", "x.verdicts"))


class AppendTest(Base):
    def setUp(self):
        super().setUp()
        create_verdict_file(self.path)

    def test_appends_canonical_lines_numbered_from_one(self):
        self.log().append(entry())
        self.log().append(entry(client_order_id="co-2"))
        rec = read_verdicts(self.path)
        self.assertEqual([x["line"] for x in rec.lines], [1, 2])
        first = rec.lines[0]
        self.assertEqual(first["version"], 1)
        self.assertEqual(first["record"], "send-verdict")
        self.assertEqual(first["independent"], {"outcome": "not_built"})
        self.assertEqual(first["disagreement"]["state"], "not_compared")
        self.assertEqual(first["reservations"]["independent"], "not_built")
        self.assertTrue(self.raw().endswith(b"\n"))
        self.assertEqual(self.raw().count(b"\n"), 2)

    def test_never_creates_the_file(self):
        os.unlink(self.path)
        with self.assertRaises(VerdictUnrecorded):
            self.log().append(entry())
        self.assertFalse(os.path.exists(self.path))

    def test_refuses_a_symlinked_record(self):
        real = os.path.join(self.dir.name, "real")
        os.rename(self.path, real)
        os.symlink(real, self.path)
        with self.assertRaises(VerdictUnrecorded):
            self.log().append(entry())
        self.assertEqual(Path(real).read_bytes(), b"")

    def test_refuses_to_append_after_a_torn_line_and_writes_nothing(self):
        self.log().append(entry())
        self.put(self.raw() + b'{"version":1')
        before = self.raw()
        with self.assertRaises(VerdictUnrecorded) as cm:
            self.log().append(entry(client_order_id="co-2"))
        self.assertIsNone(cm.exception.__cause__)
        self.assertTrue(cm.exception.__suppress_context__)
        self.assertIn("strict reader", str(cm.exception))
        self.assertEqual(self.raw(), before)

    def test_refuses_a_bad_entry_and_writes_nothing(self):
        for bad in (
            entry(quantity=10.0),
            entry(quantity="1."),
            entry(quantity="-1"),
            entry(input_sequence=True),
            entry(mode="live"),
            entry(extra=1),
            {k: v for k, v in entry().items() if k != "side"},
            entry(mirror={"outcome": "passed", "limit": "x", "detail": None}),
            entry(mirror={"outcome": "refused", "limit": None, "detail": None}),
            entry(attempt_kind="resend"),
            entry(read_time_fresh="yes"),
            entry(at="TTTTTTTTTTTTTTTTTTTZ"),
            entry(at="2026-13-45T99:99:99Z"),
            entry(at="2026-01-05T14:30:00"),
            entry(at="2026-01-05T14:30:00.50Z"),
            entry(at="2026-01-05T14:30:00.Z"),
            entry(at="2026-01-05T14:30:00.1234567891Z"),
            entry(at="2026-01-05T14:30:00,5Z"),
            entry(read_time="2026-01-05T14:00:00.000Z"),
            entry(at="2026-1-5T14:30:00Z"),
            entry(at="2026-02-30T14:30:00Z"),
            entry(read_time="2026-01-05 14:00:00Z"),
            entry(input_event_time="yesterday"),
            entry(side="BUY"),
            entry(side="sideways"),
            entry(quantity="0"),
            entry(quantity="000"),
            entry(quantity="010"),
            entry(quantity="1.50"),
            entry(input_sequence=-1),
            entry(input_sequence=0),
            entry(input_sequence=2 ** 64),
            entry(quantity="0.00001"),
            entry(quantity="922337203685477.5808"),
            entry(quantity="9223372036854775808"),
            entry(input_id=" "),
            entry(client_order_id="   "),
            entry(input_id="in-1 "),
            entry(instrument_id=" SYN"),
            entry(run="\t"),
            entry(run=" "),
            entry(run="run-a "),
            entry(read_time_source="none", read_time_fresh=False,
                  mirror={"outcome": "refused", "limit": "net-liquidation-unavailable", "detail": "none"}),
            entry(run="a\x9bb"),
            entry(input_id="in\u202e1"),
            entry(client_order_id="co\u2066"),
            entry(input_id="in-1\u200b"),
            entry(client_order_id="co-\ufeff1"),
            entry(instrument_id="S\u00adYN"),
            entry(run="run-\u2060a", client_order_id="co-2"),
            entry(reservations={"mirror": ["co-\u200b1"], "mirror_applied": True}, client_order_id="co-3"),
            entry(input_id="in-1\u034f", client_order_id="co-4"),
            entry(client_order_id="co-5\ufe0f"),
            entry(instrument_id="S\u2800YN", client_order_id="co-6"),
            entry(run="run-\u3164a", client_order_id="co-7"),
            entry(reservations={"mirror": ["co\u00a01"], "mirror_applied": True}, client_order_id="co-8"),
            entry(input_id="in 1", client_order_id="co-9"),
            entry(input_id="in-\u00e91", client_order_id="co-10"),
            entry(reservations={"mirror": [" "], "mirror_applied": True}),
            entry(read_time=None, read_time_fresh=False, read_time_source="none"),
            entry(read_time_fresh=False),
            entry(risk_reducing=True),
            entry(read_time=None, read_time_fresh=True),
            entry(read_time=None, read_time_fresh=None),
            entry(read_time=None, read_time_source="engine-journal-snapshot", read_time_fresh=False),
            entry(read_time_source="none"),
            entry(run="run\nb"),
            entry(configuration_hash="sha256:abc"),
            entry(configuration_hash="sha256:" + "A" * 64),
            entry(configuration_hash=None),
            entry(input_id="\ud83d\ude00"),
            entry(input_sequence=None),
            entry(input_event_time=None),
            entry(quantity="1" * 5000),
            entry(quantity="1" * 5000 + ".5"),
            entry(quantity="92233720368547758070"),
        ):
            with self.subTest(bad=bad), self.assertRaises(VerdictUnrecorded):
                self.log().append(bad)
        self.assertEqual(self.raw(), b"")

    def test_masks_and_flattens_free_text(self):
        detail = "adapter-limit:gross: account {} over\nline two\r\nthree\u2028four".format(ACCOUNT)
        self.log().append(entry(mirror={"outcome": "refused", "limit": "gross", "detail": detail}))
        stored = read_verdicts(self.path).lines[0]["mirror"]["detail"]
        self.assertNotIn(ACCOUNT, stored)
        self.assertIn("<account>", stored)
        self.assertEqual(len(stored.splitlines()), 1)
        self.assertNotIn(ACCOUNT.encode(), self.raw())

    def test_accepts_the_edges_of_each_field(self):
        log = self.log()
        log.append(entry(quantity="0.5", input_sequence=1, side="sell", at="2026-01-05T14:30:00.5Z"))
        log.append(entry(client_order_id="co-2", quantity="12.25", input_sequence=2 ** 64 - 1, input_event_time=None,
                         read_time=None, read_time_fresh=False, read_time_source="none", side="sell",
                         risk_reducing=True))
        log.append(entry(client_order_id="co-3", quantity="0.0001", at="2026-01-05T14:30:00.123456789Z",
                         input_event_time="2026-01-05T14:29:59.000000001Z", read_time="2026-01-05T14:00:00.25Z"))
        log.append(entry(client_order_id="co-4", quantity="922337203685477.5807"))
        log.append(entry(client_order_id="co-5", side="sell", risk_reducing=True, read_time_fresh=False))
        log.append(entry(client_order_id="co-6", read_time_fresh=False,
                         mirror={"outcome": "refused", "limit": "net-liquidation-unavailable", "detail": "stale"}))
        log.append(entry(client_order_id="co-7", quantity="9223372036854775807"))
        log.append(entry(client_order_id="co-8", read_time="2026-01-05T14:29:59Z"))
        log.append(entry(client_order_id="co-9", side="sell", risk_reducing=True, input_sequence=None))
        self.assertEqual(read_verdicts(self.path).attempt_count(), 9)

    def test_records_a_pass_whose_reading_was_taken_after_the_input(self):
        # ADR 0019: a post-close snapshot is effective at the close but read by the broker later, so the
        # recorded read_time may follow the input's event time; limits.py judges freshness on as_of.
        log = self.log()
        log.append(entry(input_event_time="2026-01-05T21:00:00Z", read_time="2026-01-06T08:00:00Z"))
        log.append(entry(client_order_id="co-2", input_event_time="2026-01-05T21:00:00Z",
                         read_time="2026-01-05T21:00:00.000000001Z"))
        self.assertEqual(read_verdicts(self.path).attempt_count(), 2)

    def test_refuses_an_account_number_in_any_field_and_writes_nothing(self):
        for account, number in ((ACCOUNT, ACCOUNT), (ACCOUNT, "U7654321"), (ODD_ACCOUNT, ODD_ACCOUNT)):
            for bad in (
                entry(run="run-" + number),
                entry(input_id=number),
                entry(client_order_id="co-" + number),
                entry(instrument_id=number),
                entry(configuration_hash="acct " + number),
                entry(reservations={"mirror": [number], "mirror_applied": True}),
            ):
                with self.subTest(account=account, bad=bad):
                    with self.assertRaises(VerdictUnrecorded) as cm:
                        VerdictLog(self.path, account).append(bad)
                    self.assertNotIn(number, str(cm.exception))
        self.assertEqual(self.raw(), b"")

    def test_masks_the_configured_account_where_the_pattern_misses_it(self):
        detail = "over for {} today".format(ODD_ACCOUNT)
        log = VerdictLog(self.path, ODD_ACCOUNT)
        log.append(entry(mirror={"outcome": "refused", "limit": "gross " + ODD_ACCOUNT, "detail": detail}))
        stored = read_verdicts(self.path).lines[0]["mirror"]
        self.assertEqual(stored["detail"], "over for <account> today")
        self.assertEqual(stored["limit"], "gross <account>")
        self.assertNotIn(ODD_ACCOUNT.encode(), self.raw())

    def test_flattens_control_characters(self):
        self.log().append(entry(mirror={"outcome": "refused", "limit": "gross", "detail": "a\x00b\x1bc\x7fd"}))
        self.assertEqual(read_verdicts(self.path).lines[0]["mirror"]["detail"], "a b c d")

    def test_fsyncs_the_file_on_append(self):
        kinds = []
        real = os.fsync

        def spy(fd):
            kinds.append(stat.S_IFMT(os.fstat(fd).st_mode))
            real(fd)

        with mock.patch.object(verdict_record.os, "fsync", side_effect=spy):
            self.log().append(entry())
        self.assertEqual(kinds, [stat.S_IFREG])

    def test_a_failing_fsync_is_unrecorded(self):
        with mock.patch.object(verdict_record.os, "fsync", side_effect=OSError(5, "io")):
            with self.assertRaises(VerdictUnrecorded) as cm:
                self.log().append(entry())
        self.assertIn("sync", str(cm.exception))

    def test_allows_no_hash_on_a_refused_or_error_verdict(self):
        self.log().append(entry(configuration_hash=None,
                                mirror={"outcome": "error", "limit": "ConfigurationUnusable", "detail": "d"}))
        self.assertIsNone(read_verdicts(self.path).lines[0]["configuration_hash"])

    def test_refuses_a_retry_whose_order_differs(self):
        self.log().append(entry())
        before = self.raw()
        for over in ({"instrument_id": "SYN2"}, {"side": "sell"}, {"quantity": "11"},
                     {"mode": "dry-run"}, {"input_sequence": 8}, {"input_sequence": None},
                     {"input_event_time": "2026-01-05T14:29:58Z"}, {"input_event_time": None}):
            with self.subTest(over=over), self.assertRaises(VerdictUnrecorded):
                self.log().append(entry(attempt_kind="resend", **over))
        self.assertEqual(self.raw(), before)
        self.log().append(entry(attempt_kind="resend", at="2026-01-05T14:31:00Z"))

    def test_refuses_a_retry_that_changes_the_risk_class_of_a_sell(self):
        # A sell, so the changed retry is a pass the mirrored check could give: only the order comparison refuses it.
        self.log().append(entry(side="sell"))
        before = self.raw()
        with self.assertRaises(VerdictUnrecorded) as cm:
            self.log().append(entry(side="sell", attempt_kind="resend", risk_reducing=True))
        self.assertIn("risk_reducing", str(cm.exception))
        self.assertEqual(self.raw(), before)

    def test_refuses_a_retry_under_another_configuration(self):
        refused = {"outcome": "error", "limit": "ConfigurationUnusable", "detail": "d"}
        self.log().append(entry(configuration_hash=None, mirror=refused))
        self.log().append(entry(attempt_kind="resend"))
        self.log().append(entry(attempt_kind="resend", configuration_hash=None, mirror=refused))
        before = self.raw()
        with self.assertRaises(VerdictUnrecorded):
            self.log().append(entry(attempt_kind="resend", configuration_hash="sha256:" + "b" * 64))
        self.assertEqual(self.raw(), before)
        self.log().append(entry(attempt_kind="resend", run="run-b"))
        self.assertEqual(read_verdicts(self.path).attempt_count(), 4)

    def test_a_write_error_is_unrecorded_and_keeps_earlier_bytes(self):
        self.log().append(entry())
        before = self.raw()
        with mock.patch.object(verdict_record.os, "write", side_effect=OSError(28, "full")):
            with self.assertRaises(VerdictUnrecorded):
                self.log().append(entry(client_order_id="co-2"))
        self.assertEqual(self.raw(), before)
        self.assertEqual(read_verdicts(self.path).attempt_count(), 1)

    def test_a_short_write_is_unrecorded_and_its_torn_prefix_is_refused(self):
        self.log().append(entry())
        before = self.raw()
        real = os.write

        def short(fd, data):
            return real(fd, data[:3])

        with mock.patch.object(verdict_record.os, "write", side_effect=short):
            with self.assertRaises(VerdictUnrecorded) as cm:
                self.log().append(entry(client_order_id="co-2"))
        self.assertIn("short write", str(cm.exception))
        self.assertEqual(self.raw(), before + b'{"a')
        with self.assertRaises(VerdictRecordInvalid):
            read_verdicts(self.path)
        with self.assertRaises(VerdictUnrecorded):
            self.log().append(entry(client_order_id="co-2"))
        self.assertEqual(self.raw(), before + b'{"a')

    def test_a_close_failure_does_not_replace_an_earlier_write_failure(self):
        real = os.close

        def failing(fd):
            real(fd)
            raise OSError(5, "io")

        with mock.patch.object(verdict_record.os, "write", side_effect=OSError(28, "full")) as write, \
                mock.patch.object(verdict_record.os, "close", side_effect=failing) as close:
            with self.assertRaises(VerdictUnrecorded) as cm:
                self.log().append(entry())
        write.assert_called_once()
        close.assert_called_once_with(write.call_args.args[0])
        self.assertIn("cannot write or sync", str(cm.exception))
        self.assertNotIn("cannot close", str(cm.exception))
        self.assertIsNone(cm.exception.__cause__)
        self.assertEqual(self.raw(), b"")

    def test_a_close_failure_after_a_whole_synced_line_is_unrecorded_and_the_line_stays(self):
        real = os.close

        def failing(fd):
            real(fd)
            raise OSError(5, "io")

        with mock.patch.object(verdict_record.os, "close", side_effect=failing):
            with self.assertRaises(VerdictUnrecorded) as cm:
                self.log().append(entry())
        self.assertIn("cannot close", str(cm.exception))
        self.assertIsNone(cm.exception.__cause__)
        self.assertTrue(cm.exception.__suppress_context__)
        self.assertEqual(read_verdicts(self.path).attempt_count(), 1)

    def test_refuses_a_fifo_at_the_path(self):
        os.unlink(self.path)
        os.mkfifo(self.path)
        with self.assertRaises(VerdictUnrecorded) as cm:
            self.log().append(entry())
        self.assertIn("not a regular file", str(cm.exception))

    def test_a_deeply_nested_line_is_unrecorded_and_found(self):
        self.put(b"[" * 200000 + b"\n")
        with self.assertRaises(VerdictUnrecorded) as cm:
            self.log().append(entry())
        self.assertIs(find_unrecorded(cm.exception), cm.exception)
        self.assertIsNone(cm.exception.__cause__)

    def test_a_line_on_disk_from_a_crash_refuses_a_retry_as_first(self):
        # A crash between write and fsync can leave the line in the file: the retry as first is refused and the file
        # is kept as it is, for a person to read.
        with mock.patch.object(verdict_record.os, "fsync", side_effect=OSError(5, "io")):
            with self.assertRaises(VerdictUnrecorded):
                self.log().append(entry())
        before = self.raw()
        with self.assertRaises(VerdictUnrecorded) as cm:
            self.log().append(entry())
        self.assertIn("attempt_kind first does not fit attempt 2", str(cm.exception))
        self.assertEqual(self.raw(), before)

    def test_attempts_counted_per_order_across_resends(self):
        log = self.log()
        log.append(entry())
        log.append(entry(client_order_id="co-2"))
        log.append(entry(attempt_kind="resend"))
        log.append(entry(attempt_kind="held-retry",
                         mirror={"outcome": "error", "limit": "ConfigurationUnusable", "detail": "bad"}))
        rec = read_verdicts(self.path)
        self.assertEqual([x["attempt"] for x in rec.lines], [1, 1, 2, 3])
        self.assertEqual(rec.order_count(), 2)
        self.assertEqual(rec.attempt_count(), 4)

    def test_first_kind_is_refused_on_a_later_attempt(self):
        self.log().append(entry())
        with self.assertRaises(VerdictUnrecorded):
            self.log().append(entry())


class ReaderTest(Base):
    def good_line(self, **over):
        create_verdict_file(self.path)
        self.log().append(entry())
        obj = json.loads(self.raw())
        obj.update(over)
        return obj

    def write_obj(self, obj):
        self.put((json.dumps(obj, sort_keys=True, separators=(",", ":")) + "\n").encode())

    def assertInvalid(self):
        with self.assertRaises(VerdictRecordInvalid) as cm:
            read_verdicts(self.path)
        self.assertIn(self.path, str(cm.exception))
        return cm.exception

    def test_torn_last_line(self):
        self.good_line()
        self.put(self.raw()[:-1])
        self.assertInvalid()

    def test_not_json_blank_or_not_utf8(self):
        for data in (b"nope\n", b"\n", b"\xff\xfe\n"):
            with self.subTest(data=data):
                self.put(data)
                self.assertInvalid()

    def test_repeated_name_at_any_depth(self):
        self.good_line()
        line = self.raw().decode()
        self.put(line.replace('"limit":null', '"limit":null,"limit":null', 1).encode())
        self.assertInvalid()
        self.put(line.replace('{"at"', '{"at":"x","at"', 1).encode())
        self.assertInvalid()

    def test_non_canonical(self):
        obj = self.good_line()
        self.put(json.dumps(obj, sort_keys=True).encode() + b"\n")
        self.assertInvalid()

    def test_nan_and_infinity(self):
        self.good_line()
        good = self.raw()
        for constant in (b"NaN", b"Infinity", b"-Infinity"):
            with self.subTest(constant=constant):
                bad = good.replace(b'"input_sequence":7', b'"input_sequence":' + constant)
                self.assertNotEqual(bad, good)
                self.put(bad)
                self.assertIn("not one JSON object", str(self.assertInvalid()))

    def test_deeply_nested_line(self):
        self.put(b"[" * 200000 + b"\n")
        self.assertIn("not one JSON object", str(self.assertInvalid()))

    def test_account_number_in_any_string_is_refused(self):
        for over in (
            {"run": "run-U1234567"},
            {"instrument_id": "U1234567"},
            {"configuration_hash": "acct U1234567"},
            {"input_id": "DU1234567"},
            {"reservations": {"mirror": ["U1234567"], "mirror_applied": True, "independent": "not_built"}},
            {"mirror": {"outcome": "refused", "limit": "U1234567", "detail": "d"}},
        ):
            with self.subTest(over=over):
                self.write_obj(self.good_line(**over))
                err = self.assertInvalid()
                self.assertNotIn("1234567", str(err))
                os.unlink(self.path)

    def test_spaces_invisible_and_look_alike_characters_in_identifiers_are_refused(self):
        good = self.good_line()
        for over in (
            {"input_id": "in-1\u200b"},
            {"client_order_id": "co-\ufeff1"},
            {"instrument_id": "S\u00adYN"},
            {"run": "run-\u2060a"},
            {"reservations": dict(good["reservations"], mirror=["co-\u200b1"])},
            {"input_id": "in-1\u034f"},
            {"client_order_id": "co-5\ufe0f"},
            {"instrument_id": "S\u2800YN"},
            {"run": "run-\u3164a"},
            {"reservations": dict(good["reservations"], mirror=["co\u00a01"])},
            {"input_id": "in 1"},
            {"input_id": "in-\u00e91"},
        ):
            with self.subTest(over=over):
                self.write_obj(dict(good, **over))
                self.assertInvalid()

    def test_bad_times_sides_quantities_and_reading_fields(self):
        for over in (
            {"at": "TTTTTTTTTTTTTTTTTTTZ"},
            {"read_time": "2026-13-45T99:99:99Z"},
            {"input_event_time": "x"},
            {"side": "BUY"},
            {"quantity": "007"},
            {"input_sequence": -10 ** 30},
            {"read_time": None, "read_time_fresh": True, "read_time_source": "none"},
            {"run": "a\x1bb"},
            {"configuration_hash": "sha256:abc"},
            {"configuration_hash": None},
        ):
            with self.subTest(over=over):
                self.write_obj(self.good_line(**over))
                self.assertInvalid()
                os.unlink(self.path)

    def test_repeated_name_is_not_quoted(self):
        self.good_line()
        line = self.raw().decode()
        self.put(line.replace('{"at"', '{"secretname":1,"secretname":1,"at"', 1).encode())
        self.assertNotIn("secretname", str(self.assertInvalid()))

    def test_lines_of_one_order_with_different_orders_are_invalid(self):
        create_verdict_file(self.path)
        self.log().append(entry())
        self.log().append(entry(attempt_kind="resend"))
        first, second = self.raw().splitlines(keepends=True)
        obj = json.loads(second)
        obj["quantity"] = "11"
        self.put(first + (json.dumps(obj, sort_keys=True, separators=(",", ":")) + "\n").encode())
        self.assertInvalid()

    def test_fifo_directory_and_missing_are_invalid_without_blocking(self):
        os.mkfifo(self.path)
        self.assertInvalid()
        os.unlink(self.path)
        os.mkdir(self.path)
        self.assertInvalid()
        os.rmdir(self.path)
        self.assertInvalid()

    def test_version_and_kind(self):
        for over in ({"version": 2}, {"version": True}, {"version": "1"}, {"record": "other"}):
            with self.subTest(over=over):
                obj = self.good_line(**over)
                self.write_obj(obj)
                self.assertInvalid()
                os.unlink(self.path)

    def test_key_set_exact_top_and_nested(self):
        obj = self.good_line(extra=1)
        self.write_obj(obj)
        self.assertInvalid()
        obj.pop("extra")
        obj["mirror"]["more"] = 1
        self.write_obj(obj)
        self.assertInvalid()

    def test_line_gap_repeat_and_attempt_gap(self):
        create_verdict_file(self.path)
        self.log().append(entry())
        self.log().append(entry(client_order_id="co-2"))
        lines = self.raw().splitlines(keepends=True)
        self.put(lines[1])
        self.assertInvalid()
        self.put(lines[0] + lines[0].replace(b'"line":1', b'"line":2'))
        self.assertInvalid()
        second = json.loads(lines[1])
        second.update(client_order_id="co-1", attempt=3, attempt_kind="resend")
        self.put(lines[0] + (json.dumps(second, sort_keys=True, separators=(",", ":")) + "\n").encode())
        self.assertInvalid()

    def test_v1_constants_enums_and_live(self):
        for over in (
            {"independent": {"outcome": "passed"}},
            {"disagreement": {"state": "agree", "reason": "x"}},
            {"mode": "live"},
            {"mirror": {"outcome": "maybe", "limit": None, "detail": None}},
            {"attempt_kind": "other"},
        ):
            with self.subTest(over=over):
                self.write_obj(self.good_line(**over))
                self.assertInvalid()
                os.unlink(self.path)

    def test_a_stated_time_without_a_reading_is_invalid(self):
        refused = {"outcome": "refused", "limit": "net-liquidation-unavailable", "detail": "none"}
        self.write_obj(self.good_line(read_time_source="none", read_time_fresh=False, mirror=refused))
        self.assertInvalid()

    def test_a_symlink_to_a_valid_record_is_invalid(self):
        self.good_line()
        real = os.path.join(self.dir.name, "real")
        os.rename(self.path, real)
        os.symlink(real, self.path)
        self.assertEqual(read_verdicts(real).attempt_count(), 1)
        self.assertInvalid()

    def test_first_kind_belongs_to_attempt_one_only(self):
        create_verdict_file(self.path)
        self.log().append(entry())
        self.log().append(entry(attempt_kind="resend"))
        first, second = (json.loads(x) for x in self.raw().splitlines())
        for pair in ((first, dict(second, attempt_kind="first")), (dict(first, attempt_kind="resend"), second)):
            with self.subTest(kinds=[x["attempt_kind"] for x in pair]):
                self.put(b"".join((json.dumps(x, sort_keys=True, separators=(",", ":")) + "\n").encode()
                                  for x in pair))
                self.assertIn("attempt_kind first", str(self.assertInvalid()))

    def test_unmasked_account_number_is_refused(self):
        obj = self.good_line(mirror={"outcome": "refused", "limit": "gross", "detail": "U1234567 over"})
        self.write_obj(obj)
        err = self.assertInvalid()
        self.assertNotIn("U1234567", str(err))


class StrictRereadTest(Base):
    """The append rereads and the reader given the account refuse a stored line holding the configured account."""

    def stored(self, run):
        create_verdict_file(self.path)
        VerdictLog(self.path, "DU9999999").append(entry(run=run))
        return self.raw()

    def test_append_refuses_a_stored_line_with_the_configured_account(self):
        for account, run in ((ODD_ACCOUNT, "run-" + ODD_ACCOUNT), (ACCOUNT, "pre" + ACCOUNT + "post")):
            with self.subTest(account=account):
                if os.path.exists(self.path):
                    os.unlink(self.path)
                before = self.stored(run)
                with self.assertRaises(VerdictUnrecorded) as cm:
                    VerdictLog(self.path, account).append(entry(client_order_id="co-2"))
                self.assertNotIn(account, str(cm.exception))
                self.assertEqual(self.raw(), before)
                with self.assertRaises(VerdictRecordInvalid) as rd:
                    read_verdicts(self.path, account_id=account)
                self.assertNotIn(account, str(rd.exception))

    def test_a_stored_passed_verdict_the_mirror_must_refuse_is_invalid(self):
        create_verdict_file(self.path)
        self.log().append(entry())
        good = json.loads(self.raw())
        for over in ({"read_time": None, "read_time_fresh": False, "read_time_source": "none"},
                     {"read_time_fresh": False}, {"risk_reducing": True}, {"input_sequence": None},
                     {"input_event_time": None}, {"quantity": "1" * 5000}):
            with self.subTest(over=over):
                self.put((json.dumps(dict(good, **over), sort_keys=True, separators=(",", ":")) + "\n").encode())
                with self.assertRaises(VerdictRecordInvalid):
                    read_verdicts(self.path)

    def test_a_stored_retry_with_other_provenance_is_invalid(self):
        create_verdict_file(self.path)
        self.log().append(entry())
        first = json.loads(self.raw())
        for over in ({"mode": "dry-run"}, {"input_sequence": 9}, {"input_event_time": None},
                     {"configuration_hash": "sha256:" + "b" * 64}):
            with self.subTest(over=over):
                second = dict(first, line=2, attempt=2, attempt_kind="resend", **over)
                self.put(b"".join((json.dumps(x, sort_keys=True, separators=(",", ":")) + "\n").encode()
                                  for x in (first, second)))
                with self.assertRaises(VerdictRecordInvalid):
                    read_verdicts(self.path)


    def test_a_stored_retry_under_a_later_configuration_is_invalid_after_a_null_hash(self):
        # null, A, null, B: the first named hash (A) is kept past a later null, so B is refused by the reader alone.
        create_verdict_file(self.path)
        error = {"outcome": "error", "limit": "ConfigurationUnusable", "detail": "d"}
        self.log().append(entry(configuration_hash=None, mirror=error))
        self.log().append(entry(attempt_kind="resend"))
        self.log().append(entry(attempt_kind="resend", configuration_hash=None, mirror=error))
        lines = [json.loads(x) for x in self.raw().splitlines()]
        fourth = dict(lines[1], line=4, attempt=4, configuration_hash="sha256:" + "b" * 64)
        self.put(b"".join((json.dumps(x, sort_keys=True, separators=(",", ":")) + "\n").encode()
                          for x in lines + [fourth]))
        with self.assertRaises(VerdictRecordInvalid) as cm:
            read_verdicts(self.path)
        self.assertIn("configuration_hash", str(cm.exception))


class ErrorPathTest(Base):
    def test_reader_messages_mask_an_account_shaped_path_without_the_account(self):
        folder = os.path.join(self.dir.name, "DU7654321")
        os.mkdir(folder)
        path = os.path.join(folder, "p.verdicts")
        for data in (None, b"torn"):
            with self.subTest(data=data):
                if data is not None:
                    with open(path, "wb") as f:
                        f.write(data)
                with self.assertRaises(VerdictRecordInvalid) as cm:
                    read_verdicts(path)
                self.assertNotIn("DU7654321", str(cm.exception))
                self.assertIn("<account>", str(cm.exception))

    def test_reader_messages_mask_the_configured_account_in_the_path(self):
        folder = os.path.join(self.dir.name, ODD_ACCOUNT)
        os.mkdir(folder)
        path = os.path.join(folder, "p.verdicts")
        for data in (None, b"torn"):
            with self.subTest(data=data):
                if data is not None:
                    with open(path, "wb") as f:
                        f.write(data)
                with self.assertRaises(VerdictRecordInvalid) as cm:
                    read_verdicts(path, account_id=ODD_ACCOUNT)
                self.assertNotIn(ODD_ACCOUNT, str(cm.exception))

    def test_a_reader_close_failure_is_invalid_not_oserror(self):
        create_verdict_file(self.path)
        with mock.patch.object(verdict_record.os, "close", side_effect=OSError(5, "io")):
            with self.assertRaises(VerdictRecordInvalid) as cm:
                read_verdicts(self.path)
        self.assertIn("close", str(cm.exception))

    def test_a_reader_close_failure_keeps_the_parse_failure(self):
        self.put(b"torn")
        with mock.patch.object(verdict_record.os, "close", side_effect=OSError(5, "io")):
            with self.assertRaises(VerdictRecordInvalid) as cm:
                read_verdicts(self.path)
        self.assertIn("torn", str(cm.exception))

    def test_create_and_open_failures_do_not_chain_the_raw_path(self):
        missing = os.path.join(self.dir.name, ACCOUNT, "pending.json.verdicts")
        with self.assertRaises(VerdictUnrecorded) as cm:
            create_verdict_file(missing)
        self.assertIsNone(cm.exception.__cause__)
        self.assertTrue(cm.exception.__suppress_context__)
        with self.assertRaises(VerdictUnrecorded) as cm:
            VerdictLog(missing, ACCOUNT).append(entry())
        self.assertIsNone(cm.exception.__cause__)
        self.assertTrue(cm.exception.__suppress_context__)


class AttributionTest(Base):
    def setUp(self):
        super().setUp()
        create_verdict_file(self.path)

    def test_one_pass_is_attributed(self):
        self.log().append(entry(mirror={"outcome": "refused", "limit": "gross", "detail": "d"}))
        self.log().append(entry(attempt_kind="recheck"))
        got = read_verdicts(self.path).attribution("in-1", "co-1")
        self.assertIsInstance(got, Attributed)
        self.assertEqual(got.line["line"], 2)

    def test_two_passes_are_ambiguous_not_the_last(self):
        self.log().append(entry())
        self.log().append(entry(attempt_kind="resend"))
        self.log().append(entry(attempt_kind="resend",
                                mirror={"outcome": "refused", "limit": "gross", "detail": "d"}))
        got = read_verdicts(self.path).attribution("in-1", "co-1")
        self.assertIsInstance(got, Ambiguous)
        self.assertEqual([x["line"] for x in got.candidates], [1, 2])

    def test_no_pass_is_reported(self):
        self.log().append(entry(mirror={"outcome": "refused", "limit": "gross", "detail": "d"}))
        got = read_verdicts(self.path).attribution("in-1", "co-1")
        self.assertIsInstance(got, NoPassingVerdict)
        self.assertEqual(len(got.attempts), 1)


class MarkerTest(unittest.TestCase):
    def test_message_masked_flat_and_capped(self):
        err = VerdictUnrecorded("disk full for {}\nsecond".format(ACCOUNT) + "x" * 5000, account_id=ACCOUNT)
        text = str(err)
        self.assertNotIn(ACCOUNT, text)
        self.assertNotIn("\n", text)
        self.assertLessEqual(len(text), 600)
        self.assertTrue(text.startswith("verdict unsaved:"))

    def test_marker_survives_on_the_original_exception(self):
        class Refused(Exception):
            pass

        original = Refused("limit")
        failure = VerdictUnrecorded("disk", account_id=ACCOUNT)
        mark_unrecorded(original, failure)
        self.assertIs(find_unrecorded(original), failure)
        self.assertIsInstance(original, Refused)

    def test_found_inside_an_exception_group_cycle_safe(self):
        failure = VerdictUnrecorded("x", account_id=ACCOUNT)
        inner = ExceptionGroup("inner", [ValueError("v")])
        outer = ExceptionGroup("outer", [inner, KeyError("k")])
        inner.__context__ = outer
        self.assertIsNone(find_unrecorded(outer))
        self.assertIs(find_unrecorded(ExceptionGroup("g", [ValueError("v"), failure])), failure)
        marked = mark_unrecorded(ValueError("v"), failure)
        self.assertIs(find_unrecorded(ExceptionGroup("g", [marked])), failure)

    def test_an_unrelated_exceptions_attribute_is_not_walked(self):
        odd = Exception("odd")
        odd.exceptions = ("foo", 3)
        failure = VerdictUnrecorded("x", account_id=ACCOUNT)
        odd.__cause__ = failure
        self.assertIs(find_unrecorded(odd), failure)
        self.assertIsNone(find_unrecorded(Exception("plain")))

    def test_mark_refuses_a_non_marker(self):
        with self.assertRaises(TypeError):
            mark_unrecorded(ValueError("v"), ValueError("not a marker"))

    def test_message_masks_a_configured_account_the_pattern_misses(self):
        self.assertNotIn(ODD_ACCOUNT, str(VerdictUnrecorded("disk for " + ODD_ACCOUNT, account_id=ODD_ACCOUNT)))

    def test_chain_walk_is_cycle_safe(self):
        a = ValueError("a")
        b = KeyError("b")
        a.__context__ = b
        b.__context__ = a
        self.assertIsNone(find_unrecorded(a))
        failure = VerdictUnrecorded("x", account_id=ACCOUNT)
        b.__cause__ = failure
        self.assertIs(find_unrecorded(a), failure)


if __name__ == "__main__":
    unittest.main()
