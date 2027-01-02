"""Restart with synthetic margin readings on disk (ADR 0019, ADR 0027, docs/manual/ibkr-adapter.md)."""
import contextlib
import json
import os
import re
import subprocess
import sys
import unittest
from pathlib import Path
from unittest import mock

tests_dir = Path(__file__).resolve().parent
adapter_dir = str(tests_dir.parent)
for directory in (adapter_dir, str(tests_dir)):
    if directory not in sys.path:
        sys.path.insert(0, directory)

import test_delivery as fixtures
import test_urgent_snapshot as test_urgent
import test_loop as loop_fixtures
import test_margin_reading as margin_fixtures
import delivery
import outbox_guard
import relay
import urgent_snapshot
from account import NET_LIQUIDATION, SETTLED_CASH, TOTAL_CASH, Money
from datetime import datetime, timezone
from decimal import Decimal
from fake_tws import ACCOUNT
from margin_reading import MARGIN_READING_TYPE
from snapshot import (ACCOUNT_SNAPSHOT_TYPE, BROKER_SNAPSHOT_TYPE, AccountReading, account_snapshot_record,
                      reconciliation_record)
from test_loop import released_order
from test_relay import saved_evidence
from urgent_snapshot import ID_SUFFIX

_shown = outbox_guard._shown_id

AT = "2027-01-14T22:05:00Z"
RATIOS = [(sign * excess, nl) for sign in (1, -1) for excess, nl in ((1e300, 1e-300), (1e-300, 1e300))]
ZEROS = [(z, nl) for z in (0.0, -0.0) for nl in (100, -100)] + [(50, z) for z in (0.0, -0.0)]
SNAPSHOTS = [(1, False), (2, False), (2, True), (3, False), (3, True)]
STOP = "developer intervention required; do not edit the files"
# A pending input may have released orders before the stop (docs/manual/ibkr-adapter.md, "The margin ratio").
CHECK_PENDING = "check IBKR's open orders, executions and order history"
URGENT_CONFLICT = "it ends as an extra full snapshot's input does but is not one as the adapter records it"
# The most of a unit's last journal line a private failed-unit page keeps
# (internal/report.UnitFailedReason; docs/manual/ibkr-adapter.md, "The margin ratio").
PAGE_REASON = 300


def assert_page_line(test, message, waiting):
    """The running stop's last line opens with a summary and, with a pending file there, the check-IBKR line, within a page's reason."""
    last = message.splitlines()[-1]
    test.assertRegex(last, r"^\S.* while running: ")
    page = last[:PAGE_REASON]
    (test.assertIn if waiting else test.assertNotIn)(CHECK_PENDING + " before anything restarts.", page)
    test.assertIn(STOP, last)


MALFORMED_LOG_ERRORS = (ValueError, RecursionError, LookupError, TypeError, AttributeError, OverflowError)


def reading(ident="tick", excess=40, nl=100):
    return dict(id=ident, event_type=MARGIN_READING_TYPE, schema_version=1, event_time=AT,
                payload=dict(account_id=ACCOUNT, as_of=AT, currency="USD", excess_liquidity=excess,
                             net_liquidation=nl))


def snapshot(ident="daily", version=2, close=False, excess=40, nl=100):
    at = "2027-01-14T21:00:00Z" if close else AT
    payload = dict(account_id=ACCOUNT, as_of=at, market_open=False, unreadable=[], positions=[], open_orders=[],
                   excess_liquidity=excess, net_liquidation=120 if close else nl)
    if version >= 2:
        payload.update(read_at=AT, as_of_close=close, read_net_liquidation=nl,
                       not_as_of_close="" if close else "a later fill")
    if version == 3:
        payload["quantity_scale"] = 10000
    return dict(id=ident, event_type=BROKER_SNAPSHOT_TYPE, schema_version=version, event_time=at,
                payload=payload, run=fixtures.RUN)


# The figures each account.snapshot version the adapter writes carries
# (snapshot.account_snapshot_record): version 3 net liquidation only, 4 and 6
# settled and total cash beside it, 7 total cash without settled cash.
ACCOUNT_FIELDS = {3: ("net_liquidation",), 4: ("net_liquidation", "settled_cash", "total_cash"),
                  6: ("net_liquidation", "settled_cash", "total_cash"), 7: ("net_liquidation", "total_cash")}


def account(ident="book", version=3, **figures):
    payload = dict(account_id=ACCOUNT, as_of=AT, net_liquidation=100, currency="USD", positions=[])
    payload.update({field: 50 for field in ACCOUNT_FIELDS[version][1:]})
    if version in (6, 7):
        payload["quantity_scale"] = 10000
    payload.update(figures)
    return dict(id=ident, event_type=ACCOUNT_SNAPSHOT_TYPE, schema_version=version, event_time=AT,
                payload=payload, run=fixtures.RUN)


def stage(loop, entries, queued=0, snapshot_id="daily", encode=json.dumps):
    staged = loop.delivery.staged.write(encode(e) for e in entries)
    batch = dict(run=fixtures.RUN, snapshot=snapshot_id, staged=staged,
                 files=[dict(name="boost-2027-01-14.jsonl", sha256="1" * 64, lines=2)])
    loop.delivery.record.begin(batch)
    if queued is not None:
        loop.delivery.record.mark_queued(queued)


def evidence(loop):
    return saved_evidence(loop.pending, loop.outbox, loop.delivery)


def turn_effects():
    """Every call a turn strikes, records, saves or sends through, patched on the class so every instance is seen."""
    return [(relay.Outbox, "strike_all"), (relay.Outbox, "strike"), (relay.Outbox, "append"),
            (relay.PendingInput, "save"), (relay.PendingInput, "record_run"), (relay.Relay, "exchange")]


@contextlib.contextmanager
def no_effects(loop):
    """A refused start or turn stops before any cleanup, resume or retry (docs/manual/ibkr-adapter.md, "The margin ratio")."""
    effects = turn_effects() + [
        (relay.Outbox, "extend"), (relay.Outbox, "append_once"), (delivery.Deliverer, "resume"),
        (type(loop), "_drop_unsent"),
        (type(loop), "_settle_waiting"),
    ]
    with contextlib.ExitStack() as patches:
        spies = [patches.enter_context(mock.patch.object(
            owner, name, side_effect=AssertionError(f"refusal reached {owner.__name__}.{name}")))
            for owner, name in effects]
        yield
        for spy in spies:
            spy.assert_not_called()


def differing_stream_copies():
    """Outbox stream entries whose outer copy and envelope differ only as JSON types, or by an envelope field left
    out where the outer copy states null: each is a disagreement, never one input (relay._is_outbox_entry;
    docs/manual/ibkr-adapter.md, "The margin ratio")."""
    def entry(change):
        item = snapshot("stream")
        item.pop("run")
        payload = json.loads(json.dumps(item["payload"]))
        envelope = fixtures._envelope(BROKER_SNAPSHOT_TYPE, 2, item["id"], AT, payload, 1)
        whole = dict(item, envelope=envelope)
        change(whole)
        return whole

    def null_time(e):
        e["event_time"] = None
        del e["envelope"]["event_time"]

    return {
        "as_of_close false, envelope 0": entry(lambda e: e["envelope"]["payload"].update(as_of_close=0)),
        "schema_version 2, envelope 2.0": entry(lambda e: e["envelope"].update(schema_version=2.0)),
        "market_open false, envelope 0": entry(lambda e: e["envelope"]["payload"].update(market_open=0)),
        "envelope omits event_time": entry(null_time),
    }


def urgent_ambiguities():
    """Entries that end as an extra snapshot's input does, or state its identity, but are not one as _record writes it.

    Each passes the margin checks, so only the urgent-identity rule refuses
    it (urgent_snapshot.urgent_input; docs/manual/ibkr-adapter.md, "The
    margin ratio").
    """
    urgent = dict(snapshot("u" + ID_SUFFIX), payload=dict(snapshot()["payload"], market_open=True,
                                                         not_as_of_close=urgent_snapshot.WHY))
    urgent.pop("run")
    recon_id = "u" + ID_SUFFIX + ":account.reconciliation"
    recon = dict(id=recon_id, event_type="account.reconciliation", schema_version=1, event_time=AT,
                 payload=dict(account_id=ACCOUNT, reconciliation_id=recon_id, trigger="morning", as_of=AT,
                              unreadable=[], positions=[], total_cash=0))
    retired_recon = "order-retired:tw-1:" + recon_id
    return {
        # Another type under an urgent suffix (docs/manual/ibkr-adapter.md, "The margin ratio").
        "margin_reading": reading("r" + ID_SUFFIX),
        "fill": dict(reading("f" + ID_SUFFIX), event_type="execution.fill"),
        "swapped_suffix": dict(urgent, id=recon_id),
        # Urgent evidence under an ordinary ID.
        "evidence_snapshot": dict(urgent, id="daily-x"),
        "evidence_reconciliation": dict(recon, id="morning:1"),
        # The type and suffix, contradicting _record.
        "other_reconciliation_id": dict(recon, payload=dict(recon["payload"], reconciliation_id="morning:1")),
        "market_closed": dict(urgent, payload=dict(urgent["payload"], market_open=False)),
        "other_why": dict(urgent, payload=dict(urgent["payload"], not_as_of_close="a later fill")),
        "bare_suffix": dict(urgent, id=ID_SUFFIX),
        "with_run": dict(urgent, run=fixtures.RUN),
        # A retirement named after one that retire_order would not queue.
        "malformed_retirement": dict(reading("order-retired:tw-1:u" + ID_SUFFIX), event_type="execution.order.retired",
                                     event_time="0001-01-01T00:00:00Z"),
        # Named as a retirement but typed and filled as an extra snapshot's input: judged as a retirement only.
        "retirement_named_snapshot": dict(urgent, id="order-retired:tw-1:u" + ID_SUFFIX),
        "retirement_named_reconciliation": dict(recon, id=retired_recon,
                                                payload=dict(recon["payload"], reconciliation_id=retired_recon)),
    }


