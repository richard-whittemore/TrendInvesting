package journal

import (
	"errors"
	"fmt"
	"slices"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// reservedCountedCause returns the inspected cause only for a complete
// counted-then-failed group. Both recorder modes require the same final
// version 2 mark and no state (ADR 0030 §3, docs/manual/engine.md,
// "Apply error inspection").
func (walk *errorWalk) reservedCountedCause(group []Entry, failures []*event.ProcessingFailedError, unread bool, stampErr, invalid error) (string, bool) {
	if walk.emptyRoot || unread || walk.met || stampErr != nil || invalid != nil {
		return "", false
	}
	if len(group) == 0 || len(failures) == 0 || slices.Contains(failures, nil) {
		return "", false
	}
	in := group[0].Envelope
	if !event.RecordsRefusal(in.Type) || event.RefusalStopsRun(in.Type) || failures[0].Refused ||
		checkFailureInput(in, failures) != nil || checkFatalGroup(group, failures[0], walk, stampErr) != nil {
		return "", false
	}
	return walk.formattedText(failures[0].Err)
}

// ReservedMarkerStop identifies a counted report committed despite the
// reserved diagnostic in its refusal text or input ID. Only a copy
// of the failure is reachable after inspection (ADR 0030 §§3–4,
// docs/manual/engine.md, "Apply error inspection").
type ReservedMarkerStop struct {
	Input, Type string
	Sequence    uint64
	Text        string
	Failure     *event.ProcessingFailedError
	message     string
}

func newReservedMarkerStop(in event.Envelope, text, cause string) *ReservedMarkerStop {
	return &ReservedMarkerStop{
		Input: in.ID, Type: in.Type, Sequence: in.Sequence, Text: text,
		Failure: &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Refused: false, Err: errors.New(cause)},
		message: fmt.Sprintf("journal: recorded event %s at sequence %d, whose refusal carries the reserved panic diagnostic in its ID or reason, so the run stops and the log cannot be resumed: %s", in.ID, in.Sequence, text),
	}
}

func (e *ReservedMarkerStop) Error() string {
	if e == nil || e.message == "" {
		return "journal: missing reserved marker stop details"
	}
	return e.message
}

func (e *ReservedMarkerStop) Unwrap() error {
	if e == nil || e.Failure == nil {
		return nil
	}
	return e.Failure
}
