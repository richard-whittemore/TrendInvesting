package targetweight

import (
	"context"
	"errors"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// Apply implements replay.Handler. A venue report the run refuses
// (event.RecordsRefusal) is recorded as refused, beside the error: the log
// commits an input whether or not the run read it, so without the record
// nothing in the log tells a fill the run counted from one it refused. An
// error after the run counted the report is recorded as a processing failure
// instead, and returned as an event.ProcessingFailedError: a defect of the
// engine, in planning the buys that a counted report on the last sell starts
// or in Boost's verdict count after the gate has ended a retired order (ADR
// 0027, note of 2026-12-17). The handler makes either record, never the
// recorder around it, so a replay of the inputs makes it again (ADR 0017). A
// refused approval records nothing (ADR 0027). A refused broker snapshot
// or reconciliation stops the driver too, with a version 1 refusal because
// it never reached the books (docs/manual/restart.md).
//
// Invariant: a handler changes its own books only once every check, the
// gate's included, has passed, and sets counted as it first does, so a report
// recorded as refused is counted in none and one counted is never recorded as
// refused. A refused fill or lifecycle report still names the orders it may be
// about, so none is retired as never sent (refusedReport; ADR 0026, point 2,
// "Boost", clarified 2026-12-16). A driver applies nothing after a processing
// failure: the books are then not what the log's decisions say.
//
// An input whose refusal is recorded and whose payload is ambiguous at any
// depth (event.RefuseAmbiguousPayload) is refused before every
// precondition and decoder, with a version 1 mark and a stopping error:
// the decoder would keep one copy of a key while the committed bytes state
// another, so nothing after it can be trusted to read the account or its
// orders (ADR 0027, "How it is read"; fail closed, AGENTS.md). A fill or
// lifecycle report so refused names every order released before it.
// Invariant: the mark of a payload nested deeper than
// event.LivePayloadKeyDepth is returned but never durable, since its input
// cannot be encoded into a log line; the recorder fails and the run stops
// on the recording failure, so the stop sentence and the adapter's pending
// input are its only evidence (docs/manual/engine.md, "An input that repeats
// a key").
//
// An approval this call accepts, h.approved going from false to true with a
// nil error, is noted in the account-state writer's evidence slot if ctx
// carries one, so a builder can tell which handler accepted it in this call
// (ADR 0030 §§1–2). Applied and refused lifecycle reports and clearances
// leave their ID, type, schema and payload hash. If a lifecycle report or
// clearance fails after it was counted, the slot notes it as refused, but
// nothing reads that note. The writer returns on event.ProcessingFailedError
// before building state (ADR 0030 §3). The notes change no output.
func (h *Handler) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	h.counted = false
	if event.RecordsRefusal(in.Type) {
		if cause := event.RefuseAmbiguousPayload(in.Type, in.Payload); cause != nil {
			noteReport(ctx, h, in, true)
			h.nameAmbiguous(in)
			failed := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: cause, Refused: true}
			return h.recorded(nil, failed, "input-refused:", event.InputRefusedSchemaVersion, in,
				event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: failed.Error()})
		}
	}
	wasApproved := h.approved
	out, err := h.apply(in)
	if err == nil && !wasApproved && h.approved {
		noteAcceptance(ctx, h)
	}
	noteReport(ctx, h, in, err != nil)
	if err == nil || !event.RecordsRefusal(in.Type) {
		return out, err
	}
	if h.counted {
		failed := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: err}
		return h.recorded(out, failed, "input-processing-failed:", event.InputProcessingFailedVersion, in,
			event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: err.Error()})
	}
	if event.RefusalStopsRun(in.Type) {
		err = &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: err, Refused: true}
	}
	return h.recorded(out, err, "input-refused:", event.InputRefusedSchemaVersion, in,
		event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: err.Error()})
}

// recorded is what Apply returns for err: out with the record of it, p, named
// by prefix for in.
func (h *Handler) recorded(out []event.Envelope, err error, prefix string, version uint32, in event.Envelope, p interface{ Validate() error }) ([]event.Envelope, error) {
	record, stampErr := h.stamp(prefix+in.ID, event.InputRefusedEventType, version, in.EventTime, in, p)
	if stampErr != nil {
		return out, fmt.Errorf("%w; the refusal could not be recorded: %w", err, stampErr)
	}
	return append(out, record), err
}

// nameAmbiguous names, for an ambiguous fill or lifecycle report in, every
// order it may be about, as a report refused when read is (refusedReport):
// event.VenueReportNames names every order released before it.
func (h *Handler) nameAmbiguous(in event.Envelope) {
	if in.Type != event.FillEventType && in.Type != event.OrderLifecycleEventType {
		return
	}
	if h.momentum != nil {
		h.momentum.orders.Refused(in)
		return
	}
	_ = h.refusedReport(in, errAmbiguous)
}

// errAmbiguous stands for the refusal nameAmbiguous passes to refusedReport.
var errAmbiguous = errors.New("ambiguous payload")
