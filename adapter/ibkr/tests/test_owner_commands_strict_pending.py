"""Repeated pending fields stop owner commands (docs/manual/redelivery.md, "Who runs the commands")."""
import json
import os
import sys
import unittest
from contextlib import contextmanager
from pathlib import Path

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import relay
import test_relay


@unittest.skipIf(os.geteuid() == 0, "the legitimate owner is a non-root user")
class StrictPendingTests(unittest.TestCase):
    setUp = test_relay.OwnerCommandTests.setUp
    files = test_relay.OwnerCommandTests.files

    @contextmanager
    def refuses_repeat(self, envelope, field):
        key = json.dumps(field) + ":"
        data = json.dumps(envelope).replace(key, key + '"other",' + key, 1)
        Path(self.pending.path).write_text(data, encoding="utf-8")
        Path(self.pending.lock_path).touch()
        before = self.files()
        with self.assertRaisesRegex(relay.OutboxInvalid, f'states the field "{field}" twice'):
            yield
        self.assertEqual(self.files(), before)

    def queue_retirement(self, input_id, order):
        relay.retire_order(self.pending, order, relay.RETIRED_SESSION_OVER, "session over", "adapter",
                           test_relay.RETIRED_AT, self.today, input_id)

    def test_resolve_refuses_repeated_pending_id(self):
        self.queue_retirement("session:0", test_relay.go_release("tw-1")["payload"])
        with self.refuses_repeat(test_relay.envelope(0), "id"):
            relay.resolve(self.pending, "tw-1", "sent", "IBKR shows tw-1", today=self.today)

    def test_retire_refuses_repeated_pending_id(self):
        self.pending.record_refusal("session:0", "tw-1", "no contract", order=test_relay.go_release("tw-1")["payload"])
        with self.refuses_repeat(test_relay.envelope(0), "id"):
            relay.retire(self.pending, "tw-1", "owner", "no contract", today=self.today)

    def test_settle_ended_run_refuses_repeated_pending_session(self):
        order = test_relay.go_release("tw-1")["payload"]
        journal = self.folder / "engine.log"
        group = test_relay.log_group(1, [test_relay.BAR, ("decision", relay.RELEASED, 3, order)])
        journal.write_text(test_relay.chained([test_relay.log_header()] + group), encoding="utf-8")
        (self.folder / relay.ENGINE_LOCK).touch()
        self.pending.record_run("e:1", relay.run_identity(str(journal)), journal.name)
        self.queue_retirement("e:1", order)
        waiting = {"id": "e:1", "type": "market.session.closed", "payload": {"session": "2026-10-16"}}
        with self.refuses_repeat(waiting, "session"):
            relay.settle_ended_run(self.pending, str(journal), "owner", "run ended")

    def test_acknowledge_late_fill_refuses_repeated_pending_status(self):
        waiting = {"id": "lifecycle:tw-1", "type": relay.LIFECYCLE_TYPE, "schema_version": 2,
                   "payload": test_relay.lifecycle_payload("tw-1", "canceled")}
        with self.refuses_repeat(waiting, "status"):
            relay.acknowledge_late_fill(self.pending, "e.5.01", "tw-1", "checked IBKR", fills=set(), ended=set())
