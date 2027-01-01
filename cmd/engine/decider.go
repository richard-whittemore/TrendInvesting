package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// decisionsEventType identifies decisionsPayload for the Envelope's Type
// field. It is not a domain event a strategy ever emits — it belongs
// to this command's own composition, never to internal/event's contract —
// and exists only because of the mismatch decision 1 (below) resolves.
const decisionsEventType = "engine.decisions"

// decisionsSchemaVersion is decisionsPayload's own schema version. It shares
// nothing with event.ConfigurationSchemaVersion or any payload schema
// a strategy writes: this shape belongs to this command alone.
const decisionsSchemaVersion uint32 = 1

// decisionsPayload holds the original decisions in emission order. The
// wire keeps their sequence numbers from the stream without account state,
// including slots spent by decisions never bundled. Causation and correlation
// match storage on every delivery (ADR 0027 §4, ADR 0030 §1).
//
// Decisions is never nil on the wire: bundleDecisions normalises a reducer
// that decided nothing for this input into an empty JSON array, never the
// `null` a bare json.Marshal of a nil slice would write. The two decode to
// the same length in Go, which is exactly why a Go-only test would miss the
// difference — but the IBKR adapter is Python, where `null` and `[]` are not
// the same value and a consumer written against "a list of decisions" is
// entitled to assume it is never handed anything else.
type decisionsPayload struct {
	Decisions []event.Envelope `json:"decisions"`
}

// wireGuard is what makes the strategy handler's state safe to read once this
// process is ready to write its journal, given the two facts a round of
// review confirmed against the tree:
//
//   - targetweight.Handler.Apply's own signature discards its context
//     (its first parameter is `_`): once called, it runs to completion
//     however long that takes, and nothing about ctx being cancelled stops
//     it partway through.
//   - transport.Server.decideWithTimeout races a Decider call against
//     ctx.Done() in a goroutine transport's own Server.wg does not track,
//     and gives up waiting the moment ctx.Done() fires — leaving that
//     goroutine to keep running, unobserved by anything transport itself
//     ever waits for again.
//
// So a decision transport has already abandoned (a configured
// DecisionTimeout firing, or this process's own shutdown cancelling the
// server's lifetime while a decision is mid-flight) can still be inside
// engine.Apply — still mutating the journal.Recorder engine wraps — after
// transport.Server has told the connection the decision was abandoned, and
// even after Server.ServeContext has returned control to run. Reading
// recorder.Header()/WriteJournal() at that point, or admitting a further
// decision as though nothing had happened, would race that goroutine or
// finalise a journal it might still be appending to.
//
// wireGuard closes that gap with the smallest mechanism that actually
// prevents it, rather than a second, independent timeout of its own:
//
//   - mu is held for the WHOLE of one call to answer, not merely entered and
//     released around it, so an abandoned call's goroutine still holds mu
//     for as long as it is actually running inside the reducer — serialising
//     it against every OTHER call this composition ever makes into engine,
//     including one on the very next frame the same connection sends after
//     an abandoned decision. ADR 0014's own measured failure table gives
//     "Drop the bar" as the adapter's correct response to a rejected
//     timeout, over the SAME connection — nothing about that response stops
//     a second answer call from starting while the first one's goroutine is
//     still running.
//   - The moment a call's own ctx is found to have been cancelled once
//     engine.Apply returns, wireGuard is permanently poisoned: every answer
//     call after that point — on this connection or a later one — returns
//     the same error immediately, without touching engine again, instead of
//     going on as though the abandoned call had never happened. Once one
//     decision's true effect on the reducer was no longer being waited for
//     by anything, this process can no longer vouch for what state the
//     reducer is in, and applying MORE input against it would compound a
//     state nothing has verified rather than merely reporting it once.
//   - close, called once ServeContext has returned and before run reads
//     anything from the recorder, blocks until whichever call currently
//     holds mu — ordinarily none, but possibly a very late, abandoned one —
//     has actually finished, so this process never finalises a journal a
//     goroutine may still be appending decisions to. It does not shorten how
//     long an abandoned call takes to finish (nothing can, since neither the
//     reducer nor journal.Recorder ever look at ctx); it only makes sure
//     this process never reads the recorder before that call is done.
//
// What this costs: a decision transport judges to be stuck stops this
// engine's forward progress rather than being cast adrift while everything
// else carries on — every later decision blocks behind it, and if it never
// returns (the reducer is, by internal/'s own rules, deterministic and does
// no I/O, so "never" means a genuine defect, not an expected outcome) this
// process's shutdown blocks on close for ever too, and the only recourse
// is to SIGKILL it, losing every decision since the journal was last
// written — the identical exposure ADR 0017 already states for a run that
// ends without writing at all, reached here through a different door.
type wireGuard struct {
	mu sync.Mutex
	// Writers hold mu and stopMu, so either lock suffices to read the
	// reason an abandoned decision, a committed group that cannot be
	// delivered (replyLocked) or a closed run refuses further input.
	poisoned error
	// stop, when set, ends the run with its cause; stopped is that cause,
	// under stopMu. An operator record that could not be delivered stops
	// the run, since its log has failed (operatorInbox), as does an input
	// whose sequence was spent but not recorded (committedLocked), and an
	// envelope the identity check refuses, which spends none (identity).
	// The cause is recorded when it happens and the run is stopped once
	// the reply stating it has been written (afterReply), so the adapter
	// receives the refusal, and the sequence it states, before the socket
	// closes; when that reply is never written, it stops anyway after
	// stopGrace.
	stop    context.CancelCauseFunc
	stopMu  sync.Mutex
	stopped error
	// late, under stopMu, is a failure of the decision still running when
	// the wire's refusal became the stop cause (noteLateFailure); the run's
	// final error names it after that cause (runFailure).
	late error
	// stopGrace bounds how long a recorded cause waits for its reply; zero
	// is defaultStopGrace.
	stopGrace time.Duration
	// ledger, when set, is the Flex ledger whose records and status are
	// delivered after the operator inbox's, in the same hold (flexLedger).
	ledger *flexLedger
	// identity, when set, is the check that what arrives over the socket is
	// from the configured adapter (adapterIdentity; ADR 0025, point 3).
	identity *adapterIdentity
}

