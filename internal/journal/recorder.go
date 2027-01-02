package journal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// DefaultMaxRecords is how many records a Recorder holds before it refuses to
// record more: roughly twice the largest daily-bar run this platform is built
// for, and a size the machines it runs on hold comfortably (ADR 0017).
//
// ADR 0017 sizes it at about 2 GB resident: 2,000,000 records at ~1 kB a
// record. WriteJournal writes the journal from the records held, with no
// second copy of their payloads, so the payloads are held once while it is
// written.
const DefaultMaxRecords = 2_000_000

// MaxEmissionsPerInput is the most decisions a Recorder journals for one
// input before it refuses the input entirely. It is what gives the record
// bound a finite size: the bound is checked between inputs, so a run holds
// at most DefaultMaxRecords + MaxEmissionsPerInput records (ADR 0017).
//
// The largest burst one input can cause is the end of the input stream,
// which ends every proposal still outstanding: ADR 0011's three proposal
// kinds, across every instrument the run holds state for. Every other input
// decides for one instrument. This ceiling therefore covers a universe two
// orders of magnitude larger than the hundred instruments ADR 0017 sizes the
// platform's largest run at, while capping the overshoot at about a
// thirtieth of the records the bound itself allows.
const MaxEmissionsPerInput = 65_536

// RecordLimitError reports a run stopped because recording another input
// would take its journal past the records a Recorder holds in memory.
//
// It is a stopped run, not a lost one: the records already taken are a
// journal, under a header stating the span they cover.
type RecordLimitError struct {
	Recorded int
	Limit    int
}

func (e *RecordLimitError) Error() string {
	return fmt.Sprintf("journal: this run has recorded %d of the %d records a journal is composed from in memory, and stops here rather than dying on an allocation having written nothing; the records it took are journalled under the span they cover, so run a shorter span or a smaller universe, or raise the bound, which costs memory in proportion", e.Recorded, e.Limit)
}

// EmissionLimitError reports a run stopped because one input caused more
// decisions than a journal held in memory takes from a single input.
//
// Nothing of that input is recorded. The records taken before it are a
// journal, under a header stating the span they cover.
type EmissionLimitError struct {
	Input   string
	Emitted int
	Limit   int
}

func (e *EmissionLimitError) Error() string {
	return fmt.Sprintf("journal: event %s caused %d decisions, more than the %d one input may contribute to a journal composed in memory; the record bound is checked between inputs, so this ceiling is what keeps a run's overshoot of it finite; nothing of this input is recorded, and what was recorded before it is journalled under the span it covers", e.Input, e.Emitted, e.Limit)
}

