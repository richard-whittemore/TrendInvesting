package journal

import (
	"errors"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// AccountStateWriter opts a handler into the durable recorder's state and
// mark checks (ADR 0030 §§1, 3). The outer handler must declare it at
// construction, including on resume. On marked inputs a ProcessingFailedError
// must name the input's ID and type. A v1 mark must record the exact Apply
// error text for an ordinary refusal with state or a plain stopping refusal,
// and the ProcessingFailedError text for a typed stopping refusal. A counted
// failure's v2 mark must record the underlying cause (ProcessingFailedError.Err).
type AccountStateWriter interface {
	replay.Handler
	WritesAccountState()
}

// missingAccountState checks an opted-in handler's state and marks before
// append (ADR 0030 §§1, 3). Pass the input followed by the decisions that
// survived stamping and both original errors. The input and Apply error
// determine the required outcome. A fatal group on a marked input must end
// in its only mark and contain no account state. Processing failures on
// unmarked inputs are exempt, but a nil processing failure is refused even
// there (ADR 0030 §3). Groups requiring a final state must decode every
// state at its own version and match its input ID, type and sequence to
// the recorded input and its account and strategy to the run's first
// state before append (§§1, 2, 4). This does not enforce §1's exactly-one rule.
func (r *Recorder) missingAccountState(group []Entry, applyErr, stampErr error) error {
	if !r.writesAccountState {
		return nil
	}
	in := group[0].Envelope
	if err := walkProcessingFailures(applyErr, failureCheck(in, nil)); err != nil {
		return err
	}
	if len(r.entries) == 0 && in.Sequence == 1 && in.Type == event.TargetWeightConfigurationEventType {
		return nil
	}
	var failed *event.ProcessingFailedError
	typed := errors.As(applyErr, &failed)
	if applyErr != nil && (typed || event.RefusalStopsRun(in.Type)) {
		if !event.RecordsRefusal(in.Type) {
			return nil
		}
		if typed {
			if mismatch := checkFailureInput(in, applyErr, failed); mismatch != nil {
				return mismatch
			}
		}
		return checkFatalGroup(group, failed, applyErr, stampErr)
	}
	// A stamp error leaves only a prefix, even if it ends in state.
	last := len(group) - 1
	hasState := stampErr == nil && last > 0 && group[last].Envelope.Type == event.AccountStateEventType
	if hasState {
		last--
	}
	var problems []error
	if applyErr != nil && event.RecordsRefusal(in.Type) &&
		(last == 0 || !ordinaryRefusalMark(in, group[last].Envelope, applyErr, hasState)) {
		problems = append(problems, fmt.Errorf("journal: event %s at input %d has no valid %s mark. An ordinary refusal needs its own version 1 mark "+
			"immediately before the final state, with the exact error text from Apply as its reason",
			in.ID, in.Sequence, event.InputRefusedEventType))
	}
	if !hasState {
		problems = append(problems, missingFinalState(in))
	}
	// Live and resumed runs both hold the preceding committed groups here.
	// A release or another decision can precede the first state (ADR 0030 §1).
	var first event.AccountStatePayload
	for _, entry := range r.entries {
		d := entry.Envelope
		if entry.Kind == KindDecision && d.Type == event.AccountStateEventType {
			var err error
			first, err = event.DecodeAccountState(d.Payload, d.SchemaVersion)
			problems = append(problems, err)
			break
		}
	}
	for i, entry := range group[1:] {
		d := entry.Envelope
		if d.Type != event.AccountStateEventType {
			continue
		}
		state, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		if err != nil {
			problems = append(problems, fmt.Errorf("journal: event %s at input %d cannot decode %s at emission %d: %w",
				in.ID, in.Sequence, d.Type, i, err))
			continue
		}
		mismatch := func(field string) error {
			return fmt.Errorf("journal: event %s at input %d: %s at emission %d: %s mismatch",
				in.ID, in.Sequence, d.Type, i, field)
		}
		if state.InputID != in.ID {
			problems = append(problems, mismatch("input ID"))
		}
		if state.InputType != in.Type {
			problems = append(problems, mismatch("input type"))
		}
		if state.InputSequence != in.Sequence {
			problems = append(problems, mismatch("input sequence"))
		}
		if first.AccountID == "" {
			first = state
		}
		if state.AccountID != first.AccountID {
			problems = append(problems, mismatch("account"))
		}
		if state.StrategyID != first.StrategyID {
			problems = append(problems, mismatch("strategy"))
		}
	}
	return errors.Join(problems...)
}

func missingFinalState(in event.Envelope) error {
	return fmt.Errorf("journal: event %s at input %d is missing final %s decision", in.ID, in.Sequence, event.AccountStateEventType)
}

// Before exemptions, check only for nil. On marked inputs all failures must
// name the input and agree with the first on refusal (ADR 0030 §3).
func failureCheck(in event.Envelope, first *event.ProcessingFailedError) func(*event.ProcessingFailedError) error {
	return func(failed *event.ProcessingFailedError) error {
		if failed == nil {
			return fmt.Errorf("journal: event %s at input %d has a nil processing failure", in.ID, in.Sequence)
		}
		if first == nil {
			return nil
		}
		if failed.InputID != in.ID || failed.InputType != in.Type {
			return fmt.Errorf("journal: event %s at input %d has type %s but the processing failure names %s of type %s",
				in.ID, in.Sequence, in.Type, failed.InputID, failed.InputType)
		}
		if failed.Refused != first.Refused {
			return fmt.Errorf("journal: event %s at input %d has conflicting processing failure Refused flags", in.ID, in.Sequence)
		}
		return nil
	}
}

// errors.As selects the first failure for the mark reason (ADR 0030 §3).
func checkFailureInput(in event.Envelope, err error, first *event.ProcessingFailedError) error {
	check := failureCheck(in, first)
	if mismatch := check(first); mismatch != nil {
		return mismatch
	}
	return walkProcessingFailures(err, check)
}

func walkProcessingFailures(err error, check func(*event.ProcessingFailedError) error) error {
	pending := []error{err}
	for len(pending) > 0 {
		last := len(pending) - 1
		node := pending[last]
		pending = pending[:last]
		// Inspect this node before unwrapping it, including a typed nil.
		switch e := any(node).(type) {
		case *event.ProcessingFailedError:
			if mismatch := check(e); mismatch != nil {
				return mismatch
			}
			pending = append(pending, e.Unwrap())
		case interface{ Unwrap() error }:
			pending = append(pending, e.Unwrap())
		case interface{ Unwrap() []error }:
			pending = append(pending, e.Unwrap()...)
		}
	}
	return nil
}

// checkFatalGroup rejects a group unless its only mark is the input's
// final decision with the original reason and no account state appears
// anywhere (ADR 0030 §3). A stopping refusal keeps the refusal text and
// a counted failure keeps the underlying cause, even for a broker observation.
// Pass the marked input first and preserve any stamp error. A stamped
// prefix alone can never satisfy the check.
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
	last := len(group) - 1
	mark := group[last].Envelope
	var unexpected error
	for i := 1; i <= last; i++ {
		d := group[i].Envelope
		extraMark := i < last && d.Type == event.InputRefusedEventType && mark.Type == event.InputRefusedEventType
		if d.Type == event.AccountStateEventType || extraMark {
			unexpected = fmt.Errorf("journal: event %s at input %d has unexpected %s decision %s",
				in.ID, in.Sequence, d.Type, d.ID)
			break
		}
	}
	var validationErr error
	if stampErr == nil && last > 0 && mark.Type == event.InputRefusedEventType && mark.SchemaVersion == version && mark.ID == id {
		var got string
		got, validationErr = event.RefusalMarkReason(in, mark)
		if validationErr == nil && reason != nil && got == reason.Error() {
			return unexpected
		}
	}
	// A plain observation error can come from building state after
	// success. Without the observation's own mark it proves no refusal.
	// Also report a missing final state unless stamping completed
	// and the group ends in state (ADR 0030 §§1, 3).
	var missingState error
	if failed == nil && (stampErr != nil || mark.Type != event.AccountStateEventType) {
		missingState = missingFinalState(in)
	}
	return errors.Join(unexpected, fmt.Errorf("journal: event %s at input %d is missing final %s version %d mark %s with its original reason",
		in.ID, in.Sequence, event.InputRefusedEventType, version, id), validationErr, missingState)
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