// decisionRecorder is the part of the engine's journal.Recorder used to
// answer first and repeated inputs from the same log (ADR 0027 §4).
type decisionRecorder interface {
	Committed(string) (journal.Committed, bool)
	Failed() bool
	NoteSent(string, uint64)
	InputsRecordedBefore(string, func(event.Envelope) bool) uint64
}

// answer holds mu from admission through reply projection. If the committed
// group cannot be delivered, no later input may reach the reducer before
// the guard is poisoned (ADR 0027 §4, ADR 0030 §1).
func (g *wireGuard) answer(ctx context.Context, engine *replay.Engine, recorder decisionRecorder, input event.Envelope, inbox *operatorInbox, strategyVersion, configurationHash string) (_ event.Envelope, outErr error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	committed, sent, ok, err := g.committedLocked(ctx, engine, recorder, input, inbox)
	// For a concurrent wire refusal, keep the application error even when
	// the reply wraps it in the text of a committed refusal, or the
	// undeliverable group's poison when projection fails (ADR 0027, ADR
	// 0030 §1).
	defer func() {
		late := err
		if errors.Is(outErr, errUndeliverable) {
			late = outErr
		}
		g.noteLateFailure(late, recorder.Failed())
	}()
	if !ok {
		// Fail closed (docs/development.md principle 4): an envelope the
		// reducer rejects, a bound journal.Recorder itself enforces
		// (journal.RecordLimitError, journal.EmissionLimitError), a
		// non-contiguous sequence (replay.Engine.Apply), or a wireGuard
		// poisoned by an earlier abandoned decision or an undeliverable
		// committed group (replyLocked), all reach the adapter as a
		// protocol error (transport/server.go's decisionErrorCode maps any
		// non-nil error here to CodeDeciderFailed, absent a deadline of its
		// own). Nothing is fabricated in its place; an input applied but
		// not committed is refused with that error (committedLocked).
		return event.Envelope{}, err
	}
	return g.replyLocked(committed, input, sent, err, strategyVersion, configurationHash)
}

