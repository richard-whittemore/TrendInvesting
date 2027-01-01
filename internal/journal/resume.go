package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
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
// again or a group that differs. With NewAccountStateRecorder, even a
// reproduced group stops resume if it lacks its required account state
// (ADR 0030 §1).
// Decisions regenerated here are not released again. What a log holds may
// already have been sent, and matching it against the broker is reconciliation's
// job (ADR 0019).
func Resume(ctx context.Context, through replay.Handler, recorder *Recorder, recovery Recovery) error {
	if recorder.durable && len(recorder.entries) == 0 && recorder.failed != nil {
		return fmt.Errorf("journal: cannot resume with a failed recorder: %w", recorder.failed)
	}
	if recorder.log == nil {
		return errors.New("journal: resume requires a durable recorder, so the resumed run keeps a durable log")
	}
	if len(recorder.entries) != 0 {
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
		if err := recorder.resumeError(input, applyErr); err != nil {
			recorder.unstage()
			return err
		}
	}
	return nil
}

// resumeReport separates the first difference and recorder-generated
// diagnostics from the untrusted Apply error. The diagnostic origins are
// used only to count reports for this input (ADR 0027 §6, ADR 0030 §3).
type resumeReport struct {
	refusal     error // identity of the refusal whose text was staged
	divergence  error
	recording   error
	panicked    bool
	diagnostics inspectionDiagnostics
}

