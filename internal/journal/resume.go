package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// UnmarshalJSON decodes one durable log line strictly: exactly one JSON
// object (event.DecodeStrict). It keeps why the line is ambiguous, a key
// stated twice in any case in the line, its record or commit, or the
// record's envelope. encoding/json keeps the last copy and merges a
// repeated object, so the chain can verify the decoded values while an
// earlier copy says otherwise, whatever type the envelope decodes to. A
// committed line so marked stops both starts for a person (ADR 0027,
// docs/manual/restart.md).
func (line *logLine) UnmarshalJSON(raw []byte) error {
	type plain logLine
	if err := event.DecodeStrict(raw, (*plain)(line)); err != nil {
		return err
	}
	line.ambiguity = repeatedKey(raw, "durable log line", "record", "commit")
	return nil
}

// repeatedKey reports the first key raw states twice, or, in a field named
// one of within, below it; within ends at the record's envelope. It
// returns "" when raw is unambiguous.
func repeatedKey(raw []byte, what string, within ...string) string {
	if err := event.RefuseDuplicateKeys(raw, what); err != nil {
		return err.Error()
	}
	// raw decoded strictly, so it is valid JSON; a value that is not an
	// object (null) leaves fields empty, with nothing below it to read.
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	for key, value := range fields {
		for _, name := range within {
			if !strings.EqualFold(key, name) {
				continue
			}
			var below []string
			if name == "record" {
				below = []string{"envelope"}
			}
			if why := repeatedKey(value, name, below...); why != "" {
				return why
			}
		}
	}
	return ""
}

// ResumeDivergenceError reports a restart whose handler, given a recorded
// input, did not reproduce the records the durable log holds for it. The
// run cannot continue from that log: an adapter may already have acted on
// what the log says was decided (ADR 0026 §5; ADR 0027).
type ResumeDivergenceError struct {
	Input  string
	Reason string
}

func (e *ResumeDivergenceError) Error() string {
	return fmt.Sprintf("journal: resuming from the durable log, event %s did not reproduce what the log records for it: %s; the run cannot continue from this log", e.Input, e.Reason)
}

// compareGroup reports the first difference between the group a durable log
// recorded for input and the group a resumed run produced, or nil. Records
// are compared by kind and canonical envelope bytes, the same definition of
// "the same envelope" the chain hashes over (ADR 0016; ADR 0017).
func compareGroup(input string, want, got []Entry) *ResumeDivergenceError {
	for i := 0; i < len(want) || i < len(got); i++ {
		switch {
		case i >= len(got):
			return &ResumeDivergenceError{Input: input, Reason: fmt.Sprintf("the log records %s %s at position %d of the group, and the resumed run decided nothing there", want[i].Kind, want[i].Envelope.ID, i+1)}
		case i >= len(want):
			return &ResumeDivergenceError{Input: input, Reason: fmt.Sprintf("the resumed run decided %s at position %d of the group, beyond what the log records", got[i].Envelope.ID, i+1)}
		case want[i].Kind != got[i].Kind || !bytes.Equal(event.CanonicalEnvelopeBytes(want[i].Envelope), event.CanonicalEnvelopeBytes(got[i].Envelope)):
			return &ResumeDivergenceError{Input: input, Reason: fmt.Sprintf("position %d of the group: the log records %s %s, the resumed run produced %s %s", i+1, want[i].Kind, want[i].Envelope.ID, got[i].Kind, got[i].Envelope.ID)}
		}
	}
	return nil
}

// Resume rebuilds a run from its durable log: it applies each recovered
// input through through — the path live inputs take, which ends at recorder
// — and requires recorder to reproduce, record for record, the group the
// log holds for it, writing each into recorder's own new log. State is read
// back from the log, never recomputed from anything else (ADR 0026 §5).
//
// recorder must be a fresh durable Recorder whose log was created under the
// recovered log's header, so a log recorded with the same handler resumes
// into a byte-identical log. The recovered log itself is never written: it
// stays the evidence it is, torn tail included.
//
// An ordinary refusal can be reproduced. A processing failure stops the
// resume even when the group matches, as does an input that is not recorded
// again or a group that differs. With an AccountStateWriter, even a reproduced
// group stops resume if it lacks its required account state (ADR 0030 §1).
// Decisions regenerated here are not released again. What a log holds may
// already have been sent, and matching it against the broker is reconciliation's
// job (ADR 0019).
func Resume(ctx context.Context, through replay.Handler, recorder *Recorder, recovery Recovery) error {
	if recorder.log == nil {
		return errors.New("journal: resume requires a durable recorder, so the resumed run keeps a durable log")
	}
	if len(recorder.entries) != 0 || recorder.failed != nil {
		return errors.New("journal: resume requires a recorder that has recorded nothing yet")
	}
	if recorder.log.Header() != recovery.Header {
		return fmt.Errorf("journal: the durable log was recorded by run %s / %s, not this run %s / %s; a log resumes only into the run that recorded it",
			recovery.Header.ConfigurationHash, recovery.Header.StrategyVersion, recorder.log.Header().ConfigurationHash, recorder.log.Header().StrategyVersion)
	}
	groups, err := groupsOf(recovery.Entries)
	if err != nil {
		return err
	}
	for _, group := range groups {
		input := group[0].Envelope
		recorder.expected = group
		_, applyErr := through.Apply(ctx, input)
		if err := recorder.resumeError(input.ID, applyErr); err != nil {
			return err
		}
	}
	return nil
}