class StartTests(unittest.TestCase):
    def fresh(self, streams=True):
        self.site = fixtures.DeliveryTests()
        self.addCleanup(self.site.doCleanups)
        self.site.setUp()
        self.engine = self.site.engine
        self.loop = self.site.loop(streams=streams)
        return self.loop

    def waiting(self, entry, committed=False, record_run=True):
        envelope = self.loop._envelope(entry, relay.read_engine_log(self.site.engine_log))
        if record_run:
            self.loop.pending.record_run(entry["id"], relay.run_identity(self.site.engine_log), self.engine.path.name)
        self.loop.pending.save(envelope)
        if committed:
            self.engine.decide(envelope)
        return envelope

    def refused(self, *words, exception=relay.OutboxInvalid):
        before, sent = evidence(self.loop), list(self.engine.received)
        with no_effects(self.loop), self.assertRaises(exception) as caught:
            self.loop.start()
        self.assertEqual(self.engine.received, sent)
        self.assertEqual(evidence(self.loop), before)
        message = str(caught.exception)
        for word in (*words, STOP):
            self.assertIn(word, message)
        return message

    def test_pending_before_and_after_commit_including_a_second_restart(self):
        for committed in (False, True):
            for excess, nl in RATIOS + ZEROS:
                with self.subTest(committed=committed, excess=excess, nl=nl):
                    loop = self.fresh()
                    entry = reading(excess=excess, nl=nl)
                    self.waiting(entry, committed)
                    loop.outbox.append(entry)
                    stage(loop, [snapshot()])
                    loop.pending.mark("other", relay.SENT)
                    loop.pending.record_decision(dict(client_order_id="other", decision=relay.DECIDE_AT_BROKER))
                    view = "committed, same content" if committed else "absent"
                    rule = "zero" if (excess, nl) in ZEROS else "ratio"
                    self.refused("tick", "pending", "outbox", view, rule, str(excess), str(nl))
                    loop.close()
                    self.loop = self.site.loop()
                    self.refused("tick", view, rule)

    def test_margin_cleanup_only_strikes_passing_readings(self):
        for excess, nl in RATIOS + ZEROS + [(40, 100), (40, -100)]:
            with self.subTest(excess=excess, nl=nl):
                loop = self.fresh()
                loop.outbox.append(reading(excess=excess, nl=nl))
                if (excess, nl) in RATIOS + ZEROS:
                    self.refused("tick", "outbox")
                else:
                    loop.start()
                    self.assertEqual(loop.outbox.load(), [])

    def test_daily_snapshot_versions_and_log_comparison(self):
        for version, close in SNAPSHOTS:
            for view in ("absent", "committed, same content", "committed, other content", "passing"):
                with self.subTest(version=version, close=close, view=view):
                    loop = self.fresh()
                    entry = snapshot(version=version, close=close, excess=40 if view == "passing" else 1e300,
                                     nl=100 if view == "passing" else 1e-300)
                    loop.outbox.append(entry)
                    if view != "absent":
                        other = snapshot(version=version, close=close) if "other" in view else entry
                        self.engine.decide(loop._envelope(other, relay.read_engine_log(self.site.engine_log)))
                    if view == "passing":
                        loop.start()
                        loop.step()
                        self.assertEqual(loop.outbox.load(), [])
                        self.assertEqual(len(self.engine.received), 1)
                    else:
                        self.refused("daily", view, "ratio")

    def test_earlier_stream_batch_is_kept_whole(self):
        loop = self.fresh()
        loop.outbox.extend([dict(snapshot(excess=0), run="earlier"), dict(snapshot("tail"), run="earlier")])
        self.refused("daily", "outbox")

    def test_an_ambiguous_urgent_entry_is_refused_at_start(self):
        # An entry whose extra-snapshot identity is unclear is refused before
        # resume, either drop or any send, with an unsent margin reading kept
        # beside it (docs/manual/ibkr-adapter.md, "The margin ratio").
        for name, entry in urgent_ambiguities().items():
            for where in ("outbox", "pending", "pending_struck"):
                if name == "with_run" and where != "outbox":
                    continue  # its envelope states no run: as pending it is _record's own
                with self.subTest(case=name, where=where):
                    loop = self.fresh()
                    loop.outbox.append(reading("beside"))
                    if where != "outbox":
                        self.waiting(entry)
                    if where != "pending_struck":
                        loop.outbox.append(entry)
                    self.refused(_shown(entry["id"]), "pending" if where != "outbox" else "outbox", "cannot be judged")

    def test_an_ambiguous_urgent_entry_in_a_move_stops_before_resume(self):
        # A staged line carries its batch's run, so a suffixed one is never
        # _record's; judged in both copies before delivery.resume
        # (docs/manual/ibkr-adapter.md, "The margin ratio").
        for in_outbox in (True, False):
            with self.subTest(in_outbox=in_outbox):
                loop = self.fresh()
                entry = dict(snapshot("tail" + ID_SUFFIX))
                stage(loop, [snapshot(), entry], queued=0)
                if in_outbox:
                    loop.outbox.append(entry)
                self.refused("tail" + ID_SUFFIX, loop.delivery.staged.path, "extra full snapshot")

    def test_the_exact_urgent_pair_and_a_retirement_named_after_one_pass_at_start(self):
        loop = self.fresh()
        pair = test_urgent.urgent_pair()
        retirement = test_urgent.queued_retirement(pair[1]["id"])
        for entry in pair + [retirement]:
            self.assertIsNone(outbox_guard._problem(entry, "outbox"))
            self.assertIsNone(outbox_guard._problem(test_urgent.as_pending(entry), "pending"))
        loop.close()

    def test_a_pending_retirement_named_after_an_extra_snapshot_is_asked_again_once(self):
        # A retirement named after an extra snapshot's input goes to the
        # engine as any retirement does: one a stop left awaiting its reply is
        # asked for again byte for byte at the restart, never struck unsent
        # (ADR 0027 section 4; docs/manual/ibkr-adapter.md, "The margin ratio").
        for present in (True, False):
            with self.subTest(outbox_copy=present):
                loop = self.fresh()
                retirement = test_urgent.queued_retirement(test_urgent.urgent_pair()[1]["id"])
                envelope = self.waiting(retirement)
                if present:
                    loop.outbox.append(retirement)
                loop.start()
                asked = [e for e in self.engine.received if e["id"] == retirement["id"]]
                self.assertEqual(asked, [envelope])
                self.assertEqual(loop.outbox.load(), [])
                loop.close()

    def test_pending_with_no_usable_id_beside_an_urgent_pair_stops_first(self):
        # The pending-ID refusal stops before either drop, the pair kept byte
        # for byte (docs/manual/ibkr-adapter.md, "The margin ratio").
        for ident in (None, "", 5, True, [], {}):
            with self.subTest(ident=ident):
                loop = self.fresh()
                pair = test_urgent.urgent_pair()
                loop.outbox.extend(pair)
                envelope = self.waiting(reading())
                envelope["id"] = ident
                loop.pending.save(envelope)
                self.refused("the pending input has no usable ID")

    def test_urgent_snapshot_and_pending_daily_including_after_strike(self):
        for urgent, pending, struck in ((True, False, False), (True, True, False),
                                        (False, True, False), (False, True, True)):
            with self.subTest(urgent=urgent, pending=pending, struck=struck):
                loop = self.fresh()
                entry = snapshot(excess=0)
                if urgent:
                    entry.pop("run")
                    entry["id"] += ID_SUFFIX
                if pending:
                    self.waiting(entry)
                if not struck:
                    loop.outbox.append(entry)
                self.refused(entry["id"], "pending" if pending else "outbox")

    def test_conflicting_copies_with_and_without_streams(self):
        for streams in (False, True):
            for pending_bad in (False, True):
                with self.subTest(streams=streams, pending_bad=pending_bad):
                    loop = self.fresh(streams)
                    self.waiting(reading(excess=0 if pending_bad else 40))
                    loop.outbox.append(reading(excess=40 if pending_bad else 0))
                    self.refused("tick", "pending", "outbox", "zero")

    def test_queued_prefix_and_rest_and_queuing_before_or_after_commit(self):
        for queued, index, held in ((1, 1, "none"), (1, 0, "none"), (None, 0, "outbox"),
                                    (None, 1, "log"), (None, 1, "none")):
            with self.subTest(queued=queued, index=index, held=held):
                loop = self.fresh()
                entries = [snapshot(), snapshot("tail")]
                entries[index]["payload"]["excess_liquidity"] = 0
                stage(loop, entries, queued)
                if held == "outbox":
                    loop.outbox.append(snapshot())
                if held == "log":
                    self.engine.decide(loop._envelope(snapshot(), relay.read_engine_log(self.site.engine_log)))
                self.refused(entries[index]["id"], loop.delivery.staged.path, f"line {index + 1}", "zero")

    def test_never_queued_passing_file_rebuilds(self):
        loop = self.fresh()
        fixtures.write_stream(self.site.folder, fixtures.FRIDAY, fixtures.session_envelopes([fixtures.FRIDAY]))
        loop.start()
        with mock.patch.object(loop.outbox, "extend", side_effect=OSError("stop")), self.assertRaises(OSError):
            loop.step()
        loop.close()
        reads = len(self.site.fake.called("req_mkt_data"))
        restarted = self.site.loop()
        restarted.start()
        self.site.settle(restarted)
        self.assertGreater(len(self.site.fake.called("req_mkt_data")), reads)
        self.assertEqual(self.site.types(), fixtures.FIRST + fixtures.DAY)

    def test_exhausted_and_dropped_files_are_not_judged(self):
        for dropped in (False, True):
            with self.subTest(dropped=dropped):
                loop = self.fresh()
                stage(loop, [snapshot(excess=0)], 0 if dropped else 1)
                if dropped:
                    loop.delivery.record.mark_dropped()
                loop.start()

    def test_interrupted_move_and_uncounted_first_part_preserve_both_copies(self):
        for ident in ("tail", "daily"):
            with self.subTest(ident=ident):
                loop = self.fresh()
                entry = snapshot(ident, excess=0)
                stage(loop, [entry])
                loop.outbox.append(entry)
                self.refused(ident, "outbox", loop.delivery.staged.path, "line 1")

    def test_resume_judges_original_folder_and_fresh_run_drops_it(self):
        loop = self.fresh()
        fixtures.commit_bar(self.engine, "previous")
        stage(loop, [snapshot(excess=0)])
        log, self.engine = self.site.crash_resume()
        self.loop = self.site.loop(engine=self.engine, engine_log=log)
        self.refused("daily", "staged")
        self.loop.close()
        log, fresh = self.site.fresh_run()
        other = self.site.loop(engine=fresh, engine_log=log)
        other.start()
        other.step()
        self.assertEqual(other.delivery.record.load()[0]["state"], delivery.DROPPED)
        self.assertNotIn("daily", [e["id"] for e in fresh.received])

    def test_passing_crash_windows_count_every_physical_copy_left_to_settle(self):
        for moving, queued in ((False, None), (False, 0), (True, 0)):
            with self.subTest(moving=moving, queued=queued):
                loop = self.fresh()
                head, tail = snapshot(), snapshot("tail")
                loop.outbox.extend([head, tail])
                stage(loop, [tail] if moving else [head, tail], queued)
                with self.assertLogs("ibkr", level="INFO") as logs:
                    loop.start()
                    self.site.settle(loop)
                self.assertEqual(self.site.ids(), ["daily", "tail"])
                outcome, = [line for line in logs.output if "outcome=delivered" in line]
                counts = {k: int(v) for k, v in re.findall(r" (inputs|answered|struck)=(\d+)", outcome)}
                self.assertEqual(counts["inputs"], 2 if moving else 4)
                self.assertEqual(counts["answered"] + counts["struck"], counts["inputs"])

    def test_each_readable_component_is_judged_even_without_a_pair(self):
        for listed, field in (("excess-liquidity", "net_liquidation"), ("net-liquidation", "excess_liquidity")):
            for value in (40, 0, None, "missing", float("inf")):
                with self.subTest(listed=listed, value=value):
                    loop = self.fresh()
                    entry = snapshot(version=1)
                    payload = entry["payload"]
                    payload["unreadable"] = [listed]
                    payload[listed.replace("-", "_")] = 0
                    if value == "missing":
                        del payload[field]
                    else:
                        payload[field] = value
                    Path(loop.outbox.path).write_text(json.dumps([entry]))
                    if value == 40:
                        loop.start()
                    else:
                        self.refused("daily", field, "zero" if value == 0 else "cannot be judged")

    def test_only_the_read_amount_drives_a_close_snapshot(self):
        for version in (2, 3):
            for nl in (0, 100, -100):
                with self.subTest(version=version, nl=nl):
                    loop = self.fresh()
                    entry = snapshot(version=version, close=True, nl=nl)
                    entry["payload"]["net_liquidation"] = 0 if nl else 100
                    loop.outbox.append(entry)
                    if nl:
                        loop.start()
                    else:
                        self.refused("daily", "zero")

    def test_settlement_never_exempts_an_entry_or_an_interrupted_pending_copy(self):
        for excess, location in ((40, "outbox"), (50, "outbox"), (0, "outbox"), (0, "pending"), (0, "running")):
            with self.subTest(excess=excess, location=location):
                loop = self.fresh()
                entry = snapshot(excess=excess)
                pending = location == "pending"
                envelope = self.waiting(entry) if pending else {"id": "settled"}
                loop.pending.record_run_ended(dict(input=envelope, outbox=[] if pending else [snapshot()],
                                                   unsent=[], refused=relay.RUN_ENDED, reason="a fresh run",
                                                   run="earlier", at=AT, session_date=AT[:10]))
                if location == "outbox":
                    loop.outbox.append(entry)
                if not excess and location != "running":
                    self.refused("daily", "zero")
                    continue
                loop.start()
                if location == "running":
                    loop.outbox.append(entry)
                if excess == 40:
                    loop.step()
                    self.assertEqual(loop.outbox.load(), [])
                else:
                    before = evidence(loop)
                    with self.assertRaises(relay.OutboxInvalid) as caught:
                        loop.step()
                    self.assertIn('outbox "daily" differs from .run-ended (listed), kept unsent', str(caught.exception))
                    self.assertEqual(evidence(loop), before)
                    self.assertEqual(loop.outbox.load(), [entry])
                self.assertEqual(self.engine.received, [])
                self.assertEqual(self.site.fake.placed, [])

    def test_non_finite_tokens_and_huge_integers_on_disk(self):
        for token in ("Infinity", "-Infinity", "NaN", "1e400", "9" * 400):
            for location in ("pending", "outbox", "staged"):
                with self.subTest(location=location, token=token[:10]):
                    loop = self.fresh()
                    entry = snapshot(excess="TOKEN")

                    def encode(value):
                        return json.dumps(value).replace('"TOKEN"', token)

                    if location == "pending":
                        envelope = self.waiting(entry)
                        Path(loop.pending.path).write_text(encode(envelope))
                    elif location == "outbox":
                        Path(loop.outbox.path).write_text(encode([entry]))
                    else:
                        stage(loop, [entry], encode=encode)
                        if not token.startswith("9"):
                            # The staged read refuses a number the outbox's
                            # strict writer cannot encode before any judging.
                            self.refused(loop.delivery.staged.path, "line 1 holds a number the adapter never writes",
                                         exception=delivery.DeliveryRecordInvalid)
                            continue
                    self.refused("daily", location, "cannot be judged", "excess_liquidity")

    def test_a_saved_unset_marker_or_subnormal_figure_is_refused(self):
        # values.is_unset_figure applies to saved readings too (ADR 0019): a
        # record written before the rule may hold the marker with a finite ratio.
        for value in (sys.float_info.max, -sys.float_info.max, 1.7e308, 1e-310):
            for field in ("excess", "nl"):
                entries = [reading(**{field: value})] + [snapshot(version=version, close=close, **{field: value})
                                                         for version, close in SNAPSHOTS]
                for entry in entries:
                    with self.subTest(value=value, field=field, kind=entry["event_type"],
                                      version=entry["schema_version"], close=entry["payload"].get("as_of_close")):
                        loop = self.fresh()
                        Path(loop.outbox.path).write_text(json.dumps([entry]))
                        self.refused("cannot be judged", "unset")

    def test_a_close_valuation_holding_the_unset_marker_is_refused(self):
        # The close valuation is what the engine sizes from (ADR 0019); it is
        # judged by the same rule even though the ratio uses the read amount.
        for version in (2, 3):
            for value in (sys.float_info.max, -sys.float_info.max, 1e-310):
                with self.subTest(version=version, value=value):
                    loop = self.fresh()
                    entry = snapshot(version=version, close=True)
                    entry["payload"]["net_liquidation"] = value
                    loop.outbox.append(entry)
                    self.refused("daily", "cannot be judged", "net_liquidation")

    def test_figures_just_inside_the_unset_rule_still_start(self):
        for value in (1.6999999999999997e308, -1.6999999999999997e308, sys.float_info.min, 9007199254740992):
            for entry in (reading(excess=value), snapshot(excess=value), snapshot(version=3, close=True, excess=value)):
                with self.subTest(value=value, kind=entry["event_type"]):
                    loop = self.fresh()
                    if entry["event_type"] == BROKER_SNAPSHOT_TYPE and entry["payload"].get("as_of_close"):
                        entry["payload"]["net_liquidation"] = value
                    loop.outbox.append(entry)
                    loop.start()

    def test_a_saved_integer_is_judged_as_stated(self):
        # A JSON integer the engine's float cannot hold exactly changes on the
        # way (values.is_unset_figure's cents rule), so it is never a balance.
        loop = self.fresh()
        Path(loop.outbox.path).write_text(json.dumps([snapshot(excess=9007199254740993)]))
        self.refused("cannot be judged", "excess_liquidity")

    def test_only_integer_known_versions_are_judged(self):
        for entry in (reading(), snapshot()):
            for version in (True, 1.0, "1", 4, None, 2):
                if version == 2 and entry["event_type"] == BROKER_SNAPSHOT_TYPE:
                    continue
                with self.subTest(kind=entry["event_type"], version=version):
                    loop = self.fresh()
                    loop.outbox.append(dict(entry, schema_version=version))
                    self.refused(entry["id"], "cannot be judged", "schema_version")

    def test_malformed_pending_and_snapshot_fields(self):
        for field, values in (("payload", [None, []]), ("net_liquidation", ["missing", None, True, "1", {}, []]),
                              ("unreadable", [None, {}, [1]]), ("as_of_close", [1, None, "true"]),
                              ("read_net_liquidation", ["missing", None])):
            for value in values:
                with self.subTest(field=field, value=value):
                    loop = self.fresh()
                    entry = snapshot(close=field == "read_net_liquidation")
                    if field == "payload":
                        self.waiting(dict(entry, payload=value))
                    else:
                        if value == "missing":
                            del entry["payload"][field]
                        else:
                            entry["payload"][field] = value
                        loop.outbox.append(entry)
                    self.refused("cannot be judged", field)

    def test_stream_envelope_and_multiple_locations_include_staged_log_view(self):
        loop = self.fresh()
        loop.outbox.append(snapshot(excess=1e300, nl=1e-300))
        item = snapshot("stream", excess=0)
        envelope = fixtures._envelope(BROKER_SNAPSHOT_TYPE, 2, item["id"], AT, item["payload"],
                                      self.engine.next_sequence)
        self.engine.decide(envelope)
        self.waiting(reading(excess=0))
        item.pop("run")
        stage(loop, [snapshot("good"), dict(item, envelope=envelope), snapshot("also-bad", excess=0)])
        message = self.refused("tick", "daily", "stream", "also-bad", "line 2", "line 3", "committed, same content")
        self.assertLess(message.index("tick"), message.index("daily"))
        self.assertLess(message.index("daily"), message.index("line 2"))

    def released(self, excess=0):
        loop = self.fresh()
        marks = {"passing": relay.HANDING_OVER, "placed": relay.SENT, "shown": relay.AT_BROKER,
                 "retired": relay.NEVER_SENT, "retry": "resend:2026-01-05", "unknown": None,
                 "found": None, "disabled": None}
        orders = []
        for cid, mark in marks.items():
            order = released_order()
            order["payload"].update(client_order_id=cid, send=cid != "disabled")
            orders.append(order)
            if mark:
                loop.pending.mark(cid, mark)
        self.engine.decisions["tick"] = orders
        self.waiting(reading(excess=excess), committed=True)
        loop.pending.record_decision(dict(client_order_id="found", input_id="tick", decision=relay.DECIDE_AT_BROKER))
        return loop

    def test_repeated_handover_fields_stop_before_cleanup_or_resend(self):
        for record, raw, field in (
                ("handover_path", '{"tw-paper-1":"sent","tw-paper-1":"resend:2026-10-17"}', '"tw-paper-1"'),
                ("decisions_path", '\n{"client_order_id":"tw-paper-1","decision":"sent","decision":"resend"}\n',
                 'line 2 states the field "decision"')):
            with self.subTest(record=record):
                loop = self.fresh()
                self.engine.decisions["tick"] = [released_order()]
                self.waiting(reading(), committed=True)
                tail = snapshot("tail")
                stage(loop, [tail], queued=0)
                loop.outbox.append(tail)
                path = getattr(loop.pending, record)
                Path(path).write_text(raw, encoding="utf-8")
                with mock.patch.object(loop.delivery, "resume", wraps=loop.delivery.resume) as resume:
                    self.refused(path, field, "twice in one object", exception=relay.HandoverRecordInvalid)
                resume.assert_not_called()
                self.assertEqual(self.site.fake.placed, [])
                loop.close()

    def test_a_field_stated_twice_in_a_saved_open_order_stops_the_start(self):
        # json.loads keeps the last of two values under one name, so a
        # repeated client_order_id could hide a tw- ID from the engine's
        # duplicate-field refusal: the read stops instead (fail closed,
        # AGENTS.md; docs/manual/ibkr-adapter.md, "What can go wrong").
        # released(40) and a passing snapshot keep the margin guard quiet, so
        # only the repeat can stop the start.
        row = '"client_order_id": "tw-B"'
        cases = {
            "client_order_id twice": (row, '"client_order_id": "tw-A", ' + row, '"client_order_id"'),
            "another field twice": ('"status": "Submitted"', '"status": "Filled", "status": "Submitted"',
                                    '"status"'),
            "an escaped equivalent": (row, '"client_order_id": "tw-A", "client\\u005forder_id": "tw-B"',
                                      '"client_order_id"'),
            "the entry's id": ('"id": "daily"', '"id": "other", "id": "daily"', '"id"'),
            "another section": ('"excess_liquidity": 40', '"excess_liquidity": 1, "excess_liquidity": 40',
                                '"excess_liquidity"'),
            "identical values": (row, row + ", " + row, '"client_order_id"'),
        }
        for name, (old, repeat, field) in cases.items():
            with self.subTest(name):
                loop = self.released(40)
                entry = snapshot()
                entry["payload"]["open_orders"] = [dict(client_order_id="tw-B", status="Submitted")]
                text = json.dumps([entry])
                self.assertIn(old, text)
                Path(loop.outbox.path).write_text(text.replace(old, repeat, 1), encoding="utf-8")
                message = self.refused(field, "states the field", "twice in one object",
                                       "check IBKR for these orders first")
                self.assertIn(loop.outbox.path, message)
                loop.close()

    def test_a_repeat_in_either_stream_payload_or_the_envelope_stops_the_start(self):
        for where in ("payload", "envelope.payload", "both", "envelope"):
            with self.subTest(where=where):
                loop = self.released(40)
                item = snapshot("stream")
                item.pop("run")
                item["envelope"] = fixtures._envelope(BROKER_SNAPSHOT_TYPE, 2, item["id"], AT,
                                                       item["payload"], self.engine.next_sequence)
                loop.outbox.append(item)
                self.assertEqual(loop.outbox.load(), [item])
                text = json.dumps([item])
                if where == "envelope":
                    field = "sequence"
                    text = text.replace('"sequence":', '"sequence": 0, "sequence":', 1)
                else:
                    field = "excess_liquidity"
                    key = '"excess_liquidity":'
                    head, middle, tail = text.split(key)
                    repeat = key + " 1, " + key
                    text = (head + (key if where == "envelope.payload" else repeat) + middle
                            + (key if where == "payload" else repeat) + tail)
                self.assertEqual(json.loads(text), [item])
                Path(loop.outbox.path).write_text(text, encoding="utf-8")
                self.refused(f'states the field "{field}" twice', "check IBKR for these orders first")
                loop.close()

    def test_a_repeated_name_in_the_stop_is_masked_escaped_and_cut(self):
        # Masked before it is escaped, so no account number survives a
        # control character before it, and cut after (ADR 0028).
        long = "n" * 500
        cases = {
            "DU1234567": ('"<account>"', "1234567"),
            "\nx": ('"\\nx"', None),
            "\nDU1234567": ('"\\n<account>"', "1234567"),
            "\tU1234567x": ("<account>", "1234567"),
            "\tDUA0B1C2D3x": ('"\\t<account>x"', "DUA0B1C2D3"),
            "xDFA12B345": ('"x<account>"', "DFA12B345"),
            "prefixABDUX1Y2Z3CDsuffix": ('"prefix<account>suffix"', "DUX1Y2Z3"),
            "xU123456y": ('"x<account>y"', "123456"),
            "DUPLICATE": ('"DUPLICATE"', None),
            long: ("\u2026", long),
            "a" * 58 + "DU1234567": ("<acc\u2026", "1234567"),
        }
        for name, (shown, hidden) in cases.items():
            with self.subTest(name=name[:20]):
                loop = self.released(40)
                entry = snapshot()
                entry["payload"]["open_orders"] = [{"client_order_id": "tw-B", "x": 1}]
                quoted = json.dumps(name)
                text = json.dumps([entry]).replace('"x": 1', quoted + ": 1, " + quoted + ": 2", 1)
                Path(loop.outbox.path).write_text(text, encoding="utf-8")
                message = self.refused("states the field")
                self.assertIn(shown, message)
                if hidden:
                    self.assertNotIn(hidden, message)
                stated = message.split("states the field ", 1)[1].split(" twice", 1)[0]
                self.assertLessEqual(len(stated), 64)
                loop.close()

    def test_a_long_uppercase_field_is_promptly_cut(self):
        # The name is scanned once, whatever its length: 'DU' * 100_000 (no
        # digit) is the DU/DF branch's costly case.
        for unit, count in (("A", 200_000), ("DU", 100_000)):
            with self.subTest(unit):
                result = subprocess.run(
                    [sys.executable, "-c", "import relay; print(relay._shown_name({!r} * {}))".format(unit, count)],
                    cwd=adapter_dir, capture_output=True, text=True, timeout=5, check=True)
                self.assertEqual(result.stdout.strip(), '"' + (unit * count)[:62] + "\u2026")

    def test_a_hand_over_record_that_is_not_utf8_stops_the_start(self):
        # The pending file, .run-ended and .handover.decisions, when not
        # UTF-8, stop the start with the do-not-edit list, never a bare
        # decode error (docs/manual/ibkr-adapter.md).
        for record, exception in (("path", relay.OutboxInvalid),
                                  ("run_ended_path", relay.HandoverRecordInvalid),
                                  ("decisions_path", relay.HandoverRecordInvalid)):
            with self.subTest(record):
                loop = self.fresh()
                path = getattr(loop.pending, record)
                Path(path).write_bytes(b'{"a":"\xff"}\n')
                self.refused(path, "is not JSON", exception=exception)
                loop.close()

    def test_a_repeat_in_a_settlement_stops_before_a_half_made_move_is_finished(self):
        # start_refusals reads the settlements before delivery.resume can
        # strike a half-made move's entries (docs/manual/redelivery.md).
        loop = self.fresh()
        tail = snapshot("tail")
        stage(loop, [tail], queued=0)
        loop.outbox.append(tail)
        settled = dict(input=dict(id="session:9"), refused=relay.RUN_ENDED, reason="a fresh run", run="run-0",
                       unsent=[], outbox=[reading("struck")], at=AT, session_date="2027-01-14")
        line = json.dumps(settled).replace('"id": "struck"', '"id": "tail", "id": "struck"', 1)
        Path(loop.pending.run_ended_path).write_text(line + "\n", encoding="utf-8")
        with mock.patch.object(loop.delivery, "resume", wraps=loop.delivery.resume) as resume:
            message = self.refused('"id"', "states the field", "line 1", exception=relay.HandoverRecordInvalid)
        resume.assert_not_called()
        self.assertIn(loop.pending.run_ended_path, message.split(STOP + ": ", 1)[1].split(", "))

    def test_an_ownership_conflict_in_a_settlement_stops_before_a_half_made_move_is_finished(self):
        settled = dict(input=dict(id="session:9"), refused=relay.RUN_ENDED, reason="a fresh run", run="run-0",
                       unsent=[], outbox=[reading("struck")], at=AT, session_date="2027-01-14")
        for case, lines in (
                ("two outboxes", [settled, dict(settled, input=dict(id="other"))]),
                ("own outbox", [dict(settled, input=dict(id="struck"))]),
                ("empty retry", [settled, dict(settled, outbox=[])])):
            with self.subTest(case):
                loop = self.fresh()
                Path(loop.pending.lock_path).touch()
                tail = snapshot("tail")
                stage(loop, [tail], queued=0)
                loop.outbox.append(tail)
                for line in lines:
                    loop.pending.record_run_ended(line)
                with mock.patch.object(loop.delivery, "resume", wraps=loop.delivery.resume) as resume:
                    self.refused(loop.pending.run_ended_path, "line 1", exception=relay.HandoverRecordInvalid)
                resume.assert_not_called()
                loop.close()

    def test_an_ownership_conflict_in_a_settlement_stops_a_start_with_an_input_waiting(self):
        # Read before the waiting input is judged or asked for again, so a
        # conflicting line stops the start with the check-IBKR guidance and
        # nothing changed or sent, whether or not it names that input
        # (docs/manual/redelivery.md, "Who runs the commands";
        # docs/manual/ibkr-adapter.md, "The margin ratio").
        settled = dict(input=dict(id="session:9"), refused=relay.RUN_ENDED, reason="a fresh run", run="run-0",
                       unsent=[], outbox=[reading("struck")], at=AT, session_date="2027-01-14")
        for case, lines, words in (
                ("names the waiting input", [dict(settled, input=dict(id="tick")),
                                             dict(settled, input=dict(id="tick", type="other"), outbox=[])],
                 ("line 1 and line 2", _shown("tick"))),
                ("names another input", [settled, dict(settled, input=dict(id="other"))],
                 ("line 2", _shown("struck")))):
            with self.subTest(case):
                loop = self.fresh()
                Path(loop.pending.lock_path).touch()
                self.waiting(reading())
                loop.outbox.append(reading("beside"))
                for line in lines:
                    loop.pending.record_run_ended(line)
                self.refused(loop.pending.run_ended_path, *words,
                             'pending input "tick" was not found committed; check IBKR for any order this input '
                             "released.\n", exception=relay.HandoverRecordInvalid)
                loop.close()

    def test_ambiguous_pending_identity_requires_checking_any_order(self):
        unrelated = dict(reading("other"), event_type="test.input", payload={})
        for name, entry in (("id", reading("other", excess=0)), ("ID", reading("other", excess=0)),
                            ("id", reading("other")), ("ID", reading("other")), ("id", unrelated)):
            with self.subTest(name=name, kind=entry["event_type"], payload=entry["payload"]):
                loop = self.released()
                self.waiting(entry, committed=True)
                path = Path(loop.pending.path)
                path.write_text('{"' + name + '":"tick",' + path.read_text()[1:])
                message = self.refused(outbox_guard._CHECK_ANY)
                self.assertNotIn("released no orders", message)

    def test_changed_or_unverifiable_pending_identity_requires_checking_any_order(self):
        for case in ("replaced", "missing", "null", "unreadable"):
            with self.subTest(case=case):
                loop = self.released()
                path = Path(loop.pending.path)
                original = path.read_bytes()
                self.waiting(reading("other"), committed=True)
                replacement = path.read_bytes()
                path.write_bytes(original)
                trusted = outbox_guard._trusted_log

                def change_after_guard(log):
                    current = trusted(log)
                    if case == "missing":
                        path.unlink()
                    else:
                        path.write_bytes({"replaced": replacement, "null": b"null", "unreadable": b"{"}[case])
                    return current

                with mock.patch.object(outbox_guard, "_trusted_log", side_effect=change_after_guard), \
                        no_effects(loop), self.assertRaises(relay.OutboxInvalid) as caught:
                    loop.start()
                message = str(caught.exception)
                self.assertIn(outbox_guard._CHECK_ANY, message)
                self.assertNotIn("released no orders", message)
                self.assertIn(STOP, message)

    def test_real_marks_on_current_earlier_and_unrelated_stops(self):
        for source in ("current", "earlier", "unrelated"):
            with self.subTest(source=source):
                loop = self.released(40 if source == "unrelated" else 0)
                if source == "earlier":
                    log, self.engine = self.site.fresh_run()
                    self.loop = self.site.loop(engine=self.engine, engine_log=log)
                if source == "unrelated":
                    loop.outbox.append(snapshot(excess=0))
                message = self.refused("tick", "check IBKR for these orders first",
                                       "passing (may have reached IBKR: it was being handed over)",
                                       "placed (sent to IBKR)", "shown (IBKR showed it)",
                                       "retired (recorded as never sent)", "unknown (unmarked)",
                                       "retry (cleared for resending on 2026-01-05; may already be at IBKR)",
                                       "found (IBKR showed it (recorded decision))")
                self.assertNotIn("disabled", message)
                if source == "earlier":
                    self.assertIn("engine.log", message)
                    self.assertIn("earlier run", message)

    def test_unreadable_handover_and_decisions_are_named(self):
        for record in ("handover_path", "decisions_path"):
            with self.subTest(record=record):
                loop = self.released()
                path = getattr(loop.pending, record)
                Path(path).write_text("{")
                message = self.refused("tick", path, "handover marks could not be read", "passing",
                                       "check IBKR for these orders first")
                self.assertNotIn("unmarked", message)

    def break_record_chain(self, path):
        data = path.read_text()
        hashes = [json.loads(line)["record"]["record_hash"] for line in data.splitlines()
                  if "record" in json.loads(line)]
        path.write_text(data.replace(hashes[-1], "sha256:" + "a" * 64))
        self.assertIsNotNone(relay._committed_groups(str(path)).chain_break)

    def test_a_log_whose_record_chain_breaks_is_not_read_for_released_orders(self):
        for source in ("current", "earlier"):
            with self.subTest(source=source):
                self.released()
                path = self.engine.path
                if source == "earlier":
                    log, self.engine = self.site.fresh_run()
                    self.loop = self.site.loop(engine=self.engine, engine_log=log)
                self.break_record_chain(path)
                # The earlier run's own verified walk refuses the broken log before it is read.
                words = ("its releases are not read",) if source == "current" else ("could not be identified",)
                message = self.refused("tick", "breaks its record hash chain", *words,
                                       "check IBKR for any order this input released")
                self.assertNotIn("could not be read or compared", message)
                self.assertNotIn("check IBKR for these orders first", message)
                self.assertNotIn("released no orders", message)

    def test_changed_content_with_unchanged_input_ids_and_sequences_is_refused(self):
        for change in ("no release", "extra release", "next_sequence", "configuration_hash", "strategy_version",
                       "refused", "damaged", "send false", "send numeric", "input payload"):
            with self.subTest(change=change):
                loop = self.fresh()
                order = released_order()
                self.engine.decisions["tick"] = [order]
                self.waiting(reading(excess=0), committed=True)
                loop.pending.mark(order["payload"]["client_order_id"], relay.SENT)
                first = relay.read_engine_log(self.site.engine_log)
                if change == "no release":
                    first = first._replace(released=())
                elif change == "extra release":
                    first = first._replace(released=first.released + (first.released[-1],))
                elif change == "next_sequence":
                    first = first._replace(next_sequence=first.next_sequence + 1)
                elif change in ("configuration_hash", "strategy_version"):
                    first = first._replace(**{change: "changed"})
                elif change in ("refused", "damaged"):
                    marked = first.inputs[-1]._replace(**{change: "changed"})
                    first = first._replace(inputs=first.inputs[:-1] + (marked,))
                elif change == "input payload":
                    first.inputs[-1].payload["excess_liquidity"] = 40
                else:
                    first.released[0].payload["send"] = False if change == "send false" else 1
                with mock.patch.object(relay, "read_engine_log", return_value=first):
                    message = self.refused("tick", "changed while it was read",
                                           "check IBKR for any order this input released")
                self.assertNotIn("released no orders", message)
                self.assertNotIn("check IBKR for these orders first", message)

    def test_nonfinite_log_payload_preserves_margin_refusal(self):
        self.released()
        first = relay.read_engine_log(self.site.engine_log)
        first.inputs[-1].payload["excess_liquidity"] = float("nan")
        with mock.patch.object(relay, "read_engine_log", return_value=first):
            self.refused("tick", "zero rule", "could not be read or compared",
                         "check IBKR for any order this input released.")

    def test_pending_input_committed_between_reads_is_refused(self):
        for releases in (False, True):
            with self.subTest(releases=releases):
                self.fresh()
                envelope = self.waiting(reading(excess=0))
                writer = fixtures.LoggedEngine(self.site.engine_log)
                if releases:
                    writer.decisions["tick"] = [released_order()]
                real = relay.read_engine_log

                def read_then_commit(path):
                    first = real(path)
                    if not writer.received:
                        writer.decide(envelope)
                    return first

                with mock.patch.object(relay, "read_engine_log", side_effect=read_then_commit):
                    message = self.refused("tick", "changed while it was read",
                                           "check IBKR for any order this input released")
                self.assertNotIn("was not found committed", message)

    def test_pending_input_not_committed_in_this_run_requires_broker_check(self):
        self.fresh()
        self.waiting(reading(excess=0))
        self.refused("pending input \"tick\" was not found committed; check IBKR for any order this input released.\n")

    def test_pending_input_not_committed_in_an_earlier_run_requires_broker_check(self):
        for name in ("engine.log", "", None):
            with self.subTest(log=name):
                loop = self.fresh()
                run = relay.run_identity(self.site.engine_log)
                if name is not None:
                    loop.pending.record_run("tick", run, name)
                loop.pending.save(loop._envelope(reading(excess=0), relay.read_engine_log(self.site.engine_log)))
                log, self.engine = self.site.fresh_run()
                self.loop = self.site.loop(engine=self.engine, engine_log=log)
                source = (name or run) if name is not None else "unknown"
                self.refused(f"pending input \"tick\" from earlier run {source} was not found committed; "
                             "check IBKR for any order this input released.\n")

    def test_pending_input_committed_during_earlier_run_lookup_requires_broker_check(self):
        self.fresh()
        envelope = self.waiting(reading(excess=0))
        writer = fixtures.LoggedEngine(self.site.engine_log, decisions={"tick": [released_order()]})
        real = relay.read_engine_log

        def commit_before_second_read(path):
            if read.call_count == 2:
                writer.decide(envelope)
            return real(path)

        with mock.patch.object(relay, "read_engine_log", side_effect=commit_before_second_read) as read:
            message = self.refused("pending input \"tick\": commitment changed during the check; "
                                   "check IBKR for any order this input released.\n")
        self.assertIn("tick", writer.committed)
        self.assertNotIn("was not found committed", message)
        self.assertIn("absent from the engine log on the first read", message)

    def test_late_commit_without_a_pending_run_record_requires_broker_check(self):
        self.fresh()
        envelope = self.waiting(reading(excess=0), record_run=False)
        writer = fixtures.LoggedEngine(self.site.engine_log, decisions={"tick": [released_order()]})
        discover = relay.earlier_run

        def commit_after_lookup(pending, path):
            earlier = discover(pending, path)
            self.assertFalse(earlier.committed)
            writer.decide(envelope)
            return earlier

        with mock.patch.object(relay, "earlier_run", side_effect=commit_after_lookup):
            message = self.refused("zero rule", "absent from the engine log on the first read",
                                   "pending input \"tick\": commitment changed during the check; "
                                   "check IBKR for any order this input released.\n")
        self.assertNotIn("was not found committed", message)

    def test_broken_chain_on_commitment_recheck_preserves_margin_refusal(self):
        self.fresh()
        self.waiting(reading(excess=0), record_run=False)
        discover = relay.earlier_run

        def break_chain_after_lookup(pending, path):
            earlier = discover(pending, path)
            self.break_record_chain(Path(path))
            return earlier

        with mock.patch.object(relay, "earlier_run", side_effect=break_chain_after_lookup):
            message = self.refused("Saved margin readings refused at start", "zero rule",
                                   "pending input \"tick\": commitment could not be rechecked",
                                   "breaks its record hash chain", "check IBKR for any order this input released.\n")
        self.assertNotIn("was not found committed", message)

    def test_commit_between_recheck_reads_preserves_margin_refusal(self):
        loop = self.fresh()
        envelope = self.waiting(reading(excess=0), record_run=False)
        earlier = relay.earlier_run(loop.pending, self.site.engine_log)
        writer = fixtures.LoggedEngine(self.site.engine_log, decisions={"tick": [released_order()]})
        real = relay.read_engine_log

        def commit_after_recheck_read(path):
            first = real(path)
            if read.call_count == 2:
                writer.decide(envelope)
            return first

        with mock.patch.object(relay, "earlier_run", return_value=earlier), \
                mock.patch.object(relay, "read_engine_log", side_effect=commit_after_recheck_read) as read:
            message = self.refused("Saved margin readings refused at start", "zero rule",
                                   "pending input \"tick\": commitment could not be rechecked",
                                   "changed while it was read", "check IBKR for any order this input released.\n")
        self.assertIn("tick", writer.committed)
        self.assertNotIn("was not found committed", message)

    def test_failed_commitment_recheck_preserves_margin_refusal(self):
        for error in (OSError, relay.ResolveRefused):
            with self.subTest(error=error), mock.patch.object(relay, "earlier_run", return_value=None):
                self.fresh()
                self.waiting(reading(excess=0))
                first = relay.read_engine_log(self.site.engine_log)
                with mock.patch.object(relay, "read_engine_log", side_effect=[first, error("unavailable")]):
                    message = self.refused("zero rule", "pending input \"tick\": commitment could not be rechecked: "
                                           "unavailable; check IBKR for any order this input released.\n")
                self.assertNotIn("was not found committed", message)

    def test_earlier_run_for_a_different_input_is_refused_even_if_the_log_commits_tick(self):
        self.fresh()
        self.waiting(reading(excess=0), committed=True)
        log, self.engine = self.site.fresh_run()
        self.loop = self.site.loop(engine=self.engine, engine_log=log)
        earlier = relay.earlier_run(self.loop.pending, log)
        self.assertTrue(earlier.committed)
        with mock.patch.object(relay, "earlier_run", return_value=earlier._replace(input_id="other")):
            self.refused("pending input \"tick\" from earlier run engine.log: its log no longer confirms the "
                         "committed input; check IBKR for any order this input released.\n")

    def test_a_log_that_changes_between_its_two_reads_is_not_read_for_released_orders(self):
        real = relay.read_engine_log

        def grown(log):
            found = real(log)
            if log != path:
                return found
            extra = found.inputs[-1]._replace(id="later", sequence=found.next_sequence)
            return found._replace(inputs=found.inputs + (extra,))

        for source in ("current", "earlier"):
            with self.subTest(source=source):
                self.released()
                path = str(self.engine.path)
                if source == "earlier":
                    log, self.engine = self.site.fresh_run()
                    self.loop = self.site.loop(engine=self.engine, engine_log=log)
                with mock.patch.object(relay, "read_engine_log", side_effect=grown):
                    message = self.refused("tick", "changed while it was read", "its releases are not read",
                                           "check IBKR for any order this input released")
                self.assertNotIn("check IBKR for these orders first", message)
                if source == "earlier":
                    self.assertIn("from earlier run engine.log: its log could not be read for released orders:", message)
                    self.assertNotIn("could not be identified", message)

    def test_earlier_log_replaced_after_discovery_is_refused(self):
        discover = relay.earlier_run
        for change in ("committed prefix", "no releases", "different releases"):
            with self.subTest(change=change):
                self.fresh()
                path = self.engine.path
                prefix = path.read_bytes()
                first, second = released_order(), released_order()
                second["payload"]["client_order_id"] = "second"
                if change != "committed prefix":
                    self.engine.decisions["tick"] = [first, second]
                envelope = self.waiting(reading(excess=0), committed=True)
                log, self.engine = self.site.fresh_run()
                self.loop = self.site.loop(engine=self.engine, engine_log=log)

                def replace_after_discovery(pending, current):
                    earlier = discover(pending, current)
                    self.assertTrue(earlier.committed)
                    path.write_bytes(prefix)
                    if change != "committed prefix":
                        writer = fixtures.LoggedEngine(path)
                        if change == "different releases":
                            writer.decisions["tick"] = [first]
                        writer.decide(envelope)
                    self.assertIsNone(relay._committed_groups(str(path)).chain_break)
                    return earlier

                with mock.patch.object(relay, "earlier_run", side_effect=replace_after_discovery):
                    message = self.refused("pending input \"tick\" from earlier run engine.log",
                                           "check IBKR for any order this input released.\n")
                self.assertNotIn("was not found committed", message)
                self.assertNotIn("released no orders", message)
                self.assertNotIn("check IBKR for these orders first", message)

    def test_malformed_log_header_preserves_margin_refusal(self):
        read = relay.read_engine_log
        for source in ("current", "earlier"):
            for timing in ("before start", "between reads"):
                with self.subTest(source=source, timing=timing):
                    self.fresh(streams=False)
                    self.engine.decisions["tick"] = [released_order()]
                    self.waiting(reading(excess=0), committed=True)
                    path = self.engine.path
                    if source == "earlier":
                        log, self.engine = self.site.fresh_run()
                        self.loop = self.site.loop(engine=self.engine, engine_log=log, streams=False)
                    header, rest = path.read_text().split("\n", 1)
                    malformed = json.dumps(dict(json.loads(header), strategy_version="\ud800")) + "\n" + rest

                    def read_then_damage(log_path):
                        result = read(log_path)
                        if Path(log_path) == path:
                            path.write_text(malformed)
                        return result

                    if timing == "before start":
                        path.write_text(malformed)
                    with mock.patch.object(relay, "read_engine_log", side_effect=read_then_damage):
                        message = self.refused("Saved margin readings refused at start", "tick", "zero rule",
                                               "check IBKR for any order this input released.\n")
                    self.assertNotIn("check IBKR for these orders first", message)
                    if source == "earlier":
                        self.assertIn("could not be identified" if timing == "before start" else
                                      "its log could not be read for released orders", message)

    def test_malformed_group_during_comparison_preserves_margin_refusal(self):
        for error in MALFORMED_LOG_ERRORS:
            with self.subTest(error=error):
                self.fresh()
                self.waiting(reading(excess=0), committed=True)
                with mock.patch.object(relay, "_canonical", side_effect=error("invalid payload")):
                    self.refused("Saved margin readings refused at start", "tick", "zero rule",
                                 "could not be read or compared: invalid payload",
                                 "check IBKR for any order this input released.\n")

    def test_earlier_run_errors_preserve_margin_refusal(self):
        for error in MALFORMED_LOG_ERRORS + (OSError,):
            with self.subTest(error=error):
                self.fresh()
                self.waiting(reading(excess=0))
                with mock.patch.object(relay, "earlier_run", side_effect=error("bad log")):
                    self.refused("Saved margin readings refused at start", "tick", "zero rule",
                                 "the earlier run could not be identified: bad log; "
                                 "check IBKR for any order this input released.\n")

    def test_earlier_run_cannot_be_identified(self):
        loop = self.fresh()
        self.waiting(reading(excess=0))
        Path(loop.pending.run_path).write_text("{")
        self.refused("tick", "the earlier run could not be identified", loop.pending.run_path)

    def test_diagnostic_log_failure_does_not_change_the_verdict(self):
        loop = self.fresh(streams=False)
        loop.outbox.append(reading(excess=0))
        with mock.patch.object(relay, "read_engine_log", side_effect=relay.ResolveRefused("unavailable")):
            self.refused("tick", "could not be judged against the engine log")

    def test_loader_errors_take_precedence_and_include_handover_risk(self):
        for location in ("outbox", "staged"):
            with self.subTest(location=location):
                loop = self.released()
                if location == "outbox":
                    Path(loop.outbox.path).write_text(json.dumps([dict(snapshot(), payload=[])]))
                    error = relay.OutboxInvalid
                    first = loop.outbox.path + " is not a list of inputs as the adapter records them"
                else:
                    stage(loop, [snapshot()])
                    Path(loop.delivery.staged.path).write_text("broken")
                    error = delivery.DeliveryRecordInvalid
                    first = "the staged batch " + loop.delivery.staged.path + " cannot be read: line 1 is not JSON"
                message = self.refused("passing (may have reached IBKR", exception=error)
                self.assertTrue(message.startswith(first), message)

    def test_unreadable_earlier_log_does_not_hide_the_stop(self):
        self.fresh()
        self.waiting(reading(excess=0))
        with mock.patch.object(relay, "earlier_run", side_effect=relay.ResolveRefused("bad chain")):
            self.refused("the earlier run could not be identified: bad chain")

    def test_pending_without_usable_id_and_bad_version_names_the_file(self):
        loop = self.fresh()
        envelope = self.waiting(reading())
        del envelope["id"]
        del envelope["schema_version"]
        loop.pending.save(envelope)
        self.refused(loop.pending.path, "schema_version", "cannot be judged")

    def test_staged_stream_uses_its_envelope_and_compares_the_commit(self):
        loop = self.fresh()
        entry = snapshot(excess=0)
        self.engine.decide(loop._envelope(snapshot(), relay.read_engine_log(self.site.engine_log)))
        envelope = fixtures._envelope(BROKER_SNAPSHOT_TYPE, 2, entry["id"], AT, entry["payload"], 1)
        entry.pop("run")
        stage(loop, [dict(entry, envelope=envelope)])
        self.refused("line 1", "daily", "committed, other content")

    def test_close_flag_on_a_legacy_snapshot_cannot_select_the_new_field(self):
        loop = self.fresh()
        legacy = snapshot(version=1, nl=0)
        legacy["payload"].update(as_of_close=True, read_net_liquidation=100)
        loop.outbox.append(legacy)
        self.refused("daily", "zero")

    def test_pure_ratio_checks_both_floats_even_when_the_divisor_is_negative(self):
        import snapshot as snapshots
        for tag, pair in ((snapshots.EXCESS_LIQUIDITY, (float("inf"), -1)),
                          (snapshots.NET_LIQUIDATION, (1, float("nan")))):
            with self.subTest(tag=tag):
                self.assertIn(tag, snapshots.margin_pair_problems(*pair))

    def test_loader_failure_reading_pending_is_not_masked_by_the_diagnostic_read(self):
        loop = self.fresh()
        self.waiting(reading())
        with mock.patch.object(loop.pending, "_read_input", side_effect=relay.OutboxInvalid("bad pending input")):
            message = self.refused("bad pending input", loop.pending.path)
        self.assertTrue(message.startswith("bad pending input"))

    def test_unreadable_delivery_record_stops_before_retry_of_a_committed_release(self):
        loop = self.released(excess=40)
        path = loop.delivery.record.path
        Path(path).write_text("{", encoding="utf-8")
        before = evidence(loop)
        with no_effects(loop), self.assertRaises(delivery.DeliveryRecordInvalid) as caught:
            loop.start()
        self.assertIn(f"the delivery record {path} cannot be read", str(caught.exception))
        self.assertEqual(evidence(loop), before)
        self.assertEqual(self.site.fake.placed, [])

    def test_unreadable_staged_file_is_a_delivery_stop_with_handover_risk(self):
        loop = self.released()
        stage(loop, [snapshot()])
        scan = loop.delivery.staged
        with mock.patch.object(scan, "_scan", side_effect=PermissionError("unreadable")):
            self.refused(scan.path, "unreadable", "passing (may have reached IBKR",
                         exception=delivery.DeliveryRecordInvalid)

    def test_a_close_stamp_must_state_the_read_field_even_when_net_is_unreadable(self):
        for version in (2, 3):
            with self.subTest(version=version):
                loop = self.fresh()
                entry = snapshot(version=version, close=True)
                entry["payload"].update(unreadable=["net-liquidation"], net_liquidation=0)
                del entry["payload"]["read_net_liquidation"]
                loop.outbox.append(entry)
                self.refused("read_net_liquidation", "cannot be judged")

    def test_outbox_only_stop_names_an_unreadable_decision_record(self):
        loop = self.fresh()
        loop.outbox.append(reading(excess=0))
        Path(loop.pending.decisions_path).write_text("{")
        self.refused("tick", "handover marks could not be read", loop.pending.decisions_path)

    def test_close_zero_names_the_balance_the_alarm_uses(self):
        loop = self.fresh()
        loop.outbox.append(snapshot(close=True, nl=0))
        self.refused("zero rule: read_net_liquidation")

    def test_a_torn_pending_file_keeps_the_loaders_error_and_names_the_stop(self):
        loop = self.fresh()
        Path(loop.pending.path).write_text("{")
        with self.assertRaises(json.JSONDecodeError) as loader:
            loop.pending.load()
        message = self.refused(loop.pending.path, exception=json.JSONDecodeError)
        self.assertTrue(message.startswith(str(loader.exception)), message)

    def test_a_pending_file_that_holds_no_input_object_is_refused(self):
        for text in ("null", "[]", "1", '"tick"'):
            with self.subTest(text=text):
                loop = self.fresh()
                loop.outbox.append(reading())
                Path(loop.pending.path).write_text(text)
                self.refused(loop.pending.path, "not an input object")

    def test_a_pending_file_that_holds_text_masks_an_account_number_in_the_refusal(self):
        # A saved value is shown masked (ADR 0028); the account number is synthetic.
        loop = self.fresh()
        loop.outbox.append(reading())
        Path(loop.pending.path).write_text('"DU1234567"')
        message = self.refused(loop.pending.path, "not an input object")
        self.assertNotIn("1234567", message)

    def test_a_saved_entry_whose_envelope_states_no_exact_type_is_refused(self):
        # The engine reads the type field case-insensitively, so an envelope
        # spelling it "TYPE", or stating none, cannot be passed as unrelated
        # (docs/manual/ibkr-adapter.md, "The margin ratio").
        for spelling in ("TYPE", None):
            for where in ("outbox", "staged"):
                with self.subTest(spelling=spelling, where=where):
                    loop = self.fresh()
                    item = snapshot("stream", excess=1e300, nl=1e-300)
                    item.pop("run")
                    envelope = fixtures._envelope(BROKER_SNAPSHOT_TYPE, 2, item["id"], AT, item["payload"], 1)
                    kind = envelope.pop("type")
                    if spelling:
                        envelope[spelling] = kind
                    entry = dict(item, event_type=None, envelope=envelope)
                    if where == "outbox":
                        # Written directly: the outbox's own writer refuses it.
                        Path(loop.outbox.path).write_text(json.dumps([entry]))
                        self.refused(loop.outbox.path, "not a list of inputs as the adapter records them")
                    else:
                        stage(loop, [snapshot(), entry], 1)
                        self.refused(loop.delivery.staged.path, "line 2 is not an outbox entry",
                                     exception=delivery.DeliveryRecordInvalid)

    def test_a_saved_entry_whose_event_type_is_not_text_is_refused(self):
        for kind in (None, 7, ""):
            with self.subTest(kind=kind):
                loop = self.fresh()
                loop.outbox.append(dict(reading("odd"), event_type=kind))
                self.refused("odd", "cannot be judged", "event type")

    def test_a_staged_entry_whose_envelope_is_not_an_object_is_refused(self):
        for envelope in (None, [], "x"):
            with self.subTest(envelope=envelope):
                loop = self.fresh()
                stage(loop, [snapshot(), dict(id="tail", envelope=envelope)], 1)
                self.refused(loop.delivery.staged.path, "line 2 is not an outbox entry",
                             exception=delivery.DeliveryRecordInvalid)

    def test_a_decision_read_failure_during_the_order_check_still_reports_the_stop(self):
        loop = self.released()
        error = relay.HandoverRecordInvalid(loop.pending.decisions_path + " could not be read")
        with mock.patch.object(relay, "_found_at_broker", side_effect=error):
            self.refused("tick", loop.pending.decisions_path, "handover marks could not be read", "passing")


    # A saved account.snapshot gets the unset-figure rule of a fresh read (ADR
    # 0019, docs/manual/ibkr-adapter.md, "The margin ratio"): orders are valued against its net
    # liquidation and, for the cash IRA, its settled and total cash.
    def test_a_saved_account_snapshot_figure_holding_the_unset_marker_is_refused(self):
        for version, fields in ACCOUNT_FIELDS.items():
            for field in fields:
                for value, wheres in ((1.7e308, ("pending", "outbox", "staged")), (-sys.float_info.max, ("outbox",)),
                                      (1e-310, ("outbox",))):
                    for where in wheres:
                        with self.subTest(version=version, field=field, value=value, where=where):
                            loop = self.fresh()
                            entry = account(version=version, **{field: value})
                            if where == "pending":
                                self.waiting(entry)
                            elif where == "outbox":
                                loop.outbox.append(entry)
                            else:
                                stage(loop, [entry], snapshot_id="book")
                            self.refused("book", where, "cannot be judged", field, "unset")

    def test_account_figures_just_inside_the_unset_rule_still_start(self):
        for version, fields in ACCOUNT_FIELDS.items():
            for field in fields:
                for value in (1.6999999999999997e308, -1.6999999999999997e308, sys.float_info.min, 0, -0.0, -250.5):
                    with self.subTest(version=version, field=field, value=value):
                        loop = self.fresh()
                        loop.outbox.append(account(version=version, **{field: value}))
                        loop.start()

    def test_an_account_snapshot_the_current_adapter_writes_still_starts(self):
        balances = {NET_LIQUIDATION: Money(Decimal("123456.78"), "USD"),
                    SETTLED_CASH: Money(Decimal("2500.00"), "USD"), TOTAL_CASH: Money(Decimal("-12.34"), "USD")}
        at = datetime(2027, 1, 14, 22, 5, tzinfo=timezone.utc)
        for version, scale, held in ((3, 0, balances), (4, 0, balances), (6, 10000, balances),
                                     (6, 10000, {k: v for k, v in balances.items() if k != SETTLED_CASH})):
            reading = AccountReading(ACCOUNT, {"SPY": 3}, held, [], frozenset(), at, quantity_scale=scale)
            record = account_snapshot_record(reading, at, version=version)
            with self.subTest(version=record.schema_version):
                loop = self.fresh()
                loop.outbox.append(dict(id="book", event_type=record.event_type, schema_version=record.schema_version,
                                        event_time=AT, payload=record.payload, run=fixtures.RUN))
                loop.start()

    def test_the_judged_versions_are_exactly_those_the_adapter_writes(self):
        # A version the adapter starts writing must be added to the restart
        # check, or every restart with one saved would stop.
        import config
        import outbox_guard
        written = set(config.CONFIGURABLE_ACCOUNT_SNAPSHOT_VERSIONS)
        written |= {outbox_guard.kinds.ACCOUNT_SNAPSHOT_UNAVAILABLE_SETTLED_CASH[1]}
        self.assertEqual(set(outbox_guard.ACCOUNT_FIGURES), written)

    def test_a_figure_its_version_carries_must_be_a_stated_number(self):
        for version, fields in ACCOUNT_FIELDS.items():
            for field in fields:
                for value in ("missing", None, True, "1", float("inf")):
                    with self.subTest(version=version, field=field, value=value):
                        loop = self.fresh()
                        entry = account(version=version)
                        if value == "missing":
                            del entry["payload"][field]
                        else:
                            entry["payload"][field] = value
                        Path(loop.outbox.path).write_text(json.dumps([entry]))
                        self.refused("book", "cannot be judged", field)

    def test_only_versions_the_adapter_writes_are_judged(self):
        for version in (True, 2, 5, 8, "3", None):
            with self.subTest(version=version):
                loop = self.fresh()
                loop.outbox.append(dict(account(), schema_version=version))
                self.refused("book", "cannot be judged", "schema_version")


