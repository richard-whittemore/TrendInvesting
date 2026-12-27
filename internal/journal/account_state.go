package journal

import (
	"errors"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// AccountStateWriter opts a handler into the durable recorder's check
// for the required account state and refusal or processing failure
// mark (ADR 0030 §§1, 3). The outer handler must declare it when constructing
// the recorder, including on resume. For an ordinary refusal with state,
// the handler must return exactly the error whose text the mark records.
type AccountStateWriter interface {
	replay.Handler
	WritesAccountState()
}

// missingAccountState checks the required end of this group before append
// (ADR 0030 §§1, 3). For groups requiring a final state it does not
// count earlier states to enforce §1's exactly-one rule. The input and
// Apply error determine what is required, independently of the decisions
// that survived stamping.
func (r *Recorder) missingAccountState(group []Entry, applyErr, stampErr error) error {
	if !r.writesAccountState {
		return nil
	}
	in := group[0].Envelope
	if len(r.entries) == 0 && in.Sequence == 1 && in.Type == event.TargetWeightConfigurationEventType {
		return nil
	}
	var failed *event.ProcessingFailedError
	if applyErr != nil && (errors.As(applyErr, &failed) || event.RefusalStopsRun(in.Type)) {
		if !event.RecordsRefusal(in.Type) {
			return nil
		}
		return checkFatalGroup(group, failed, applyErr, stampErr)
	}
	// A stamp error leaves only a prefix, even if it ends in state.
	last := len(group) - 1
	hasState := stampErr == nil && last > 0 && group[last].Envelope.Type == event.AccountStateEventType
	if hasState {
		last--
	}
	var missingMark, missingState error
	if applyErr != nil && event.RecordsRefusal(in.Type) &&
		(last == 0 || !ordinaryRefusalMark(in, group[last].Envelope, applyErr, hasState)) {
		missingMark = fmt.Errorf("journal: event %s at input %d has no valid %s mark. An ordinary refusal needs its own version 1 mark "+
			"immediately before the final state, with the exact error text from Apply as its reason",
			in.ID, in.Sequence, event.InputRefusedEventType)
	}
	if !hasState {
		missingState = fmt.Errorf("journal: event %s at input %d is missing final %s decision", in.ID, in.Sequence, event.AccountStateEventType)
	}
	return errors.Join(missingMark, missingState)
}

// A stopping refusal keeps the refusal text. A counted failure keeps
// the underlying cause, even for a broker observation. Neither may
// record account state anywhere in the group (ADR 0030 §3).
func checkFatalGroup(group []Entry, failed *event.ProcessingFailedError, applyErr, stampErr error) error {
	in := group[0].Envelope
	id, version := "input-refused:"+in.ID, event.InputRefusedSchemaVersion
	reason := applyErr
	if failed != nil {
		reason = failed
		if !failed.Refused {
			id, version = "input-processing-failed:"+in.ID, event.InputProcessingFailedVersion
			reason = failed.Err
		}
	}
	var unexpectedState error
	for _, decision := range group[1:] {
		if decision.Envelope.Type == event.AccountStateEventType {
			unexpectedState = fmt.Errorf("journal: event %s at input %d has unexpected %s decision %s",
				in.ID, in.Sequence, event.AccountStateEventType, decision.Envelope.ID)
			break
		}
	}
	mark := group[len(group)-1].Envelope
	var validationErr error
	if stampErr == nil && len(group) > 1 && mark.Type == event.InputRefusedEventType && mark.SchemaVersion == version && mark.ID == id {
		var got string
		got, validationErr = event.RefusalMarkReason(in, mark)
		if validationErr == nil && reason != nil && got == reason.Error() {
			return unexpectedState
		}
	}
	return errors.Join(unexpectedState, fmt.Errorf("journal: event %s at input %d is missing final %s version %d mark %s with its original reason",
		in.ID, in.Sequence, event.InputRefusedEventType, version, id), validationErr)
}

// An ordinary refusal keeps its own version 1 mark and reason (ADR 0030 §3).
// When state is missing, Apply can also carry the builder failure. Identify
// the surviving mark without comparing its reason to that combined error.
func ordinaryRefusalMark(in, mark event.Envelope, applyErr error, hasState bool) bool {
	if mark.Type != event.InputRefusedEventType || mark.SchemaVersion != event.InputRefusedSchemaVersion ||
		mark.ID != "input-refused:"+in.ID {
		return false
	}
	if !hasState {
		return true
	}
	reason, err := event.RefusalMarkReason(in, mark)
	return err == nil && reason == applyErr.Error()
}
