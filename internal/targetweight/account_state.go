package targetweight

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// StateHandler supplies the run's real Apply, approval guard and decision
// identity (ADRs 0026, 0027 and 0030 §1). Every decorator must forward
// arming and apply each input exactly once, only to the bound handler,
// with the writer's context unchanged. Losing its evidence makes the
// builder refuse an accepted opening. The writer cannot detect an extra
// call to another handler under a separate context.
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
	// Only the writer supplies evidence of which handlers accepted an
	// approval or applied or refused a lifecycle report or clearance.
	// A nil error alone cannot prove the bound handler applied the input.
	// The evidence expires when the writer returns (ADR 0030 §1).
	evidence *acceptance
}

// acceptance is the evidence slot the writer hands the inner Apply for one
// call. It lives only in memory and only for that call: the writer makes a
// new one each call and ends it on every return, so a saved result or
// context proves nothing afterwards, and a replay through a fresh handler
// and writer fills it again (ADR 0030 §§1, 4). Only Handler.Apply writes
// it: no code outside this package can name acceptanceKey. A run applies
// one input at a time, so the slot is single-threaded by contract and has
// no mutex.
type acceptance struct {
	by      []*Handler
	reports []appliedInput
	ended   bool
}

type appliedInput struct {
	handler       *Handler
	id, typ, hash string
	schema        uint32
	refused       bool
}

func (ev *acceptance) proves(h *Handler, in event.Envelope) bool {
	return ev.provesReport(h, in, false)
}

// provesReport binds one outcome to the handler and the bytes it received.
// A decorator can substitute bytes without updating the hash (ADR 0030 §1).
func (ev *acceptance) provesReport(h *Handler, in event.Envelope, refused bool) bool {
	return ev != nil && !ev.ended && len(ev.reports) == 1 &&
		ev.reports[0] == (appliedInput{h, in.ID, in.Type, in.PayloadHash, in.SchemaVersion, refused}) &&
		in.PayloadHash == event.HashPayload(in.Payload)
}

// noteReport preserves the input identity without decoding refused fields
// or relying on times the handler need not retain (ADR 0030 §§1–2).
func noteReport(ctx context.Context, h *Handler, in event.Envelope, refused bool) {
	if ctx == nil || (in.Type != event.OrderLifecycleEventType && in.Type != event.RebalanceClearedEventType) {
		return
	}
	if ev, ok := ctx.Value(acceptanceKey{}).(*acceptance); ok {
		ev.reports = append(ev.reports, appliedInput{h, in.ID, in.Type, event.HashPayload(in.Payload), in.SchemaVersion, refused})
	}
}

// only reports whether h alone accepted an approval in the writer call ev
// records, while that call runs (ADR 0030 §1). A nil or ended slot proves
// nothing.
func (ev *acceptance) only(h *Handler) bool {
	return ev != nil && !ev.ended && len(ev.by) == 1 && ev.by[0] == h
}

// acceptanceKey is the context key of the writer's evidence slot.
type acceptanceKey struct{}

// noteAcceptance records h in ctx's evidence slot, if ctx carries one.
// Handler.Apply calls it only on a successful transition to approved: a nil
// error with h.approved going from false to true (ADR 0030 §§1–2).
func noteAcceptance(ctx context.Context, h *Handler) {
	if ctx == nil {
		return
	}
	if ev, ok := ctx.Value(acceptanceKey{}).(*acceptance); ok {
		ev.by = append(ev.by, h)
	}
}

type stateWriter struct {
	inner   StateHandler
	build   func(StateResult) (event.AccountStatePayload, error)
	opening event.Envelope
	// noUsableStart stays set if input 2 leaves the run without a usable
	// starting state (ADR 0030 §§2–3). The start was unaccepted, the writer
	// could not build or stamp the first state for a dry or accepted start,
	// or input 2 caused a processing failure or run-stopping refusal.
	noUsableStart bool
}

// WithAccountState builds a handler that emits account state (ADR 0030 §§1–3).
// Supply a fresh deterministic builder for this strategy on every run and
// replay. Pass the returned handler directly to NewAccountStateRecorder.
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
// At input 2, an unaccepted start, a processing failure, a refusal
// that stops the run or a failure to build or stamp the first state
// leaves the run without a usable starting state (ADR 0030 §§2–3).
// The writer refuses every later input before the handler applies it and
// emits no state, which stops the recorder before commit (ADR 0030 §1).
func (w *stateWriter) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	if w.noUsableStart {
		return nil, fmt.Errorf("targetweight: input %s at sequence %d follows a start that left this run with no usable starting state, so it decides nothing (ADR 0030 §§2–3)", in.ID, in.Sequence)
	}
	// The inner handler gets bytes of its own, as the recorder gives the
	// writer, so no decorator editing its argument in place can change what
	// the builder states (ADR 0030 §1; journal's cloneEnvelope rule, ADR 0017).
	// A nil ctx carries no evidence slot. Construction then fails for an
	// accepted opening, an applied or refused Boost lifecycle report or
	// clearance, or a refused paper Momentum lifecycle report. An ambiguous
	// refusal or a report that fails after it was counted returns
	// event.ProcessingFailedError. The writer returns before building
	// anything in that case (ADR 0030 §§1–3).
	handed := in
	handed.Payload = bytes.Clone(in.Payload)
	ev := &acceptance{}
	defer func() { ev.ended = true }()
	innerCtx := ctx
	if ctx != nil {
		innerCtx = context.WithValue(ctx, acceptanceKey{}, ev)
	}
	out, applyErr := w.inner.Apply(innerCtx, handed)
	if in.Sequence == 1 && in.Type == event.TargetWeightConfigurationEventType {
		w.opening = in
		return out, applyErr
	}
	var failed *event.ProcessingFailedError
	if applyErr != nil && (errors.As(applyErr, &failed) || event.RefusalStopsRun(in.Type)) {
		if in.Sequence == 2 {
			w.noUsableStart = true
		}
		return out, applyErr
	}
	result := StateResult{Opening: w.opening, Input: in, Decisions: out, Err: applyErr, evidence: ev}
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
		w.noUsableStart = start.ApprovalDisposition == "required-approval-not-accepted"
	}
	p, err := w.build(result)
	if err != nil {
		if in.Sequence == 2 {
			w.noUsableStart = true
		}
		return out, stateConstructionError(applyErr, fmt.Errorf("targetweight: build account state for %s: %w", in.ID, err))
	}
	p.Start = start
	if p.Start != nil && len(p.Standing) == 1 {
		p.Standing[0].AcceptedApprovalID = p.Start.AcceptedApprovalID
	}
	state, err := w.inner.stamp(fmt.Sprintf("account-state:%d", in.Sequence), event.AccountStateEventType, event.AccountStateSchemaVersion, in.EventTime, in, p)
	if err != nil {
		if in.Sequence == 2 {
			w.noUsableStart = true
		}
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