// resumeError classifies the handler's error within the same bounds and
// panic guards as Apply. Keep the recorder's first difference ahead of a
// missing group or a separate handler failure (ADR 0027 §6). Its
// diagnostics name the recovered input in.
func (r *Recorder) resumeError(in event.Envelope, applyErr error) error {
	report := r.report
	r.report = resumeReport{}
	staged := r.staged
	walk := errorWalk{target: r.failed, allowance: resumeWrapperAllowance}
	if report.refusal != nil && sameError(applyErr, report.refusal) {
		walk.rootText = r.stagedRefusal
	}
	if report.panicked {
		walk.met = true
		walk.diagnostics = slices.Clip(report.diagnostics)
	}
	handler, failures, problem := walk.inspectApplyError(in, applyErr)
	// Even if another Apply has already stopped the recorder, joining
	// the original refusal would call Error again when the person reads
	// the report. Keep the captured message instead (ADR 0027 §6).
	if problem == nil && walk.rootText != "" && !verifiedSharedRefusal(applyErr, &walk) {
		reason := fmt.Sprintf("cannot verify the shared %T refusal without calling Error() again: %s", applyErr, walk.rootText)
		r.failed = errors.Join(r.failed, &ResumeDivergenceError{Input: in.ID, Reason: reason})
		return r.failed
	}
	// A join or processing failure renders its causes again when the
	// report is read, so only the captured message is stated (ADR 0027 §6).
	if walk.rootText != "" {
		applyErr = &capturedRefusal{text: walk.rootText, err: applyErr}
	}
	if problem == nil && r.failed == nil && r.expected == nil {
		// Inspecting the outer error must not apply anything: an Apply it
		// makes would supply the group the handler never did. A durability
		// failure or divergence the handler reports of its own leaves the
		// match unclear. Either stops replay for a person before the group
		// is written (ADR 0027 §6, docs/manual/engine.md, "Apply error
		// inspection").
		if walk.stop {
			r.failed = &ResumeDivergenceError{Input: in.ID, Reason: "the handler reported a durability failure or divergence the recorder did not"}
			return applyErr
		}
		if staged == nil {
			r.failed = &ResumeDivergenceError{Input: in.ID, Reason: "Apply was called while the handler's error was inspected"}
			return r.failed
		}
		// An outer refusal with no text would index the input as a
		// success (ADR 0027 §6).
		if applyErr != nil && walk.text == "" {
			r.unstage()
			r.failed = &ResumeDivergenceError{Input: in.ID, Reason: "the handler refused it without a reason, so the refusal cannot be recorded"}
			return r.failed
		}
		// An outer refusal of an input the inner Apply accepted would be
		// committed and indexed as a success (ADR 0027 §6).
		if applyErr != nil && r.stagedRefusal == "" {
			r.unstage()
			r.failed = &ResumeDivergenceError{Input: in.ID, Reason: "the handler refused an input the recorder applied without a refusal"}
			return r.failed
		}
		// A processing failure stops resume even when the group matches,
		// and the first one is authoritative, so an outer error that
		// hides, replaces, reorders, repeats or alters one, or whose cause
		// now reads differently, stops it before the group is written.
		// A text either walk did not prove matches nothing, so it stops
		// resume too (ADR 0030 §3).
		outerTexts := failureTexts(failures, &walk)
		if !slices.Equal(r.stagedFailures, failures) || !unchangedFailures(r.stagedFailures, r.stagedFacts) ||
			!slices.Equal(r.stagedTexts, outerTexts) ||
			unprovenText(r.stagedFailures, r.stagedTexts) || unprovenText(failures, outerTexts) {
			r.unstage()
			r.failed = &ResumeDivergenceError{Input: in.ID, Reason: "the handler's error does not carry the processing failures the recorder saw"}
			return r.failed
		}
		// The outer message must be the refusal as inspected, alone or
		// after a wrapper's ": " prefix. A wrapper such as the replay
		// engine's formats it again, and fmt prints a panic there, which
		// may quote the refusal, instead of raising it (ADR 0027 §6).
		if r.stagedRefusal != "" && (strings.Contains(walk.text, "(PANIC=") ||
			walk.text != r.stagedRefusal && !strings.HasSuffix(walk.text, ": "+r.stagedRefusal)) {
			r.unstage()
			r.failed = &ResumeDivergenceError{Input: in.ID, Reason: "the handler's error no longer states the refusal the recorder inspected"}
			return r.failed
		}
		// A wrapper can cache the refusal's text while the refusal itself
		// now reads differently, or a join no longer reads as its causes
		// (ADR 0027 §6).
		if !walk.readsAsStaged(report.refusal, r.stagedRefusal) {
			r.unstage()
			r.failed = &ResumeDivergenceError{Input: in.ID, Reason: "the handler's error no longer states the refusal the recorder inspected"}
			return r.failed
		}
		if err := r.commitStaged(); err != nil {
			return err
		}
		if len(failures) != 0 {
			return applyErr
		}
		return nil
	}
	var missing error
	if r.expected != nil {
		r.expected = nil
		// A difference the recorder already found is the report; the
		// input is not also called missing (ADR 0027 §6).
		if report.divergence == nil {
			missing = &ResumeDivergenceError{Input: in.ID, Reason: "the input was not recorded again"}
		}
	}
	if r.failed == nil {
		if problem != nil {
			applyErr = report.diagnostics.include(&walk)
		}
		r.failed = errors.Join(missing, applyErr)
		return r.failed
	}
	if problem == nil && walk.occurrences > 0 && !report.panicked && walk.rootText == "" {
		// Only a single occurrence keeps its original wrapper (ADR 0027 §6).
		if missing != nil {
			return errors.Join(missing, handler)
		}
		return handler
	}

	// A matcher can panic on a second call. After any panic or failed
	// unwrap, neither tree is safe to keep or inspect again. Keep only
	// the first difference and the diagnostics (ADR 0027 §6, ADR 0030 §3,
	// docs/manual/engine.md, "Apply error inspection").
	if report.panicked || walk.met {
		r.failed = errors.Join(report.divergence, missing, report.recording, report.diagnostics.include(&walk))
		return r.failed
	}
	recorder := errorWalk{target: report.divergence, allowance: resumeWrapperAllowance}
	safe, _, issue := recorder.inspectApplyError(in, r.failed)
	if issue != nil {
		if recorder.met || recorder.exhausted && len(report.diagnostics) != 0 {
			// A truncated prefix may contain only some of the diagnostics
			// already counted by Apply. Use its complete report instead
			// (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
			safe = report.recording
		} else if recorder.occurrences > 0 && safe != nil {
			// The safe prefix already carries the first difference.
			report.divergence = nil
		}
		r.failed = errors.Join(report.divergence, safe, report.diagnostics.include(&recorder))
	}
	if problem != nil || recorder.met {
		// An independent handler problem survives even when the handler
		// also carries the recorder's failure (ADR 0027 §6).
		return errors.Join(r.failed, missing, report.diagnostics.include(&walk))
	}
	if missing != nil {
		applyErr = errors.Join(missing, applyErr)
	}
	if applyErr == nil {
		return r.failed
	}
	return errors.Join(r.failed, applyErr)
}

