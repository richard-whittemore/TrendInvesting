package main

import (
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// sourceMarketData is the source the data job writes on the envelopes the
// configured adapter forwards unchanged (adapter/marketdata/kinds.py,
// SOURCE).
const sourceMarketData = "marketdata"

// adapterIdentity is the live engine's identity check (ADR 0025, point 3):
// each type has exactly one socket source. Check every envelope because the
// first after a reconnect can be one the adapter forwards (wireGuard.answer).
type adapterIdentity struct {
	adapter      string
	sourceByType map[string]string
}

// servingIdentity returns the socket identity check for every mode, including
// resumed runs (ADR 0025, point 3). Recorded inputs bypass the wire guard in
// both resume and shadow replay. Resume alone runs a separate preflight,
// checkRecordedApproval, which refuses to restore state from an approval the
// engine did not record (docs/manual/restart.md, "Resuming after a crash").
func servingIdentity(c composition) *adapterIdentity {
	return &adapterIdentity{
		adapter: c.adapter,
		sourceByType: map[string]string{
			// The adapter stamps its own outbox entries (adapter/ibkr/loop.py).
			event.AccountSnapshotEventType: c.adapter,
			event.BrokerSnapshotEventType:  c.adapter,
			event.ReconciliationEventType:  c.adapter,
			event.MarginReadingEventType:   c.adapter,
			event.MarkRecordedEventType:    c.adapter,
			event.MarkUnavailableEventType: c.adapter,
			event.FillEventType:            c.adapter,
			event.OrderLifecycleEventType:  c.adapter,
			event.OrderRetiredEventType:    c.adapter,

			// Forwarded with the data job's source (adapter/marketdata/kinds.py, KINDS).
			event.SessionCalendarEventType:  sourceMarketData,
			event.UniverseSnapshotEventType: sourceMarketData,
			event.CompletedBarEventType:     sourceMarketData,
			event.SessionClosedEventType:    sourceMarketData,
			event.CloseHistoryEventType:     sourceMarketData,
			event.SessionRetractedEventType: sourceMarketData,
		},
	}
}

// check returns the refusal of input, or nil when its type is one the socket
// takes and its source is that type's one sender (ADR 0025, point 3). The envelope's own text is quoted, so a sender cannot forge a line
// in the engine's error output.
func (a *adapterIdentity) check(input event.Envelope) error {
	if source, ok := a.sourceByType[input.Type]; ok && input.Source == source {
		return nil
	}
	return fmt.Errorf("engine: input %q of type %q names source %q, and this run's configuration names the adapter %q: this type is not allowed from that source on the socket (ADR 0025, point 3); it is not recorded, and the run stops",
		input.ID, input.Type, input.Source, a.adapter)
}
