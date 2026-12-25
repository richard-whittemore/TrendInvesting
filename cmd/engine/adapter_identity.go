package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// sourceMarketData is the source the data job writes on the envelopes the
// configured adapter forwards unchanged (adapter/marketdata/kinds.py,
// SOURCE).
const sourceMarketData = "marketdata"

// adapterIdentity checks the run and the one socket source for each
// type (ADR 0016 and ADR 0025, point 3). Check every envelope, including
// the first after a reconnect, which may be forwarded (wireGuard.answer).
type adapterIdentity struct {
	adapter           string
	configurationHash string
	strategyVersion   string
	sourceByType      map[string]string
}

// servingIdentity returns the socket identity check for every mode, including
// resumed runs (ADR 0025, point 3). Recorded inputs bypass the wire guard in
// both resume and shadow replay. Resume alone runs a separate preflight,
// checkRecordedApproval, which refuses to restore state from an approval the
// engine did not record (docs/manual/restart.md, "Resuming after a crash").
func servingIdentity(c composition) *adapterIdentity {
	return &adapterIdentity{
		adapter:           c.adapter,
		configurationHash: c.configurationHash,
		strategyVersion:   c.strategyVersion,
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

// check refuses, before lookup or delivery, a foreign sender (ADR 0025,
// point 3) or an input stamped for another run (docs/manual/engine.md, "What
// it is"). Envelope.Validate owns presence. Each supplied stamp is compared
// exactly, the build included, as the build is part of the strategy version
// (ADR 0016).
func (a *adapterIdentity) check(input event.Envelope) error {
	if source, ok := a.sourceByType[input.Type]; !ok || input.Source != source {
		return fmt.Errorf("engine: input %q of type %q names source %q, and this run's configuration names the adapter %q: this type is not allowed from that source on the socket (ADR 0025, point 3); it is not recorded, and the run stops",
			input.ID, input.Type, input.Source, a.adapter)
	}
	var differences []string
	if got := input.ConfigurationHash; got != "" && got != a.configurationHash {
		differences = append(differences, fmt.Sprintf("configuration_hash received %s, expected %s", quoteIdentity(got), quoteIdentity(a.configurationHash)))
	}
	if got := input.StrategyVersion; got != "" && got != a.strategyVersion {
		differences = append(differences, fmt.Sprintf("strategy_version received %s, expected %s", quoteIdentity(got), quoteIdentity(a.strategyVersion)))
	}
	if len(differences) == 0 {
		return nil
	}
	return fmt.Errorf("engine: refused input %s of type %q from %q for a different run (%s). It is not recorded and the run stops",
		quoteIdentity(input.ID), input.Type, input.Source, strings.Join(differences, ", "))
}

// quoteIdentity bounds the diagnostic for the socket reply (ADR 0014) and
// quotes sender text so it cannot forge a line in the engine's error output.
func quoteIdentity(value string) string {
	const limit = 128
	if len(value) > limit {
		return strconv.Quote(value[:limit]) + "..."
	}
	return strconv.Quote(value)
}
