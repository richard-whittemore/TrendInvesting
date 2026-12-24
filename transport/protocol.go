// Package transport implements the local process boundary between the Python
// IBKR adapter and the Go decision engine (ADR 0014; ADR 0025 point 2).
//
// The wire protocol is deliberately small. A request is one JSON-encoded
// [event.Envelope] followed by a newline. A reply is one JSON-encoded
// [Response] followed by a newline. Requests are answered in order on a
// connection, so a connection is a strictly sequential request/response
// channel — which is what the adapter needs: it sends one input (for
// example a market session, an account or broker snapshot, or a report on an
// order) and sends no other until it holds the reply (ADR 0027 section 4).
//
// The domain never imports this package: it lives outside internal/ precisely
// so that the `domain-purity` depguard rule keeps networking out of the
// reducer. See docs/architecture.md and docs/adr/0014-lean-go-transport.md.
package transport

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// Protocol error codes. They are part of the wire contract, so they must stay
// stable: the adapter treats CodeUnavailable as the engine gone, reconnecting
// and asking for the same input again a bounded number of times, and stops for
// a person on every other code, with the input kept on its disk (ADR 0027
// section 4).
const (
	// CodeInvalidFrame reports a frame that cannot be decoded as a request
	// or repeats a top-level name (docs/manual/engine.md, "What it is").
	CodeInvalidFrame = "invalid_frame"
	// CodeInvalidEnvelope reports a frame that decodes but fails
	// [event.Envelope.Validate].
	CodeInvalidEnvelope = "invalid_envelope"
	// CodeOversized reports a frame longer than the negotiated maximum. The
	// server discards the remainder of the line and stays connected.
	CodeOversized = "oversized"
	// CodeDeciderFailed reports that the decision engine returned an error.
	CodeDeciderFailed = "decider_failed"
	// CodeTimeout reports that the decision engine did not answer within the
	// server's decision timeout.
	CodeTimeout = "timeout"
	// CodeUnavailable reports that the engine is shutting down and abandoned
	// the decision. It exists so that an orderly shutdown says so, instead of
	// reaching the adapter as an anonymous dropped connection.
	CodeUnavailable = "unavailable"
)

// Response is the server's reply to exactly one request frame. Exactly one of
// Envelope and Error is set.
type Response struct {
	Envelope *event.Envelope `json:"envelope,omitempty"`
	Error    *ProtocolError  `json:"error,omitempty"`
}

// ProtocolError is a failure the server can describe. It is deliberately
// distinct from a transport failure: a ProtocolError means the connection is
// still usable and the peer is still alive, which is the difference between
// "this input was refused" and "the decision engine is gone".
type ProtocolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// CausationID echoes the request envelope's id whenever the server could
	// read it, so the adapter can tell which input was refused.
	CausationID string `json:"causation_id,omitempty"`
	// Sequence, when set, is the last sequence the engine recorded in this
	// exchange, set because the engine recorded inputs of its own before the
	// request (a Decider's *SequencedError): the request's own, where its
	// refusal was recorded, or, when the request was not recorded, the last
	// of the engine's own inputs; the message says which. Zero means the
	// engine recorded no input of its own first: the request was recorded at
	// its own sequence, or not at all. It is informational: the adapter takes
	// the sequence of its next input from the engine's durable log (ADR
	// 0027), never from this field.
	Sequence uint64 `json:"sequence,omitempty"`
}

func (e *ProtocolError) Error() string {
	return "transport: " + e.Code + ": " + e.Message
}

// SequencedError is a Decider's error for an exchange in which it recorded
// inputs of its own before the request: Sequence is the last sequence it
// recorded, the request's own or, the request not recorded, its own last.
// The server states Sequence in the reply's ProtocolError, where it is
// informational: the adapter continues from the engine's durable log.
type SequencedError struct {
	Sequence uint64
	Err      error
}

func (e *SequencedError) Error() string { return e.Err.Error() }

func (e *SequencedError) Unwrap() error { return e.Err }

func errorResponse(code, message, causationID string) Response {
	return Response{Error: &ProtocolError{
		Code:        code,
		Message:     message,
		CausationID: causationID,
	}}
}
