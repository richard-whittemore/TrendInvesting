"""Every version the adapter has ever written for a venue report is read, and any other is refused, naming the way out.

A run's durable log, the adapter's outbox and its settlements outlive the
build that wrote them, so a reader that knew only today's version would stop
every restart after an ordinary version change (ADR 0015; ADR 0027: every
earlier run's log of the chain is read back). A version this build does not
know is never guessed at (fail closed, AGENTS.md;
docs/manual/order-lifecycle.md, "After a refused report"). Synthetic figures
only.
"""
import hashlib
import json
import sys
import tempfile
import unittest
from datetime import date
from pathlib import Path
from unittest import mock

tests_dir = Path(__file__).resolve().parent
for folder in (tests_dir, tests_dir.parent):
    if str(folder) not in sys.path:
        sys.path.insert(0, str(folder))

from fake_tws import ACCOUNT  # noqa: E402
from test_book_basis import FILL as BOOK_FILL  # noqa: E402
from test_book_basis import final_hash, run_approval  # noqa: E402
from engine_double import LoggedEngine  # noqa: E402
from test_delivery import commit  # noqa: E402
from test_relay import CONFIGURATION, chained, fill_payload, lifecycle_payload, log_group, log_header  # noqa: E402
import book_basis  # noqa: E402
import probe  # noqa: E402
import relay  # noqa: E402
import report_versions  # noqa: E402
import reports  # noqa: E402
from wire import kinds, marketdata_module  # noqa: E402

FILL, LIFECYCLE = "execution.fill", "execution.order.lifecycle"
WHOLE, FRACTIONAL = 0, 10000
UNKNOWN = 99
TODAY = date(2026, 10, 17)
# Every version the adapter has written, by type and quantity scale, oldest
# first. Append a new one; never remove or replace one, since a log that
# holds it may still be read (ADR 0027).
EVER_WRITTEN = {FILL: {WHOLE: (5,), FRACTIONAL: (6,)}, LIFECYCLE: {WHOLE: (2,), FRACTIONAL: (4,)}}
CURRENT = {FILL: {WHOLE: "TARGET_WEIGHT_FILL", FRACTIONAL: "TARGET_WEIGHT_FILL_FRACTIONAL"},
           LIFECYCLE: {WHOLE: "ORDER_LIFECYCLE_LIMIT", FRACTIONAL: "ORDER_LIFECYCLE_FRACTIONAL"}}
WAY_OUT = ("Treat the order as sent", "adapter and data job build", "an engine that reads it", "fresh run",
           "stating the book", "After a refused report")


def versions_fault(table):
    """What is wrong with table's version lists: a current version not its list's last, or a list not EVER_WRITTEN's."""
    for event_type, scales in CURRENT.items():
        for scale, name in scales.items():
            current, listed = getattr(table, name), table.VENUE_REPORT_VERSIONS[event_type][scale]
            if current[0] != event_type or listed[-1] != current[1]:
                return "{} is not the last version listed for it".format(name)
            if listed != EVER_WRITTEN[event_type][scale]:
                return "{}'s list is not every version ever written: append, never remove".format(name)
    return ""


def moved(event_type, scale, version):
    """The version lists with version written after today's, as a build that changes the version keeps them."""
    table = {t: dict(s) for t, s in kinds.VENUE_REPORT_VERSIONS.items()}
    table[event_type][scale] += (version,)
    return mock.patch.object(kinds, "VENUE_REPORT_VERSIONS", table)


def payload_of(event_type, scale=WHOLE):
    payload = fill_payload("e.1.01") if event_type == FILL else lifecycle_payload("tw-1", "canceled")
    return dict(payload, quantity_scale=scale) if scale else payload