// committedLocked returns the committed group for input, applying input
// only when its ID was not committed before. The caller holds mu.
// An input sent again is the adapter asking for its committed
// reply, so it is never applied twice and never yields a second order (ADR
// 0027, section 4: durable means possibly sent), and no operator record is
// delivered before it. The lookup is under g because the recorder is not
// safe for concurrent use.
//
// With an operator inbox, its pending records are delivered first, in the
// same hold (operatorInbox), and input is recorded after them, at the
// sequence they leave; the group returned is input's as recorded, and the
// recorder notes beside it the sequence input was sent with
// (journal.Recorder.NoteSent), so a re-send is checked against that
// sequence (sentWith). An input not committed always gets an error. sent
// reports whether input carries a sequence the group can have been sent
// with (sentWith), decided here because that reads the recorder.
//
// The durable log must never miss a sequence, or Resume refuses it. So when
// input was not recorded and its sequence was spent (the engine's cursor
// moved during this call: the recorder refused input of its own, its record
// bound or its emission ceiling), or records were delivered first and so
// moved it, or a record could not be delivered, the run
// stops with the cause (stopWith), whether or not any record was delivered.
// A recording failure stops the run even if a valid prefix committed or
// the decision was cancelled (ADR 0027, "What counts as a clean stop").
// When records were delivered first, the error states the last sequence
// committed (transport.SequencedError).
//
// An envelope the identity check refuses (adapterIdentity; ADR 0025, point 3)
// also stops the run, with nothing recorded and no sequence spent. So does an
// event.ProcessingFailedError, whether the handler counted a report and
// then failed or refused a broker snapshot or reconciliation. The input is
// recorded and the adapter gets its failure first (docs/manual/engine.md).
func (g *wireGuard) committedLocked(ctx context.Context, engine *replay.Engine, recorder decisionRecorder, input event.Envelope, inbox *operatorInbox) (committed journal.Committed, sent, ok bool, err error) {
	if cause := g.failure(); cause != nil {
		return journal.Committed{}, false, false, cause
	}
	if g.poisoned != nil {
		return journal.Committed{}, false, false, g.poisoned
	}
	// Before the committed lookup, the operator inbox and the engine: an
	// envelope the configured adapter did not send gets no committed reply,
	// delivers no pending record and is never recorded, so the log holds only
	// what the engine applied. The run stops (ADR 0025, point 3).
	if g.identity != nil {
		if refusal := g.identity.check(input); refusal != nil {
			return journal.Committed{}, false, false, g.stopWith(refusal)
		}
	}
	if committed, ok = recorder.Committed(input.ID); ok {
		return committed, sentWith(recorder, committed, input.Sequence), true, nil
	}
	before, _ := engine.Next()
	at, err := g.applyLocked(ctx, engine, recorder, input, inbox)
	if cause := g.failure(); cause != nil {
		// Delivery failures already carry their reply. If the wire refused
		// a later frame during apply (ADR 0014), report only earlier
		// confirmed sequences on a recording failure (ADR 0027 §§4–5).
		// An input committed with incomplete decisions says so, as with no
		// stop armed. On any other failure after operator or Flex records,
		// an input committed (a committed refusal, a deadline passed after
		// the commit) states the sequence it was recorded at, since durable
		// means possibly sent (ADR 0027 §4); only here, since with no stop
		// armed such an input gets its reply instead. One not committed
		// states the operator or Flex sequence, as it does with no stop
		// armed.
		if err == nil {
			err = cause
		} else if failed := unconfirmed(err); failed != nil && !errors.As(err, new(*recordingFailed)) {
			err = failed
			if at != input.Sequence {
				err = &transport.SequencedError{Sequence: at - 1, Err: err}
			}
		} else if recorded, ok := recorder.Committed(input.ID); failed == nil && ok && recorder.Failed() && !errors.As(err, new(*transport.SequencedError)) {
			err = fmt.Errorf("engine: %s was recorded at sequence %d with incomplete decisions, so the run stops: %w", input.ID, recorded.Input.Sequence, err)
			if at != input.Sequence {
				err = &transport.SequencedError{Sequence: recorded.Input.Sequence, Err: err}
			}
		} else if failed == nil && at != input.Sequence && !errors.As(err, new(*transport.SequencedError)) {
			if recorded, ok := recorder.Committed(input.ID); ok {
				err = &transport.SequencedError{Sequence: recorded.Input.Sequence, Err: err}
			} else {
				err = deliveredThrough(err, at, input.ID)
			}
		}
		return journal.Committed{}, false, false, err
	}
	committed, ok = recorder.Committed(input.ID)
	// A backstop: a delivery taking the ID stops before the apply
	// (applyLocked), but only the input applied at this sequence can
	// supply its reply (ADR 0027 §4).
	mismatch := ok && !sameInput(committed.Input, input, committed.Input.Sequence == at)
	if ok && !mismatch && recorder.Failed() {
		err = fmt.Errorf("engine: %s was recorded at sequence %d with incomplete decisions, so the run stops: %w", input.ID, at, err)
		if at != input.Sequence {
			err = &transport.SequencedError{Sequence: at, Err: err}
		}
		return journal.Committed{}, false, false, g.stopWith(err)
	}
	if !recorder.Failed() && !mismatch {
		abandoned := g.poisoned != nil
		if failed := new(event.ProcessingFailedError); errors.As(err, &failed) {
			_ = g.stopWith(fmt.Errorf("engine: the run stops for a person to investigate (docs/manual/engine.md): %w", err))
		}
		if abandoned {
			return journal.Committed{}, false, false, err
		}
		if ok {
			recorder.NoteSent(input.ID, input.Sequence)
			committed.Sent = input.Sequence
			return committed, true, true, err
		}
	}
	if err == nil {
		err = fmt.Errorf("engine: input %s was applied but not committed, so it has no reply", input.ID)
	}
	// Spent means this exchange moved the cursor. A sequence the engine
	// refused as non-contiguous (a duplicated or stale one) leaves it where
	// it was and spends nothing, so that refusal alone never stops the run.
	if next, _ := engine.Next(); recorder.Failed() || mismatch || next > before || at != input.Sequence {
		if failed := unconfirmed(err); failed != nil {
			err = g.stopWith(failed)
			if at != input.Sequence {
				err = &transport.SequencedError{Sequence: at - 1, Err: err}
			}
		} else {
			err = g.stopWith(fmt.Errorf("%w (%s was given sequence %d and not recorded; the run stops, so its log ends at sequence %d)", err, input.ID, at, at-1))
			if at != input.Sequence {
				err = deliveredThrough(err, at, input.ID)
			}
		}
	}
	return journal.Committed{}, false, false, err
}

// defaultStopGrace is how long a recorded cause waits for the reply
// stating it before the run stops anyway. A reply over the local socket is
// written in well under it.
const defaultStopGrace = 2 * time.Second

// stopWith refuses later decisions and arms the stop for a failed decision
// (ADR 0027). The caller still needs the decision's own error for its reply.
func (g *wireGuard) stopWith(cause error) error {
	g.stopMu.Lock()
	defer g.stopMu.Unlock()
	g.armStopLocked(cause)
	return cause
}

