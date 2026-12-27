package journal

import (
	"errors"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// AccountStateWriter opts a handler into the durable recorder's check
// that each group requiring account state ends with that decision
// (ADR 0030 §§1, 3). The outer handler must declare it when constructing
// the recorder, including on resume.
type AccountStateWriter interface {
	replay.Handler
	WritesAccountState()
}

// missingAccountState checks only whether the group ends in an account
// state decision. It does not count state decisions (ADR 0030 §1).
// Only the configuration at input 1 on an empty recorder is exempt as
// the opening group (ADR 0030 §1, "The first group stays the configuration alone").
//
// Leave marked refusals (event.RecordsRefusal) and ProcessingFailedError
// to the refusal rules (ADR 0030 §3). Classify the outcome independently
// of the emissions: even a type whose refusal stops the run needs state
// on success.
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