class RunningTests(unittest.TestCase):
    """Checks before cleanup and before a staged part moves (docs/manual/ibkr-adapter.md, "The margin ratio")."""

    fresh = StartTests.fresh
    waiting = StartTests.waiting
    refused = StartTests.refused

    def started(self, streams=True):
        loop = self.fresh(streams)
        loop.start()
        return loop

    def stopped(self, *words, exception=relay.OutboxInvalid, restart=True):
        loop = self.loop
        before, sent = evidence(loop), list(self.engine.received)
        waiting = os.path.lexists(loop.pending.path)
        tracking = json.dumps(loop.delivery._tracking, default=repr, sort_keys=True) if loop.delivery else None
        with no_effects(loop), self.assertRaises(exception) as caught:
            loop.step()
        self.caught = caught.exception
        self.assertEqual(self.engine.received, sent)
        self.assertEqual(evidence(loop), before)
        if loop.delivery:
            self.assertEqual(json.dumps(loop.delivery._tracking, default=repr, sort_keys=True), tracking)
        message = str(caught.exception)
        for word in (*words, STOP):
            self.assertIn(word, message)
        # The stop names the same files as at start, and a waiting pending
        # input sends the person to IBKR first, on the last line a failed-unit
        # page reads.
        files = [loop.pending.path, loop.outbox.path, loop.pending.handover_path, loop.pending.decisions_path,
                 loop.pending.run_ended_path]
        if loop.delivery:
            files += [loop.delivery.record.path, loop.delivery.staged.path]
        self.assertTrue(message.endswith(STOP + ": " + ", ".join(files)), message)
        assert_page_line(self, message, waiting)
        if restart:
            # Close the first loop so its pending lock is released, then the
            # same files stop the next start too (docs/manual/ibkr-adapter.md).
            loop.close()
            self.loop = self.site.loop()
            self.refused(*words[:1], exception=exception)
        return message

    def refused_part(self, *problems, waiting=False):
        """The entire part waits, including passing entries before the first refusal."""
        loop = self.loop
        record = loop.delivery.record
        sent = list(self.engine.received)
        judge = loop.delivery._judge_moving
        snapshots = []

        def capture(part, offset):
            snapshots.append(evidence(loop))
            judge(part, offset)

        with (mock.patch.object(loop.delivery, "_judge_moving", side_effect=capture),
              mock.patch.object(loop.outbox, "extend", wraps=loop.outbox.extend) as extend,
              mock.patch.object(record, "advance", wraps=record.advance) as advance,
              mock.patch.object(loop.relay, "exchange", wraps=loop.relay.exchange) as exchange,
              self.assertRaises(outbox_guard.WhileRunningRefused) as caught):
            loop.step()
        extend.assert_not_called()
        advance.assert_not_called()
        exchange.assert_not_called()
        self.assertEqual(self.engine.received, sent)
        self.assertEqual(snapshots, [evidence(loop)])
        self.assertEqual(Path(loop.pending.path).exists(), waiting)
        warning = ("a pending input was waiting and may already have released orders: "
                   f"{CHECK_PENDING} before anything restarts. ") if waiting else ""
        files = [loop.pending.path, loop.outbox.path, loop.pending.handover_path, loop.pending.decisions_path,
                 loop.pending.run_ended_path, record.path, loop.delivery.staged.path]
        heading = "Saved margin readings refused while running:"
        lines = [f"staged {loop.delivery.staged.path} line {n}: {_shown(ident)}: {why}" for n, ident, why in problems]
        message = str(caught.exception)
        self.assertEqual(message.splitlines(), [heading, *lines, f"{heading} {warning}{STOP}: {', '.join(files)}"])
        assert_page_line(self, message, waiting)
        loop.close()
        self.loop = self.site.loop()
        self.refused("Saved margin readings refused at start:", *lines)

    def test_running_refused_part_at_offset_zero_is_not_written(self):
        for excess, nl in RATIOS:
            with self.subTest(excess=excess, nl=nl):
                loop = self.started()
                stage(loop, [snapshot(excess=excess, nl=nl), fixtures._adapter_entry("tail")])
                fault = "is not finite" if abs(excess) > nl else "underflows to zero"
                self.refused_part((1, "daily", f"ratio rule: its ratio to net liquidation {fault} "
                                   f"(excess_liquidity={excess}, net_liquidation={nl})"))

    def test_running_unjudgeable_head_line_stops_before_the_move(self):
        cases = [
            (dict(unreadable=[1]), "unreadable must be a list of strings"),
            (dict(unreadable=["other"]), 'unreadable component "other" is not recognised'),
            (dict(unreadable=["positions", "net-liquidation"]),
             'unreadable components must be strictly ascending; "net-liquidation" follows "positions"'),
            (dict(unreadable=["excess-liquidity"]), "an unreadable excess liquidity carries no value "
             "(excess_liquidity is 40)"),
            (dict(as_of_close=1), "as_of_close must be a boolean"),
            (dict(Net_Liquidation=20), 'net_liquidation is stated in another case, as "Net_Liquidation"'),
        ]
        entries = []
        for fields, why in cases:
            entry = snapshot()
            entry["payload"].update(fields)
            entries.append((entry, why))
        close = snapshot(close=True)
        del close["payload"]["read_net_liquidation"]
        entries.extend([
            (close, "a close snapshot must state read_net_liquidation"),
            (account(version=4, total_cash=sys.float_info.max),
             "total_cash is IBKR's unset marker or cannot be sent exactly"),
            (dict(account(), schema_version=9), "unknown schema_version 9 for account.snapshot"),
        ])
        for entry, why in entries:
            with self.subTest(why=why):
                loop = self.started()
                stage(loop, [entry])
                self.refused_part((1, entry["id"], "cannot be judged: " + why))

    def test_running_refused_later_part_keeps_the_whole_part(self):
        margin = dict(reading(), run=fixtures.RUN)
        urgent = snapshot("tail" + ID_SUFFIX)
        # An earlier build could already have staged a stream ID reserved for
        # the extra snapshot (docs/manual/ibkr-adapter.md, "The margin ratio").
        cases = [(margin, "a margin reading is never part of a stream batch"), (urgent, URGENT_CONFLICT)]
        cases.extend((fixtures._stream_entry("bar" + suffix), URGENT_CONFLICT) for suffix in urgent_snapshot.SENT_IDS)
        for entry, why in cases:
            with self.subTest(ident=entry["id"]), mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
                loop = self.started()
                entries = [fixtures._adapter_entry(f"item-{i}") for i in range(6)]
                stage(loop, entries + [entry, fixtures._adapter_entry("last")], queued=4)
                self.refused_part((7, entry["id"], "cannot be judged: " + why))

    def assert_reserved_stream_id_refused(self, chunk):
        # Three adapter entries put stream line 4 at batch entry 7. Changing
        # part size must not change the refusal (docs/manual/market-data.md,
        # "A file the adapter would refuse").
        for suffix in urgent_snapshot.SENT_IDS:
            with self.subTest(suffix=suffix), mock.patch.object(delivery, "CHUNK_ENTRIES", chunk):
                loop = self.started()
                written = fixtures.session_envelopes([fixtures.FRIDAY.replace(day=12), fixtures.FRIDAY.replace(day=13),
                                                      fixtures.FRIDAY])
                written[3]["id"] += suffix
                fixtures.write_stream(self.site.folder, fixtures.FRIDAY, written)
                before = evidence(loop)
                with self.assertRaisesRegex(delivery.StreamRefused, "line 4 .*reserved") as caught:
                    loop.step()
                self.assertIn(suffix, str(caught.exception))
                self.assertEqual(self.site.types(), [])
                self.assertEqual(evidence(loop), before)

    def test_reserved_stream_id_in_first_part_refuses_entire_file(self):
        self.assert_reserved_stream_id_refused(8)

    def test_reserved_stream_id_in_later_part_refuses_entire_file(self):
        self.assert_reserved_stream_id_refused(4)

    def assert_reserved_mark_instrument_refused(self, chunk):
        # A reserved mark ending refuses the file at the bar or history line,
        # with or without a prefix and whatever the part size
        # (docs/manual/market-data.md, "A file the adapter would refuse").
        sessions = [fixtures.FRIDAY.replace(day=12), fixtures.FRIDAY.replace(day=13), fixtures.FRIDAY]
        session = str(fixtures.FRIDAY)
        for suffix in urgent_snapshot.SENT_IDS:
            for instrument in (suffix[1:], "ABC" + suffix):
                for kind, line in (("bar", 5), ("history", 7)):
                    with (self.subTest(instrument=instrument, kind=kind),
                          mock.patch.object(delivery, "CHUNK_ENTRIES", chunk)):
                        loop = self.started()
                        written = fixtures.session_envelopes(sessions)
                        bar, close = written[4], written[5]
                        if kind == "bar":
                            written[4] = fixtures._envelope(
                                *fixtures.kinds.BAR, f"marketdata:bar:{instrument}:{session}", bar["event_time"],
                                dict(bar["payload"], instrument_id=instrument), 5)
                            written[5] = fixtures._envelope(
                                *fixtures.kinds.SESSION_CLOSED, close["id"], close["event_time"],
                                dict(close["payload"], instrument_ids=[instrument]), 6)
                        else:
                            universe = fixtures._envelope(
                                *fixtures.kinds.UNIVERSE, f"marketdata:universe:{session}", bar["event_time"],
                                dict(session=session, rows=[dict(instrument_id=instrument, close=400.5)]), 6)
                            history = fixtures._envelope(
                                *fixtures.kinds.HISTORY, f"marketdata:history:{instrument}:{session}", bar["event_time"],
                                dict(instrument_id=instrument, session=session, adjusted_base="2027-01-12",
                                     closes=[dict(session=session, close=400.5)]), 7)
                            written[5:] = [universe, history, dict(close, sequence=8)]
                        fixtures.write_stream(self.site.folder, fixtures.FRIDAY, written)
                        before = evidence(loop)
                        with self.assertRaisesRegex(delivery.StreamRefused, f"line {line} .*reserved") as caught:
                            loop.step()
                        self.assertIn(instrument, str(caught.exception))
                        self.assertIn(suffix, str(caught.exception))
                        self.assertEqual(self.site.types(), [])
                        self.assertEqual(evidence(loop), before)

    def test_reserved_mark_instrument_in_first_part_refuses_entire_file(self):
        # Even the history batch fits in one part with three adapter inputs,
        # eight stream lines and two marks (docs/manual/market-data.md,
        # "A file the adapter would refuse").
        self.assert_reserved_mark_instrument_refused(16)

    def test_reserved_mark_instrument_in_later_part_refuses_entire_file(self):
        self.assert_reserved_mark_instrument_refused(4)

    def test_running_reports_every_refusal_in_the_part_and_warns_about_pending_orders(self):
        loop = self.started()
        pending = reading("waiting")
        self.waiting(pending)
        loop.outbox.append(pending)
        stage(loop, [dict(snapshot(), schema_version=9), fixtures._adapter_entry("ok"),
                     dict(reading(), run=fixtures.RUN)])
        self.refused_part((1, "daily", "cannot be judged: unknown schema_version 9 for " + BROKER_SNAPSHOT_TYPE),
                          (3, "tick", "cannot be judged: a margin reading is never part of a stream batch"),
                          waiting=True)

    def test_running_good_part_moves_and_sends_unchanged(self):
        # Ready, uncommitted and unobstructed, so the drain can send each part this turn.
        loop = self.started()
        entries = [snapshot(excess=0)] + [fixtures._adapter_entry(f"input-{i}") for i in range(5)]
        stage(loop, entries)
        record = loop.delivery.record
        written = []
        advance_count = record.advance

        def count(queued):
            written.append(Path(loop.outbox.path).read_bytes())
            advance_count(queued)

        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
            for offset in (0, 4):
                part = entries[offset:offset + 4]
                queued = offset + len(part)
                with (self.subTest(offset=offset), self.assertLogs("ibkr", level="INFO") as logs,
                      mock.patch.object(outbox_guard, "_problem", wraps=outbox_guard._problem) as problem,
                      mock.patch.object(record, "advance", side_effect=count) as advance,
                      mock.patch.object(loop.outbox, "extend", wraps=loop.outbox.extend) as extend):
                    loop.step()
                    extend.assert_called_once_with(part)
                    advance.assert_called_once_with(queued)
                    self.assertEqual(written.pop(), json.dumps(part, separators=(",", ":")).encode())
                    self.assertEqual(record.load()[-1]["staged"]["queued"], queued)
                    self.assertEqual([e["id"] for e in self.engine.received], [e["id"] for e in entries[:queued]])
                    lines = [r.getMessage() for r in logs.records if "ibkr stream part queued" in r.getMessage()]
                    self.assertEqual(lines, [f"ibkr stream part queued run={fixtures.RUN} files=boost-2027-01-14.jsonl "
                                             f"entries={offset + 1}-{queued} of {len(entries)}"])
                    judged = [c.args[0] for c in problem.call_args_list if c.args[1] == "staged"]
                    self.assertEqual(judged, part)

    def test_running_ratio_refusal_keeps_an_unsent_margin_reading(self):
        for excess, nl in RATIOS:
            with self.subTest(excess=excess, nl=nl):
                loop = self.started()
                loop.outbox.append(reading("passing"))
                loop.outbox.append(reading(excess=excess, nl=nl))
                self.stopped("tick", "outbox", "ratio rule", str(excess), str(nl))

    def test_an_ambiguous_urgent_entry_is_refused_while_running(self):
        for name, entry in urgent_ambiguities().items():
            for where in ("outbox", "pending"):
                if name == "with_run" and where != "outbox":
                    continue  # its envelope states no run: as pending it is _record's own
                with self.subTest(case=name, where=where):
                    loop = self.started()
                    loop.outbox.append(reading("beside"))
                    if where == "pending":
                        self.waiting(entry)
                    loop.outbox.append(entry)
                    self.stopped(_shown(entry["id"]), where, "cannot be judged")

    def test_running_ratio_refusal_keeps_an_unsent_urgent_pair(self):
        for version, close in SNAPSHOTS:
            with self.subTest(version=version, close=close):
                loop = self.started()
                pair = snapshot("u" + ID_SUFFIX, version=version, close=close, excess=1e300, nl=1e-300)
                loop.outbox.append(dict(id="u", event_type="reconciliation", schema_version=1, event_time=AT,
                                        payload={}))
                loop.outbox.append(pair)
                self.stopped("u" + ID_SUFFIX, "ratio rule")

    def test_running_ratio_refusal_stops_before_a_batch_snapshot_is_sent(self):
        loop = self.started()
        loop.outbox.append(snapshot(excess=-1e-300, nl=1e300))
        self.stopped("daily", "ratio rule")

    def test_running_refusal_of_an_earlier_batch_member_keeps_the_whole_batch(self):
        # A passing head, a refused tail and a passing unsent tick: the
        # refusal comes before the first cleanup.
        for streams in (True, False):
            with self.subTest(streams=streams):
                loop = self.started(streams)
                loop.outbox.append(reading("passing"))
                loop.outbox.append(dict(snapshot(), run="earlier"))
                loop.outbox.append(dict(snapshot("tail", excess=1e300, nl=1e-300), run="earlier"))
                self.stopped("tail", "ratio rule")

    def test_running_unjudgeable_entry_stops_the_turn(self):
        cases = [("schema_version", lambda e: e.update(schema_version=9)),
                 ("unreadable", lambda e: e["payload"].update(unreadable={})),
                 ("as_of_close", lambda e: e["payload"].update(as_of_close=1)),
                 ("read_net_liquidation", lambda e: e["payload"].pop("read_net_liquidation")),
                 ("unset marker", lambda e: e["payload"].update(excess_liquidity=1.7976931348623157e308)),
                 ("net_liquidation", lambda e: e["payload"].update(net_liquidation="1"))]
        for field, damage in cases:
            with self.subTest(field=field):
                loop = self.started()
                entry = snapshot(close=field == "read_net_liquidation")
                damage(entry)
                loop.outbox.append(entry)
                self.stopped("daily", "cannot be judged", field)

    def test_running_independent_figure_checks_are_kept(self):
        # Finite is not enough; each readable figure is judged alone, and an
        # unreadable component beside an invalid one still refuses.
        cases = [(dict(excess_liquidity=1.7e308, net_liquidation=-100), "excess_liquidity"),
                 (dict(unreadable=["excess-liquidity"], excess_liquidity=0, net_liquidation="x"), "net_liquidation"),
                 (dict(unreadable=["net-liquidation"], net_liquidation=0, excess_liquidity=None), "excess_liquidity"),
                 (dict(unreadable=["net-liquidation"], net_liquidation=0, excess_liquidity=sys.float_info.max),
                  "excess_liquidity")]
        for figures, field in cases:
            with self.subTest(field=field, figures=figures):
                loop = self.started()
                entry = snapshot(version=1)
                entry["payload"].update(figures)
                loop.outbox.append(entry)
                self.stopped("daily", "cannot be judged", field)
        loop = self.started()
        entry = snapshot(close=True)
        entry["payload"]["net_liquidation"] = "x"
        loop.outbox.append(entry)
        self.stopped("daily", "cannot be judged", "net_liquidation")

    def test_running_bad_account_figure_stops_the_turn(self):
        for version in ACCOUNT_FIELDS:
            for field in ACCOUNT_FIELDS[version]:
                with self.subTest(version=version, field=field):
                    loop = self.started()
                    loop.outbox.append(account(version=version, **{field: "1"}))
                    self.stopped("book", "cannot be judged", field)

    def test_running_refused_pending_is_not_retried(self):
        for entry in (reading(excess=1e300, nl=1e-300), snapshot(excess=1e-300, nl=1e300),
                      dict(snapshot(), payload=[])):
            with self.subTest(kind=entry["event_type"], payload=type(entry["payload"]).__name__):
                loop = self.started()
                self.waiting(entry)
                if isinstance(entry["payload"], dict):
                    loop.outbox.append(entry)
                self.stopped(entry["id"], "pending")

    def test_running_null_or_non_object_pending_stops_before_drops(self):
        for content in ("null", "[]", "1", "7", '"tick"'):
            with self.subTest(content=content):
                loop = self.started()
                loop.outbox.append(reading())
                Path(loop.pending.path).write_text(content)
                self.stopped("not an input object", restart=False)
                loop.close()
                self.loop = self.site.loop()
                self.refused("not an input object")

    def test_running_text_pending_masks_an_account_number_in_the_stop(self):
        # A saved value is shown masked (ADR 0028); the account number is synthetic.
        loop = self.started()
        loop.outbox.append(reading())
        Path(loop.pending.path).write_text('"DU1234567"')
        message = self.stopped("not an input object", restart=False)
        self.assertNotIn("1234567", message)

    def test_running_unreadable_files_stop_with_the_loaders_error(self):
        # Pending not UTF-8 is a refusal, as at start (docs/manual/ibkr-adapter.md).
        loop = self.started()
        loop.outbox.append(reading())
        Path(loop.pending.path).write_bytes(b"\xff")
        self.stopped(f"pending {loop.pending.path} is not JSON", "utf-8", restart=False)
        # A torn pending file keeps the decoder's type and position, and names the file.
        loop = self.started()
        loop.outbox.append(reading())
        Path(loop.pending.path).write_text('{"id": ')
        self.stopped(f"pending {loop.pending.path} is not JSON", "Expecting value",
                     exception=json.JSONDecodeError, restart=False)
        self.assertEqual(self.caught.pos, 7)
        # Malformed outbox shapes stay the loader's own refusal, naming the file.
        for content in ([dict(snapshot(), payload=[])], [dict(snapshot(), envelope=[])], {}):
            with self.subTest(content=content):
                loop = self.started()
                Path(loop.outbox.path).write_text(json.dumps(content))
                self.stopped(f"{loop.outbox.path} is not a list of inputs", restart=False)

    def test_outbox_copies_differing_bool_and_number_stop_the_turn(self):
        for name, entry in differing_stream_copies().items():
            with self.subTest(name):
                loop = self.started()
                Path(loop.outbox.path).write_text(json.dumps([entry]))
                self.stopped(f"{loop.outbox.path} is not a list of inputs as the adapter records them")
                self.loop.close()

    def test_running_refusal_between_parts_of_a_tracked_batch_keeps_its_tracking(self):
        self.fresh()
        fixtures.write_stream(self.site.folder, fixtures.FRIDAY, fixtures.session_envelopes(
            [fixtures.FRIDAY.replace(day=12), fixtures.FRIDAY.replace(day=13), fixtures.FRIDAY]))
        with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
            loop = self.loop
            loop.start()
            loop.step()
            tracking = loop.delivery._tracking
            self.assertIsNotNone(tracking, "setup: a batch is being tracked")
            self.assertTrue(tracking["more"], "setup: a part is still to be queued")
            self.assertEqual((tracking["inputs"], tracking["answered"]), (10, 4))
            before = json.dumps(tracking, default=sorted, sort_keys=True)
            loop.outbox.append(reading(excess=1e300, nl=1e-300))
            self.stopped(f"outbox {loop.outbox.path} element 1: \"tick\": ratio rule", restart=False)
            self.assertIs(loop.delivery._tracking, tracking)
            self.assertEqual(json.dumps(tracking, default=sorted, sort_keys=True), before)

    def test_running_check_judges_each_copy_not_the_id(self):
        for refused_copy in ("pending", "outbox"):
            with self.subTest(refused_copy=refused_copy):
                loop = self.started()
                good, bad = reading(), reading(excess=1e300, nl=1e-300)
                self.waiting(bad if refused_copy == "pending" else good)
                loop.outbox.append(good if refused_copy == "pending" else bad)
                where = f"pending {loop.pending.path}" if refused_copy == "pending" else \
                    f"outbox {loop.outbox.path} element 1"
                self.stopped(f"{where}: \"tick\": ratio rule")

    def test_running_refusal_ignores_commitment_and_settlement(self):
        for how in ("committed", "run-ended"):
            with self.subTest(how=how):
                loop = self.started()
                entry = snapshot(excess=1e300, nl=1e-300)
                if how == "committed":
                    self.engine.decide(loop._envelope(entry, relay.read_engine_log(self.site.engine_log)))
                else:
                    loop.pending.record_run_ended(dict(input={"id": "settled"}, outbox=[snapshot()], unsent=[],
                                                       refused=relay.RUN_ENDED, reason="a fresh run", run="earlier",
                                                       at=AT, session_date=AT[:10]))
                loop.outbox.append(entry)
                self.stopped("daily", "ratio rule")

    def test_running_check_never_applies_the_zero_rule(self):
        # A genuine zero still reaches the engine while running; only the
        # start refuses a saved zero (docs/manual/ibkr-adapter.md, "The
        # margin ratio").
        listed = [dict(unreadable=["excess-liquidity"], excess_liquidity=0, net_liquidation=0),
                  dict(unreadable=["net-liquidation"], net_liquidation=0, excess_liquidity=0.0)]
        for figures in [dict(excess_liquidity=z) for z in (0.0, -0.0, 0)] + listed:
            with self.subTest(figures=figures):
                loop = self.started()
                entry = snapshot(version=1)
                entry["payload"].update(figures)
                loop.outbox.append(entry)
                loop.step()
                self.assertNotIn(entry, loop.outbox.load())
                self.assertEqual([e["id"] for e in self.engine.received].count(entry["id"]), 1)

    def test_running_check_passes_a_saved_zero_pending_reading(self):
        # A current-run pending zero passes, is excluded from cleanup and is
        # asked for again byte for byte.
        loop = self.started()
        entry = reading(excess=-0.0)
        envelope = self.waiting(entry)
        loop.outbox.append(entry)
        loop.outbox.append(reading("old", excess=0.0))
        with mock.patch.object(relay.PendingInput, "record_run") as record_run:
            loop.step()
        record_run.assert_not_called()
        # Asked for once, exactly as saved, the signed zero included.
        same = [e for e in self.engine.received if e["id"] == envelope["id"]]
        self.assertEqual([json.dumps(e, sort_keys=True) for e in same], [json.dumps(envelope, sort_keys=True)])
        self.assertIn('"excess_liquidity": -0.0', json.dumps(same[0]))
        self.assertNotIn("old", [e["id"] for e in self.engine.received])

    def test_start_still_applies_the_zero_rule(self):
        for excess, nl in ZEROS:
            with self.subTest(excess=excess, nl=nl):
                loop = self.fresh()
                loop.outbox.append(reading(excess=excess, nl=nl))
                self.refused("tick", "zero rule")

    def test_running_check_passes_nonpositive_net(self):
        for nl in (0.0, -0.0, -100):
            with self.subTest(nl=nl):
                loop = self.started()
                entry = snapshot(excess=40, nl=nl)
                loop.outbox.append(entry)
                loop.step()
                self.assertEqual([e["id"] for e in self.engine.received].count(entry["id"]), 1)

    def test_running_check_passes_entries_without_a_pair(self):
        loop = self.started()
        # The account.reconciliation the adapter writes carries no margin pair.
        held = {TOTAL_CASH: Money(Decimal("2500.00"), "USD")}
        reading = AccountReading(ACCOUNT, {"SPY": 3}, held, [], frozenset(),
                                 datetime(2027, 1, 14, 22, 5, tzinfo=timezone.utc))
        record = reconciliation_record(reading, "morning:2027-01-14")
        entry = dict(id="r", event_type=record.event_type, schema_version=record.schema_version, event_time=AT,
                     payload=record.payload)
        loop.outbox.append(entry)
        loop.step()
        self.assertEqual([e["id"] for e in self.engine.received].count("r"), 1)
        self.assertNotIn("r", [e["id"] for e in loop.outbox.load()])

    def test_running_check_does_not_repeat_the_start_scan(self):
        loop = self.started()
        with mock.patch.object(type(loop.delivery), "scan_staged_at_start") as scan:
            loop.step()
        scan.assert_not_called()

    def test_running_refusal_is_a_stop_for_a_person(self):
        loop = self.fresh()
        calls = []

        def should_stop():
            # The fault arrives after start(), before the first step().
            if not calls:
                loop.outbox.append(reading(excess=1e300, nl=1e-300))
            calls.append(None)
            return len(calls) > 3
        with self.assertRaises(relay.OutboxInvalid):
            loop.run(should_stop)
        self.assertEqual(len(calls), 1)
        self.assertFalse(loop.relay.holds())
        self.loop = self.site.loop()
        self.refused("tick", "ratio rule")


