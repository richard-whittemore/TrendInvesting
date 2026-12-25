"""The adapter's side of the engine socket (ADR 0014; ADR 0025 point 2): one exchange at a time, fail closed."""
import hashlib
import json
import os
import socket
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
adapter_dir = str(Path(__file__).resolve().parents[1])
for p in (tests_dir, adapter_dir):
    if p not in sys.path:
        sys.path.insert(0, p)

import engine_client
from engine_client import EngineClient, EngineRejected, InputNotEncodable, InputTooLarge, connector
from relay import EngineUnavailable
from thread_guard import fail_on_thread_exceptions

INPUT = {"id": "ibkr:1", "type": "execution.fill", "envelope_version": 1, "schema_version": 5, "sequence": 4,
         "event_time": "2026-10-17T13:30:01Z", "recorded_at": "2026-10-17T13:30:02Z", "source": "ibkr",
         "strategy_version": "build-1", "configuration_hash": "c" * 64, "payload_hash": "0" * 64,
         "payload": {"fill_id": "x"}}


def reply_line(req, payload=b'{"decisions":[]}', drop=(), **overrides):
    """A reply as cmd/engine writes one: the decision envelope, payload last, hashed over its exact bytes."""
    head = {"id": "decisions:" + req["id"], "type": "engine.decisions", "envelope_version": 1, "schema_version": 1,
            "causation_id": req["id"], "sequence": req["sequence"], "strategy_version": req["strategy_version"],
            "configuration_hash": req["configuration_hash"], "payload_hash": hashlib.sha256(payload).hexdigest()}
    head.update(overrides)
    for key in drop:
        del head[key]
    text = json.dumps(head, separators=(",", ":"))
    return b'{"envelope":' + text[:-1].encode() + b',"payload":' + payload + b"}}\n"


RELEASE = b'{"decisions":[{"type":"order.released","payload":{"client_order_id":"tw-x","quantity":1}}]}'
BENIGN = b'{"decisions":[]}'
# Every socket wait in the stand-in engine's thread (a held answer waits up
# to HOLD instead), and the test's wait for that thread to end, is bounded: a
# test never hangs on a peer that misbehaves.
SERVER_WAIT = 5
# How long a held reply is kept back: well past the client's own timeout in
# the held-reply test, and past SERVER_WAIT, so a client that ignored its
# timeout is still waiting when the test's bounds run out.
HOLD = 30


def head_bytes(req, payload):
    """The decision envelope's fields before its payload, as reply_line writes them, hashed over payload."""
    return reply_line(req, payload)[len(b'{"envelope":'):-len(b',"payload":' + payload + b"}}\n")]


def forged_replies(req):
    """Replies whose hashed bytes are not the payload json.loads selects, or that state a name twice."""
    head = head_bytes(req, BENIGN)
    return {
        # Two payloads: the first is hashed, the last is the one json.loads keeps.
        "two payloads": b'{"envelope":' + head + b',"payload":' + BENIGN + b',"payload":' + RELEASE + b"}}\n",
        # A decoy object before the envelope's own payload holds the hashed bytes.
        "decoy in the envelope": b'{"envelope":' + head + b',"note":{"payload":' + BENIGN + b'},"payload":'
                                 + RELEASE + b"}}\n",
        "decoy before the envelope": b'{"note":{"payload":' + BENIGN + b'},"envelope":' + head + b',"payload":'
                                     + RELEASE + b"}}\n",
        # Two envelopes: the first is hashed, the last is the one json.loads keeps.
        "two envelopes": b'{"envelope":' + head + b',"payload":' + BENIGN + b'},"envelope":' + head
                         + b',"payload":' + RELEASE + b"}}\n",
        # A name stated twice inside the payload, hashed over all of it.
        "a name twice in the payload": reply_line(req, b'{"decisions":[],"decisions":[]}'),
        "a name twice in a decision": reply_line(
            req, b'{"decisions":[{"type":"x","payload":{"quantity":1,"quantity":2}}]}'),
        "a name twice in the envelope": b'{"envelope":' + head + b',"causation_id":"' + req["id"].encode()
                                        + b'","payload":' + BENIGN + b"}}\n",
        # Names are compared as decoded, so an escape does not make another name.
        "an escaped twin of payload": b'{"envelope":' + head + b',"pay\\u006coad":' + BENIGN + b',"payload":'
                                      + RELEASE + b"}}\n",
        "an escaped twin of another name": b'{"envelope":' + head + b',"\\u0074ype":"engine.decisions","payload":'
                                           + BENIGN + b"}}\n",
        # A decoy envelope nested before the reply's own one holds the hashed bytes.
        "a nested decoy envelope": b'{"note":{"envelope":' + head + b',"payload":' + BENIGN + b'}},"envelope":'
                                   + head + b',"payload":' + RELEASE + b"}}\n",
        # Nesting deeper than the interpreter's limit: the reply cannot be read.
        "nesting too deep": reply_line(req, b'{"decisions":[' + b"[" * 200000 + b"]" * 200000 + b"]}"),
    }