class VersionListTests(unittest.TestCase):
    def test_unlisted_text_is_unchanged_without_a_display_function(self):
        payload = dict(payload_of(FILL), client_order_id="order\none")
        for version in (UNKNOWN, None, "v\n9", int("9" * 200)):
            expected = (
                f"input a\nb is a report from IBKR, execution.fill version {version}, on order order\none, "
                "and this build reads only versions 5 and 6 of it. Treat the order as sent: look for it at IBKR first. "
                f"Then install the adapter and data job build that reads version {version}, and an engine that reads "
                'it, and do the usual fresh run, stating the book you read at IBKR (docs/manual/order-lifecycle.md, '
                '"After a refused report")')
            for diagnostic in (report_versions.unlisted, report_versions.problem):
                with self.subTest(version=version, diagnostic=diagnostic.__name__):
                    self.assertEqual(diagnostic("a\nb", FILL, version, payload), expected)
        self.assertEqual(report_versions.unlisted("a\nb", FILL, 6, payload), "")
        self.assertEqual(report_versions.problem("a\nb", FILL, 6, payload),
                         "input a\nb is execution.fill version 6, whose version and quantity_scale disagree")

    def test_every_version_ever_written_is_listed_and_the_current_one_is_the_last(self):
        self.assertEqual(versions_fault(kinds), "")
        self.assertEqual({t: set(s) for t, s in kinds.VENUE_REPORT_VERSIONS.items()},
                         {t: set(s) for t, s in EVER_WRITTEN.items()})

    def test_a_current_version_changed_without_keeping_the_old_one_fails(self):
        for event_type, scales in CURRENT.items():
            for scale, name in scales.items():
                with self.subTest(name), mock.patch.object(kinds, name, (event_type, 7)):
                    self.assertIn(name, versions_fault(kinds), "the constant moved alone")
                    table = {t: dict(s) for t, s in kinds.VENUE_REPORT_VERSIONS.items()}
                    table[event_type][scale] = (7,)
                    with mock.patch.object(kinds, "VENUE_REPORT_VERSIONS", table):
                        self.assertIn("append, never remove", versions_fault(kinds), "the old version was replaced")

    def test_the_data_job_reads_every_fill_version_listed(self):
        self.assertEqual(sorted(kinds.TARGET_WEIGHT_FILLS), [(FILL, 5), (FILL, 6)])
        listed = {(FILL, v) for versions in kinds.VENUE_REPORT_VERSIONS[FILL].values() for v in versions}
        self.assertEqual(set(kinds.TARGET_WEIGHT_FILLS), listed)

    def test_the_writer_writes_the_current_version_of_each_scale(self):
        for scale, names in ((WHOLE, ("FILL_VERSION", "LIFECYCLE_VERSION")),
                             (FRACTIONAL, ("FILL_FRACTIONAL_VERSION", "LIFECYCLE_FRACTIONAL_VERSION"))):
            for event_type, name in zip((FILL, LIFECYCLE), names):
                with self.subTest(name), mock.patch.object(reports, name, 7):
                    journal = mock.Mock(quantity_scale=scale)
                    record = reports.OrderReportJournal._record(
                        journal, event_type, getattr(reports, names[0] if event_type == FILL else names[1])
                        if not scale else 0, {})
                    self.assertEqual(record.schema_version, 7)