class StopForAPersonTests(unittest.TestCase):
    """A running refusal ends an open incomplete-read episode and keeps the rest (docs/manual/ibkr-adapter.md)."""

    setUp = loop_fixtures.LoopTests.setUp
    gateway = loop_fixtures.LoopTests.gateway
    loop = loop_fixtures.LoopTests.loop
    incomplete_loop = loop_fixtures.LoopTests.incomplete_loop
    episode = loop_fixtures.LoopTests.episode

    def test_a_running_refusal_in_run_ends_the_episode_and_keeps_pending_and_outbox(self):
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        seen = []

        def should_stop():
            if not seen:
                seen.append(self.episode())
                loop.outbox.append(reading(excess=1e300, nl=1e-300))
                seen.append(evidence(loop))
            return False
        with self.assertRaises(relay.OutboxInvalid) as caught:
            loop.run(should_stop)
        self.assertIsNotNone(seen[0], "setup: an episode was open")
        self.assertIn("ratio rule", str(caught.exception))
        self.assertIsNone(self.episode(), "the stop for a person ended it")
        self.assertEqual(evidence(loop), seen[1])


class PassingTurnTests(unittest.TestCase):
    """What a refused turn must not call, a passing turn calls (docs/manual/ibkr-adapter.md, "The margin ratio")."""

    setUp = margin_fixtures.ReadingTests.setUp
    start_engine = margin_fixtures.ReadingTests.start_engine
    loop = margin_fixtures.ReadingTests.loop
    snapshot = margin_fixtures.ReadingTests.snapshot
    started = margin_fixtures.ReadingTests.started
    move = margin_fixtures.ReadingTests.move

    def test_a_passing_turn_with_an_unsent_margin_reading_reaches_every_spied_call(self):
        loop = self.started()
        loop.outbox.append(reading("unsent"))
        self.move(margin_fixtures.ny(margin_fixtures.WEDNESDAY, 9, 35, 2))
        with contextlib.ExitStack() as patches:
            spies = {name: patches.enter_context(mock.patch.object(owner, name, autospec=True,
                                                                   side_effect=getattr(owner, name)))
                     for owner, name in turn_effects()}
            loop.step()
        for name, spy in spies.items():
            with self.subTest(name=name):
                spy.assert_called()
        self.assertNotIn("unsent", [e["id"] for e in loop.outbox.load()])
        self.assertEqual(len(self.engine.inputs(MARGIN_READING_TYPE)), 1)


    def test_delivery_written_batch_passes_start_and_turn(self):
        # A batch the real writer staged, stream envelopes included, is not
        # refused at start, in the outbox's key order or another
        # (docs/manual/redelivery.md, "What can go wrong").
        for reorder in (False, True):
            with self.subTest(reorder=reorder):
                site = fixtures.DeliveryTests()
                self.addCleanup(site.doCleanups)
                site.setUp()
                written = fixtures.session_envelopes([fixtures.date(2027, 1, 12), fixtures.date(2027, 1, 13),
                                                      fixtures.FRIDAY])
                fixtures.write_stream(site.folder, fixtures.FRIDAY, written)
                with mock.patch.object(delivery, "CHUNK_ENTRIES", 4):
                    loop = site.loop(engine=site.stopping(3, True))
                    loop.start()
                    with self.assertRaises(fixtures.EngineUnavailable):
                        site.settle(loop)
                    loop.close()
                    staged = Path(loop.delivery.staged.path)
                    self.assertTrue(staged.read_text(), "a part is left in the staged file")
                    if reorder:
                        path = Path(loop.outbox.path)
                        entries = json.loads(path.read_text())
                        self.assertTrue(entries)
                        path.write_text(json.dumps([dict(reversed(list(e.items()))) for e in entries]))
                    restarted = site.loop()
                    self.assertEqual(outbox_guard.start_refusals(restarted.pending, restarted.outbox,
                                                                 restarted.delivery)[0], [])
                    restarted.start()
                    site.settle(restarted)
                site.assert_each_once_in_order(written)
                restarted.close()