// Recorder is a replay.Handler that wraps another and records what passes
// through it: each input, followed immediately by the decisions that input
// caused. That recording order is the journal's single contiguous sequence
// of inputs and decisions.
//
// It is also where the two are told apart, structurally and once: what
// arrives as Apply's argument is an input, what the handler returns is a
// decision. Every later reader takes that from the record's own Kind rather
// than re-deriving it from a producer's name.
//
// A decision is stamped with replay.Stamp — the same function replay.Engine
// uses — so a replay of the journal's own input stream reproduces the
// recorded decisions byte for byte, which is what makes the journal evidence
// rather than a summary. A decision that is invalid once stamped fails
// closed here exactly as it would in the engine.
//
// The records are held in memory and written by Write when the run ends,
// because the header states the span the run covered and that is not known
// until the last input has arrived (ADR 0017). That buffer is bounded, and
// the bound is checked at an input boundary: refusing part way through an
// input's emissions would leave a journal claiming the reducer decided
// nothing for its last input, which replay equivalence would then report as a
// divergence in a faithful record. A run therefore overshoots its bound by at
// most the decisions of the input that reached it, and MaxEmissionsPerInput
// is what makes that overshoot finite: a run holds at most maxRecords +
// MaxEmissionsPerInput records, and an input emitting more than the ceiling
// is refused whole rather than recorded in part.
//
// A durable Recorder also appends each input's group to
// a durable log, flushed, before Apply returns any of its decisions:
// journal-before-send (ADR 0019, amended 2026-09-24; ADR 0026 §3; ADR 0027).
// Apply's return is the only path a decision has towards an adapter, so a
// decision that was not made durable is never returned. A recording
// failure in either mode prevents later inputs from reaching the handler.
type Recorder struct {
	handler    replay.Handler
	entries    []Entry
	maxRecords int

	outputSequence uint64

	// log is nil for a Recorder that holds its records in memory only, and
	// for a durable Recorder built without one (durable tells them apart;
	// that one is failed from the start).
	log *LogWriter
	// Both durable constructors set durable, log or no log, so a durable
	// Recorder's refusal is a *DurabilityError even when it has no log.
	durable bool
	// writesAccountState is fixed before the first input, even on resume.
	writesAccountState bool
	// committedStates counts only successful appends, including ordinary
	// refusals without a mark (ADR 0030 §§1, 3).
	committedStates uint64
	// expected is the recorded group the next input must reproduce while
	// Resume rebuilds a run from its durable log, and nil otherwise.
	expected []Entry
	// report lasts only through the current resumed input. Keep the
	// recorder's evidence separate from the handler's error, which a
	// panic can force resume to discard (ADR 0027 §6, ADR 0030 §3,
	// docs/manual/engine.md, "Apply error inspection").
	report resumeReport
	// staged is the reproduced group Resume commits only after the outer
	// handler's error passes inspection, with the refusal text captured
	// when it was inspected (ADR 0027 §6, docs/manual/engine.md, "Apply
	// error inspection").
	// stagedFailures are the processing failures the inner error carried,
	// in order, stagedFacts copies of their fields and stagedTexts their
	// and their causes' messages as the inner walk formatted them: a
	// failure changed after that, even by a cause changed in place, stops
	// resume (ADR 0030 §3).
	staged         []Entry
	stagedRefusal  string
	stagedFailures []*event.ProcessingFailedError
	stagedFacts    []event.ProcessingFailedError
	stagedTexts    []failureText
	// failed is set once the Recorder cannot keep its records in step with
	// its handler, and refuses every later input.
	failed error
	// applying covers callbacks from the handler, its error and the log.
	// One input must finish before the next can start (ADR 0027 §§4, 6).
	applying bool
	// committed indexes each committed group by its input's ID, first
	// occurrence kept, so the reply to an input can be served again.
	committed map[string]committedGroup
}

// committedGroup locates one committed group in entries, with the error the
// handler returned for its input, if any.
type committedGroup struct {
	start, end          int
	refusal             string
	sent                uint64
	accountStatesBefore uint64
}

// Committed is one input as it was committed, with the decisions recorded
// for it, in order and stamped, and the refusal its application returned
// (empty when there was none).
//
// Sent is the sequence the input was sent with, as its caller stated it
// (Recorder.NoteSent), or zero when none was stated. The log holds the input
// as recorded, not as sent, so a group Resume recovers has none.
//
// WritesAccountState identifies a run created with NewAccountStateRecorder.
// AccountStatesBefore counts its state decisions strictly before this
// group, so a reply can recover the original decision numbers without
// changing storage (ADR 0030 §1). Both values are in memory only and
// rebuilt on resume.
type Committed struct {
	Input               event.Envelope
	Decisions           []event.Envelope
	Refusal             string
	Sent                uint64
	WritesAccountState  bool
	AccountStatesBefore uint64
}

// Committed returns the group committed for the input with this ID: made
// durable for a durable Recorder, recorded for an in-memory one. It reports
// false on resume divergence, a record or emission limit, or a failed log
// append. An invalid or uninspectable Apply error stops any recorder
// without a commit, except for the stamp-failure evidence a plain durable
// recorder keeps (ADR 0027, ADR 0030 §3).
// With NewAccountStateRecorder, an invalid stamped decision or a
// missing or invalid required state or mark stops recording without a
// commit. The live journal keeps the input and every decision that passed
// stamping before the first bad stamp, even an unreadable state (ADR 0030 §§1, 3).
//
// A committed refusal includes the handler's error. Without opt-in a live
// log can also hold an input and its valid prefix after a stamp failure.
// Check Failed before treating a commit as delivery.
// Because the group is the log's own record,
// the reply built from it is the same however often it is asked for and
// whether the run was resumed since (ADR 0027, sections 4 and 6).
func (r *Recorder) Committed(inputID string) (Committed, bool) {
	g, ok := r.committed[inputID]
	if !ok {
		return Committed{}, false
	}
	c := Committed{
		Input: cloneEnvelope(r.entries[g.start].Envelope), Refusal: g.refusal, Sent: g.sent,
		WritesAccountState: r.writesAccountState, AccountStatesBefore: g.accountStatesBefore,
	}
	for _, e := range r.entries[g.start+1 : g.end] {
		c.Decisions = append(c.Decisions, cloneEnvelope(e.Envelope))
	}
	return c, true
}

