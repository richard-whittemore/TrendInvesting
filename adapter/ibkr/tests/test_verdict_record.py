"""The send-verdict record: create-if-absent, strict append-only writer, strict reader, attribution.

Rule: ADR 0026, amendment of 2026-12-24, decision 8 (run both checks side by
side on paper) and docs/live-trading/adapter-hard-limits-proposal.md,
"Migration", step 2 (record both results; preserve existing logs and
refusals); AGENTS.md rules 5 and 6 (fail closed, preserve evidence); ADR 0028
(account numbers are secrets). Synthetic IDs, quantities and clocks only.
"""
import json
import os
import sys
import tempfile
import unittest
from pathlib import Path

ibkr_dir = Path(__file__).resolve().parent.parent
if str(ibkr_dir) not in sys.path:
    sys.path.insert(0, str(ibkr_dir))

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
        "side": "BUY",
        "quantity": "10",
        "risk_reducing": False,
        "configuration_hash": "sha256:abc",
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
        self.assertIsInstance(cm.exception.__cause__, VerdictRecordInvalid)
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

    def test_nan_and_non_canonical(self):
        obj = self.good_line()
        self.put(json.dumps(obj, sort_keys=True).encode() + b"\n")
        self.assertInvalid()
        self.put(self.raw().replace(b'"input_sequence":7', b'"input_sequence":NaN'))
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

    def test_unmasked_account_number_is_refused(self):
        obj = self.good_line(mirror={"outcome": "refused", "limit": "gross", "detail": "U1234567 over"})
        self.write_obj(obj)
        err = self.assertInvalid()
        self.assertNotIn("U1234567", str(err))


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
