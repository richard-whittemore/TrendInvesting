package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// InputRefusedEventType identifies a run's record that it refused a venue
// report (RecordsRefusal): the report is in the log, and the run counted
// nothing from it. It is a decision, recorded beside the report; a report
// the run reads records none, and a refused approval records nothing at all
// (ADR 0027). A log written under target-weight rules before 1.43.0 holds
// none whatever it refused, so a reader must never take its absence there as
// a report counted. At InputProcessingFailedVersion it says the opposite: the
// run counted the report and then failed. Broker snapshots and reconciliations
// carry refusal marks only from target-weight rules 1.46.0.
const InputRefusedEventType = "strategy.input.refused"

// InputRefusedSchemaVersion is the current schema version of
// InputRefusedPayload.
const InputRefusedSchemaVersion uint32 = 1

// InputRefusedPayload is one refused venue report.
type InputRefusedPayload struct {
	// InputID and InputType are the refused input's envelope ID and type.
	InputID   string `json:"input_id"`
	InputType string `json:"input_type"`
	// Reason is the refusal as the run returned it. It is part of the
	// record a replay must reproduce (ADR 0016).
	Reason string `json:"reason"`
}

// RecordsRefusal reports whether a run records its refusal of an input of
// this type (docs/manual/engine.md, "A venue report the engine refuses",
// and docs/manual/restart.md, "When the engine refuses a broker snapshot or reconciliation").
func RecordsRefusal(inputType string) bool {
	switch inputType {
	case FillEventType, OrderLifecycleEventType, OrderRetiredEventType, RebalanceClearedEventType:
		return true
	}
	return RefusalStopsRun(inputType)
}

// RefusalStopsRun identifies observations whose refusal can hide an order
// or a reason to halt (ADR 0019, docs/manual/restart.md).
func RefusalStopsRun(inputType string) bool {
	return inputType == BrokerSnapshotEventType || inputType == ReconciliationEventType
}

// Validate checks the input named and the reason.
func (p InputRefusedPayload) Validate() error {
	var errs []error
	if p.InputID == "" {
		errs = append(errs, errors.New("input id is required: the record names the report refused"))
	}
	if !RecordsRefusal(p.InputType) {
		errs = append(errs, fmt.Errorf("input type %q is not one whose refusal is recorded", p.InputType))
	}
	if blank(p.Reason) {
		errs = append(errs, errors.New("reason is required"))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid input refused payload: %w", err)
	}
	return nil
}

// InputProcessingFailedVersion is the schema version of an
// InputProcessingFailedPayload: a strategy.input.refused record that says the
// run counted the report and then failed (ADR 0027, note of 2026-12-17). It is
// a version of the refusal's own type, not a type of its own, so a reader
// built before it finds a mark at a version it does not read and fails
// closed (ADR 0015); a type it did not know it would pass over.
const InputProcessingFailedVersion uint32 = 2

// OutcomeProcessingFailed is the outcome an InputProcessingFailedPayload
// states.
const OutcomeProcessingFailed = "processing_failed"

// InputProcessingFailedPayload is one venue report the run counted in its
// books before an error in what follows from it. It is a defect of the
// engine, which stops.
//
// Invariant: a reader never takes the report as refused, nor the log's state
// as known: it needs a person's investigation (fail closed, AGENTS.md).
type InputProcessingFailedPayload struct {
	// InputID and InputType are the counted input's envelope ID and type.
	InputID   string `json:"input_id"`
	InputType string `json:"input_type"`
	// Outcome is OutcomeProcessingFailed.
	Outcome string `json:"outcome"`
	// Reason is the failure as the run met it, part of the record a replay
	// must reproduce (ADR 0016).
	Reason string `json:"reason"`
}

// Validate checks the input named, the outcome and the reason.
func (p InputProcessingFailedPayload) Validate() error {
	var errs []error
	if p.InputID == "" {
		errs = append(errs, errors.New("input id is required: the record names the report counted"))
	}
	if !RecordsRefusal(p.InputType) {
		errs = append(errs, fmt.Errorf("input type %q is not one whose outcome is recorded", p.InputType))
	}
	if p.Outcome != OutcomeProcessingFailed {
		errs = append(errs, fmt.Errorf("outcome %q is not %q", p.Outcome, OutcomeProcessingFailed))
	}
	if blank(p.Reason) {
		errs = append(errs, errors.New("reason is required"))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid input processing failed payload: %w", err)
	}
	return nil
}

// blank reports whether reason holds only characters Python's str.isspace
// counts as space, the set the adapter strips before it refuses a blank
// reason (docs/manual/restart.md): unicode.IsSpace's, and U+001C to U+001F,
// which Go does not count. A reason the adapter would refuse as blank is
// never valid here.
func blank(reason string) bool {
	return strings.TrimFunc(reason, func(r rune) bool {
		return unicode.IsSpace(r) || (r >= '\x1c' && r <= '\x1f')
	}) == ""
}