// errRefusedDuringDecision marks a refusal that arrived while an abandoned
// decision still held mu. That decision may yet fail to record or commit
// incomplete decisions, so the error directs the operator to the stop
// sentence first and forbids resuming this run (docs/manual/restart.md,
// "The stop sentence" and ADR 0027).
var errRefusedDuringDecision = errors.New("engine: the wire refused a frame while an abandoned decision was still running, so this engine's state can no longer be vouched for; follow the stop sentence (docs/manual/restart.md) first, check the log and every order at IBKR, and never resume this run")

// beforeRefusal records a repeated key without waiting for a decision
// still holding mu (ADR 0014). An earlier abandonment takes precedence, and
// a decision still running turns the cause into errRefusedDuringDecision:
// fail closed rather than let a later failure of it go unreported.
func (g *wireGuard) beforeRefusal(refusal error) {
	if g.mu.TryLock() {
		// Same lock order as applyLocked and close: mu, then stopMu.
		defer g.mu.Unlock()
	} else {
		refusal = fmt.Errorf("%w: %w", errRefusedDuringDecision, refusal)
	}
	g.stopMu.Lock()
	defer g.stopMu.Unlock()
	if g.poisoned != nil {
		refusal = g.poisoned
	}
	g.armStopLocked(refusal)
}

// armStopLocked bounds the wait for a reply that may block or never be
// attempted after a timeout (ADR 0014). Under stopMu only the first cause
// starts the timer and leads the run's error (runFailure).
func (g *wireGuard) armStopLocked(cause error) {
	if g.stopped != nil {
		return
	}
	g.stopped = cause
	if g.stop != nil {
		grace := g.stopGrace
		if grace <= 0 {
			grace = defaultStopGrace
		}
		time.AfterFunc(grace, func() { g.stop(cause) })
	}
}

// afterReply stops the run after the reply write (ADR 0025, point 3).
func (g *wireGuard) afterReply(refusal error) {
	if refusal != nil {
		g.beforeRefusal(refusal)
	}
	if cause := g.failure(); cause != nil && g.stop != nil {
		g.stop(cause)
	}
}

// isStopped reports whether the run has a stop cause (stopWith), so the
// transport ends the connection once the reply stating it is written,
// rather than reading another input (ADR 0025, point 3).
func (g *wireGuard) isStopped() bool { return g.failure() != nil }

// deliveredThrough is cause for an exchange that recorded operator records
// up to the sequence before at and then did not record the adapter's input
// inputID; it states that sequence (transport.ProtocolError.Sequence).
func deliveredThrough(cause error, at uint64, inputID string) error {
	return &transport.SequencedError{
		Sequence: at - 1,
		Err:      fmt.Errorf("%w (operator or Flex inputs were recorded through sequence %d, so %s was not recorded)", cause, at-1, inputID),
	}
}

// recordingFailed is cause for an exchange in which a record could not be
// made durable (journal.DurabilityError). Such a record may have been
// written completely before its flush failed, so recovery may or may not
// find it (ADR 0027 §§4-5): its text says only that recording failed, that
// the run stops and to recover the log to see where it ends, and names no
// sequence and promises no delivery (docs/manual/engine.md, "What can go
// wrong, and what the program does then"). The chain it wraps is kept for
// errors.As.
type recordingFailed struct {
	err error
}

func (e *recordingFailed) Error() string {
	return "engine: recording failed, so the run stops; recover the log to see where it ends: " + withoutWrappers(e.err)
}

func (e *recordingFailed) Unwrap() error { return e.err }

// namedRecording is the failure to record the operator record or Flex input
// that what names, around its journal.DurabilityError. withoutWrappers keeps
// what, so the text says which record it was, and drops the rest. Invariant:
// the text keeps the record's identity but claims no sequence and no
// delivery outcome, since the record may or may not be in the log (ADR 0027
// §§4-5).
type namedRecording struct {
	what string
	err  error
}

func (e *namedRecording) Error() string {
	return "engine: " + e.what + " could not be recorded: " + e.err.Error()
}

func (e *namedRecording) Unwrap() error { return e.err }

// withoutWrappers is err's text without the wrappers around its
// journal.DurabilityError, which name the sequence the record was given or
// what delivery follows; every cause beside it keeps its full text. The
// operator record or Flex input a namedRecording names stays named.
func withoutWrappers(err error) string {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var parts []string
		for _, part := range joined.Unwrap() {
			parts = append(parts, withoutWrappers(part))
		}
		return strings.Join(parts, "; ")
	}
	if named := new(namedRecording); errors.As(err, &named) {
		return named.what + ": " + withoutWrappers(named.err)
	}
	// err wraps its first DurabilityError, rather than being it, when the
	// error it wraps holds that same one.
	var first, below *journal.DurabilityError
	if inner := errors.Unwrap(err); errors.As(err, &first) && errors.As(inner, &below) && below == first {
		return withoutWrappers(inner)
	}
	return err.Error()
}

// unconfirmed is recordingFailed for cause when cause holds a
// journal.DurabilityError, and nil otherwise.
func unconfirmed(cause error) error {
	if !errors.As(cause, new(*journal.DurabilityError)) {
		return nil
	}
	return &recordingFailed{err: cause}
}