// NoteSent states the sequence the input committed under inputID was sent
// with, for a caller that records inputs of its own ahead of another's and
// so records that input later than it was sent (ADR 0027, amendment
// "re-delivery on request"). It is held in memory beside the group, never
// in the log, and is ignored for an ID with no committed group.
func (r *Recorder) NoteSent(inputID string, sequence uint64) {
	if g, ok := r.committed[inputID]; ok {
		g.sent = sequence
		r.committed[inputID] = g
	}
}

// InputsRecordedBefore returns how many inputs recorded immediately before
// the input committed under inputID match, counted back, decisions skipped,
// to the nearest input that does not; 0 when no input with that ID was
// committed. The log records no boundary between one exchange's inputs and
// another's, so for a group it recovers this bounds, and does not state,
// how far inputs a caller recorded ahead of it moved it.
func (r *Recorder) InputsRecordedBefore(inputID string, match func(event.Envelope) bool) uint64 {
	g, ok := r.committed[inputID]
	if !ok {
		return 0
	}
	var n uint64
	for i := g.start - 1; i >= 0; i-- {
		e := r.entries[i]
		if e.Kind != KindInput {
			continue
		}
		if !match(cloneEnvelope(e.Envelope)) {
			break
		}
		n++
	}
	return n
}

// NewRecorder returns a Recorder wrapping handler, which is required, holding
// up to DefaultMaxRecords records.
func NewRecorder(handler replay.Handler) *Recorder {
	return NewBoundedRecorder(handler, DefaultMaxRecords)
}

// NewBoundedRecorder returns a Recorder holding up to maxRecords records.
//
// A run that would exceed the bound stops with a *RecordLimitError rather
// than growing: the failure a bound replaces is an allocation that kills the
// process with nothing written at all.
func NewBoundedRecorder(handler replay.Handler, maxRecords int) *Recorder {
	return &Recorder{handler: handler, maxRecords: maxRecords}
}

// NewDurableRecorder holds up to maxRecords records and appends each group
// to log before releasing decisions (ADR 0027). It performs no account-state
// or refusal mark checks. Use NewAccountStateRecorder to opt in (ADR 0030
// §§1, 3). A missing log, a nil handler or an AccountStateWriter fails the
// recorder before any input reaches the handler or any decision can be released.
func NewDurableRecorder(handler replay.Handler, log *LogWriter, maxRecords int) *Recorder {
	r := &Recorder{handler: handler, maxRecords: maxRecords, log: log, durable: true}
	if IsNilHandler(handler) {
		r.failed = errNoHandler
	} else if _, ok := handler.(AccountStateWriter); ok {
		r.failed = ErrAccountStateRecorderRequired
	} else if log == nil {
		r.failed = errNoDurableLog
	}
	return r
}

// NewAccountStateRecorder opts a durable recorder into account-state and
// refusal mark checks before each commit, including on resume (ADR 0030
// §§1, 3). The outer handler must declare WritesAccountState. As with
// NewDurableRecorder, maxRecords bounds the records held in memory. A nil
// log or handler fails the recorder before any input reaches the handler.
func NewAccountStateRecorder(handler AccountStateWriter, log *LogWriter, maxRecords int) *Recorder {
	r := &Recorder{handler: handler, maxRecords: maxRecords, log: log, durable: true, writesAccountState: true}
	if log == nil {
		r.failed = errNoDurableLog
	} else if IsNilHandler(handler) {
		r.failed = errNoHandler
	}
	return r
}

