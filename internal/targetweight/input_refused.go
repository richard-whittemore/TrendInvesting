package targetweight

import (
	"context"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// Apply implements replay.Handler. A venue report the run refuses
// (event.RecordsRefusal) is recorded as refused, beside the error: the log
// commits an input whether or not the run read it, so without the record
// nothing in the log tells a fill the run counted from one it refused. The
// handler makes the record, never the recorder around it, so a replay of
// the inputs makes it again (ADR 0017). A refused approval records nothing
// (ADR 0027).
//
// Invariant: a handler changes its own books only once every check, the
// gate's included, has passed, so a report recorded as refused is counted in
// none. A refused fill or lifecycle report still names the orders it may be
// about, so none is retired as never sent (refusedReport; ADR 0026, point 2,
// "Boost", clarified 2026-12-16). An error after those checks is a defect of
// the engine, recorded as refused although the report was counted: in
// planning the buys that a counted report on the last sell starts, or in
// Boost's verdict count after the gate has ended a retired order.
func (h *Handler) Apply(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
	out, err := h.apply(in)
	if err == nil || !event.RecordsRefusal(in.Type) {
		return out, err
	}
	refused, stampErr := h.stamp("input-refused:"+in.ID, event.InputRefusedEventType, event.InputRefusedSchemaVersion, in.EventTime, in,
		event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: err.Error()})
	if stampErr != nil {
		return out, fmt.Errorf("%w; the refusal could not be recorded: %w", err, stampErr)
	}
	return append(out, refused), err
}