class CheckWhileRunningTests(unittest.TestCase):
    """The running check alone, without the loop."""

    def setUp(self):
        site = fixtures.DeliveryTests()
        self.addCleanup(site.doCleanups)
        site.setUp()
        self.pending = relay.PendingInput(site.pending)
        self.outbox = relay.Outbox(site.pending + relay.OUTBOX_SUFFIX)

    def test_passing_files_return_and_a_refused_entry_raises(self):
        from outbox_guard import check_while_running
        self.outbox.append(reading(excess=0))
        self.assertIsNone(check_while_running(self.pending, self.outbox))
        self.outbox.append(reading("bad", excess=1e300, nl=1e-300))
        with self.assertRaises(relay.OutboxInvalid) as caught:
            check_while_running(self.pending, self.outbox)
        for word in (f"outbox {self.outbox.path} element 2: \"bad\": ratio rule", STOP):
            self.assertIn(word, str(caught.exception))

    def test_a_loader_error_keeps_its_type_and_names_the_file_and_the_stop(self):
        from outbox_guard import check_while_running
        Path(self.pending.path).write_text('{"id": ')
        with self.assertRaises(json.JSONDecodeError) as caught:
            check_while_running(self.pending, self.outbox)
        self.assertEqual(caught.exception.pos, 7)
        for word in (f"pending {self.pending.path} is not JSON", "Expecting value", CHECK_PENDING, STOP):
            self.assertIn(word, str(caught.exception))
        Path(self.pending.path).unlink()
        Path(self.outbox.path).write_text("{}")
        with self.assertRaises(relay.OutboxInvalid) as caught:
            check_while_running(self.pending, self.outbox)
        for word in (f"{self.outbox.path} is not a list of inputs", STOP):
            self.assertIn(word, str(caught.exception))
        self.assertNotIn(CHECK_PENDING, str(caught.exception))

    def test_permission_and_plain_value_errors_keep_their_type_and_carry_the_stop(self):
        # These errors can carry the stop in their own type
        # (docs/manual/ibkr-adapter.md, "The margin ratio").
        from outbox_guard import check_while_running
        Path(self.pending.path).write_text(json.dumps(reading()))
        for source, error in ((self.pending, PermissionError(13, "Permission denied")),
                              (self.outbox, PermissionError(13, "Permission denied")),
                              (self.pending, ValueError("integer exceeds digit limit"))):
            with self.subTest(file=source.path, kind=type(error).__name__):
                with mock.patch.object(source, "load", side_effect=error), self.assertRaises(type(error)) as caught:
                    check_while_running(self.pending, self.outbox)
                self.assertIs(type(caught.exception), type(error))
                message = str(caught.exception)
                for word in (source.path, CHECK_PENDING, STOP):
                    self.assertIn(word, message)
                assert_page_line(self, message, waiting=True)

    def test_an_error_that_cannot_restate_the_message_becomes_a_running_refusal(self):
        Path(self.pending.path).write_text("{}")
        with mock.patch.object(self.pending, "load", side_effect=KeyError("missing")), \
                self.assertRaises(outbox_guard.WhileRunningRefused) as caught:
            outbox_guard.check_while_running(self.pending, self.outbox)
        message = str(caught.exception)
        self.assertEqual(message.splitlines()[0], f"pending {self.pending.path} could not be read: 'missing'")
        assert_page_line(self, message, waiting=True)

    def test_an_os_error_without_errno_keeps_its_type_and_stop_text(self):
        with mock.patch.object(self.outbox, "load", side_effect=OSError("unreadable")), \
                self.assertRaises(OSError) as caught:
            outbox_guard.check_while_running(self.pending, self.outbox)
        self.assertIsNone(caught.exception.errno)
        message = str(caught.exception)
        self.assertEqual(message.splitlines()[0], f"outbox {self.outbox.path} could not be read: unreadable")
        assert_page_line(self, message, waiting=False)

    def test_a_refusal_puts_the_check_ibkr_line_on_the_page(self):
        # A private failed-unit page reads the last journal line only, cut to
        # PAGE_REASON characters (docs/manual/ibkr-adapter.md, "The margin ratio").
        from outbox_guard import check_while_running
        for waiting in (True, False):
            with self.subTest(waiting=waiting):
                if waiting:
                    Path(self.pending.path).write_text(json.dumps(reading("waiting")))
                elif os.path.lexists(self.pending.path):
                    os.unlink(self.pending.path)
                if os.path.lexists(self.outbox.path):
                    os.unlink(self.outbox.path)
                self.outbox.append(reading("bad", excess=1e300, nl=1e-300))
                with self.assertRaises(relay.OutboxInvalid) as caught:
                    check_while_running(self.pending, self.outbox)
                assert_page_line(self, str(caught.exception), waiting)

    def test_zero_rule_keyword_defaults_on(self):
        from outbox_guard import _problem
        entry = reading(excess=0)
        self.assertIn("zero rule", _problem(entry, "outbox"))
        self.assertIsNone(_problem(entry, "outbox", zero_rule=False))

    def test_a_non_object_envelope_is_refused(self):
        from outbox_guard import _problem
        self.assertIn("envelope must be a JSON object", _problem(dict(id="x", envelope=[]), "staged", zero_rule=False))