// IsNilHandler reports whether a handler is nil, including a typed nil,
// so the engine can refuse it before creating the durable log (ADR 0027 §4).
func IsNilHandler(handler replay.Handler) bool {
	v := reflect.ValueOf(handler)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return handler == nil
	}
}

var errNoHandler = errors.New("journal: a recorder requires a handler to record")

// ErrAccountStateRecorderRequired reports an account-state writer passed
// to the plain durable recorder (ADR 0030 §§1, 3).
var ErrAccountStateRecorderRequired = errors.New("journal: an account-state handler must be recorded with NewAccountStateRecorder")

// errNoDurableLog is why a durable Recorder built without a log refuses
// every input (ADR 0027, journal-before-send).
var errNoDurableLog = errors.New("journal: a durable recorder requires a durable log, so it records nothing and releases no decision")

// cloneEnvelope returns e with a payload of its own. A Recorder keeps and
// hands out only such copies, so no caller holding the same bytes can alter
// the evidence a journal or a re-delivered reply is built from (ADR 0017;
// ADR 0027, amendment "re-delivery on request").
func cloneEnvelope(e event.Envelope) event.Envelope {
	e.Payload = bytes.Clone(e.Payload)
	return e
}

// DurabilityError reports an input whose records could not be made durable
// or that a durable Recorder refused after recording stopped (ADR 0027).
// Err holds the cause, including a log or stamp failure, a record or
// emission limit, or a missing or invalid state or mark.
// With NewAccountStateRecorder, a state or mark violation or any stamp failure
// leaves the input and stamped prefix in the live journal without a commit,
// even if the group requires neither state nor mark (ADR 0030 §§1, 3).
// No decisions are released.
type DurabilityError struct {
	Input string
	Err   error
}

func (e *DurabilityError) Error() string {
	if e == nil {
		return "journal: nil durability error"
	}
	return fmt.Sprintf("journal: the records of event %s are not durable, so none of its decisions is released: %v", e.Input, e.Err)
}