// sentWith reports whether sequence is one the input committed as committed
// can have been sent with: the sequence it was recorded at, or the one the
// recorder noted it was sent with. A group recovered from the log has no
// sent sequence noted, and the log records no boundary between exchanges,
// so for it any sequence from the first of the operator inputs recorded
// immediately before it is accepted (journal.Recorder.InputsRecordedBefore):
// an operator input stands at each of those sequences, so no other input
// can have been sent with one, and the adapter's waiting input after a
// restart carries one of them.
func sentWith(recorder decisionRecorder, committed journal.Committed, sequence uint64) bool {
	recorded := committed.Input.Sequence
	switch {
	case sequence == recorded:
		return true
	case committed.Sent != 0:
		return sequence == committed.Sent
	default:
		moved := recorder.InputsRecordedBefore(committed.Input.ID, func(e event.Envelope) bool {
			return e.Source == operator.Source || e.Source == event.FlexSource
		})
		return sequence < recorded && sequence >= recorded-moved
	}
}

// applyLocked delivers the inbox's pending records, if any, and applies
// input through engine after them; g must be held for the call's whole
// duration (see wireGuard's own doc comment). It permanently poisons g the
// moment ctx is found to have been cancelled once engine.Apply returns, and
// when a record could not be delivered. It returns the sequence input was
// applied at.
//
// A record delivered first that took input's ID stops the run before input
// is applied, so nothing more is recorded under that ID: the log holds one
// group per input ID (ADR 0027, amendment "re-delivery on request"). Resume does not check this, and
// shadow replay stops at a second group under an ID, so nothing may write
// one; the inbox and the Flex ledger refuse a record whose ID is already
// held the same way. The error states the last sequence committed.
func (g *wireGuard) applyLocked(ctx context.Context, engine *replay.Engine, recorder decisionRecorder, input event.Envelope, inbox *operatorInbox) (uint64, error) {
	sent := input.Sequence
	// The engine's cursor is read before any delivery: engine.Apply moves
	// it past a record whose handler ran even when recording that record
	// failed, so a cursor read after a failed delivery overstates the log.
	before, hasBefore := engine.Next()
	stopDelivery := func(sequence uint64, failed error) (uint64, error) {
		// Even a failed delivery may have committed an input. Report
		// the last committed sequence and keep both causes (ADR 0027).
		// When nothing was confirmed the refusal carries no sequence. A
		// record that could not be made durable may or may not be in the
		// log, so its text says only that recording failed (unconfirmed).
		cause := errors.Join(failed, ctx.Err())
		recording := unconfirmed(cause)
		switch {
		case recording != nil && sequence != sent:
			cause = &transport.SequencedError{Sequence: sequence - 1, Err: recording}
		case recording != nil:
			cause = recording
		case sequence != sent:
			cause = deliveredThrough(cause, sequence, input.ID)
		case !hasBefore:
		default:
			cause = fmt.Errorf("%w (nothing was recorded in this exchange, so the log ends at sequence %d)", cause, before-1)
		}
		return sequence, g.stopWith(cause)
	}
	if inbox != nil {
		sequence, failed := inbox.deliver(ctx, engine, input)
		if failed != nil {
			return stopDelivery(sequence, failed)
		}
		input.Sequence = sequence
	}
	if g.ledger != nil {
		sequence, failed := g.ledger.deliver(ctx, engine, input)
		if failed != nil {
			return stopDelivery(sequence, failed)
		}
		input.Sequence = sequence
	}
	if taken, ok := recorder.Committed(input.ID); ok {
		return stopDelivery(input.Sequence, fmt.Errorf("engine: a record delivered before %s took its ID at sequence %d, so it is not applied and the run stops", input.ID, taken.Input.Sequence))
	}
	_, err := engine.Apply(ctx, input)
	if ctxErr := ctx.Err(); ctxErr != nil {
		g.stopMu.Lock()
		g.poisoned = fmt.Errorf("engine: this decision's deadline passed while it was still running against the reducer, so the wire had already abandoned it; this engine's state can no longer be vouched for; follow the stop sentence (docs/manual/restart.md) first, check the log and every order at IBKR, and never resume this run; no further decisions will be made: %w", ctxErr)
		g.stopMu.Unlock()
		if err != nil {
			return input.Sequence, fmt.Errorf("%w; applying it returned: %w", g.poisoned, err)
		}
		return input.Sequence, g.poisoned
	}
	return input.Sequence, err
}

// errRunEnded refuses a decision that reaches the guard after close.
var errRunEnded = errors.New("engine: the run has ended, so this input is not applied")

// close blocks until no call to answer is in progress, then refuses every
// later one. Call it once transport.Server.ServeContext has returned and
// before reading anything engine.Apply (and so answer) may have written to:
// transport abandons a decision at shutdown without waiting for it (see
// wireGuard's own doc comment), so one could otherwise reach the recorder
// after the journal is composed, and after the durable log is marked as
// stopped, which nothing may follow (ADR 0027, amended 2026-12-15).
//
// The wait is mu itself, which answer holds for its whole call, so it
// covers a call that has taken mu but not yet reached the reducer, and no
// call has to register with a counter before the wait begins.
func (g *wireGuard) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopMu.Lock()
	defer g.stopMu.Unlock()
	if g.poisoned == nil {
		g.poisoned = errRunEnded
	}
}