class NullPendingPresenceTests(unittest.TestCase):
    """A pending file holding JSON null that cannot be looked at counts as there (fail closed, AGENTS.md)."""

    setUp = CheckWhileRunningTests.setUp

    def unlookable(self):
        # An lstat of the pending file fails with EIO; every other path is looked at normally.
        real = os.lstat
        path = self.pending.path

        def lstat(target, *args, **kwargs):
            if os.fspath(target) == path:
                raise OSError(5, "Input/output error", path)
            return real(target, *args, **kwargs)
        return mock.patch("os.lstat", side_effect=lstat)

    def test_an_unlookable_pending_file_counts_as_there(self):
        from outbox_guard import _pending_there
        for error in (OSError(5, "Input/output error"), ValueError("embedded null byte")):
            with self.subTest(error=type(error).__name__), mock.patch("os.lstat", side_effect=error):
                self.assertIs(_pending_there(self.pending), True)
        self.assertIs(_pending_there(self.pending), False)

    def test_running_refuses_a_null_pending_file_whose_lookup_fails(self):
        from outbox_guard import check_while_running
        Path(self.pending.path).write_text("null")
        self.outbox.append(reading())
        before = (Path(self.pending.path).read_text(), Path(self.outbox.path).read_text())
        with self.unlookable(), self.assertRaises(relay.OutboxInvalid) as caught:
            check_while_running(self.pending, self.outbox)
        message = str(caught.exception)
        for word in (f"pending {self.pending.path}", "not an input object", CHECK_PENDING, STOP):
            self.assertIn(word, message)
        self.assertEqual((Path(self.pending.path).read_text(), Path(self.outbox.path).read_text()), before)

    def test_start_refuses_a_null_pending_file_whose_lookup_fails(self):
        from outbox_guard import check_at_start
        Path(self.pending.path).write_text("null")
        self.outbox.append(reading())
        before = (Path(self.pending.path).read_text(), Path(self.outbox.path).read_text())
        log = self.pending.path + ".no-engine-log"
        with self.unlookable(), self.assertRaises(relay.OutboxInvalid) as caught:
            check_at_start(self.pending, self.outbox, None, log)
        message = str(caught.exception)
        for word in (f"pending {self.pending.path}", "not an input object", STOP):
            self.assertIn(word, message)
        self.assertEqual((Path(self.pending.path).read_text(), Path(self.outbox.path).read_text()), before)