func (e *DurabilityError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Failed reports whether recording has stopped. A committed input can
// still have an incomplete decision group (docs/manual/engine.md, "What
// can go wrong"). Never release decisions or count delivery after failure.
func (r *Recorder) Failed() bool { return r.failed != nil }

// Apply records one input and its decisions before releasing them (ADR
// 0027). A handler refusal may include a valid explanation. A recording
// failure releases nothing and stops the recorder in either mode.
func (r *Recorder) Apply(ctx context.Context, input event.Envelope) ([]event.Envelope, error) {
	if r.failed != nil {
		if !r.durable {
			return nil, r.failed
		}
		return nil, &DurabilityError{Input: input.ID, Err: r.failed}
	}
	if r.applying {
		if r.expected != nil {
			return nil, r.refuseReentry(r.expected[0].Envelope)
		}
		r.failed = fmt.Errorf("journal: cannot apply event %s while another input is being applied", input.ID)
		return nil, r.failed
	}
	// One recovered input reproduces one group. Any later Apply before
	// Resume commits it stops replay for a person (ADR 0027 §6).
	if r.staged != nil {
		r.failed = &ResumeDivergenceError{Input: r.staged[0].Envelope.ID, Reason: fmt.Sprintf("Apply was called again, for event %s, before the group was committed", input.ID)}
		r.report.recording = r.failed
		return nil, r.failed
	}
	if r.handler == nil {
		return nil, errNoHandler
	}
	// Before the input is recorded, so nothing of this input reaches the
	// journal without the decisions it caused.
	if len(r.entries) >= r.maxRecords {
		r.failed = &RecordLimitError{Recorded: len(r.entries), Limit: r.maxRecords}
		if r.expected != nil {
			r.report.recording = r.failed
		}
		return nil, r.failed
	}

	// The journal keeps the input as it arrived, and the handler is applied
	// to a copy of exactly those bytes, so neither a handler changing its
	// argument nor a caller reusing its buffer alters what is recorded.
	input = cloneEnvelope(input)
	r.applying = true
	defer func() { r.applying = false }()
	decisions, applyErr := r.handler.Apply(ctx, cloneEnvelope(input))
	if r.failed != nil {
		return nil, r.failed
	}
	var walk errorWalk
	// Reentry during inspection clears expected. Remember failed methods
	// so the outer handler's error cannot invoke them again (ADR 0027 §6).
	resuming := r.expected != nil
	refused := applyErr != nil
	applyErr, failures, invalid := walk.inspectOnce(input, applyErr, resuming)
	if resuming && invalid != nil {
		r.report.panicked = walk.met
		if d := r.report.diagnostics.include(&walk); d != nil {
			invalid = d
		}
	}
	if r.failed != nil {
		if invalid != nil {
			r.failed = errors.Join(r.failed, invalid)
		}
		if resuming {
			r.report.recording = r.failed
		}
		return nil, r.failed
	}
	// Keep the live walk's cycle and depth diagnostics, but never commit
	// a refusal whose tree resume cannot identify (ADR 0027 §6).
	if r.durable && r.expected == nil && invalid == nil {
		for _, f := range walk.formatted {
			if !sameError(f.node, f.node) {
				applyErr, invalid = nil, walk.unknownIdentity(f.node)
				break
			}
		}
	}
	// Replace the empty refusal before even the emission limit or a
	// divergence can keep it, live or on resume. Reading the failure must
	// never call Error again (ADR 0027 §6).
	if walk.emptyRoot {
		applyErr = fmt.Errorf("journal: event %s was refused without a reason, so the refusal cannot be recorded", input.ID)
	}
	// Replay prefixes the refusal with the input ID. Check both before
	// either append and keep only the inspected text, as for an empty
	// refusal (docs/manual/engine.md, "Apply error inspection").
	reserved := !resuming && walk.text != "" && (HasPanicDiagnostic(walk.text) || HasPanicDiagnostic(input.ID))
	if reserved {
		applyErr = fmt.Errorf("journal: cannot record event %s with the reserved panic diagnostic in its ID or refusal: %s", input.ID, walk.text)
	}
	// A cause that stopped inspection, whether it panicked, gave an
	// invalid match, was a nil journal error, closed a cycle or went past
	// the depth or node limit, left the refusal's own reason unread, so it
	// may be empty too (ADR 0027 §§4, 6).
	unread := refused && !walk.rootRead
	// Also before the input is recorded, so a run that trips the ceiling
	// journals whole inputs only, and so the overshoot the input-boundary
	// check permits has a size this package states rather than one the
	// handler chooses.
	if len(decisions) > MaxEmissionsPerInput {
		ceiling := &EmissionLimitError{Input: input.ID, Emitted: len(decisions), Limit: MaxEmissionsPerInput}
		if r.expected != nil {
			r.report.recording = errors.Join(ceiling, invalid)
		}
		r.failed = errors.Join(applyErr, ceiling, invalid)
		return nil, r.failed
	}

	group := []Entry{{Kind: KindInput, Envelope: input}}
	var stampErr error
	for i, decision := range decisions {
		stamped := replay.Stamp(input, decision, r.outputSequence+uint64(i)+1)
		if err := stamped.Validate(); err != nil {
			stampErr = fmt.Errorf("journal: emission %d of event %s cannot be journalled: %w", i, input.ID, err)
			break
		}
		group = append(group, Entry{Kind: KindDecision, Envelope: cloneEnvelope(stamped)})
	}
	// Check the original Apply error before either call to record. A
	// stamp failure would otherwise replace it for a partial append.
	// An opted-in run must stamp even exempt groups in full (ADR 0030 §1).
	if invalid == nil {
		invalid = r.missingAccountState(group, applyErr, stampErr, failures, &walk)
	}
	// An empty refusal would be answered as a success. Stop before
	// keeping even a failed stamp's prefix in memory or in the log,
	// regardless of other inspection failures. So does a refusal whose
	// reason inspection could not read (ADR 0027 §§4, 6).
	// An unread refusal over a whole valid group is still kept as
	// evidence, as for any rejected refusal (ADR 0030 §3). A sibling
	// inspection read safely stays in the error.
	if !resuming && unread && (walk.met || stampErr != nil) {
		applyErr = errors.Join(applyErr, fmt.Errorf("journal: event %s was refused, but its reason could not be inspected, so the refusal cannot be recorded", input.ID))
	} else {
		unread = false
	}
	// A counted report needs its evidence even when its refusal cannot
	// be replayed. Prove the group and capture the cause before the
	// writer can change the handler's error (ADR 0030 §§3–4).
	var cause string
	var keep bool
	if reserved {
		cause, keep = walk.reservedCountedCause(group, failures, unread, stampErr, invalid)
	}
	if !resuming && (walk.emptyRoot || unread || reserved && !keep) {
		r.failed = errors.Join(stampErr, invalid, applyErr)
		return nil, r.failed
	}
	if stampErr != nil || invalid != nil {
		// On resume an indexed stamp failure and the missing-state
		// diagnostic it causes go ahead of the Apply error, so the bounded
		// reinspection keeps them even when the Apply error fills the
		// limit. A live refusal keeps the Apply error first (ADR 0027 §6,
		// ADR 0030 §§1, 3, docs/manual/engine.md, "Account state in tests").
		if r.expected != nil {
			r.report.recording = errors.Join(stampErr, invalid)
		}
		if r.expected != nil && stampErr != nil {
			r.failed = errors.Join(stampErr, invalid, applyErr)
		} else {
			r.failed = errors.Join(applyErr, stampErr, invalid)
		}
	}
	if invalid != nil && (r.writesAccountState || stampErr == nil) || r.writesAccountState && stampErr != nil {
		// Keep the prefix only as live journal evidence (ADR 0030 §§1, 4).
		// On resume a matching omission still stops recording, but only a
		// difference from the source is a divergence (ADR 0027 §6).
		if r.expected != nil {
			if divergence := compareGroup(input.ID, r.expected, group); divergence != nil {
				r.report.divergence = divergence
				// The first difference from the source goes first, ahead
				// of a handler's own mismatch (ADR 0027 §6).
				r.failed = errors.Join(divergence, r.failed)
			}
			r.expected = nil
		} else if r.writesAccountState {
			r.entries = append(r.entries, group...)
		}
		return nil, r.failed
	}
	if stampErr != nil {
		// Preserve the live log's input and valid prefix (ADR 0027).
		// A candidate or resume must never match that prefix as a
		// complete group. Leaving expected set makes Resume diverge.
		if r.log != nil && r.expected == nil {
			if err := r.record(input, group, stampErr.Error()); err != nil {
				// The append failure goes first, so a bounded
				// reinspection on resume reaches it (ADR 0027 §6).
				r.failed = errors.Join(err, r.failed)
			}
		}
		return nil, r.failed
	}
	if r.expected != nil {
		return r.stage(input, group, applyErr, &walk, failures)
	}
	if err := r.record(input, group, walk.text); err != nil {
		// The divergence or append failure goes first, so a bounded
		// reinspection on resume reaches it (ADR 0027 §6).
		r.failed = errors.Join(err, applyErr)
		return nil, r.failed
	}
	// A writer can attempt another Apply during an otherwise successful
	// append. Keep that commit as evidence but release nothing (ADR 0027 §4).
	if r.failed != nil {
		return nil, r.failed
	}
	if keep {
		r.failed = newReservedMarkerStop(input, walk.text, cause)
		return nil, r.failed
	}
	return decisions, applyErr
}

// refuseReentry stops replay for a person when the handler, or inspecting
// its error, applied an input from inside this Apply (ADR 0027 §6).
func (r *Recorder) refuseReentry(input event.Envelope) error {
	r.failed = errors.Join(&ResumeDivergenceError{Input: input.ID, Reason: "Apply was called again while the input was being applied"}, r.failed)
	r.report.recording = r.failed
	r.expected = nil
	return r.failed
}

// stage holds a group that reproduces the recovered one until Resume has
// inspected the outer handler's error, so nothing of it is written,
// flushed or committed before then. It returns none of the group's
// decisions: they are not yet durable in the new log (ADR 0027 §4).
// walk.text is the refusal as inspection formatted it: no method of the
// handler's error is called again. A refusal with no text would be indexed
// as a success, and a durability failure or divergence the handler reports
// leaves the match unclear, so either stops resume for a person. failures
// are the processing failures the inner error carries: the outer error
// must carry exactly these, in the same order and unchanged, so it neither
// hides, replaces, reorders nor alters one (ADR 0027 §6, ADR 0030 §3,
// docs/manual/engine.md, "Apply error inspection").
func (r *Recorder) stage(input event.Envelope, group []Entry, applyErr error, walk *errorWalk, failures []*event.ProcessingFailedError) ([]event.Envelope, error) {
	if divergence := compareGroup(input.ID, r.expected, group); divergence != nil {
		r.report.divergence = divergence
		r.failed = errors.Join(divergence, applyErr)
		return nil, r.failed
	}
	r.expected = nil
	if applyErr != nil && walk.text == "" {
		r.failed = &ResumeDivergenceError{Input: input.ID, Reason: "the handler refused it without a reason, so the refusal cannot be recorded"}
		return nil, r.failed
	}
	if walk.stop {
		r.failed = &ResumeDivergenceError{Input: input.ID, Reason: "the handler reported a durability failure or divergence the recorder did not"}
		return nil, r.failed
	}
	r.staged = group
	r.stagedRefusal, r.stagedFailures, r.stagedFacts = "", failures, failureFacts(failures)
	r.stagedTexts = failureTexts(failures, walk)
	if applyErr != nil {
		r.stagedRefusal = walk.text
		// A custom leaf could panic or hang if asked for its text
		// again. Wrappers still undergo full inspection on resume,
		// and errors.New stores its message (ADR 0027 §6).
		switch any(applyErr).(type) {
		case interface{ Unwrap() error }, interface{ Unwrap() []error }:
		default:
			if reflect.TypeOf(applyErr) != reflect.TypeOf(errors.New("")) {
				r.report.refusal = applyErr
			}
		}
	}
	return nil, applyErr
}

// commitStaged appends the staged group to the new log once the outer
// error has passed inspection. A failed append reports only the log's own
// diagnostic: no handler error is inspected or formatted after the write
// (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
// The group stays staged until the append returns, so an Apply the writer
// makes while it writes or flushes is refused and stops resume.
func (r *Recorder) commitStaged() error {
	group, refusal := r.staged, r.stagedRefusal
	err := r.record(group[0].Envelope, group, refusal)
	r.unstage()
	if err != nil {
		durability := &DurabilityError{Input: group[0].Envelope.ID, Err: appendDiagnostic(err.Err)}
		if r.failed == nil {
			r.failed = durability
		} else {
			r.failed = errors.Join(r.failed, durability)
		}
		return r.failed
	}
	return r.failed
}

// unstage drops the staged group and everything validated with it.
func (r *Recorder) unstage() {
	r.staged, r.stagedRefusal, r.stagedFailures, r.stagedFacts, r.stagedTexts = nil, "", nil, nil, nil
}

// failureFacts copies each failure's fields as they were validated.
// Inspection reports a nil failure as a problem, so none reaches here.
func failureFacts(failures []*event.ProcessingFailedError) []event.ProcessingFailedError {
	facts := make([]event.ProcessingFailedError, 0, len(failures))
	for _, f := range failures {
		facts = append(facts, *f)
	}
	return facts
}

// failureText is a failure's message and its cause's, as one walk
// formatted them; ok is false when the walk did not format both once
// consistently.
type failureText struct {
	failure, cause string
	ok             bool
}

// unprovenText reports whether a failure with a cause has texts its walk
// did not format once consistently: such a text proves nothing, so two of
// them never match (ADR 0030 §3).
func unprovenText(failures []*event.ProcessingFailedError, texts []failureText) bool {
	for i, f := range failures {
		if f != nil && f.Err != nil && (i >= len(texts) || !texts[i].ok) {
			return true
		}
	}
	return false
}

// failureTexts reads each failure's texts from walk, so no method of the
// handler's error is called (ADR 0027 §6, ADR 0030 §3).
func failureTexts(failures []*event.ProcessingFailedError, walk *errorWalk) []failureText {
	texts := make([]failureText, 0, len(failures))
	for _, f := range failures {
		failure, failureOK := walk.formattedText(f)
		cause, causeOK := walk.formattedText(f.Err)
		texts = append(texts, failureText{failure, cause, failureOK && causeOK})
	}
	return texts
}

// record holds the group for the end-of-run journal and appends it to the
// live log (ADR 0027). refusal is the handler's refusal text, already
// captured, or empty.
//
// A group whose log append failed is still held: the journal written at the
// end of the run keeps it as evidence of what was decided, even if the log a
// restart reads lacks it. Nothing of it was released.
func (r *Recorder) record(input event.Envelope, group []Entry, refusal string) *DurabilityError {
	start := len(r.entries)
	r.outputSequence += uint64(len(group[1:]))
	r.entries = append(r.entries, group...)
	if r.log != nil {
		if err := r.log.Append(group); err != nil {
			return &DurabilityError{Input: input.ID, Err: err}
		}
	}
	// The writer check permits at most one state, always last. Even a
	// repeated ID whose first index entry we keep advances the stream.
	before := r.committedStates
	if r.writesAccountState && len(group) > 1 && group[len(group)-1].Envelope.Type == event.AccountStateEventType {
		r.committedStates++
	}
	if _, seen := r.committed[input.ID]; !seen {
		if r.committed == nil {
			r.committed = map[string]committedGroup{}
		}
		r.committed[input.ID] = committedGroup{start: start, end: len(r.entries), accountStatesBefore: before, refusal: refusal}
	}
	return nil
}

// appendDiagnostic keeps the log's write or flush message for a failed
// inspection (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
// Append's fmt wrapper has already captured the text. Only a plain
// errors.New cause can be retained without trusting writer methods, and
// any cause but that wrapper gets a fixed message.
func appendDiagnostic(err error) error {
	failure, ok := any(err).(*LogFailedError)
	if !ok {
		return err
	}
	if failure == nil || reflect.TypeOf(failure.Err) != reflect.TypeOf(fmt.Errorf("%w", errors.New(""))) {
		return &LogFailedError{Err: errors.New("journal: log write failed")}
	}
	cause := failure.Err
	if reflect.TypeOf(errors.Unwrap(cause)) != reflect.TypeOf(errors.New("")) {
		cause = errors.New(cause.Error())
	}
	return &LogFailedError{Err: cause}
}

// Entries returns a copy of everything recorded, in recording order, each
// payload its own, so changing it changes nothing recorded.
func (r *Recorder) Entries() []Entry {
	out := make([]Entry, len(r.entries))
	for i, e := range r.entries {
		out[i] = Entry{Kind: e.Kind, Envelope: cloneEnvelope(e.Envelope)}
	}
	return out
}

// WriteJournal writes the journal of everything recorded to w under header,
// byte for byte the journal Write composes from Entries, and refusing what
// Write refuses.
//
// It writes from the records the Recorder holds rather than a copy of them,
// so a run at DefaultMaxRecords holds its payloads once while its journal is
// written. Like Entries, it must not run while an input is being applied:
// the Recorder holds no lock of its own, and its caller keeps every Apply
// from overlapping a read of the records.
func (r *Recorder) WriteJournal(w io.Writer, header Header) error {
	return Write(w, header, r.entries)
}

// Len is how many records the Recorder holds: inputs and decisions, the
// count Entries would return.
func (r *Recorder) Len() int { return len(r.entries) }

// Header returns the journal header for this run, with the span derived from
// the inputs actually applied rather than supplied by a caller.
//
// It derives the span through the same function Write checks a header
// against, so a header composed here cannot be one Write refuses.
func (r *Recorder) Header(configurationHash, strategyVersion string) (Header, error) {
	start, end, ok := inputSpan(r.entries, entrySpanOf)
	if !ok {
		return Header{}, errors.New("journal: the run applied no input, so there is no span to state")
	}
	header := NewHeader(configurationHash, strategyVersion, start, end)
	if err := header.validate(); err != nil {
		return Header{}, err
	}
	return header, nil
}
