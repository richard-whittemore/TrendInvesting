package journal

import (
	"errors"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// AccountStateWriter opts a handler into the durable recorder's final
// state check (ADR 0030 §§1, 3). The outer handler must declare it when
// constructing the recorder, including on resume. Only tests opt in.
type AccountStateWriter interface {
	replay.Handler
	WritesAccountState()
}

// missingAccountState checks success and ordinary unmarked errors only
// (ADR 0030 §§1, 3). Classify the outcome independently of the emissions:
// even a type whose refusal stops the run needs state on success.
func (r *Recorder) missingAccountState(group []Entry, applyErr, stampErr error) bool {
	in := group[0].Envelope
	if len(r.entries) == 0 && in.Sequence == 1 && in.Type == event.TargetWeightConfigurationEventType {
		return false
	}
	var failed *event.ProcessingFailedError
	if applyErr != nil && (errors.As(applyErr, &failed) || event.RecordsRefusal(in.Type)) {
		return false
	}
	// A stamp error leaves only a prefix, even if it ends in state.
	return stampErr != nil || len(group) == 1 || group[len(group)-1].Envelope.Type != event.AccountStateEventType
}
