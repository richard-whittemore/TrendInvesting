"""Outside writers during a turn (docs/manual/ibkr-adapter.md, "The margin ratio")."""
import io
import os
import sys
import unittest
from contextlib import redirect_stderr
from pathlib import Path
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import loop
import relay
import test_loop
import test_outbox_guard


class SingleWriterTests(unittest.TestCase):
    setUp = test_loop.LoopTests.setUp
    gateway = test_loop.LoopTests.gateway
    loop = test_loop.LoopTests.loop

    def test_no_outside_writer_gets_in_between_the_running_check_and_cleanup(self):
        running = self.loop()
        running.start()
        tick = test_outbox_guard.reading("tick")
        running.outbox.append(tick)
        cleanup = running._drop_unsent

        def files():
            return {p.name: (p.stat().st_ino, p.read_bytes()) for p in Path(self.dir.name).iterdir()}

        def probe_then_clean():
            check.assert_called_once_with(running.pending, running.outbox, running.delivery)
            self.assertEqual(running.outbox.load(), [tick])
            before = files()
            root = os.geteuid() == 0
            if not root:
                with redirect_stderr(io.StringIO()) as error:
                    status = relay.main(["resolve", self.pending, "tw-1", "--sent", "--reason", "IBKR shows it"])

            second = self.loop(fake=self.gateway())
            refused = False
            try:
                second.start()
            except relay.PendingInUse:
                refused = True
            finally:
                second.close()

            with self.subTest(writer="resolve --sent"):
                if root:
                    self.skipTest("the legitimate owner is a non-root user")
                self.assertEqual(status, 1, error.getvalue())
                self.assertIn("stop it first", error.getvalue())
            with self.subTest(writer="second adapter"):
                self.assertTrue(refused, "second adapter started instead of raising PendingInUse")
            with self.subTest(evidence="after both probes"):
                self.assertEqual(files(), before)
            with self.subTest(reading="before cleanup"):
                self.assertEqual(running.outbox.load(), [tick])
            cleanup()
            self.assertEqual(running.outbox.load(), [])

        with mock.patch.object(loop, "check_while_running", wraps=loop.check_while_running) as check, \
                mock.patch.object(running, "_drop_unsent", wraps=probe_then_clean) as drop:
            running.step()
        drop.assert_called_once_with()
        self.assertNotIn("tick", [entry["id"] for entry in running.outbox.load()])
        self.assertNotIn("tick", [entry["id"] for entry in self.engine.received])
        self.assertTrue(running.relay.holds())