// failure is the cause the run stops with (stopWith), or nil. It takes
// stopMu, not mu, so a reply written while a decision still holds mu is not
// held up behind it.
func (g *wireGuard) failure() error {
	g.stopMu.Lock()
	defer g.stopMu.Unlock()
	return g.stopped
}

// noteLateFailure keeps the first failure of a decision that was still
// running when the wire refused a frame, so the run's final error reports it
// too. That refusal's cause is errRefusedDuringDecision, or the poisoned
// cause when the decision's engine.Apply had already returned past its
// deadline (beforeRefusal). err is kept unless its text is that cause's or
// the poisoned cause's alone, which would only repeat it; text, not
// identity, since a stop of the decision's own can wrap the poisoned cause
// in words of its own. An undeliverable group's poison (replyLocked) is
// kept: it is set after the refusal became the cause, so it repeats
// nothing. A recording failure (recording) is worded as one, and one whose
// records could not be made durable takes the ordinary path's form
// (unconfirmed), naming no sequence (ADR 0027 §§4-5). It never replaces the
// stop cause or arms a stop: the first cause alone decides both, and the
// recovery it directs: the stop sentence first, never a resume
// (docs/manual/restart.md, "The stop sentence"; ADR 0027). Call it holding
// mu: every other stop is armed holding mu, so a stop cause set during this
// decision can only be the wire's refusal.
func (g *wireGuard) noteLateFailure(err error, recording bool) {
	g.stopMu.Lock()
	defer g.stopMu.Unlock()
	if g.late != nil || err == nil || g.stopped == nil {
		return
	}
	poisoned := ""
	if g.poisoned != nil {
		poisoned = g.poisoned.Error()
	}
	refused := errors.Is(g.stopped, errRefusedDuringDecision) || g.stopped.Error() == poisoned
	if !refused || err.Error() == g.stopped.Error() || (err.Error() == poisoned && !errors.Is(err, errUndeliverable)) {
		return
	}
	switch durable := unconfirmed(err); {
	case durable != nil:
		g.late = fmt.Errorf("engine: the decision still running then failed to record: %w", durable)
	case recording:
		g.late = fmt.Errorf("engine: the decision still running then failed to record: %w", err)
	default:
		g.late = fmt.Errorf("engine: the decision still running then failed: %w", err)
	}
}

// runFailure is the error the run ends with once close has returned: the
// stop cause (failure), first, joined by a failure of the decision that
// was still running when that cause was the wire's refusal
// (noteLateFailure; docs/manual/engine.md, "What can go wrong, and what the
// program does then").
func (g *wireGuard) runFailure() error {
	g.stopMu.Lock()
	defer g.stopMu.Unlock()
	if g.stopped == nil || g.late == nil {
		return g.stopped
	}
	return errors.Join(g.stopped, g.late)
}

