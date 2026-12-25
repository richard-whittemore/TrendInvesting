"""The IBKR adapter's client of the engine's socket (ADR 0014; ADR 0025 point 2).

A Unix-domain socket with newline-delimited JSON, one exchange at a time:
the adapter sends one input envelope and reads one reply, the engine's
decision envelope or an error. Nothing on the wire pairs a reply with its
request beyond order, so a connection is abandoned the moment an exchange
does not complete, and every reply is checked before it is used: it names
the input just sent (causation_id), it is the run's own (configuration hash
and strategy version), it is in an envelope version and an engine.decisions
schema version this adapter reads (ACCEPTED_ENVELOPE_VERSIONS,
ACCEPTED_SCHEMA_VERSIONS: event.CurrentEnvelopeVersion and cmd/engine's
decisionsSchemaVersion; another shape could carry other orders under the
same keys), and its payload's exact bytes match its payload_hash
(event.Envelope.Validate's rule; Go's encoding is not re-created here, so
the bytes are taken from the line as received). The bytes hashed are those
of the very payload the reply is read for: the reply states no name twice
in any object (json.loads keeps the last of two, so a hash over the first
would vouch for a payload never read), and the payload is found by its
place in the reply, the envelope member's payload member, never by a search
of the line. A reply holding NaN, an infinity or a number, integer or not, too
large for a float is refused too: Go's encoding/json never writes one.

Any failure to get a usable reply to an input sent raises
relay.EngineUnavailable: the relay keeps the input on disk and asks for it
again under its ID (ADR 0027 section 4). An error the engine states about
the input raises EngineRejected, which is its answer, not a lost one: the
adapter stops. An input above the frame limit raises InputTooLarge before
anything is sent, and one JSON cannot carry (for example NaN or an infinity)
raises InputNotEncodable: neither is an answer, and asking again cannot
succeed, so the adapter stops.
"""
import hashlib
import json
import math
import socket
from json.decoder import scanstring

from json_names import stated_once
from relay import ENVELOPE_VERSION, EngineUnavailable

MAX_FRAME_BYTES = 1 << 20
CODE_UNAVAILABLE = "unavailable"
DECISIONS_TYPE = "engine.decisions"
ACCEPTED_ENVELOPE_VERSIONS = (ENVELOPE_VERSION,)
ACCEPTED_SCHEMA_VERSIONS = (1,)
_WHITESPACE = " \t\n\r"


class EngineRejected(Exception):
    """The engine refused the input; the adapter stops for a person (the input stays on disk)."""

    def __init__(self, code, message):
        super().__init__("the engine refused the input: {}: {}".format(code, message))
        self.code = code


class InputTooLarge(Exception):
    """The input is above the frame limit, so it was never sent and the engine has decided nothing on it.

    The connection is left as it was. Asking again would build the same
    frame, so the relay never retries it: the adapter stops for a person,
    with the input kept on disk (ADR 0027 section 4; fail closed, AGENTS.md).
    """


class InputNotEncodable(Exception):
    """The input cannot be written as JSON (for example, it holds NaN or an infinity), so it was never sent.

    The engine has decided nothing on it and the connection is left as it
    was. Asking again would fail the same way, so the relay never retries
    it: the adapter stops for a person (fail closed, AGENTS.md).
    """


def _shown(text):
    """text as a refusal names it: at most its first 40 characters, and its length when longer."""
    return text if len(text) <= 40 else "{}... ({} characters)".format(text[:40], len(text))


def _refuse_constant(name):
    """parse_constant: NaN, Infinity and -Infinity are not JSON, and Go's encoding/json never writes them."""
    raise ValueError("the engine's reply holds {}, which JSON cannot carry".format(name))


def _finite_float(text):
    """parse_float: a number read as a float only when finite; 1e999 would read as an infinity (fail closed)."""
    value = float(text)
    if not math.isfinite(value):
        raise ValueError("the engine's reply holds {}, too large for a float".format(_shown(text)))
    return value


def _float_sized_int(text):
    """parse_int: an integer read only when a float can hold its magnitude, the bound _finite_float sets (fail closed)."""
    value = int(text)
    try:
        float(value)
    except OverflowError:
        raise ValueError("the engine's reply holds {}, too large for a float".format(_shown(text))) from None
    return value


def _read_reply(text):
    """The JSON value of text, read as the engine writes it: no name stated twice (stated_once), no NaN or
    infinity, and no number, integer or not, too large for a float."""
    return json.loads(text, object_pairs_hook=stated_once, parse_constant=_refuse_constant,
                      parse_float=_finite_float, parse_int=_float_sized_int)


def _skip_whitespace(text, at):
    while at < len(text) and text[at] in _WHITESPACE:
        at += 1
    return at


def _member(text, at, name):
    """The (start, end) in text of member name's value in the JSON object at text[at].

    text has already been read whole by _read_reply with no name stated twice
    (stated_once), so the one member called name is the one json.loads
    kept. EngineUnavailable when the object has no such member.
    """
    decoder = json.JSONDecoder()
    at = _skip_whitespace(text, at)
    if text[at:at + 1] != "{":
        raise EngineUnavailable("the engine's reply has no object where {} was looked for".format(name))
    at = _skip_whitespace(text, at + 1)
    while text[at:at + 1] == '"':
        key, at = scanstring(text, at + 1)
        at = _skip_whitespace(text, at)
        if text[at:at + 1] != ":":
            break
        start = _skip_whitespace(text, at + 1)
        _, end = decoder.raw_decode(text, start)
        if key == name:
            return start, end
        at = _skip_whitespace(text, end)
        if text[at:at + 1] != ",":
            break
        at = _skip_whitespace(text, at + 1)
    raise EngineUnavailable("the engine's reply carries no {}".format(name))


