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
// it refuses every envelope arriving over the socket that names neither the
// adapter the configuration names nor the data job whose envelopes that
// adapter forwards. Every envelope is checked, not only a connection's
// first, because the first after a reconnect may be a forwarded one. The
// wire guard applies it (wireGuard.answer).
type adapterIdentity struct {
	adapter string
}

// servingIdentity returns the identity check a run of c serves its socket
// under: in dry-run, paper and live, the modes that serve a live adapter. A
// backtest has none. A resumed run serves under the check too, but the records
// a resume recovers and a shadow replay re-decides never pass the wire guard:
// their sources are recorded evidence and are not judged again (AGENTS.md
// rule 6).
func servingIdentity(c composition) *adapterIdentity {
	switch c.mode {
	case modeDryRun, modePaper, modeLive:
		return &adapterIdentity{adapter: c.adapter}
	default:
		return nil
	}
}

// check returns the refusal of input, or nil when the configured adapter
// sent it. The envelope's own text is quoted, so a sender cannot forge a line
// in the engine's error output.
func (a *adapterIdentity) check(input event.Envelope) error {
	if input.Source == a.adapter || input.Source == sourceMarketData {
		return nil
	}
	return fmt.Errorf("engine: input %q of type %q names source %q, and this run's configuration names the adapter %q: a live engine takes inputs only from that adapter, or %q, which it forwards (ADR 0025, point 3); it is not recorded, and the run stops",
		input.ID, input.Type, input.Source, a.adapter, sourceMarketData)
}