// newDecider composes engine — a *replay.Engine already wrapping a
// journal.Recorder around the configured strategy's handler (see run) — into a
// transport.Decider, guarded by guard (see wireGuard).
//
// # Decision 1: a Decider returns one envelope; a handler returns many
//
// transport.Decider is func(ctx, bar) (event.Envelope, error): the wire
// protocol carries exactly one reply per request (transport/protocol.go's
// own doc comment: "A reply is one JSON-encoded [Response] followed by a
// newline. Requests are answered in order on a connection, so a connection
// is a strictly sequential request/response channel"), a shape ADR 0014
// measured and adopted after comparing it against gRPC. A strategy
// implements replay.Handler, whose own doc comment says a handler "returns
// the decision envelopes it emits, in emission order" and "that emits
// nothing returns (nil, nil); this is valid, not an error" — zero or more
// decisions per input, never exactly one: one session's close routinely
// produces several, in a fixed order (the targets decided, then each planned
// order and the limits' answer to it).
//
// Two ways to close that gap were considered.
//
// Changing transport.Decider to return []event.Envelope was rejected here.
// It would touch transport/protocol.go's Response shape, transport/client.go's
// Client.Decide, its callers and the whole of transport/transport_test.go —
// the wire shape ADR 0014 actually measured round-trip latency for — to solve
// a problem this composition can avoid creating in the first place: nothing
// about the newline-delimited frame format needs to change for one reply to
// carry several decisions.
//
// So this Decider returns exactly one envelope, of Type decisionsEventType,
// whose Payload is decisionsPayload. Only committedReply hides the extra
// account state and restores the original wire numbering (ADR 0030 §1).
// The outer sequence remains the recorded input's. Every other decision,
// including a change of engine state, stays in order. This command makes
// no choice about which decision matters to an order (.golangci.yml,
// cmd-is-composition-only). A quiet input has an empty list, never a
// fabricated envelope pretending to be one of the strategy's own domain
// events, which is exactly the kind of default docs/development.md's
// principle 4 ("Fail closed on unknown schemas, missing sequences, stale
// data, or uncertain brokerage state") rules out generally.
//
// transport.Client.exchange already treats this outer envelope exactly like
// any other reply: it checks the single reply's CausationID against the bar
// it sent (transport/client.go), which this envelope carries (see
// bundleDecisions), so the existing client-side machinery needs no change
// either.
//
// The journal this command writes is unaffected by this choice either way:
// journal.Recorder records each decision as its own stamped record
// unconditionally, independent of how this Decider chooses to answer the
// wire.
//
// # Decision 1, continued: the input stream must be routed through
// replay.Engine, not journal.Recorder alone
//
// journal.Recorder.Apply performs no sequence-contiguity check of its own —
// nothing does, unless something wraps it in a replay.Engine, whose Apply
// (and Run, built on it) is where that check actually lives. Calling
// journal.Recorder.Apply directly, as an earlier version of this command
// did, let a duplicated or gapped input reach the handler and be journalled
// as though it were a well-formed stream: a journal that could then fail
// its own replay, in the one artefact this project treats as evidence.
//
// The fix is not a second contiguity check written here: replay.Engine.Apply
// already enforces it — a missing, duplicated, or reordered input fails
// closed there, by Apply's own doc comment, the same way Run already
// enforced it for a whole batch handed to it at once — so this composition
// inherits the one existing implementation of the rule rather than
// restating it. engine, the parameter here, IS that Engine, constructed
// once in run and reused for every call this Decider ever makes, so its own
// persisted cursor spans the whole run, across as many separate connections
// as arrive at it (decision 3, run's own doc comment).
//
// # Decision 4: only one active executor, and what protects the handler
// even when that holds
//
// docs/architecture.md's safety invariants require that "Only one active
// executor may submit orders." transport.Server, unchanged, accepts more
// than one connection and would invoke a shared Decider concurrently for
// each — Serve spawns one goroutine per accepted connection. The fix for
// that is not inside this Decider at all: a Decider carries no connection
// identity (it is called once per REQUEST, not once per connection), so it
// cannot itself tell "a second call from the same connection I'm already
// serving" apart from "a call from a genuinely different connection". That
// distinction belongs to whatever sees a connection as a connection, which
// is transport.Server alone — so run configures
// transport.ServerConfig.MaxConnections: 1 (a new, additive field: zero
// keeps every existing caller's unlimited behaviour, and Server refuses a
// connection beyond the bound at accept time, before it ever reaches a
// Decider, while continuing to serve whichever connection it already has).
// That is an argued transport change, not a workaround: docs/architecture.md
// already says the single-active-executor requirement exists, and nothing
// before this let the transport layer enforce even the narrow slice of it
// this composition needs (excluding a second connection outright; the
// broader executor-election and fencing policy ADR 0014's access-control
// amendment describes remains, in its own words, "a prerequisite of
// paper/live order submission, together with its existing reconciliation
// and readiness gates" — not attempted here).
//
// MaxConnections: 1 is necessary and NOT sufficient on its own, which is
// exactly wireGuard's other job. Excluding a second CONNECTION does not
// exclude a second, overlapping GOROUTINE from the SAME connection: transport
// abandoning a decision by deadline (or this process's own shutdown doing
// the same) does not stop that decision's goroutine, and the connection
// that sent it — per ADR 0014's own documented behaviour, "the session
// survives" — may send its next bar immediately after, starting a second
// call to this Decider while the first is still running. wireGuard's mu
// serialises exactly that case: targetweight.Handler holds mutable state
// with no lock of its own, and two overlapping calls into it, whatever connection or
// goroutine either one came from, would race that state — memory corruption
// in the component that decides real positions, not a mere correctness
// nicety.
func newDecider(guard *wireGuard, engine *replay.Engine, recorder decisionRecorder, strategyVersion, configurationHash string, inbox *operatorInbox) transport.Decider {
	return func(ctx context.Context, input event.Envelope) (event.Envelope, error) {
		return guard.answer(ctx, engine, recorder, input, inbox, strategyVersion, configurationHash)
	}
}

// replyLocked projects a first or repeated reply while answer holds mu
// (ADR 0027 §4, ADR 0030 §1). Only an undeliverable group poisons the
// guard: one whose decisions cannot be numbered for the wire or whose reply
// cannot be encoded (errUndeliverable). A conflict or a committed refusal
// affects that input alone.
func (g *wireGuard) replyLocked(committed journal.Committed, input event.Envelope, sent bool, err error, strategyVersion, configurationHash string) (event.Envelope, error) {
	reply, replyErr := committedReply(committed, input, sent, strategyVersion, configurationHash)
	if errors.Is(replyErr, errUndeliverable) {
		return event.Envelope{}, g.poisonLocked(fmt.Errorf("engine: the decisions committed for input %s cannot be turned into a reply, so no further decisions will be made: %w", input.ID, replyErr))
	}
	if replyErr != nil && err != nil && committed.Refusal != "" {
		// The first answer to a refused input: the committed refusal's
		// text, which a later re-delivery repeats, unwrapping to the
		// error the reducer returned.
		replyErr = &refusalError{text: committed.Refusal, err: err}
	}
	if replyErr != nil && committed.Refusal != "" && committed.Input.Sequence != input.Sequence && sameInput(committed.Input, input, sent) {
		// Operator inputs were recorded first, so the refusal states
		// where the input was recorded, in the reply's Sequence
		// (transport.SequencedError), and the adapter continues from it
		// (the wire contract, engine.go).
		replyErr = &transport.SequencedError{
			Sequence: committed.Input.Sequence,
			Err:      fmt.Errorf("%w (operator inputs were recorded first, so %s was applied at sequence %d)", replyErr, input.ID, committed.Input.Sequence),
		}
	}
	return reply, replyErr
}