// resumeError preserves a specific divergence before reporting a missing
// group or other recorder and handler failures (ADR 0027 §6).
// A custom As can panic even if it succeeded during Apply, so guard
// classification separately from the handler call.
func (r *Recorder) resumeError(input string, applyErr error) (err error) {
	missingGroup := func(cause error) error {
		r.expected = nil
		missing := &ResumeDivergenceError{Input: input, Reason: "the input was not recorded again"}
		var divergence *ResumeDivergenceError
		if errors.As(r.failed, &divergence) && divergence != nil {
			// A differing group leaves the expected group outstanding.
			// Keep the first differing decision and its position (ADR 0027 §6).
			return errors.Join(r.failed, errors.Join(missing, cause))
		}
		r.failed = missing
		return errors.Join(missing, cause)
	}
	defer func() {
		if recover() != nil {
			r.failed = fmt.Errorf("journal: Apply error for event %s cannot be inspected on resume", input)
			err = r.failed
			if r.expected != nil {
				err = missingGroup(err)
			}
		}
	}()
	// If the handler already carries the recorder failure, preserve its
	// context without invoking custom matchers again (ADR 0027 §6).
	if r.expected == nil && r.failed != nil {
		found, exhausted := containsErrorIdentity(applyErr, r.failed)
		if exhausted {
			return errors.Join(r.failed, errors.New("journal: resume error search exceeded inspection limit"))
		}
		if found {
			return applyErr
		}
	}
	var divergence *ResumeDivergenceError
	var durability *DurabilityError
	var failed *event.ProcessingFailedError
	switch {
	case errors.As(applyErr, &divergence) && divergence != nil:
		return applyErr
	case r.expected != nil:
		return missingGroup(applyErr)
	case r.failed != nil:
		// Even a reproduced group can lack its required state (ADR 0030 §1).
		if applyErr == nil {
			return r.failed
		}
		return errors.Join(r.failed, applyErr)
	case errors.As(applyErr, &durability) && durability != nil:
		// Recording has not stopped, so this is the handler's own claim:
		// it still stops the resume (ADR 0027).
		return applyErr
	case errors.As(applyErr, &failed):
		return applyErr
	}
	return nil
}

// containsErrorIdentity looks for the recorder's exact failure through
// Unwrap alone (ADR 0027 §6). If the search runs out of visits, the
// handler's error may still contain the failure.
func containsErrorIdentity(err, target error) (found, exhausted bool) {
	remaining := maxApplyErrorNodes
	var visit func(error) bool
	visit = func(node error) bool {
		if node == nil {
			return false
		}
		if remaining == 0 {
			exhausted = true
			return false
		}
		remaining--
		if reflect.ValueOf(node).Comparable() && any(node) == any(target) {
			return true
		}
		children, _ := unwrapNode(node)
		for _, child := range children {
			if visit(child) {
				return true
			}
			if exhausted {
				break
			}
		}
		return false
	}
	found = visit(err)
	return found, exhausted
}

// groupsOf splits recovered entries into the groups the log committed them
// in: each input with the decisions that follow it.
func groupsOf(entries []Entry) ([][]Entry, error) {
	var groups [][]Entry
	for i, entry := range entries {
		switch {
		case entry.Kind == KindInput:
			groups = append(groups, []Entry{entry})
		case len(groups) == 0:
			return nil, fmt.Errorf("journal: recovered entry %d is a decision before any input", i+1)
		default:
			groups[len(groups)-1] = append(groups[len(groups)-1], entry)
		}
	}
	return groups, nil
}
