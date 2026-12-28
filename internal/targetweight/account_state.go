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
	stamp(id, eventType string, version uint32, at time.Time, in event.Envelope, payload interface{ Validate() error }) (event.Envelope, error)
}

// StateResult gives the builder the completed outer Apply result before
// recorder stamping (ADR 0030 §§1–3). Treat envelopes and decisions as
// read-only. ApprovalDisposition is set only for the first state. The
// writer owns the start and both approval references.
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
	armed   bool
}

// WithAccountState opts one run into account state recording (ADR 0030 §§1–3).
// Supply a fresh deterministic builder for this strategy on every run and
// replay. Pass the returned handler directly to the durable recorder.
func WithAccountState(inner StateHandler, build func(StateResult) (event.AccountStatePayload, error)) *stateWriter {
	return &stateWriter{inner: inner, build: build}
}

// WritesAccountState declares the recorder contract before the first input (ADR 0030 §1).
func (*stateWriter) WritesAccountState() {}

// AwaitApproval arms the real handler before configuration (ADR 0027 §6).
func (w *stateWriter) AwaitApproval() {
	w.armed = true
	w.inner.AwaitApproval()
}

// Apply concludes a completed group after the handler has classified it
// (ADR 0030 §§1, 3). Leave the original prefix and both causes for the
// recorder if construction fails. Only the recorder can commit the group.
func (w *stateWriter) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	out, applyErr := w.inner.Apply(ctx, in)
	if in.Sequence == 1 && in.Type == event.TargetWeightConfigurationEventType {
		w.opening = in
		return out, applyErr
	}
	var failed *event.ProcessingFailedError
	if applyErr != nil && (errors.As(applyErr, &failed) || event.RefusalStopsRun(in.Type)) {
		return out, applyErr
	}
	result := StateResult{Opening: w.opening, Input: in, Decisions: out, Err: applyErr}
	var start *event.StateStart
	if in.Sequence == 2 {
		start = &event.StateStart{ConfigurationInputID: w.opening.ID, ApprovalDisposition: "dry"}
		if w.armed {
			start.ApprovalDisposition = "required-approval-not-accepted"
			if in.Type == event.OperatorRunApprovedEventType && applyErr == nil {
				start.ApprovalDisposition = "accepted"
				start.AcceptedApprovalID = new(in.ID)
			}
		}
		result.ApprovalDisposition = start.ApprovalDisposition
	}
	p, err := w.build(result)
	if err != nil {
		return out, errors.Join(applyErr, fmt.Errorf("targetweight: build account state for %s: %w", in.ID, err))
	}
	p.Start = start
	if p.Start != nil && len(p.Standing) == 1 {
		p.Standing[0].AcceptedApprovalID = p.Start.AcceptedApprovalID
	}
	state, err := w.inner.stamp(fmt.Sprintf("account-state:%d", in.Sequence), event.AccountStateEventType, event.AccountStateSchemaVersion, in.EventTime, in, p)
	if err != nil {
		return out, errors.Join(applyErr, err)
	}
	return append(out, state), applyErr
}