// poisonLocked refuses later inputs without replacing an earlier cause.
// The caller holds mu and acquires stopMu second, as in applyLocked.
func (g *wireGuard) poisonLocked(cause error) error {
	g.stopMu.Lock()
	defer g.stopMu.Unlock()
	if g.poisoned == nil {
		g.poisoned = cause
	}
	return cause
}

// errUndeliverable marks a committed group whose decisions cannot be turned
// into a reply: they break the projection a reply needs (ADR 0030 §1), a
// decision numbered at or below the account states before it or an account
// state that is not last, or the reply cannot be encoded (bundleDecisions).
var errUndeliverable = errors.New("its decisions cannot be put on the wire")

// refusalError is a committed refusal answered for the first time.
type refusalError struct {
	text string
	err  error
}

func (e *refusalError) Error() string { return e.text }

func (e *refusalError) Unwrap() error { return e.err }

// committedReply is the one reply an input ever gets: built from the group
// committed for it, so the first answer and every answer served again are
// the same bytes, before a restart or after one (ADR 0027, sections 4 and
// 6). An input ID names one input: a different input sent under a
// committed input's ID is refused, never answered with the other's reply.
// sent reports whether input carries a sequence the committed input can
// have been sent with (sentWith).
func committedReply(committed journal.Committed, input event.Envelope, sent bool, strategyVersion, configurationHash string) (event.Envelope, error) {
	if !sameInput(committed.Input, input, sent) {
		return event.Envelope{}, fmt.Errorf("engine: input %s was committed with different content; an input ID names one input, so this one is refused and nothing is recorded", input.ID)
	}
	if committed.Refusal != "" {
		return event.Envelope{}, errors.New(committed.Refusal)
	}
	decisions := committed.Decisions
	if committed.WritesAccountState {
		// The current state's slot follows every survivor. Only earlier
		// groups shifted their numbers, even on redelivery (ADR 0030 §1).
		decisions = make([]event.Envelope, 0, len(committed.Decisions))
		for i, d := range committed.Decisions {
			if d.Sequence <= committed.AccountStatesBefore {
				return event.Envelope{}, fmt.Errorf("engine: input %s has decision sequence %d after %d earlier account states: %w", input.ID, d.Sequence, committed.AccountStatesBefore, errUndeliverable)
			}
			if d.Type == event.AccountStateEventType {
				if i != len(committed.Decisions)-1 {
					return event.Envelope{}, fmt.Errorf("engine: account state at decision sequence %d is not last for input %s: %w", d.Sequence, input.ID, errUndeliverable)
				}
				continue
			}
			d.Sequence -= committed.AccountStatesBefore
			decisions = append(decisions, d)
		}
	}
	return bundleDecisions(committed.Input, decisions, strategyVersion, configurationHash)
}

// sameInput reports whether input is the input committed. The engine
// records operator inputs before an adapter's input and so records it at a
// later sequence than the one it was sent with (operatorInbox). Sent again,
// it carries a sequence it can have been sent with (sent, from sentWith),
// and every other field must match; any other sequence is another input.
func sameInput(committed, input event.Envelope, sent bool) bool {
	if !sent {
		return false
	}
	input.Sequence = committed.Sequence
	return bytes.Equal(event.CanonicalEnvelopeBytes(committed), event.CanonicalEnvelopeBytes(input))
}

// bundleDecisions builds the wire envelope newDecider returns for one
// accepted input.
func bundleDecisions(input event.Envelope, decisions []event.Envelope, strategyVersion, configurationHash string) (event.Envelope, error) {
	// Normalised to a non-nil, possibly-empty slice before marshalling: Go's
	// encoding/json writes a nil slice as `null`, and decisionsPayload's own
	// doc comment states why that must never reach the wire for "the
	// reducer decided nothing" (this is not a rule about internal/ or
	// domain events; it is what happens when json.Marshal([]T(nil)) is
	// asked to render a nil slice, so no citation applies beyond that fact).
	if decisions == nil {
		decisions = []event.Envelope{}
	}
	payload, err := json.Marshal(decisionsPayload{Decisions: decisions})
	if err != nil {
		// A committed group whose reply cannot be encoded is as
		// undeliverable as one that cannot be numbered: its decisions are
		// durable, so possibly sent, and must stop further decisions (ADR
		// 0027 §4; docs/development.md principle 4).
		return event.Envelope{}, fmt.Errorf("engine: encode the decisions payload for %s: %w: %w", input.ID, errUndeliverable, err)
	}
	return event.Envelope{
		ID:              "decisions:" + input.ID,
		Type:            decisionsEventType,
		SchemaVersion:   decisionsSchemaVersion,
		EnvelopeVersion: event.CurrentEnvelopeVersion,
		EventTime:       input.EventTime,
		// The input's, never the wall clock, so the reply served again is
		// the reply first served.
		RecordedAt:        input.RecordedAt,
		Sequence:          input.Sequence,
		CorrelationID:     input.CorrelationID,
		CausationID:       input.ID,
		Source:            sourceEngine,
		StrategyVersion:   strategyVersion,
		ConfigurationHash: configurationHash,
		PayloadHash:       event.HashPayload(payload),
		Payload:           payload,
	}, nil
}
