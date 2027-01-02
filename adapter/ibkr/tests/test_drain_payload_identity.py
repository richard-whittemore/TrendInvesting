"""A warm-up repeat must verify the queued envelope before the drain strikes it (docs/manual/redelivery.md)."""
import contextlib
import json
import sys
import unittest
from pathlib import Path
from unittest import mock

tests_dir = Path(__file__).resolve().parent
for folder in (tests_dir, tests_dir.parent):
    if str(folder) not in sys.path:
        sys.path.insert(0, str(folder))

import test_delivery as fixtures
import loop as loop_module
import outbox_guard
import relay


def entry(envelope):
    return dict(id=envelope["id"], event_type=envelope["type"], event_time=envelope["event_time"],
                schema_version=envelope["schema_version"], payload=envelope["payload"], envelope=envelope)


def reordered(bar):
    return dict(bar, payload=dict(reversed(bar["payload"].items())))


def settlement(envelope, listed=()):
    return {"input": envelope, "refused": relay.RUN_ENDED, "reason": "a fresh run", "run": "run-a",
            "unsent": [], "outbox": list(listed), "at": "2027-01-15T07:30:00+00:00", "session_date": "2027-01-15"}


class DrainPayloadIdentityTests(unittest.TestCase):
    def session(self):
        site = fixtures.DeliveryTests()
        self.addCleanup(site.doCleanups)
        site.setUp()
        self.site = site
        day = fixtures.FRIDAY
        path = fixtures.write_stream(site.folder, day, fixtures.session_envelopes([day]))
        stream = fixtures.read_stream(str(path), fixtures.RUN, site.engine.configuration_hash,
                                      site.engine.strategy_version)
        return site.loop(streams=False), *stream.envelopes

    def assert_kept(self, loop, ident, reason="fails its payload hash", *, pending=False):
        def evidence():
            return {p: (p.stat().st_ino, p.stat().st_mtime_ns, p.read_bytes())
                    for p in Path(self.site.dir.name).rglob("*") if p.is_file()}

        loop.start()
        self.assertIsNone(loop.pending.load())
        self.assertEqual([e["id"] for e in loop.outbox.load()], [ident])
        before = evidence()
        received, placed = list(self.site.engine.received), list(self.site.fake.placed)
        watched = [(loop.outbox, "strike"), (loop.outbox, "strike_all"), (loop.pending, "record_run"),
                   (loop.relay, "exchange"), (loop, "_settled")]
        with contextlib.ExitStack() as stack:
            spies = {name: stack.enter_context(mock.patch.object(obj, name, wraps=getattr(obj, name)))
                     for obj, name in watched}
            selected = stack.enter_context(mock.patch.object(loop_module, "_next_entry", wraps=loop_module._next_entry))
            if pending:
                stack.enter_context(mock.patch.object(loop_module, "_pending_there", return_value=True))
            try:
                loop.step()
            except relay.OutboxInvalid as err:
                self.assertIs(type(err), relay.OutboxInvalid)
                message = str(err)
            else:
                spies["strike"].assert_called_once_with(ident)
                spies["_settled"].assert_called_once_with(ident, answered=False)
                self.assertEqual(loop.outbox.load(), [])
                self.fail("struck and settled with answered=False instead of OutboxInvalid")
        selected.assert_called_once()
        self.assertEqual(selected.call_args.args[0][0]["id"], ident)
        for spy in spies.values():
            spy.assert_not_called()
        self.assertEqual(evidence(), before)
        self.assertEqual(self.site.engine.received, received)
        self.assertEqual(self.site.fake.placed, placed)

        shown = relay._shown_id(ident)
        summary = f"outbox {shown} {reason}, kept unsent: "
        warning = outbox_guard._CHECK_PENDING + " " if pending else ""
        stop = outbox_guard._do_not_edit(loop.pending, loop.outbox, loop.delivery)
        self.assertEqual(message, summary + warning + stop)
        self.assertIn(loop.outbox.path, stop)
        self.assertIn(loop.pending.run_ended_path, stop)
        self.assertNotIn("resolve --run-ended", message)
        self.assertNotIn(fixtures.ACCOUNT, message)
        self.assertNotIn("\n", message)
        prefix = "adapter stopped: OutboxInvalid: "
        self.assertIn(summary + warning, (prefix + message)[:300])
        if pending:
            self.assertEqual(len(shown), 64)
            self.assertIn("<account>\\n", shown)
            self.assertEqual(len(prefix + summary + warning.rstrip()), 287)
            self.assertEqual(len(prefix + summary + warning), 288)

    def assert_struck(self, loop, ident):
        received, placed = list(self.site.engine.received), list(self.site.fake.placed)
        with mock.patch.object(loop.outbox, "strike", wraps=loop.outbox.strike) as strike, \
                mock.patch.object(loop, "_settled", wraps=loop._settled) as settled, \
                mock.patch.object(loop.relay, "exchange", wraps=loop.relay.exchange) as exchange:
            loop.step()
        strike.assert_called_once_with(ident)
        settled.assert_called_once_with(ident, answered=False)
        exchange.assert_not_called()
        self.assertEqual(loop.outbox.load(), [])
        self.assertEqual(self.site.engine.received, received)
        self.assertEqual(self.site.fake.placed, placed)

    def test_reordered_envelope_with_its_old_hash_stays_queued(self):
        for pending in (False, True):
            with self.subTest(pending_warning=pending):
                loop, bar, _ = self.session()
                if pending:
                    bar = dict(bar, id=("bar:" + fixtures.ACCOUNT + "\n").ljust(64, "x"))
                self.site.record_settlement(bar)
                loop.outbox.append(dict(entry(bar), envelope=reordered(bar)))
                self.assert_kept(loop, bar["id"], pending=pending)

    def test_reordering_only_the_outer_payload_still_reaches_the_run_log_check(self):
        loop, bar, _ = self.session()
        self.site.record_settlement(bar)
        loop.outbox.append(dict(entry(bar), payload=reordered(bar)["payload"]))
        self.assert_kept(loop, bar["id"], "settled data absent from run log")

    def test_a_listed_only_copy_still_matches_despite_reordered_envelope_and_stale_hash(self):
        loop, bar, close = self.session()
        loop.pending.record_run_ended(settlement(close, listed=[entry(bar)]))
        loop.outbox.append(dict(entry(bar), envelope=reordered(bar)))
        loop.start()
        self.assert_struck(loop, bar["id"])

    def test_wrong_digest_on_both_copies_or_only_the_settlement(self):
        for both in (True, False):
            with self.subTest(both=both):
                loop, bar, _ = self.session()
                wrong = dict(bar, payload_hash="0" * 64)
                self.assertNotEqual(wrong["payload_hash"], bar["payload_hash"])
                self.site.record_settlement(wrong)
                loop.outbox.append(entry(wrong if both else bar))
                self.assert_kept(loop, bar["id"], "fails its payload hash" if both else "differs from .run-ended")

    def test_market_data_kind_refusal_precedes_a_bad_hash(self):
        loop, bar, _ = self.session()
        self.site.record_settlement(dict(bar, source="ibkr"))
        loop.outbox.append(entry(reordered(bar)))
        self.assert_kept(loop, bar["id"], "is no market-data copy")

    def test_missing_or_malformed_hash_on_both_copies(self):
        for digest in (None, 7, "not a digest"):
            with self.subTest(digest=digest):
                loop, bar, _ = self.session()
                if digest is None:
                    del bar["payload_hash"]
                else:
                    bar["payload_hash"] = digest
                self.site.record_settlement(bar)
                loop.outbox.append(entry(bar))
                self.assert_kept(loop, bar["id"])

    def test_nonfinite_bar_close_on_both_saved_copies(self):
        # The writers reject these numbers. Only the saved copies are damaged (docs/manual/redelivery.md).
        for value in ("NaN", "Infinity", "-Infinity"):
            with self.subTest(close=value):
                loop, bar, _ = self.session()
                bar["payload"]["raw"]["close"] = float(value)
                Path(loop.outbox.path).write_text(json.dumps([entry(bar)]))
                Path(loop.pending.run_ended_path).write_text(json.dumps(settlement(bar), sort_keys=True) + "\n")
                self.assert_kept(loop, bar["id"])

    def test_sorted_settlement_does_not_need_to_hash_in_storage_order(self):
        loop, _, close = self.session()
        self.site.record_settlement(close)
        loop.outbox.append(entry(close))
        stored = json.loads(Path(loop.pending.run_ended_path).read_text())["input"]
        self.assertNotEqual(list(close["payload"]), sorted(close["payload"]))
        self.assertEqual(list(stored["payload"]), sorted(close["payload"]))
        self.assert_kept(loop, close["id"], "settled data absent from run log")

    def twice_settled_close(self, **earlier):
        loop, _, close = self.session()
        settled = dict(close, **earlier)
        for run in ("run-a", "run-before-a"):
            self.site.record_settlement(settled, run)
        loop.outbox.append(entry(close))
        return loop, close

    def test_fresh_run_stops_at_a_twice_settled_close(self):
        for field, value in (("configuration_hash", "sha256:" + "2" * 64),
                             ("strategy_version", "target-weight-boost/0.9.0"), ("correlation_id", "run-a")):
            with self.subTest(field=field):
                loop, close = self.twice_settled_close(**{field: value})
                self.assertNotEqual(close[field], value)
                self.assert_kept(loop, close["id"], "settled data absent from run log")

    def test_drain_verifies_the_queued_payload_once_across_settlements(self):
        loop, close = self.twice_settled_close(configuration_hash="sha256:" + "2" * 64)
        engine_log = relay.engine_log
        with mock.patch.object(engine_log, "stream_payload_hash_matches",
                               wraps=engine_log.stream_payload_hash_matches) as verify:
            self.assert_kept(loop, close["id"], "settled data absent from run log")
        verify.assert_called_once_with(close)