def _raw_payload(text):
    """The exact UTF-8 bytes of the decision envelope's own payload value: reply.envelope.payload, by place."""
    envelope, _ = _member(text, 0, "envelope")
    start, end = _member(text, envelope, "payload")
    return text[start:end].encode("utf-8")


class EngineClient:
    """One connection to the engine's socket at path; every socket wait is bounded by timeout seconds."""

    def __init__(self, path, timeout):
        self._buffer = b""
        self._broken = False
        self._sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self._sock.settimeout(timeout)
        try:
            self._sock.connect(path)
        except OSError as err:
            self.close()
            raise EngineUnavailable("cannot connect to the engine's socket {}: {}".format(
                path, err.strerror or err)) from None

    def close(self):
        self._broken = True
        try:
            self._sock.close()
        except OSError:
            pass

    def decide(self, envelope):
        """Send one input envelope; return the engine's decision envelope for it (see the module's checks)."""
        if self._broken:
            raise EngineUnavailable("the connection to the engine was abandoned by an earlier failure")
        try:
            return self._exchange(envelope)
        except (EngineRejected, InputNotEncodable, InputTooLarge):
            raise
        except EngineUnavailable:
            self.close()
            raise
        except (OSError, ValueError, RecursionError) as err:
            # RecursionError: a reply nested deeper than the interpreter can read.
            self.close()
            raise EngineUnavailable("the exchange with the engine failed: {}".format(err)) from None

    def _exchange(self, envelope):
        try:
            frame = json.dumps(envelope, separators=(",", ":"), allow_nan=False).encode("utf-8") + b"\n"
        except ValueError as err:
            raise InputNotEncodable("input {} cannot be written as JSON ({}): it was not sent, and the engine has "
                                    "decided nothing on it".format(envelope.get("id"), err)) from None
        if len(frame) > MAX_FRAME_BYTES:
            raise InputTooLarge("input {} is {} bytes, above the {}-byte frame limit: it was not sent, and the "
                                "engine has decided nothing on it".format(
                                    envelope.get("id"), len(frame), MAX_FRAME_BYTES))
        self._sock.sendall(frame)
        # One strict UTF-8 text is both parsed and walked to the envelope's
        # payload member, so the hashed bytes and the payload read cannot
        # come from two decodings of the line.
        text = self._read_line().decode("utf-8")
        reply = _read_reply(text)
        if not isinstance(reply, dict):
            raise EngineUnavailable("the engine's reply is not a JSON object")
        error = reply.get("error")
        if error is not None:
            if not isinstance(error, dict):
                raise EngineUnavailable("the engine's error is not a JSON object")
            causation = error.get("causation_id", "")
            if causation and causation != envelope["id"]:
                raise EngineUnavailable("the engine's error names {}, not {}".format(causation, envelope["id"]))
            if error.get("code") == CODE_UNAVAILABLE:
                raise EngineUnavailable(error.get("message", "the engine is shutting down"))
            raise EngineRejected(error.get("code", ""), error.get("message", ""))
        decision = reply.get("envelope")
        if not isinstance(decision, dict):
            raise EngineUnavailable("the engine's reply carries neither a decision envelope nor an error")
        for key, want in (("causation_id", envelope["id"]), ("type", DECISIONS_TYPE),
                          ("configuration_hash", envelope["configuration_hash"]),
                          ("strategy_version", envelope["strategy_version"])):
            if decision.get(key) != want:
                raise EngineUnavailable("the engine's reply has {} {!r}, not {!r}".format(key, decision.get(key), want))
        for key, accepted in (("envelope_version", ACCEPTED_ENVELOPE_VERSIONS),
                              ("schema_version", ACCEPTED_SCHEMA_VERSIONS)):
            value = decision.get(key)
            if not isinstance(value, int) or isinstance(value, bool) or value not in accepted:
                raise EngineUnavailable("the engine's reply has {} {!r}; this adapter reads only {}".format(
                    key, value, ", ".join(map(str, accepted))))
        if hashlib.sha256(_raw_payload(text)).hexdigest() != decision.get("payload_hash"):
            raise EngineUnavailable("the engine's decision payload does not match its payload_hash")
        if not isinstance(decision.get("payload"), dict) or not isinstance(decision["payload"].get("decisions"), list):
            raise EngineUnavailable("the engine's decision payload carries no decisions list")
        return decision

    def _read_line(self):
        while b"\n" not in self._buffer:
            chunk = self._sock.recv(65536)
            if not chunk:
                raise EngineUnavailable("the engine closed the connection mid-exchange")
            self._buffer += chunk
            if len(self._buffer) > MAX_FRAME_BYTES:
                raise EngineUnavailable("the engine's reply exceeds the frame limit")
        line, _, self._buffer = self._buffer.partition(b"\n")
        return line


def connector(path, timeout):
    """The relay's connect: a callable opening a new EngineClient to path (EngineUnavailable if none listens)."""
    return lambda: EngineClient(path, timeout)