// maxMarkFields is the most fields any version of a mark states: version 2,
// InputProcessingFailedPayload.
const maxMarkFields = 4

// refuseRewrittenText refuses JSON whose text encoding/json would decode to
// other text than it states: bytes that are not valid UTF-8, or a \u escape
// of a surrogate not paired with its other half, each of which it reads as
// U+FFFD. Read so, an input ID could match an input it does not name, and
// a reason would not be the one recorded (ADR 0015, fail closed). The
// adapter reads a log line as UTF-8 and refuses it otherwise. raw must be
// valid JSON, where a backslash occurs only inside a string.
func refuseRewrittenText(raw []byte) error {
	if !utf8.Valid(raw) {
		return errors.New("it is not valid UTF-8 text")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if !bytes.HasPrefix(raw[i:], []byte("u")) {
			continue
		}
		r := escapedRune(raw, i+1)
		i += 4
		switch {
		case r < 0xd800 || r > 0xdfff:
		case r <= 0xdbff && isLowSurrogate(escapedRune(raw, i+3)) && bytes.HasPrefix(raw[i+1:], []byte("\\u")):
			i += 6
		default:
			return errors.New("it holds a lone surrogate escape, which decodes as U+FFFD")
		}
	}
	return nil
}

// RefuseRewrittenText is refuseRewrittenText for a payload a strategy
// states as read: decoded, its text would not be the text recorded
// (ADR 0015, fail closed).
func RefuseRewrittenText(raw []byte) error { return refuseRewrittenText(raw) }

// escapedRune is the code unit the four hex digits at raw[at:] state, or 0
// when they are not four hex digits (valid JSON has them after every \u).
func escapedRune(raw []byte, at int) rune {
	n, _ := strconv.ParseUint(string(raw[min(at, len(raw)):min(at+4, len(raw))]), 16, 16)
	return rune(n)
}

func isLowSurrogate(r rune) bool { return r >= 0xdc00 && r <= 0xdfff }

// RefuseDuplicateKeys refuses a JSON object stating any top-level key twice,
// in any case, as ambiguous evidence (ADR 0015, fail closed). A value that
// is not an object is left to the caller's decoder.
func RefuseDuplicateKeys(raw []byte, what string) error {
	return refuseDuplicateKeys(raw, what)
}

// RefusalMarkReason checks a refusal or processing failure against its own
// input before restart (docs/manual/restart.md). Read the exact field names
// after checking the payload for duplicates; the durable log's reader checks
// the envelope (Ambiguity). Both versions require every field, and none may
// be supplied by a case-insensitive alias. A mark stating more than
// maxMarkFields fields is refused at the first past that count, and one
// whose text the decoder would rewrite (refuseRewrittenText) is refused.
func RefusalMarkReason(input, mark Envelope) (string, error) {
	if err := refuseDuplicateKeysAtMost(mark.Payload, "refusal mark", maxMarkFields); err != nil {
		return "", err
	}
	var fields map[string]string
	if err := json.Unmarshal(mark.Payload, &fields); err != nil {
		return "", err
	}
	if err := refuseRewrittenText(mark.Payload); err != nil {
		return "", fmt.Errorf("refusal mark: %w", err)
	}
	id, typ, reason := fields["input_id"], fields["input_type"], fields["reason"]
	if mark.CausationID != input.ID || id != input.ID || typ != input.Type {
		return "", errors.New("the refusal does not match its group's input")
	}
	var err error
	switch {
	case mark.SchemaVersion == InputRefusedSchemaVersion && len(fields) == 3:
		p := InputRefusedPayload{InputID: id, InputType: typ, Reason: reason}
		err = p.Validate()
	case mark.SchemaVersion == InputProcessingFailedVersion && len(fields) == 4:
		p := InputProcessingFailedPayload{InputID: id, InputType: typ, Reason: reason, Outcome: fields["outcome"]}
		err = p.Validate()
	default:
		return "", errors.New("expected a version 1 refusal or version 2 processing failure")
	}
	if err != nil {
		return "", err
	}
	return reason, nil
}

// ProcessingFailedError stops the driver after an unfinished update to the
// books (ADR 0027, note of 2026-12-17) or a refused observation
// (RefusalStopsRun). A driver that finds one applies nothing more.
// The recorder rejects a typed nil (ADR 0030 §3). Error and Unwrap must
// let callers report and inspect it safely even before recording.
type ProcessingFailedError struct {
	InputID, InputType string
	Err                error
	Refused            bool // the input was never counted (InputRefusedPayload)
}

func (e *ProcessingFailedError) Error() string {
	if e == nil {
		return "the engine's processing failure is nil, so its state needs investigation"
	}
	if e.Refused {
		return fmt.Sprintf("the engine refused %s %s, so its state needs investigation: %v", e.InputType, e.InputID, e.Err)
	}
	return fmt.Sprintf("the engine counted %s %s and then failed, so its state needs investigation: %v", e.InputType, e.InputID, e.Err)
}

func (e *ProcessingFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
