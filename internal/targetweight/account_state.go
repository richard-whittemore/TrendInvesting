package targetweight

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// StateHandler supplies the run's real Apply, approval guard and decision
// identity (ADRs 0026, 0027 and 0030 §1). A decorator must forward arming.
type StateHandler interface {
	replay.Handler
	AwaitApproval()
	awaitingApproval() bool
	stamp(id, eventType string, version uint32, at time.Time, in event.Envelope, payload interface{ Validate() error }) (event.Envelope, error)
}

// awaitingApproval reports whether this run requires approval, even after
// the handler accepts it (ADR 0027, amended 2026-10-17).
func (h *Handler) awaitingApproval() bool { return h.awaiting }

// StateResult gives the builder the completed outer Apply result before
// recorder stamping (ADR 0030 §§1–3). Treat envelopes and decisions as
// read-only. ApprovalDisposition is set only for the first state. On the
// first state the writer owns the start and both approval references; on a
// later state the builder states the standing's approval reference.
type StateResult struct {
	Opening, Input      event.Envelope
	Decisions           []event.Envelope
	Err                 error
	ApprovalDisposition string
}

type stateWriter struct {
	inner   StateHandler
	build   func(StateResult) (event.AccountStatePayload, error)
	opening event.Envelope
	// unaccepted records an unusable start even if the writer cannot
	// build or stamp its state (ADR 0030 §2).
	unaccepted bool
}

// WithAccountState opts one run into account state recording (ADR 0030 §§1–3).
// Supply a fresh deterministic builder for this strategy on every run and
// replay. Pass the returned handler directly to the durable recorder.
func WithAccountState(inner StateHandler, build func(StateResult) (event.AccountStatePayload, error)) *stateWriter {
	return &stateWriter{inner: inner, build: build}
}

// WritesAccountState declares the recorder contract before the first input (ADR 0030 §1).
func (*stateWriter) WritesAccountState() {}

// AwaitApproval arms the real handler before configuration (ADR 0027, amended 2026-10-17).
func (w *stateWriter) AwaitApproval() {
	w.inner.AwaitApproval()
}

// Apply concludes a completed group after the handler has classified it
// (ADR 0030 §§1, 3). Leave the original prefix and both causes for the
// recorder if construction fails. Only the recorder can commit the group.
// An unaccepted start, a processing failure at input 2 or a refusal that
// stops the run at input 2 leaves no usable starting state (ADR 0030 §2).
// The writer refuses every later input before the handler applies it and
// emits no state, which stops the recorder before commit (ADR 0030 §1).
func (w *stateWriter) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	if w.unaccepted {
		return nil, fmt.Errorf("targetweight: input %s at sequence %d follows a start marked required-approval-not-accepted, so this run has no usable starting state and decides nothing (ADR 0030 §2)", in.ID, in.Sequence)
	}
	out, applyErr := w.inner.Apply(ctx, in)
	if in.Sequence == 1 && in.Type == event.TargetWeightConfigurationEventType {
		w.opening = in
		return out, applyErr
	}
	var failed *event.ProcessingFailedError
	if applyErr != nil && (errors.As(applyErr, &failed) || event.RefusalStopsRun(in.Type)) {
		if in.Sequence == 2 {
			w.unaccepted = true
		}
		return out, applyErr
	}
	result := StateResult{Opening: w.opening, Input: in, Decisions: out, Err: applyErr}
	var start *event.StateStart
	if in.Sequence == 2 {
		start = &event.StateStart{ConfigurationInputID: w.opening.ID, ApprovalDisposition: "dry"}
		switch {
		case in.Type == event.OperatorRunApprovedEventType && applyErr == nil:
			start.ApprovalDisposition = "accepted"
			start.AcceptedApprovalID = new(in.ID)
		case w.inner.awaitingApproval(), in.Type == event.OperatorRunApprovedEventType:
			// A refused approval is never a usable dry start, armed or not
			// (ADR 0030 §2).
			start.ApprovalDisposition = "required-approval-not-accepted"
		}
		result.ApprovalDisposition = start.ApprovalDisposition
		w.unaccepted = start.ApprovalDisposition == "required-approval-not-accepted"
	}
	p, err := w.build(result)
	if err != nil {
		return out, stateConstructionError(applyErr, fmt.Errorf("targetweight: build account state for %s: %w", in.ID, err))
	}
	p.Start = start
	if p.Start != nil && len(p.Standing) == 1 {
		p.Standing[0].AcceptedApprovalID = p.Start.AcceptedApprovalID
	}
	state, err := w.inner.stamp(fmt.Sprintf("account-state:%d", in.Sequence), event.AccountStateEventType, event.AccountStateSchemaVersion, in.EventTime, in, p)
	if err != nil {
		return out, stateConstructionError(applyErr, err)
	}
	return append(out, state), applyErr
}

// Only the handler can report a processing failure that exempts a group
// from state (ADR 0030 §§1, 3). A builder or stamp error keeps its text
// without that classification.
func stateConstructionError(applyErr, cause error) error {
	return errors.Join(applyErr, hideProcessingFailure(cause))
}

// hideProcessingFailure returns err unchanged unless its chain holds a
// ProcessingFailedError, a typed nil included (ADR 0030 §3). Each failure
// and each wrapper on a path to it keeps its text but loses its identity
// and type. errors.Is and errors.As still reach causes off those paths,
// including the failure's own cause if it wraps no further failure.
func hideProcessingFailure(err error) error {
	var failed *event.ProcessingFailedError
	if err == nil || !errors.As(err, &failed) {
		return err
	}
	// Each error's own unwrap method is read, not its chain, so the walk
	// visits every node.
	var next []error
	var node any = err
	switch e := node.(type) {
	case interface{ Unwrap() []error }:
		next = e.Unwrap()
	case interface{ Unwrap() error }:
		next = []error{e.Unwrap()}
	}
	hidden := &failureHidden{text: err.Error()}
	for _, c := range next {
		if c = hideProcessingFailure(c); c != nil {
			hidden.causes = append(hidden.causes, c)
		}
	}
	return hidden
}

// failureHidden is a construction error with any processing-failure
// classification removed from its chain.
type failureHidden struct {
	text   string
	causes []error
}

func (e *failureHidden) Error() string   { return e.text }
func (e *failureHidden) Unwrap() []error { return e.causes }
