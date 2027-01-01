"""Failed hand-over instructions (docs/manual/ibkr-adapter.md, "Every stop, and the command that settles it")."""
import shlex
from unittest import mock

import relay


def assert_handover_message(test, message, order_id):
    test.assertEqual(message.splitlines(), [message])
    test.assertIn("nothing was handed to IB Gateway in this attempt", message)
    test.assertNotIn("--never-sent", message)
    test.assertIn("permission is dated", message)
    test.assertEqual(message.count("relay.py resolve"), 3)
    before = message.partition("relay.py resolve")[0]
    with test.subTest(check="broker views before any command"):
        test.assertIn("check IBKR's open orders, executions and order history for orderRef " + order_id, before)
    with test.subTest(check="incomplete checks"):
        test.assertIn("If any check is incomplete or unclear, leave the adapter stopped and ask.", before)

    conditions = (
        ("If IBKR shows the order at all", relay.DECIDE_SENT),
        ("If there is no trace and the order was committed in today's session (New York date) and is still wanted",
         relay.DECIDE_RESEND),
        ("If there is no trace and either it is a later day or the order is no longer wanted",
         relay.DECIDE_NOT_HANDED_OVER),
    )
    for condition, decision in conditions:
        with test.subTest(decision=decision):
            prefix = condition + ", run sudo -u ti-trader python3 adapter/ibkr/relay.py "
            test.assertIn(prefix, message)
            command, _, following = message.partition(prefix)[2].partition(". ")
            test.assertRegex(command, r' --reason "[^"]+"$')
            argv = shlex.split(command)
            test.assertEqual(argv[:3], ["resolve", "PENDING_FILE", order_id])
            argv[1] = "pending.json"
            _assert_resolves(test, argv, order_id, decision)
            if decision == relay.DECIDE_RESEND:
                note = "Add --journal ENGINE_LOG if a fill, cancel or refusal released the order."
                test.assertTrue(following.startswith(note), following)
                _assert_resolves(test, argv + ["--journal", "engine.log"], order_id, decision, "engine.log")

    with test.subTest(check="missing record"):
        test.assertIn("If the relay did not record the failed hand-over, --not-handed-over is refused. "
                      "Leave the adapter stopped and ask.", message)
    with test.subTest(check="engine settlement"):
        test.assertIn("After --not-handed-over, or after --sent for an order IBKR shows cancelled, expired or with "
                      "no trace, follow the manual to settle the engine side", message)
        test.assertNotIn("After --not-handed-over or --sent,", message)


def _assert_resolves(test, argv, order_id, decision, journal=None):
    # relay.main builds the real parser. Stop at resolve, before it can touch the pending file.
    with mock.patch.object(relay, "resolve") as resolve, mock.patch.object(relay, "_say"):
        test.assertEqual(relay.main(argv), 0)
    test.assertEqual(argv[3:5], ["--" + decision, "--reason"])
    test.assertTrue(argv[5].strip())
    resolve.assert_called_once_with(mock.ANY, order_id, decision, argv[5], today=None, engine_log_path=journal)
    test.assertEqual(resolve.call_args.args[0].path, "pending.json")
