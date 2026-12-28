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
// in its only mark and contain no account state. The opening configuration
// and processing failures on unmarked inputs need no mark and must also
// contain no account state. Groups requiring a final state must decode every
// state at its own version. Its input ID, type, sequence, event time and
// recording time must match the recorded input. Its envelope ID must use
// that sequence in decimal. Its account and strategy must match the run's
// first state (§§1, 2, 4). Each later state after the run's first state
// must come from target-weight and match the log header's configuration
// hash and full strategy version, including the build (ADR 0016).
// This does not enforce §1's exactly-one rule.
func (r *Recorder) missingAccountState(group []Entry, applyErr, stampErr error) error {
	if !r.writesAccountState {
		return nil
	}
	in := group[0].Envelope
	if err := walkProcessingFailures(applyErr, failureCheck(in, nil)); err != nil {
		return err
	}
	if len(r.entries) == 0 && in.Sequence == 1 && in.Type == event.TargetWeightConfigurationEventType {
		return checkNoAccountState(group)
	}
	var failed *event.ProcessingFailedError
	typed := errors.As(applyErr, &failed)
	if applyErr != nil && (typed || event.RefusalStopsRun(in.Type)) {
		if !event.RecordsRefusal(in.Type) {
			return checkNoAccountState(group)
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
	first, found, referenceErr := r.firstAccountState(in)
	if referenceErr != nil {
		problems = append(problems, referenceErr)
	}
	wantStateID := fmt.Sprintf("account-state:%d", in.Sequence)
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
		if d.ID != wantStateID {
			problems = append(problems, mismatch("state ID"))
		}
		if !d.EventTime.Equal(in.EventTime) {
			problems = append(problems, mismatch("event time"))
		}
		if !d.RecordedAt.Equal(in.RecordedAt) {
			problems = append(problems, mismatch("recorded at"))
		}
		if referenceErr != nil {
			continue
		}
		if !found {
			first, found = state, true
			continue
		}
		if state.AccountID != first.AccountID {
			problems = append(problems, mismatch("account"))
		}
		if state.StrategyID != first.StrategyID {
			problems = append(problems, mismatch("strategy"))
		}
		if r.log == nil {
			problems = append(problems, fmt.Errorf("journal: event %s at input %d: %s at emission %d: no durable log header to compare",
				in.ID, in.Sequence, d.Type, i))
			continue
		}
		header := r.log.Header()
		if d.ConfigurationHash != header.ConfigurationHash {
			problems = append(problems, mismatch("configuration hash"))
		}
		if d.StrategyVersion != header.StrategyVersion {
			problems = append(problems, mismatch("strategy version"))
		}
		if d.Source != "target-weight" {
			problems = append(problems, mismatch("source"))
		}
	}
	return errors.Join(problems...)
}

// Live and resumed runs hold only preceding committed groups at this
// point. A release can precede the first state, so count emissions from
// its own input, independently of record and decision sequences (ADR 0030 §§1–2).
func (r *Recorder) firstAccountState(in event.Envelope) (event.AccountStatePayload, bool, error) {
	var inputIndex int
	for i, entry := range r.entries {
		if entry.Kind == KindInput {
			inputIndex = i
			continue
		}
		d := entry.Envelope
		if entry.Kind != KindDecision || d.Type != event.AccountStateEventType {
			continue
		}
		first, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		if err != nil {
			origin := r.entries[inputIndex].Envelope
			return event.AccountStatePayload{}, false, fmt.Errorf("journal: event %s at input %d cannot decode reference %s %s at record %d (decision %d, event %s at input %d, emission %d): %w",
				in.ID, in.Sequence, d.Type, d.ID, i+1, d.Sequence, origin.ID, origin.Sequence, i-inputIndex-1, err)
		}
		return first, true, nil
	}
	return event.AccountStatePayload{}, false, nil
}

// A group exempt from a final state cannot establish the run's identity
// or add a replacement (ADR 0030 §§1–3).
func checkNoAccountState(group []Entry) error {
	in := group[0].Envelope
	for i, entry := range group[1:] {
		if entry.Envelope.Type == event.AccountStateEventType {
			return fmt.Errorf("journal: event %s at input %d has unexpected %s at emission %d",
				in.ID, in.Sequence, entry.Envelope.Type, i)
		}
	}
	return nil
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