class CopiesAtStartTests(unittest.TestCase):
    """At start, saved copies of one input that differ are never resumed, struck or shown as the commit's
    content (docs/manual/ibkr-adapter.md, "The margin ratio" and the stop table)."""

    fresh = StartTests.fresh
    waiting = StartTests.waiting
    refused = StartTests.refused

    def test_staged_and_outbox_copies_disagreeing_stop_before_resume(self):
        # queued 1: a part put in the outbox but not yet counted, so its copy is in both files.
        for queued, change in ((0, dict(excess=41)), (0, dict(close=True)), (None, dict(excess=41)),
                               (1, dict(excess=41))):
            with self.subTest(queued=queued, change=change):
                loop = self.fresh()
                tail = snapshot("tail")
                stage(loop, [tail] if queued == 0 else [snapshot(), tail], queued)
                loop.outbox.append(snapshot("tail", **change))
                self.engine.decide(loop._envelope(tail, relay.read_engine_log(self.site.engine_log)))
                with mock.patch.object(loop.delivery, "resume", wraps=loop.delivery.resume) as resume:
                    message = self.refused('"tail"', loop.delivery.staged.path, "cannot be judged: its copies disagree")
                resume.assert_not_called()
                self.assertNotIn("committed, same content", message)
                self.assertIn("could not be judged against the engine log", message)

    def test_outbox_copies_differing_bool_and_number_stop_before_resume(self):
        for name, entry in differing_stream_copies().items():
            with self.subTest(name):
                loop = self.fresh()
                # Written directly: the outbox's own writer refuses it.
                Path(loop.outbox.path).write_text(json.dumps([entry]))
                self.refused(loop.outbox.path, "not a list of inputs as the adapter records them")

    def test_identical_staged_and_outbox_copies_keep_resume_accounting(self):
        # The move a stop left half made is finished first: the outbox copy is
        # struck once, so the input is counted once and sent once
        # (delivery.Deliverer.resume; docs/manual/redelivery.md, "What can go wrong").
        loop = self.fresh()
        tail = snapshot("tail")
        stage(loop, [tail], queued=0)
        loop.outbox.append(tail)
        self.assertEqual(outbox_guard.start_refusals(loop.pending, loop.outbox, loop.delivery)[0], [])
        with mock.patch.object(relay.Outbox, "strike", autospec=True, side_effect=relay.Outbox.strike) as strike, \
                self.assertLogs("ibkr", level="INFO") as logs:
            loop.start()
            self.site.settle(loop)
        self.assertEqual([c.args[1:] for c in strike.call_args_list], [("tail",)])
        self.assertEqual([e["id"] for e in self.engine.received], ["tail"])
        self.assertEqual(loop.outbox.load(), [])
        queued, = [line for line in logs.output if "stream queued" in line]
        self.assertIn(" inputs=1 resumed=1", queued)
        outcome, = [line for line in logs.output if "outcome=delivered" in line]
        counts = {k: int(v) for k, v in re.findall(r" (inputs|answered|struck)=(\d+)", outcome)}
        self.assertEqual(counts, dict(inputs=1, answered=1, struck=0))
        self.assertIn(" resumed=1", outcome)

    def test_start_keeps_no_content_of_a_staged_line_no_other_copy_names(self):
        # The staged file is read a line at a time so it is never held whole:
        # only a staged line whose ID a pending or outbox copy names can
        # differ from another copy (docs/manual/redelivery.md, "What can go wrong").
        loop = self.fresh()
        stage(loop, [snapshot("one"), snapshot("two"), snapshot("tail")], queued=0)
        loop.outbox.append(snapshot("tail"))
        with mock.patch.object(relay, "_canonical_json", wraps=relay._canonical_json) as canonical:
            self.assertEqual(outbox_guard.start_refusals(loop.pending, loop.outbox, loop.delivery)[0], [])
        kept = [c.args[0] for c in canonical.call_args_list if isinstance(c.args[0], list)]
        self.assertEqual(len(kept), 2, "the outbox copy and its staged copy only")
        self.assertTrue(all(k == kept[0] for k in kept))

    def test_log_view_is_unjudged_when_copies_of_the_id_differ(self):
        loop = self.fresh()
        entry = snapshot(excess=0)
        self.engine.decide(loop._envelope(entry, relay.read_engine_log(self.site.engine_log)))
        self.waiting(snapshot(excess=40))
        loop.outbox.append(entry)
        message = self.refused('"daily"', "zero")
        self.assertNotIn("committed, same content", message)
        self.assertIn("could not be judged against the engine log", message)

    def test_log_view_tells_a_boolean_from_a_number(self):
        for saved, logged in ((False, 0), (True, 1)):
            with self.subTest(saved=saved, logged=logged):
                loop = self.fresh()
                entry = snapshot(excess=0)
                entry["payload"]["market_open"] = saved
                committed = snapshot(excess=0)
                committed["payload"]["market_open"] = logged
                self.engine.decide(loop._envelope(committed, relay.read_engine_log(self.site.engine_log)))
                loop.outbox.append(entry)
                message = self.refused('"daily"', "committed, other content")
                self.assertNotIn("committed, same content", message)


