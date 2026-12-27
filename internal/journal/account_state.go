package journal

import (
	"errors"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// AccountStateWriter opts a handler into the durable recorder's check
// that each group ends with its required account state and, for an
// ordinary refusal, the refusal mark immediately before it
// (ADR 0030 §§1, 3). The outer handler must declare it when constructing
// the recorder, including on resume. For an ordinary refusal with state,
// the handler must return exactly the error whose text the mark records.
type AccountStateWriter interface {
	replay.Handler
	WritesAccountState()
}

// missingAccountState checks the required end of this group before append
// (ADR 0030 §§1, 3). It checks for a required final state but does not
// count state decisions to enforce §1's exactly-one rule. The input and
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
		return nil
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