// verifiedSharedRefusal checks a refusal returned unchanged by the outer
// handler. errors.New and fmt.Errorf store their messages. A processing
// failure's fields and cause are checked separately below the call site.
// A join must still read as its inspected children in order. For any other
// implementation only another call could confirm the message, so stop for
// a person with the original text (ADR 0027 §6, ADR 0030 §3).
func verifiedSharedRefusal(err error, walk *errorWalk) bool {
	if _, ok := any(err).(*event.ProcessingFailedError); ok {
		return true
	}
	leaf := errors.New("")
	switch reflect.TypeOf(err) {
	case reflect.TypeOf(leaf), reflect.TypeOf(fmt.Errorf("%w", leaf)), reflect.TypeOf(fmt.Errorf("%w%w", leaf, leaf)):
		return true
	case joinErrorType:
		return walk.joinMatches(err, walk.text)
	}
	return false
}

var joinErrorType = reflect.TypeOf(errors.Join(errors.New("")))

// capturedRefusal states a shared refusal by the text inspection captured
// and keeps the refusal in the chain for errors.Is and errors.As. Error
// calls none of the refusal's methods (ADR 0027 §6).
type capturedRefusal struct {
	text string
	err  error
}

func (e *capturedRefusal) Error() string { return e.text }

func (e *capturedRefusal) Unwrap() error { return e.err }

// joinMatches checks only errors.Join's own concrete wrapper. text, the
// join's message as the walk formatted it, must be the inspected child
// messages in order. Never format the join again to check it (ADR 0027 §6).
func (walk *errorWalk) joinMatches(err error, text string) bool {
	if reflect.TypeOf(err) != joinErrorType {
		return false
	}
	children := any(err).(interface{ Unwrap() []error }).Unwrap()
	parts := make([]string, 0, len(children))
	for _, child := range children {
		part, ok := walk.formattedText(child)
		if !ok {
			return false
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "\n") == text
}

// readsAsStaged checks every place the outer walk formatted the staged
// refusal, not only its root: each must read as the staged text, and every
// join must read as its causes. It uses only the walk's captured text
// (ADR 0027 §6).
func (walk *errorWalk) readsAsStaged(refusal error, staged string) bool {
	for _, f := range walk.formatted {
		if refusal != nil && sameError(f.node, refusal) && f.text != staged {
			return false
		}
		if reflect.TypeOf(f.node) == joinErrorType && !walk.joinMatches(f.node, f.text) {
			return false
		}
	}
	return true
}

type inspectionDiagnostics []inspectionDiagnostic

// include reports each failure once across the guarded walks for one
// resumed input. Compare only the generated message and origin identity,
// without calling methods on the original errors (ADR 0027 §6).
func (reported *inspectionDiagnostics) include(walk *errorWalk) error {
	var extra []error
	for _, d := range walk.diagnostics {
		if !slices.ContainsFunc(*reported, func(other inspectionDiagnostic) bool {
			return d.message == other.message && sameError(d.origin, other.origin)
		}) {
			*reported = append(*reported, d)
			extra = append(extra, errors.New(d.message))
		}
	}
	return errors.Join(extra...)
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

// unchangedFailures reports whether each staged failure still holds the
// fields it was validated with, reading fields only: no method of the
// handler's error is called (ADR 0027 §6, ADR 0030 §3).
func unchangedFailures(failures []*event.ProcessingFailedError, facts []event.ProcessingFailedError) bool {
	return slices.EqualFunc(failures, facts, func(f *event.ProcessingFailedError, fact event.ProcessingFailedError) bool {
		return f.InputID == fact.InputID && f.InputType == fact.InputType && f.Refused == fact.Refused && sameError(f.Err, fact.Err)
	})
}