class CommittedCopyTests(unittest.TestCase):
    """A saved copy is struck as committed only when it is the committed input, type for type
    (docs/manual/paper-trading.md)."""

    fresh = StartTests.fresh
    started = RunningTests.started

    def test_drain_never_strikes_a_copy_differing_from_the_commit_by_type(self):
        for field, saved, logged in (("market_open", False, 0), ("market_open", True, 1),
                                     ("excess_liquidity", 40, 40.0)):
            with self.subTest(field=field, saved=saved, logged=logged):
                loop = self.started(streams=False)
                entry = snapshot("typed")
                entry["payload"][field] = saved
                committed = snapshot("typed")
                committed["payload"][field] = logged
                self.engine.decide(loop._envelope(committed, relay.read_engine_log(self.site.engine_log)))
                loop.outbox.append(entry)
                before = Path(loop.outbox.path).read_bytes()
                with mock.patch.object(relay.Outbox, "strike") as strike, \
                        self.assertRaisesRegex(relay.OutboxInvalid, "carries other content than the input the engine "
                                                                    "committed"):
                    loop.step()
                strike.assert_not_called()
                self.assertEqual(Path(loop.outbox.path).read_bytes(), before)
                loop.close()
        with self.subTest("same content, type for type"):
            loop = self.started(streams=False)
            entry = snapshot("typed")
            self.engine.decide(loop._envelope(snapshot("typed"), relay.read_engine_log(self.site.engine_log)))
            loop.outbox.append(entry)
            sent = list(self.engine.received)
            with mock.patch.object(relay.Outbox, "strike", autospec=True, side_effect=relay.Outbox.strike) as strike:
                loop.step()
            self.assertEqual([c.args[1:] for c in strike.call_args_list], [("typed",)])
            self.assertEqual(loop.outbox.load(), [])
            self.assertEqual(self.engine.received, sent)
            loop.close()


class StagedShapeAtStartTests(unittest.TestCase):
    """At start every staged line is read by the staged batch's rules before resume
    (docs/manual/market-data.md, "What happens to the file")."""

    fresh = StartTests.fresh
    refused = StartTests.refused

    def test_classifiable_but_incomplete_staged_line_stops_before_resume(self):
        whole = snapshot("tail")
        no_version, no_time, no_run = dict(whole), dict(whole), dict(whole)
        del no_version["schema_version"], no_time["event_time"], no_run["run"]
        no_correlation = fixtures._stream_entry("bar")
        del no_correlation["envelope"]["correlation_id"]
        cases = {
            "no schema_version": ([no_version], "line 2 is not an outbox entry"),
            "no event_time": ([no_time], "line 2 is not an outbox entry"),
            "an extra field": ([dict(whole, note="x")], "line 2 is not an outbox entry"),
            "neither run nor envelope": ([no_run], "line 2 is not an outbox entry"),
            "another run": ([dict(whole, run="other")], "line 2 is not an outbox entry"),
            "an ID an earlier line names": ([whole, whole], "line 3 names an input an earlier line names"),
            "an ID an earlier line names, other content": ([whole, snapshot("tail", excess=41)],
                                                           "line 3 names an input an earlier line names"),
            "a stream entry of another run": ([fixtures._stream_entry("bar", run="other")],
                                              "line 2 is not an outbox entry"),
            "a stream entry with no correlation_id": ([no_correlation], "line 2 is not an outbox entry"),
        }
        # Outer copy and envelope differing only as JSON types are two inputs, never one (relay._is_outbox_entry).
        for name in ("as_of_close false, envelope 0", "market_open false, envelope 0"):
            cases["a stream entry whose " + name] = ([differing_stream_copies()[name]], "line 2 is not an outbox entry")
        for name, (tail, reason) in cases.items():
            with self.subTest(name):
                loop = self.fresh()
                stage(loop, [snapshot()] + tail, 1)
                self.refused(loop.delivery.staged.path, reason, exception=delivery.DeliveryRecordInvalid)

    def test_non_finite_number_anywhere_in_staged_line_stops_before_resume(self):
        for token in ("NaN", "Infinity", "1e400"):
            with self.subTest(token=token):
                loop = self.fresh()
                entry = snapshot("tail")
                entry["payload"]["unread"] = "TOKEN"
                stage(loop, [snapshot(), entry], 1, encode=lambda e: json.dumps(e).replace('"TOKEN"', token))
                self.refused(loop.delivery.staged.path, "line 2 holds a number the adapter never writes",
                             exception=delivery.DeliveryRecordInvalid)



def with_token(value, token):
    """value's JSON with each "TOKEN" string written as the bare number token."""
    return json.dumps(value).replace('"TOKEN"', token)


def unreadable_snapshot(component, fields, ident="daily"):
    """A broker snapshot listing component unreadable, its balance fields holding TOKEN (ADR 0019)."""
    entry = snapshot(ident)
    entry["payload"]["unreadable"] = [component]
    entry["payload"].update({field: "TOKEN" for field in fields})
    return entry


class RawNumberGuardTests(unittest.TestCase):
    """A saved nonzero number that reads as zero stops the start and the turn for a person, through the guard.

    The loaders refuse it before anything judges, strikes, records or sends,
    so the stop names the file and the token, never the zero rule, and the
    next start stops on the same files (fail closed, AGENTS.md; ADR 0019;
    docs/manual/ibkr-adapter.md, "The margin ratio").
    """

    fresh = StartTests.fresh
    waiting = StartTests.waiting
    refused = StartTests.refused
    started = RunningTests.started
    stopped = RunningTests.stopped

    def write(self, location, entry, token):
        """Save entry with its "TOKEN" values written as token, in the outbox or as the pending input."""
        if location == "outbox":
            Path(self.loop.outbox.path).write_text(with_token([entry], token))
            return self.loop.outbox.path
        envelope = self.waiting(entry)
        Path(self.loop.pending.path).write_text(with_token(envelope, token))
        return self.loop.pending.path

    def refused_at_start_and_running(self, location, entry, token):
        """Each stops loader-first naming the file and the token; after the running stop a restart stops too."""
        self.fresh()
        said = f"{self.write(location, entry, token)} states the number {token}, which reads as zero"
        message = self.refused(said)
        self.assertTrue(message.startswith(said), message)
        self.assertNotIn("zero rule", message)
        if location == "pending":
            # The handover check cannot read the input either, so the stop
            # sends the person to IBKR for any order it released.
            self.assertIn(f"pending input could not be read to check released orders: {said}; "
                          + outbox_guard._CHECK_ANY, message)
        self.loop.close()
        self.started()
        said = f"{self.write(location, entry, token)} states the number {token}, which reads as zero"
        # stopped() restarts on the same files and requires the same stop, files unchanged.
        message = self.stopped(said, "could not be read")
        self.assertNotIn("zero rule", message)

    def test_underflowing_amount_in_outbox_refused_at_start_and_while_running(self):
        # A readable amount of a reading or a snapshot, either sign.
        for token in ("1e-400", "-1e-400"):
            for entry in (reading(excess="TOKEN"), snapshot(excess="TOKEN")):
                with self.subTest(token=token, kind=entry["event_type"]):
                    self.refused_at_start_and_running("outbox", entry, token)

    def test_underflowing_amount_in_pending_refused_with_check_ibkr_line(self):
        for token in ("1e-400", "-1e-400"):
            for entry in (reading(nl="TOKEN"), snapshot(nl="TOKEN")):
                with self.subTest(token=token, kind=entry["event_type"]):
                    self.refused_at_start_and_running("pending", entry, token)

    def test_underflowing_placeholder_in_outbox_refused_before_urgent_strike(self):
        # An urgent snapshot is struck by its cleanup (AdapterLoop._drop_unsent),
        # which no_effects spies on, as it does every strike.
        for token in ("1e-400", "-1e-400"):
            for urgent in (True, False):
                with self.subTest(token=token, urgent=urgent):
                    entry = unreadable_snapshot("excess-liquidity", ["excess_liquidity"])
                    if urgent:
                        entry.pop("run")
                        entry["id"] += ID_SUFFIX
                    self.refused_at_start_and_running("outbox", entry, token)

    def test_underflowing_placeholder_in_pending_refused(self):
        for token in ("1e-400", "-1e-400"):
            for close in (False, True):
                with self.subTest(token=token, close=close):
                    entry = unreadable_snapshot("net-liquidation", ["net_liquidation", "read_net_liquidation"])
                    entry["payload"]["as_of_close"] = close
                    self.refused_at_start_and_running("pending", entry, token)

    def test_underflowing_account_figure_refused(self):
        # A true zero is a balance for an account snapshot, so no zero rule could catch it.
        for location in ("outbox", "pending"):
            for field in ("net_liquidation", "settled_cash", "total_cash"):
                with self.subTest(location=location, field=field):
                    self.refused_at_start_and_running(location, account(version=4, **{field: "TOKEN"}), "1e-400")

    def test_subnormal_overflow_and_nan_keep_their_named_refusals(self):
        # Not numbers that read as zero: the loaders keep them and the guard names the entry.
        for token in ("1e-320", "1e400", "NaN"):
            for location in ("outbox", "pending"):
                with self.subTest(token=token, location=location):
                    entry = snapshot(excess="TOKEN")
                    self.fresh()
                    self.write(location, entry, token)
                    message = self.refused("daily", location, "cannot be judged", "excess_liquidity")
                    self.assertNotIn("reads as zero", message)
                    self.loop.close()
                    self.started()
                    self.write(location, entry, token)
                    message = self.stopped("daily", location, "cannot be judged", "excess_liquidity")
                    self.assertNotIn("reads as zero", message)

    def test_payload_case_variants_refused_in_each_file_kind(self):
        variants = (("excess_liquidity", "Excess_Liquidity"), ("unreadable", "Unreadable"),
                    ("excess_liquidity", "exce\u017f\u017f_liquidity"), ("as_of_close", "AS_OF_CLOSE"))
        for name, variant in variants:
            for location in ("outbox", "pending", "staged"):
                with self.subTest(variant=variant, location=location):
                    entry = snapshot()
                    entry["payload"][variant] = entry["payload"].pop(name)
                    said = f"{name} is stated in another case"
                    self.fresh()
                    if location == "staged":
                        stage(self.loop, [entry])
                    else:
                        self.write(location, entry, "0")
                    self.refused("daily", said)
                    if location == "staged":
                        # The top-of-turn check reads the pending input and the outbox only.
                        continue
                    self.loop.close()
                    self.started()
                    self.write(location, entry, "0")
                    self.stopped("daily", said)

    def test_folded_envelope_names_stop_the_turn_and_the_restart(self):
        # The engine matches a frame's names case-insensitively, so two envelope
        # names that fold together are read as one field (relay._envelope_fault).
        for name, variant in (("type", "Type"), ("payload", "Payload")):
            with self.subTest(variant=variant):
                entry = snapshot("stream")
                entry.pop("run")
                payload = json.loads(json.dumps(entry["payload"]))
                entry["envelope"] = fixtures._envelope(BROKER_SNAPSHOT_TYPE, 2, entry["id"], AT, payload, 1)
                entry["envelope"][variant] = entry["envelope"][name]
                self.started()
                Path(self.loop.outbox.path).write_text(json.dumps([entry]))
                self.stopped("element 1's envelope states", "more than once under the engine's case-insensitive "
                             "match", "could not be read")