def non_finite_replies(req):
    """Replies hashed over their exact bytes whose payload holds NaN, an infinity, or a number a float cannot hold."""
    return {text: reply_line(req, b'{"decisions":[{"type":"order.released","payload":{"quantity":' + text + b"}}]}")
            for text in (b"NaN", b"Infinity", b"-Infinity", b"1e999", b"-1e999", b"1" * 310, b"-" + b"1" * 310)}


class EngineClientTests(unittest.TestCase):
    def setUp(self):
        fail_on_thread_exceptions(self)
        self.tmpdir = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmpdir.cleanup)
        self.path = os.path.join(self.tmpdir.name, "e.sock")
        self.received = []

    def serve(self, *answers):
        """Serve one connection, answering each request with the next of answers (bytes, or a callable of it).

        An answer of None closes the connection without a reply. Every socket
        wait in the server's thread is bounded by SERVER_WAIT (a held answer by
        HOLD), and the test ends only once that thread has ended (checked at
        cleanup, itself bounded).
        """
        server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.addCleanup(server.close)
        server.bind(self.path)
        server.listen(1)
        server.settimeout(SERVER_WAIT)

        def run():
            try:
                conn, _ = server.accept()
            finally:
                server.close()
            conn.settimeout(SERVER_WAIT)
            buf = b""
            try:
                for answer in answers:
                    while b"\n" not in buf:
                        chunk = conn.recv(65536)
                        if not chunk:
                            return
                        buf += chunk
                    line, _, buf = buf.partition(b"\n")
                    req = json.loads(line)
                    self.received.append(req)
                    out = answer(req) if callable(answer) else answer
                    if out is None:
                        return
                    conn.sendall(out)
            finally:
                conn.close()
        thread = threading.Thread(target=run, daemon=True)
        thread.start()

        def ended():
            thread.join(SERVER_WAIT)
            self.assertFalse(thread.is_alive(), "the stand-in engine's thread did not end within {} s".format(
                SERVER_WAIT))
        self.addCleanup(ended)

    def held(self, release, holding):
        """An answer that sets holding, then keeps the connection open with no reply until release is set (at most HOLD seconds)."""
        def answer(req):
            holding.set()
            release.wait(HOLD)
        return answer

    def test_a_reply_in_an_envelope_or_schema_version_this_adapter_does_not_read_is_refused(self):
        # cmd/engine writes envelope version 1 and engine.decisions schema
        # version 1; any other shape could mean other orders.
        bad = [dict(envelope_version=2), dict(envelope_version=0), dict(envelope_version="1"),
               dict(envelope_version=True), dict(schema_version=2), dict(schema_version=None),
               dict(drop=("envelope_version",)), dict(drop=("schema_version",))]
        for change in bad:
            with self.subTest(change=change):
                self.tearDown_socket()
                self.serve(lambda req, change=change: reply_line(req, **change))
                client = EngineClient(self.path, timeout=2)
                self.addCleanup(client.close)
                with self.assertRaises(EngineUnavailable) as caught:
                    client.decide(INPUT)
                self.assertIn("version", str(caught.exception))

    def tearDown_socket(self):
        if os.path.exists(self.path):
            os.remove(self.path)

    def test_one_exchange_returns_the_decision_envelope(self):
        self.serve(lambda req: reply_line(req, b'{"decisions":[{"type":"x","payload":{}}]}'))
        client = EngineClient(self.path, timeout=2)
        self.addCleanup(client.close)
        reply = client.decide(INPUT)
        self.assertEqual(reply["payload"], {"decisions": [{"type": "x", "payload": {}}]})
        self.assertEqual(self.received, [INPUT])

    def test_no_engine_listening_is_unavailable(self):
        with self.assertRaises(EngineUnavailable):
            EngineClient(self.path, timeout=1)
        with self.assertRaises(EngineUnavailable):
            connector(self.path, 1)()

    def test_a_refusal_is_the_engines_answer_and_stops_the_adapter(self):
        self.serve(lambda req: json.dumps({"error": {"code": "invalid", "message": "no", "causation_id": req["id"]}})
                   .encode() + b"\n")
        client = EngineClient(self.path, timeout=2)
        self.addCleanup(client.close)
        with self.assertRaises(EngineRejected) as caught:
            client.decide(INPUT)
        self.assertEqual(caught.exception.code, "invalid")
        self.assertNotIsInstance(caught.exception, EngineUnavailable)

    def test_an_engine_shutting_down_is_unavailable(self):
        self.serve(lambda req: json.dumps({"error": {"code": "unavailable", "message": "stopping"}}).encode() + b"\n")
        client = EngineClient(self.path, timeout=2)
        self.addCleanup(client.close)
        with self.assertRaises(EngineUnavailable):
            client.decide(INPUT)

    def test_a_reply_that_does_not_answer_this_input_is_unavailable_and_the_connection_is_abandoned(self):
        cases = {
            "another input's reply": dict(causation_id="ibkr:0"),
            "not decisions": dict(type="engine.other"),
            "another run": dict(configuration_hash="d" * 64),
            "another build": dict(strategy_version="build-2"),
            "a payload that is not its hash": dict(payload_hash="0" * 64),
        }
        for name, change in cases.items():
            with self.subTest(name):
                if os.path.exists(self.path):
                    os.unlink(self.path)
                self.serve(lambda req, change=change: reply_line(req, **change))
                client = EngineClient(self.path, timeout=2)
                self.addCleanup(client.close)
                with self.assertRaises(EngineUnavailable):
                    client.decide(INPUT)
                with self.assertRaises(EngineUnavailable):
                    client.decide(INPUT)

    def test_a_reply_whose_hashed_bytes_are_not_its_selected_payload_or_that_states_a_name_twice_is_refused(self):
        # The hash must cover exactly the bytes of the payload json.loads
        # selects (event.Envelope.Validate's rule), so a name stated twice
        # anywhere in the reply, or bytes that only look like the payload, are
        # refused and the connection abandoned (ADR 0014; fail closed,
        # AGENTS.md).
        for name in forged_replies(INPUT):
            with self.subTest(name):
                self.tearDown_socket()
                self.received = []
                self.serve(lambda req, name=name: forged_replies(req)[name], reply_line)
                client = EngineClient(self.path, timeout=2)
                self.addCleanup(client.close)
                with self.assertRaises(EngineUnavailable):
                    client.decide(INPUT)
                with self.assertRaises(EngineUnavailable) as caught:
                    client.decide(INPUT)
                self.assertIn("abandoned", str(caught.exception))
                self.assertEqual(self.received, [INPUT], "the abandoned connection is never asked again")

    def test_a_repeated_name_at_any_depth_is_refused_even_outside_the_envelope(self):
        for extra in (b'"note":1,"note":2', b'"note":{"x":1,"x":2}', b'"note":[{"x":1,"x":2}]'):
            with self.subTest(extra=extra):
                self.tearDown_socket()
                self.serve(b'{' + extra + b',' + reply_line(INPUT)[1:])
                client = EngineClient(self.path, timeout=2)
                self.addCleanup(client.close)
                with self.assertRaisesRegex(EngineUnavailable, "a field is stated twice"):
                    client.decide(INPUT)

    def test_a_reply_holding_nan_an_infinity_or_a_number_too_large_for_a_float_is_refused(self):
        # Go's encoding/json never writes NaN or an infinity, Python reads
        # 1e999 as one, and a 310-digit integer has no float; such a reply is not one cmd/engine writes, and a
        # non-finite quantity or price compares false with everything (fail
        # closed, AGENTS.md).
        for text in non_finite_replies(INPUT):
            with self.subTest(text[:12], digits=len(text)):
                self.tearDown_socket()
                self.received = []
                self.serve(lambda req, text=text: non_finite_replies(req)[text], reply_line)
                client = EngineClient(self.path, timeout=2)
                self.addCleanup(client.close)
                with self.assertRaises(EngineUnavailable):
                    client.decide(INPUT)
                with self.assertRaises(EngineUnavailable) as caught:
                    client.decide(INPUT)
                self.assertIn("abandoned", str(caught.exception))

    def test_a_308_digit_integer_in_a_reply_is_read_exactly(self):
        digits = b"1" * 308
        payload = b'{"decisions":[{"type":"x","payload":{"quantity":' + digits + b"}}]}"
        self.serve(reply_line(INPUT, payload))
        client = EngineClient(self.path, timeout=2)
        self.addCleanup(client.close)
        reply = client.decide(INPUT)
        self.assertEqual(reply["payload"]["decisions"][0]["payload"]["quantity"], int(digits))

    def test_a_reply_with_members_after_its_payload_and_after_its_envelope_is_still_read(self):
        # The payload is found by place, so members after it, an escaped
        # spelling of its own name, and a trailing decoy change nothing.
        payload = b'{"decisions":[{"type":"x","payload":{}}]}'
        for name, build in (
                ("members after", lambda head: b'{"envelope":' + head + b',"payload":' + payload
                 + b',"extra":1},"trailer":{"payload":{"decisions":[]}}}\n'),
                ("an escaped payload name", lambda head: b'{"envelope":' + head + b',"pay\\u006coad":' + payload
                 + b"}}\n")):
            with self.subTest(name):
                self.tearDown_socket()
                self.serve(lambda req, build=build: build(head_bytes(req, payload)))
                client = EngineClient(self.path, timeout=2)
                self.addCleanup(client.close)
                self.assertEqual(client.decide(INPUT)["payload"], json.loads(payload))

    def test_a_reply_with_whitespace_and_a_nested_payload_name_is_still_read(self):
        # The envelope's own payload is found by its place in the reply, not
        # by the first '"payload":' in the line.
        payload = b'{ "decisions" : [ {"type":"x", "payload": {"a": "\\"payload\\":1"}} ] }'

        def answer(req):
            head = head_bytes(req, payload)
            return b'{ "envelope" : ' + head + b' , "payload" : ' + payload + b" }\t}\n"
        self.serve(answer)
        client = EngineClient(self.path, timeout=2)
        self.addCleanup(client.close)
        reply = client.decide(INPUT)
        self.assertEqual(reply["payload"], json.loads(payload))

    def test_a_reply_that_is_not_json_is_unavailable(self):
        for answer in (b"not json\n", b"[]\n", b'{"envelope":null}\n'):
            with self.subTest(answer=answer):
                if os.path.exists(self.path):
                    os.unlink(self.path)
                self.serve(answer)
                client = EngineClient(self.path, timeout=2)
                self.addCleanup(client.close)
                with self.assertRaises(EngineUnavailable):
                    client.decide(INPUT)

    def test_an_engine_that_closes_the_connection_without_replying_is_unavailable(self):
        # End of stream before the reply's newline: the engine is gone, and
        # the connection is abandoned (fail closed, AGENTS.md).
        self.serve(None, reply_line)
        client = EngineClient(self.path, timeout=2)
        self.addCleanup(client.close)
        with self.assertRaises(EngineUnavailable) as caught:
            client.decide(INPUT)
        self.assertIn("closed the connection mid-exchange", str(caught.exception))
        with self.assertRaises(EngineUnavailable) as caught:
            client.decide(INPUT)
        self.assertIn("abandoned", str(caught.exception))
        self.assertEqual(self.received, [INPUT])

    def test_a_reply_that_never_comes_on_an_open_connection_times_out_and_the_connection_is_abandoned(self):
        # EngineClient bounds every socket wait by its timeout: an engine that
        # accepts the input and holds the connection open with no reply makes
        # the exchange fail at that timeout, not when the engine lets go, and
        # the connection is never read again, since a late reply would answer
        # nothing the adapter still waits on (ADR 0014: nothing pairs a reply
        # with its request beyond order).
        release = threading.Event()
        holding = threading.Event()
        self.serve(self.held(release, holding), reply_line)
        # Cleanups run last-added first: the hold is let go before the
        # server's thread is joined.
        self.addCleanup(release.set)
        client = EngineClient(self.path, timeout=0.2)
        self.addCleanup(client.close)
        started = time.monotonic()
        with self.assertRaises(EngineUnavailable) as caught:
            client.decide(INPUT)
        elapsed = time.monotonic() - started
        # The client may give up before the stand-in has read the input on a
        # busy machine; wait (bounded) until it holds, so the input count
        # below is not a race.
        self.assertTrue(holding.wait(SERVER_WAIT), "the stand-in engine never received the input")
        self.assertIn("timed out", str(caught.exception))
        self.assertNotIn("closed the connection", str(caught.exception))
        self.assertLess(elapsed, SERVER_WAIT, "the client gave up at its own timeout, not the engine's hold")
        with self.assertRaises(EngineUnavailable) as caught:
            client.decide(INPUT)
        self.assertIn("abandoned", str(caught.exception))
        self.assertEqual(self.received, [INPUT], "the abandoned connection is never asked again")

    def test_an_input_over_the_frame_limit_is_never_sent_and_leaves_the_connection_usable(self):
        # The limit counts the newline, as transport's writeFrame does.
        size = len(json.dumps(INPUT, separators=(",", ":"))) + 1
        self.serve(reply_line)
        client = EngineClient(self.path, timeout=2)
        self.addCleanup(client.close)
        with mock.patch.object(engine_client, "MAX_FRAME_BYTES", size - 1):
            with self.assertRaises(InputTooLarge) as caught:
                client.decide(INPUT)
        self.assertNotIsInstance(caught.exception, (EngineUnavailable, EngineRejected, ValueError, OSError))
        self.assertIn("input ibkr:1 is {} bytes, above the {}-byte frame limit".format(size, size - 1),
                      str(caught.exception))
        self.assertIn("not sent", str(caught.exception))
        self.assertEqual(client.decide(INPUT)["causation_id"], "ibkr:1", "the same connection still works")
        self.assertEqual(self.received, [INPUT], "no part of the oversized frame reached the engine")

    def test_an_input_holding_nan_or_an_infinity_is_never_sent_and_leaves_the_connection_usable(self):
        self.serve(reply_line)
        client = EngineClient(self.path, timeout=2)
        self.addCleanup(client.close)
        for number in (float("nan"), float("inf"), float("-inf")):
            with self.subTest(number=number):
                with self.assertRaises(InputNotEncodable) as caught:
                    client.decide(dict(INPUT, payload={"price": number}))
                self.assertNotIsInstance(caught.exception, (EngineUnavailable, EngineRejected, ValueError, OSError))
                self.assertIn("input ibkr:1 cannot be written as JSON", str(caught.exception))
                self.assertIn("not sent", str(caught.exception))
        self.assertEqual(client.decide(INPUT)["causation_id"], "ibkr:1", "the same connection still works")
        self.assertEqual(self.received, [INPUT], "no part of the refused inputs reached the engine")

    def test_a_reply_over_the_frame_limit_is_unavailable_and_the_connection_is_abandoned(self):
        # The rest of the reply is still on the wire, so the connection is
        # never read again (ADR 0014: nothing pairs a reply with its request
        # beyond order).
        payload = json.dumps({"decisions": [], "pad": "x" * engine_client.MAX_FRAME_BYTES}).encode()
        self.serve(lambda req: reply_line(req, payload), reply_line)
        client = EngineClient(self.path, timeout=2)
        self.addCleanup(client.close)
        with self.assertRaises(EngineUnavailable) as caught:
            client.decide(INPUT)
        self.assertIn("exceeds the frame limit", str(caught.exception))
        with self.assertRaises(EngineUnavailable) as caught:
            client.decide(INPUT)
        self.assertIn("abandoned", str(caught.exception))
        self.assertEqual(self.received, [INPUT])


if __name__ == "__main__":
    unittest.main()