class Logs(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.root = Path(self.dir.name)

    def log(self, event_type, version, payload, name="a.log"):
        """A run's log: one order released, then one report committed."""
        path = self.root / name
        path.write_text(chained([log_header()] + log_group(1, [
            ("input", "market.session.closed", 1, {"session": "2026-10-16"}),
            ("decision", "risk.order.released", 1, {"client_order_id": "tw-1", "quantity": 9, "send": True})])
            + log_group(3, [("input", event_type, version, payload)])), encoding="utf-8")
        return str(path)

    def assert_names_the_way_out(self, text, input_id, order="tw-1", version=UNKNOWN):
        for part in (input_id, "version {}".format(version)) + ((order,) if order else ()) + WAY_OUT:
            self.assertIn(part, text)


class ReadersTests(Logs):
    def test_an_old_and_a_new_version_are_both_read_after_a_change(self):
        for event_type, scales in EVER_WRITTEN.items():
            for scale, versions in scales.items():
                with moved(event_type, scale, UNKNOWN):
                    for version in versions + (UNKNOWN,):
                        with self.subTest(event_type, version=version):
                            path = self.log(event_type, version, payload_of(event_type, scale))
                            self.assertEqual(relay.run_logs(path, today=TODAY), [path])
                            read = relay.journalled_reports(path)
                            self.assertEqual((read.fills, read.ended), ({"e.1.01"}, set()) if event_type == FILL
                                             else (set(), {"tw-1"}))

    def test_an_unknown_version_stops_the_read_naming_the_input_the_order_and_the_way_out(self):
        for event_type in EVER_WRITTEN:
            path = self.log(event_type, UNKNOWN, payload_of(event_type))
            for read in (lambda: relay.run_logs(path, today=TODAY), lambda: relay.journalled_reports(path)):
                with self.subTest(event_type), self.assertRaises(relay.ResolveRefused) as raised:
                    read()
                self.assertIn("a.log cannot be read at line", str(raised.exception))
                self.assert_names_the_way_out(str(raised.exception), "e:3")

    def test_an_unknown_version_naming_no_order_says_so(self):
        for payload in ({}, {"client_order_id": 7}, {"client_order_id": ""}):
            path = self.log(LIFECYCLE, UNKNOWN, payload)
            with self.subTest(payload=payload), self.assertRaises(relay.ResolveRefused) as raised:
                relay.run_logs(path, today=TODAY)
            self.assertIn("names no order", str(raised.exception))
            self.assert_names_the_way_out(str(raised.exception), "e:3", order=None)

    def test_a_known_version_that_does_not_validate_is_still_refused(self):
        for name, event_type, version, payload in (
                ("a fill at the other scale's version", FILL, 6, payload_of(FILL)),
                ("a fractional fill at the whole-share version", FILL, 5, payload_of(FILL, FRACTIONAL)),
                ("a fill of no shares", FILL, 5, dict(payload_of(FILL), quantity=0)),
                ("a status at the other scale's version", LIFECYCLE, 4, payload_of(LIFECYCLE)),
                ("a status with no order", LIFECYCLE, 2, dict(payload_of(LIFECYCLE), client_order_id=""))):
            path = self.log(event_type, version, payload)
            with self.subTest(name), self.assertRaises(relay.ResolveRefused) as raised:
                relay.run_logs(path, today=TODAY)
            self.assertIn("cannot be read at line", str(raised.exception))
            self.assertNotIn("install", str(raised.exception), "no other build reads it")

    def test_a_broken_chain_or_another_final_hash_is_still_refused(self):
        earlier = Path(self.log(FILL, 5, payload_of(FILL)))
        whole = earlier.read_text(encoding="utf-8")

        def fresh(previous_hash):
            path = self.root / "b.log"
            # Placed as the engine places it: straight after the run's
            # configuration (ADR 0027, amended 2026-10-17).
            path.write_text(chained([log_header()] + log_group(1, [CONFIGURATION]) + log_group(
                2, [("input", "operator.run.approved", 2, {
                    "previous_log": "a.log", "previous_log_final_hash": previous_hash})])), encoding="utf-8")
            return str(path)
        self.assertEqual(len(relay.run_logs(fresh(final_hash(earlier)), today=TODAY)), 2)
        with self.assertRaises(relay.ResolveRefused) as raised:
            relay.run_logs(fresh("sha256:" + "2" * 64), today=TODAY)
        self.assertIn("not the log the owner approved", str(raised.exception))
        approved = fresh(final_hash(earlier))
        # The release's input changed in place with its payload hash, the
        # record hashes left as they were.
        first, changed = ('{"session":"2026-10-16"}', '{"session":"2026-10-15"}')
        tampered = whole.replace(first, changed).replace(hashlib.sha256(first.encode()).hexdigest(),
                                                         hashlib.sha256(changed.encode()).hexdigest())
        self.assertNotEqual(tampered, whole)
        earlier.write_text(tampered, encoding="utf-8")
        with self.assertRaises(relay.ResolveRefused) as raised:
            relay.run_logs(approved, today=TODAY)
        self.assertIn("breaks its record hash chain", str(raised.exception))

    def test_read_engine_log_refuses_a_broken_chain_only_when_asked(self):
        path = Path(self.log(FILL, 5, payload_of(FILL)))
        whole = path.read_text(encoding="utf-8")
        first, changed = ('{"session":"2026-10-16"}', '{"session":"2026-10-15"}')
        tampered = whole.replace(first, changed).replace(hashlib.sha256(first.encode()).hexdigest(),
                                                         hashlib.sha256(changed.encode()).hexdigest())
        self.assertNotEqual(tampered, whole)
        path.write_text(tampered, encoding="utf-8")
        self.assertTrue(relay.read_engine_log(str(path)).inputs, "the default read is unchanged")
        with self.assertRaises(relay.ResolveRefused) as raised:
            relay.read_engine_log(str(path), verify_chain=True)
        self.assertIn("{} breaks its record hash chain at sequence".format(path), str(raised.exception))

    def test_the_report_journal_seeds_every_version_listed_and_no_other(self):
        def seed(event_type, version, payload):
            inputs = []
            return reports.OrderReportJournal(
                ACCOUNT, 11, inputs.append, now=lambda: None, commission_wait=10,
                held_path=str(self.root / "held"), owns_lock=lambda: True, ready=lambda: True,
                journalled=[reports.Record(event_type, version, dict(payload, account_id=ACCOUNT))])
        for event_type, scales in EVER_WRITTEN.items():
            for scale, versions in scales.items():
                with moved(event_type, scale, UNKNOWN):
                    for version in versions + (UNKNOWN,):
                        with self.subTest(event_type, version=version):
                            seed(event_type, version, payload_of(event_type, scale))
                for version in (UNKNOWN, True, float(versions[0])):
                    with self.subTest(event_type, refused=version), self.assertRaises(reports.UnreportableOrder):
                        seed(event_type, version, payload_of(event_type, scale))

    def test_the_probe_passes_a_fill_at_an_earlier_version(self):
        with moved(FILL, WHOLE, UNKNOWN), mock.patch.object(kinds, "TARGET_WEIGHT_FILL", (FILL, UNKNOWN)):
            for version in (5, UNKNOWN):
                self.assertEqual(probe.fill_fault(payload_of(FILL), version, 3), "")
        self.assertNotEqual(probe.fill_fault(payload_of(FILL), UNKNOWN, 3), "")


class SettledOrdersTests(Logs):
    def settled(self, event_type, version, struck):
        pending = relay.PendingInput(str(self.root / "pending.json"))
        report = {"id": "ibkr:report:9", "type": event_type, "schema_version": version,
                  "payload": payload_of(event_type)}
        outbox = [{"id": report["id"], "event_type": event_type, "schema_version": version,
                   "event_time": "2026-10-16T12:00:00Z", "payload": report["payload"]}]
        Path(pending.run_ended_path).unlink(missing_ok=True)
        pending.record_run_ended({
            "input": {"id": "session:9"} if struck else report, "outbox": outbox if struck else [], "unsent": [],
            "refused": relay.RUN_ENDED, "reason": "a fresh run", "run": "run-0", "at": "2026-10-16T12:00:00+00:00",
            "session_date": "2026-10-16"})
        return pending

    def test_a_settled_report_at_a_version_not_listed_is_refused(self):
        for event_type in EVER_WRITTEN:
            for struck in (False, True):
                with self.subTest(event_type, struck=struck), self.assertRaises(relay.HandoverRecordInvalid) as raised:
                    self.settled(event_type, UNKNOWN, struck).settled_orders()
                self.assert_names_the_way_out(str(raised.exception), "ibkr:report:9")

    def test_a_settled_report_whose_type_is_not_text_is_refused_naming_the_file_and_line(self):
        for event_type in (["x"], {"x": 1}, 7, None):
            for struck in (False, True):
                with self.subTest(event_type, struck=struck):
                    pending = self.settled(FILL, 5, struck)
                    path = Path(pending.run_ended_path)
                    line = json.loads(path.read_text(encoding="utf-8"))
                    if struck:
                        line["outbox"][0]["event_type"] = event_type
                    else:
                        line["input"]["type"] = event_type
                    path.write_text(json.dumps(line) + "\n", encoding="utf-8")
                    with self.assertRaisesRegex(relay.HandoverRecordInvalid, "line 1 is not a settled input") as raised:
                        pending.settled_orders()
                    self.assertIn(str(path), str(raised.exception))

    def test_a_settled_report_at_every_version_listed_counts(self):
        for event_type, scales in EVER_WRITTEN.items():
            with moved(event_type, WHOLE, UNKNOWN):
                for version in scales[WHOLE] + (UNKNOWN,):
                    for struck in (False, True):
                        with self.subTest(event_type, version=version, struck=struck):
                            found = self.settled(event_type, version, struck).settled_orders()
                            self.assertEqual((set(found.ended), set(found.fills)),
                                             (set(), {"e.1.01"}) if event_type == FILL else ({"tw-1"}, set()))


class ResolveTests(Logs):
    """resolve --run-ended never writes a settlement the next start could not read."""

    def left_by_an_earlier_run(self, event_type, version, queued):
        """An input of the run of a.log awaits its reply and b.log is the fresh run; with queued the report waits
        behind it in the outbox, else it is that input."""
        path = self.root / "a.log"
        path.write_text(chained([log_header()] + log_group(1, [
            ("input", "market.session.closed", 1, {"session": "2026-10-16"}),
            ("decision", "risk.order.released", 1, {"client_order_id": "tw-1", "quantity": 9, "send": True})])),
            encoding="utf-8")
        fresh = self.root / "b.log"
        fresh.write_text(chained([log_header()] + log_group(1, [CONFIGURATION], at="2026-10-17T14:00:00Z") + log_group(
            2, [("input", "operator.run.approved", 2, {
                "previous_log": "a.log", "previous_log_final_hash": final_hash(path)})], at="2026-10-17T14:00:00Z")),
            encoding="utf-8")
        pending = relay.PendingInput(str(self.root / "pending.json"))
        at = "2026-10-17T13:30:00Z"
        report = {"id": "ibkr:report:9", "type": event_type, "schema_version": version, "event_time": at,
                  "recorded_at": at, "payload": payload_of(event_type)}
        waiting = dict(report, id="session:9", type="market.session.closed", payload={}) if queued else report
        pending.record_run(waiting["id"], relay.run_identity(str(path)) + "-earlier", "a.log")
        pending.save(waiting)
        if queued:
            relay.Outbox(pending.path + relay.OUTBOX_SUFFIX).append({
                "id": report["id"], "event_type": event_type, "schema_version": version, "event_time": at,
                "payload": report["payload"]})
        return pending, waiting["id"], str(fresh)

    def test_a_report_at_an_unknown_version_is_not_settled(self):
        for event_type in EVER_WRITTEN:
            for queued in (False, True):
                with self.subTest(event_type, queued=queued):
                    pending, input_id, fresh = self.left_by_an_earlier_run(event_type, UNKNOWN, queued)
                    before = {p.name: p.read_bytes() for p in self.root.iterdir()}
                    with self.assertRaises(relay.ResolveRefused) as raised:
                        relay.resolve_run_ended(pending, input_id, "synthetic", fresh, today=TODAY)
                    self.assert_names_the_way_out(str(raised.exception), "ibkr:report:9")
                    after = {p.name: p.read_bytes() for p in self.root.iterdir()}
                    after = {n: b for n, b in after.items() if n in before or not n.endswith(".lock")}
                    self.assertEqual(after, before, "nothing recorded or struck")
                    for p in list(self.root.iterdir()):
                        p.unlink()

    def test_a_report_at_a_known_version_is_settled(self):
        for queued in (False, True):
            with self.subTest(queued=queued):
                pending, input_id, fresh = self.left_by_an_earlier_run(LIFECYCLE, 2, queued)
                relay.resolve_run_ended(pending, input_id, "synthetic", fresh, today=TODAY)
                self.assertIsNone(pending.load())
                self.assertEqual(pending.settled_orders().ended, {"tw-1"})
                for p in list(self.root.iterdir()):
                    p.unlink()


class BookBasisVersionTests(Logs):
    def chain(self, version):
        """A run holding a fill at version, then a fresh run after it; previous_close's arguments."""
        for old in list(self.root.iterdir()):
            old.unlink()
        first = self.root / "a.log"
        engine = LoggedEngine(str(first), approval=run_approval(ACCOUNT, starting_book=({"SPY": 1}, 500.0)))
        commit(engine, "ibkr:report:9", kind=FILL, version=version, payload=BOOK_FILL)
        LoggedEngine(str(self.root / "b.log"), approval=run_approval(
            ACCOUNT, previous_log="a.log", previous_log_final_hash=final_hash(first)))
        return str(self.root / "b.log")

    def test_a_fill_at_a_version_not_listed_is_never_counted(self):
        fresh = self.chain(UNKNOWN)
        for path in (str(self.root / "a.log"), fresh):
            with self.subTest(path), self.assertRaises(relay.ResolveRefused) as raised:
                book_basis.previous_close(path, account_id=ACCOUNT)
            self.assertIn("a.log", str(raised.exception))
            self.assert_names_the_way_out(str(raised.exception), "ibkr:report:9")

    def test_a_fill_at_every_version_listed_is_counted(self):
        with moved(FILL, WHOLE, UNKNOWN):
            for version in (5, UNKNOWN):
                with self.subTest(version=version):
                    self.assertEqual(book_basis.previous_close(self.chain(version), account_id=ACCOUNT)[0].fills, [BOOK_FILL])

    def test_bases_kept_by_a_build_that_counted_any_version_are_walked_again(self):
        with moved(FILL, WHOLE, UNKNOWN):
            fresh, kept = self.chain(UNKNOWN), self.root / "basis"
            book_basis.previous_close(fresh, str(kept), account_id=ACCOUNT)
        # As a build that took any version wrote the file.
        kept.write_text(json.dumps(dict(json.loads(kept.read_text(encoding="utf-8")), version=4)), encoding="utf-8")
        with self.assertRaises(relay.ResolveRefused):
            book_basis.previous_close(fresh, str(kept), account_id=ACCOUNT)


class DataJobTests(unittest.TestCase):
    def test_the_adapter_and_the_data_job_load_one_table(self):
        self.assertIs(marketdata_module("kinds"), kinds)


if __name__ == "__main__":
    unittest.main()
